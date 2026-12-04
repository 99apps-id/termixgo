package agent

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/99apps-id/termixgo/internal/config"
	"github.com/99apps-id/termixgo/internal/provider"
	"github.com/99apps-id/termixgo/internal/secrets"
)

// Session is one conversation, persisted so /sessions and resume work.
//
// The fields are unexported and reached through methods because a session is
// written by the goroutine running a turn while the terminal keeps reading it:
// the status bar asks for token usage, the transcript for the message list.
// The race detector caught exactly that, and unexported fields are what stop it
// recurring, since an unlocked read no longer compiles.
type Session struct {
	mu sync.Mutex

	id        string
	title     string
	workspace string
	model     string
	// agent names the persona this conversation belongs to. Empty on sessions
	// written before the agent registry existed; they read as the default.
	agent string
	guest bool
	// channelMeta records the messaging transport, chat, and peer identity
	// (numbers, IDs, names, participants) for channel conversations.
	channelMeta *ChannelMeta
	// dir overrides the sessions directory this file is saved to and loaded
	// from. Empty means the shared config.SessionsDir(), which is where the
	// default agent's conversations live.
	dir       string
	createdAt time.Time
	updatedAt time.Time

	messages []provider.Message
	todos    []Todo
	// discovered lists the tools find_tools loaded, in discovery order. It
	// lives with the conversation because the advertised tool list is the
	// first part of every provider's prompt cache: resetting it each turn
	// changed that prefix and re-billed the whole history at the start of
	// every turn.
	discovered []string
	usage      provider.Usage
	costUSD    float64
	// segments is the same spend as usage and costUSD, split by the provider,
	// model and billing mode that spent it. usage stays the display cache;
	// segments are the truth it is checked against, and they are what a
	// mid-session model switch needs so two models' spend never reads as one
	// model's.
	segments []UsageSegment
	// condensed records that the stored transcript was trimmed to the history
	// budget at least once, so the operator is told about it once instead of
	// every turn. It is persisted with the session for the same reason.
	condensed bool
	// inFlight marks a turn that started but has not ended. It is persisted, so
	// a crash leaves a transcript the next process can close off instead of a
	// half turn whose tool call nobody answered.
	inFlight bool
	// interrupted and recoveredCalls are what a load found: a turn that was in
	// flight, and how many tool calls had to be closed off.
	interrupted    bool
	recoveredCalls int
}

// ChannelPeer identifies one sender who participated in a channel session.
type ChannelPeer struct {
	SenderID     string    `json:"senderId"`
	SenderAlt    string    `json:"senderAlt,omitempty"`
	Phone        string    `json:"phone,omitempty"`
	Name         string    `json:"name,omitempty"`
	Admin        bool      `json:"admin,omitempty"`
	LastSeen     time.Time `json:"lastSeen,omitempty"`
	MessageCount int       `json:"messageCount,omitempty"`
}

// ChannelMeta records which messaging channel, account, chat, and peer(s)
// a channel session belongs to so the agent and operator can identify
// numbers, IDs, names, and chat histories across admin and guest chats.
type ChannelMeta struct {
	Channel      string        `json:"channel,omitempty"`
	Account      string        `json:"account,omitempty"`
	ChatID       string        `json:"chatId,omitempty"`
	ChatName     string        `json:"chatName,omitempty"`
	IsGroup      bool          `json:"isGroup,omitempty"`
	SenderID     string        `json:"senderId,omitempty"`
	SenderAlt    string        `json:"senderAlt,omitempty"`
	Phone        string        `json:"phone,omitempty"`
	SenderName   string        `json:"senderName,omitempty"`
	Admin        bool          `json:"admin,omitempty"`
	Participants []ChannelPeer `json:"participants,omitempty"`
}

func cloneChannelMeta(meta *ChannelMeta) *ChannelMeta {
	if meta == nil {
		return nil
	}
	copyMeta := *meta
	if len(meta.Participants) > 0 {
		copyMeta.Participants = make([]ChannelPeer, len(meta.Participants))
		copy(copyMeta.Participants, meta.Participants)
	}
	return &copyMeta
}

// sessionJSON is the persisted shape. It mirrors the fields so the on-disk
// format stays stable across refactors.
type sessionJSON struct {
	ID        string             `json:"id"`
	Title     string             `json:"title"`
	Agent     string             `json:"agent,omitempty"`
	Guest     bool               `json:"guest,omitempty"`
	Channel   *ChannelMeta       `json:"channel,omitempty"`
	Workspace string             `json:"workspace"`
	Model     string             `json:"model"`
	CreatedAt time.Time          `json:"createdAt"`
	UpdatedAt time.Time          `json:"updatedAt"`
	Messages  []provider.Message `json:"messages"`
	Todos     []Todo             `json:"todos,omitempty"`
	// Discovered is the tool search set; see Session.discovered.
	Discovered []string       `json:"discoveredTools,omitempty"`
	Usage      provider.Usage `json:"usage,omitempty"`
	CostUSD    float64        `json:"costUsd,omitempty"`
	Segments   []UsageSegment `json:"segments,omitempty"`
	Condensed  bool           `json:"condensed,omitempty"`
	InFlight   bool           `json:"inFlight,omitempty"`
}

// NewSession starts an empty conversation with a random id.
func NewSession(workspace, model string) *Session {
	return newSession(workspace, model, "")
}

// NewSessionFor starts an empty conversation owned by one agent.
func NewSessionFor(agentName, workspace, model string) *Session {
	return newSession(workspace, model, agentName)
}

// NewSessionWithID starts an empty conversation with a caller-chosen id, which
// is how a channel chat gets one stable session. The id names the session
// file, so it passes the same guard a load does.
func NewSessionWithID(agentName, id, workspace, model string) (*Session, error) {
	if err := checkSessionID(id); err != nil {
		return nil, err
	}
	session := newSession(workspace, model, agentName)
	session.id = id
	return session, nil
}

func newSession(workspace, model, agentName string) *Session {
	now := time.Now()
	return &Session{
		id:        newID(),
		workspace: workspace,
		model:     model,
		agent:     agentName,
		createdAt: now,
		updatedAt: now,
	}
}

func newID() string {
	buffer := make([]byte, 8)
	if _, err := rand.Read(buffer); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buffer)
}

// ID is the session identifier.
func (s *Session) ID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.id
}

// adoptID replaces the id with one the caller has already validated.
//
// A loaded session takes its id from the file, so without this the stored text
// decides where the next save writes. LoadSession confines the id it was asked
// for; this carries that decision into the live object.
func (s *Session) adoptID(id string) {
	s.mu.Lock()
	s.id = id
	s.mu.Unlock()
}

// Workspace is the folder the session was started in.
func (s *Session) Workspace() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.workspace
}

// ToolCallCountSince counts the assistant tool calls added after one message
// index. It is how a caller proves a turn actually consulted a tool instead of
// narrating from memory.
func (s *Session) ToolCallCountSince(mark int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if mark < 0 {
		mark = 0
	}
	if mark > len(s.messages) {
		mark = len(s.messages)
	}
	count := 0
	for _, message := range s.messages[mark:] {
		if message.Role == provider.RoleAssistant {
			count += len(message.ToolCalls)
		}
	}
	return count
}

// Agent is the persona that owns this conversation. A session written before
// the agent registry existed reports the empty string and reads as default.
func (s *Session) Agent() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.agent
}

// SetAgent records the owning persona.
func (s *Session) SetAgent(name string) {
	s.mu.Lock()
	s.agent = strings.TrimSpace(name)
	s.mu.Unlock()
}

// SetGuest marks the session as guest-owned for retention. Existing sessions
// are unclassified unless explicitly marked; callers must not infer ownership.
func (s *Session) SetGuest(guest bool) {
	s.mu.Lock()
	s.guest = guest
	s.mu.Unlock()
}

// Guest reports whether the session was explicitly marked as guest-owned.
func (s *Session) Guest() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.guest
}

// ChannelMeta returns a copy of the session's channel peer metadata, if any.
func (s *Session) ChannelMeta() *ChannelMeta {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneChannelMeta(s.channelMeta)
}

const maxChannelParticipants = 200

// RecordChannelPeer updates the session's channel identity and participant
// roster with the sender of an inbound message.
func (s *Session) RecordChannelPeer(meta ChannelMeta) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.channelMeta == nil {
		s.channelMeta = &ChannelMeta{}
	}
	cur := s.channelMeta
	if v := strings.ToLower(strings.TrimSpace(meta.Channel)); v != "" {
		cur.Channel = v
	}
	if v := strings.TrimSpace(meta.Account); v != "" {
		cur.Account = v
	}
	if v := strings.TrimSpace(meta.ChatID); v != "" {
		cur.ChatID = v
	}
	if v := strings.TrimSpace(meta.ChatName); v != "" {
		cur.ChatName = v
	}
	if meta.IsGroup {
		cur.IsGroup = true
	}
	senderID := strings.TrimSpace(meta.SenderID)
	senderAlt := strings.TrimSpace(meta.SenderAlt)
	phone := strings.TrimSpace(meta.Phone)
	senderName := strings.TrimSpace(meta.SenderName)
	if senderID != "" {
		cur.SenderID = senderID
	}
	if senderAlt != "" {
		cur.SenderAlt = senderAlt
	}
	if phone != "" {
		cur.Phone = phone
	}
	if senderName != "" {
		cur.SenderName = senderName
	}
	cur.Admin = meta.Admin

	if senderID == "" && senderAlt == "" && phone == "" {
		return
	}
	now := time.Now()
	for i := range cur.Participants {
		p := &cur.Participants[i]
		matched := (senderID != "" && strings.EqualFold(p.SenderID, senderID)) ||
			(senderAlt != "" && (strings.EqualFold(p.SenderID, senderAlt) || strings.EqualFold(p.SenderAlt, senderAlt))) ||
			(phone != "" && p.Phone != "" && p.Phone == phone)
		if !matched {
			continue
		}
		if senderID != "" && p.SenderID == "" {
			p.SenderID = senderID
		}
		if senderAlt != "" {
			p.SenderAlt = senderAlt
		}
		if phone != "" {
			p.Phone = phone
		}
		if senderName != "" {
			p.Name = senderName
		}
		if meta.Admin {
			p.Admin = true
		}
		p.LastSeen = now
		p.MessageCount++
		return
	}
	if len(cur.Participants) < maxChannelParticipants {
		cur.Participants = append(cur.Participants, ChannelPeer{
			SenderID:     senderID,
			SenderAlt:    senderAlt,
			Phone:        phone,
			Name:         senderName,
			Admin:        meta.Admin,
			LastSeen:     now,
			MessageCount: 1,
		})
	}
}

// StoreDir is the sessions directory this file lives in, or "" for the shared
// directory the default agent uses.
func (s *Session) StoreDir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dir
}

// SetStoreDir pins the sessions directory this file saves to. The app sets it
// from the owning agent's home before the first save.
func (s *Session) SetStoreDir(dir string) {
	s.mu.Lock()
	s.dir = strings.TrimSpace(dir)
	s.mu.Unlock()
}

// LedgerPath is where this session's usage records live.
func (s *Session) LedgerPath() (string, error) {
	return SessionLedgerPathIn(s.StoreDir(), s.ID())
}

// Title is the short summary shown in a listing. A title saved before the
// environment block was kept out of it still carries the block's first words,
// so it is cut there on the way out.
func (s *Session) Title() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.TrimSpace(stripEnvBlock(s.title))
}

// stripEnvBlock drops the <env> block the runner appends to every user turn.
// It is context for the model, not words the operator typed, and a title made
// from it reads "good morning <env> workspace_root: C:\..." in every listing.
func stripEnvBlock(text string) string {
	if index := strings.Index(text, "<env>"); index >= 0 {
		return text[:index]
	}
	return text
}

// Model is the model id the session runs on.
func (s *Session) Model() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.model
}

// SetModel records the model a session is running on.
//
// It moves the timestamp like the other setters: a session whose model changed
// has changed, and the listing sorts by last activity.
func (s *Session) SetModel(model string) {
	s.mu.Lock()
	s.model = model
	s.updatedAt = time.Now()
	s.mu.Unlock()
}

// CreatedAt is when the session began.
func (s *Session) CreatedAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.createdAt
}

// UpdatedAt is when the session last changed.
func (s *Session) UpdatedAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updatedAt
}

// Messages returns a snapshot of the conversation.
//
// The slice header is copied so a reader can range over it while a turn
// appends. The messages themselves are never mutated after being added, so
// sharing the elements is safe and avoids copying every tool result.
func (s *Session) Messages() []provider.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.messages) == 0 {
		return nil
	}
	snapshot := make([]provider.Message, len(s.messages))
	copy(snapshot, s.messages)
	return snapshot
}

// MessageCount reports how many messages the conversation holds.
func (s *Session) MessageCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.messages)
}

// Todos returns a snapshot of the plan stored with the session.
func (s *Session) Todos() []Todo {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.todos) == 0 {
		return nil
	}
	snapshot := make([]Todo, len(s.todos))
	copy(snapshot, s.todos)
	return snapshot
}

// SetTodos records the plan alongside the conversation.
func (s *Session) SetTodos(todos []Todo) {
	s.mu.Lock()
	if len(todos) == 0 {
		s.todos = nil
	} else {
		s.todos = append([]Todo(nil), todos...)
	}
	s.updatedAt = time.Now()
	s.mu.Unlock()
}

// DiscoveredTools returns the tools find_tools loaded, in discovery order.
func (s *Session) DiscoveredTools() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.discovered...)
}

// AddDiscoveredTools appends newly discovered tools, keeping the order and
// skipping names already present, so the advertised list only ever grows at
// its end.
func (s *Session) AddDiscoveredTools(names []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := make(map[string]bool, len(s.discovered))
	for _, name := range s.discovered {
		seen[name] = true
	}
	for _, name := range names {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		s.discovered = append(s.discovered, name)
	}
}

// Usage is the token accounting for the session.
func (s *Session) Usage() provider.Usage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usage
}

// AddUsage folds more token usage into the session.
func (s *Session) AddUsage(usage provider.Usage) {
	s.mu.Lock()
	s.usage = s.usage.Add(usage)
	s.mu.Unlock()
}

// Segments returns a snapshot of the per-model spend segments.
func (s *Session) Segments() []UsageSegment {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.segments) == 0 {
		return nil
	}
	snapshot := make([]UsageSegment, len(s.segments))
	copy(snapshot, s.segments)
	return snapshot
}

// AuthUsage returns token and cost totals partitioned by auth category (BYOK vs OAuth).
func (s *Session) AuthUsage() AuthUsageSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	return SummarizeAuth(s.segments)
}

// RecordUsage folds one ledger record into the session: its tokens join the
// aggregate, its dollars join the spend when it carries any, and the record
// lands in its provider/model/billing-mode segment. This is the one path a
// measured call takes, so the aggregate can never drift from the segments:
// both are this sum.
func (s *Session) RecordUsage(record UsageRecord) {
	s.mu.Lock()
	s.usage = s.usage.Add(record.Usage.Usage())
	if record.CostUSD != nil {
		s.costUSD += *record.CostUSD
	}
	s.segments = FoldSegment(s.segments, record)
	s.mu.Unlock()
}

// FoldSegmentOnly folds a record into the segments without touching the
// aggregate or the spend. It exists for callers that already folded the
// aggregate through AddUsage and AddCost, where a second fold would count
// the call twice.
func (s *Session) FoldSegmentOnly(record UsageRecord) {
	s.mu.Lock()
	s.segments = FoldSegment(s.segments, record)
	s.mu.Unlock()
}

// ReplaceUsage overwrites the token accounting. A load uses it to repair a
// total no real run could have produced.
func (s *Session) ReplaceUsage(usage provider.Usage) {
	s.mu.Lock()
	s.usage = usage
	s.mu.Unlock()
}

// Cost is the estimated spend across the session.
func (s *Session) Cost() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.costUSD
}

// SetCost records the estimated spend, which a resumed session keeps counting
// against its budget.
func (s *Session) SetCost(cost float64) {
	s.mu.Lock()
	s.costUSD = cost
	s.updatedAt = time.Now()
	s.mu.Unlock()
}

func (s *Session) AddCost(cost float64) {
	s.mu.Lock()
	s.costUSD += cost
	s.updatedAt = time.Now()
	s.mu.Unlock()
}

// AddUser appends a user turn.
func (s *Session) AddUser(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = append(s.messages, provider.Message{Role: provider.RoleUser, Content: text})
	if strings.TrimSpace(s.title) == "" {
		s.title = Shorten(stripEnvBlock(text), 60)
	}
	s.updatedAt = time.Now()
}

// AddUserWithImages appends a user turn that carries image attachments, which
// is how an uploaded image reaches a vision model with its prompt.
func (s *Session) AddUserWithImages(text string, images []provider.Image) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = append(s.messages, provider.Message{
		Role:    provider.RoleUser,
		Content: text,
		Images:  images,
	})
	if strings.TrimSpace(s.title) == "" {
		s.title = Shorten(stripEnvBlock(text), 60)
	}
	s.updatedAt = time.Now()
}

// AddAssistant appends a completed assistant turn.
func (s *Session) AddAssistant(text, reasoning string, calls []provider.ToolCall, items []provider.ReasoningItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = append(s.messages, provider.Message{
		Role:           provider.RoleAssistant,
		Content:        text,
		Reasoning:      reasoning,
		ReasoningItems: items,
		ToolCalls:      calls,
	})
	s.updatedAt = time.Now()
}

// AddToolResult appends a tool result.
func (s *Session) AddToolResult(id, name, output string) {
	s.addToolResult(id, name, output, false)
}

func (s *Session) addToolResult(id, name, output string, failed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = append(s.messages, provider.Message{
		Role:       provider.RoleTool,
		Content:    output,
		ToolID:     id,
		Name:       name,
		ToolFailed: failed,
	})
	s.updatedAt = time.Now()
}

// AddImages appends a user turn carrying image attachments. Providers accept
// images on a user message but not on a tool message, so a tool that produced an
// image (read_image) follows its tool result with this call.
func (s *Session) AddImages(text string, images []provider.Image) {
	if len(images) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = append(s.messages, provider.Message{
		Role:    provider.RoleUser,
		Content: text,
		Images:  images,
	})
	s.updatedAt = time.Now()
}

// Reset clears the conversation but keeps the identity.
func (s *Session) Reset() {
	s.mu.Lock()
	s.messages = nil
	s.todos = nil
	s.usage = provider.Usage{}
	s.costUSD = 0
	s.segments = nil
	s.title = ""
	s.condensed = false
	s.updatedAt = time.Now()
	s.mu.Unlock()
}

const toolImageBridgeText = "Image data read by the tools above is attached for you to see."

func isRealUserTurn(msg provider.Message) bool {
	if msg.Role != provider.RoleUser {
		return false
	}
	if strings.HasPrefix(msg.Content, summaryPrefix) {
		return false
	}
	if msg.Content == toolImageBridgeText {
		return false
	}
	return true
}

// LastUserPrompt returns the most recent operator-authored user message, if any.
func (s *Session) LastUserPrompt() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.messages) - 1; i >= 0; i-- {
		if strings.HasPrefix(s.messages[i].Content, summaryPrefix) {
			return "", false
		}
		if isRealUserTurn(s.messages[i]) {
			return s.messages[i].Content, true
		}
	}
	return "", false
}

// PopLastTurn removes the most recent user turn and every assistant/tool
// message after it, returning the popped user prompt so the UI can load it
// back into the composer for editing.
func (s *Session) PopLastTurn() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.messages) - 1; i >= 0; i-- {
		if strings.HasPrefix(s.messages[i].Content, summaryPrefix) {
			return "", false
		}
		if isRealUserTurn(s.messages[i]) {
			prompt := s.messages[i].Content
			s.messages = s.messages[:i]
			s.updatedAt = time.Now()
			return prompt, true
		}
	}
	return "", false
}

// summaryPrefix marks a brief that stands in for turns which are no longer in
// the history. The model has to know the text is a record, not a fresh
// instruction, or a summary of an old request reads as a new one.
const summaryPrefix = "Earlier in this session, condensed:\n"

// InsertSummary replaces the messages before the current turn with one brief of
// them, keeping the brief's role as user so the sequence stays valid.
//
// This is the one place a summary rewrites stored history. It exists because
// the brief is read on every later step: keeping it only in the request would
// mean paying for the same summarisation call again at every step, and the
// point of the call is to stop re-reading the turns it replaced.
//
// It refuses to change anything when there is nothing before the current turn
// to replace, or when an inserted brief would not begin the list, which is the
// same rule Compact obeys: a request may not open with a tool result.
func (s *Session) InsertSummary(brief string) bool {
	trimmed := strings.TrimSpace(brief)
	if trimmed == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	start := currentTurnStart(s.messages)
	if start < 1 {
		return false
	}
	replacement := make([]provider.Message, 0, len(s.messages)-start+1)
	replacement = append(replacement, provider.Message{
		Role:    provider.RoleUser,
		Content: summaryPrefix + trimmed,
	})
	replacement = append(replacement, s.messages[start:]...)
	s.messages = replacement
	s.updatedAt = time.Now()
	return true
}

// Turns counts user messages.
func (s *Session) Turns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, message := range s.messages {
		if message.Role == provider.RoleUser {
			count++
		}
	}
	return count
}

// LastAssistantText returns the newest non-empty assistant message, which is
// the answer a caller reports after a turn.
func (s *Session) LastAssistantText() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for index := len(s.messages) - 1; index >= 0; index-- {
		message := s.messages[index]
		if message.Role == provider.RoleAssistant && strings.TrimSpace(message.Content) != "" {
			return message.Content
		}
	}
	return ""
}

// LastAssistantTextSince returns the newest non-empty assistant message at or
// after mark. With a mark taken before a turn, it reports the answer this turn
// produced: an empty result means the turn said nothing, which is not the same
// as the previous turn's answer.
//
// The mark is a message count taken before the turn, so trimming the head of
// the transcript between the mark and this call would leave it past the end and
// the answer would be missed. The search therefore never starts after the
// current turn: the messages from there on are what this turn produced.
func (s *Session) LastAssistantTextSince(mark int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if mark < 0 {
		mark = 0
	}
	if turnStart := currentTurnStart(s.messages); mark > turnStart {
		mark = turnStart
	}
	for index := len(s.messages) - 1; index >= mark; index-- {
		message := s.messages[index]
		if message.Role == provider.RoleAssistant && strings.TrimSpace(message.Content) != "" {
			return message.Content
		}
	}
	return ""
}

// CompactStoredHistory trims the stored transcript to the same budget the
// request uses, and reports whether it changed anything.
//
// Without this the transcript grew for the life of a session: every turn
// appended its tool outputs up to the per-call cap, Save rewrote the whole file
// at the end of every turn, and nothing ever dropped a message. Compaction only
// ever bounded the request, so a delivered transcript that the model could not
// read in full was still kept on disk and in memory forever.
//
// It deliberately uses the same rule as the request, so the stored history
// holds exactly what the model was working from: older turns are elided and the
// oldest may be dropped, never opening with a tool result. A session with one
// turn only is left alone, because there is no earlier turn to condense and
// naming a fresh session reads its turn count.
func (s *Session) CompactStoredHistory(budgetTokens int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if budgetTokens <= 0 || len(s.messages) <= keepMinMessages {
		return false
	}
	userTurns := 0
	for _, message := range s.messages {
		if message.Role == provider.RoleUser {
			userTurns++
		}
	}
	if userTurns < 2 {
		return false
	}
	before := EstimateMessages(s.messages)
	if before <= budgetTokens {
		return false
	}
	trimmed := Compact(s.messages, budgetTokens)
	if after := EstimateMessages(trimmed); after >= before {
		return false
	}
	s.messages = trimmed
	s.condensed = true
	s.updatedAt = time.Now()
	return true
}

// Condensed reports whether the stored transcript has been trimmed to the
// history budget, which is what the one-time notice to the operator is for.
func (s *Session) Condensed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.condensed
}

// BeginTurn marks a turn as in flight. The caller saves after this, so a crash
// during the very first model call still leaves the prompt on disk instead of
// losing the request.
func (s *Session) BeginTurn() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inFlight = true
	s.updatedAt = time.Now()
}

// EndTurn clears the in-flight marker. It runs even when the turn failed: a
// failed turn is finished, not interrupted.
func (s *Session) EndTurn() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inFlight = false
}

// InFlight reports whether a turn is currently marked as running.
func (s *Session) InFlight() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inFlight
}

// RecoveryNotice describes an interrupted turn found at load time, or the empty
// string when the session was loaded cleanly.
func (s *Session) RecoveryNotice() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.interrupted {
		return ""
	}
	if s.recoveredCalls == 0 {
		return "The previous turn was interrupted by a restart. The conversation was restored to its last completed step; send your request again if it never got an answer."
	}
	return fmt.Sprintf("The previous turn was interrupted by a restart. %d tool call(s) never returned, so each was closed off as having an unknown effect; check the result before repeating one.", s.recoveredCalls)
}

// recoverInterrupted closes a turn that a crash left open. A provider rejects a
// history that ends with an unanswered tool call, so every call the last
// assistant step made without a result gets one synthetic result. The text says
// plainly that the effect is unknown: re-running such a call could repeat an
// edit or a command whose first attempt already happened.
func (s *Session) recoverInterrupted() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inFlight = false
	s.interrupted = true
	if len(s.messages) == 0 {
		return
	}

	lastAssistant := -1
	for index := len(s.messages) - 1; index >= 0; index-- {
		switch s.messages[index].Role {
		case provider.RoleAssistant:
			lastAssistant = index
		case provider.RoleUser:
			// The turn never produced a step, so there is no call to close.
		}
		if lastAssistant >= 0 || s.messages[index].Role == provider.RoleUser {
			break
		}
	}
	if lastAssistant < 0 || len(s.messages[lastAssistant].ToolCalls) == 0 {
		return
	}

	answeredIDs := map[string]bool{}
	answeredNames := map[string]bool{}
	for _, message := range s.messages[lastAssistant+1:] {
		if message.Role != provider.RoleTool {
			continue
		}
		if message.ToolID != "" {
			answeredIDs[message.ToolID] = true
		}
		if message.Name != "" {
			answeredNames[message.Name] = true
		}
	}
	for _, call := range s.messages[lastAssistant].ToolCalls {
		answered := answeredNames[call.Name]
		if call.ID != "" {
			answered = answeredIDs[call.ID]
		}
		if answered {
			continue
		}
		s.messages = append(s.messages, provider.Message{
			Role:    provider.RoleTool,
			ToolID:  call.ID,
			Name:    call.Name,
			Content: "The process restarted while this call was in flight. Whether it took effect is unknown; check the result before repeating it. (recovered after a restart)",
		})
		s.recoveredCalls++
	}
	s.updatedAt = time.Now()
}

// snapshot copies the state for persistence, taken under the lock.
func (s *Session) snapshot() sessionJSON {
	s.mu.Lock()
	defer s.mu.Unlock()
	messages := make([]provider.Message, len(s.messages))
	copy(messages, s.messages)
	todos := make([]Todo, len(s.todos))
	copy(todos, s.todos)
	segments := make([]UsageSegment, len(s.segments))
	copy(segments, s.segments)
	return sessionJSON{
		ID:         s.id,
		Title:      s.title,
		Agent:      s.agent,
		Guest:      s.guest,
		Channel:    cloneChannelMeta(s.channelMeta),
		Workspace:  s.workspace,
		Model:      s.model,
		CreatedAt:  s.createdAt,
		UpdatedAt:  s.updatedAt,
		Messages:   messages,
		Todos:      todos,
		Discovered: append([]string(nil), s.discovered...),
		Usage:      s.usage,
		CostUSD:    s.costUSD,
		Segments:   segments,
		Condensed:  s.condensed,
		InFlight:   s.inFlight,
	}
}

// Save writes the session to its sessions directory: the one pinned on the
// session when it belongs to a named agent, and the shared directory
// otherwise.
func (s *Session) Save() error {
	dir, err := sessionsDir(s.StoreDir())
	if err != nil {
		return err
	}
	// The snapshot is taken under the lock and marshalled outside it: holding
	// the lock through a disk write would block the run for no reason.
	state := s.snapshot()
	// The id names the file, so it is checked the same way a read is. Without
	// this a session whose stored id was "../../pwned" wrote its transcript one
	// level above the sessions directory, on the first turn after it loaded.
	if err := checkSessionID(state.ID); err != nil {
		return fmt.Errorf("cannot save session: %w", err)
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode session: %w", err)
	}
	path := filepath.Join(dir, state.ID+".json")
	// The temp name is unique per call: Save is called from the run loop and
	// the UI persist hook at overlapping times, and one fixed .tmp name let a
	// second writer clobber the first one's JSON mid-rename.
	tmpFile, tmpErr := os.CreateTemp(dir, state.ID+"-*.tmp")
	if tmpErr != nil {
		return fmt.Errorf("write session: %w", tmpErr)
	}
	tmp := tmpFile.Name()
	if _, err := tmpFile.Write(appendNewline(data)); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("write session: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write session: %w", err)
	}
	// The mode above only counts on POSIX. On Windows a plain write inherits
	// the parent directory's grants, and a conversation can contain a key the
	// operator pasted into it, so the file is restricted explicitly.
	if err := secrets.RestrictFile(tmp); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("protect session: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace session: %w", err)
	}
	// A rename can drop a freshly applied ACL on some filesystems.
	return secrets.RestrictFile(path)
}

// LoadSession reads one session by id from the shared sessions directory.
func LoadSession(id string) (*Session, error) {
	return LoadSessionIn("", id)
}

// LoadSessionIn reads one session by id from one sessions directory. An empty
// dir means the shared directory.
//
// The id is confined to the sessions directory, the same guard DeleteSession
// applies. Joining an unchecked id let "../name" read a file one level above the
// directory, and the id is operator input from /sessions, which is exactly where
// a separator has to be refused rather than joined.
func LoadSessionIn(dir, id string) (*Session, error) {
	if err := checkSessionID(id); err != nil {
		return nil, err
	}
	resolved, err := sessionsDir(dir)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(resolved, id+".json"))
	if err != nil {
		return nil, fmt.Errorf("read session %s: %w", id, err)
	}
	var state sessionJSON
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("parse session %s: %w", id, err)
	}
	session := fromJSON(state)
	session.adoptID(id)
	session.SetStoreDir(dir)
	repairImpossibleUsage(session)
	session.messages = repairElidedToolCallsInHistory(session.messages)
	// A stored turn still marked in flight means the process did not finish it.
	// Closing it here makes every load path safe, including a channel session
	// and a resumed terminal session, without a model call.
	if session.inFlight {
		session.recoverInterrupted()
	}
	return session, nil
}

// repairImpossibleUsage resets a stored usage total that no real run could have
// produced. The old per-chunk accounting counted a step's tokens once for every
// streamed chunk, so some sessions recorded hundreds of millions of prompt
// tokens. A request can never exceed the model's context window, so the total
// across steps cannot exceed the number of steps times the window; a figure
// past twice that is treated as corrupt and rebuilt from the messages. The cost
// derived from it is scaled by the same factor.
func repairImpossibleUsage(session *Session) {
	messages := session.Messages()
	steps := 0
	for _, message := range messages {
		if message.Role == provider.RoleAssistant {
			steps++
		}
	}
	if steps == 0 {
		return
	}
	stored := session.Usage()
	if stored.PromptTokens <= 0 {
		return
	}
	window := provider.DefaultContextWindow
	if model, ok := provider.ModelByID(session.Model()); ok {
		window = model.Window()
	}
	if int64(stored.PromptTokens) <= int64(steps)*int64(window)*2 {
		return
	}
	recomputed := recomputeUsage(messages)
	if stored.TotalTokens > 0 {
		session.SetCost(session.Cost() * float64(recomputed.TotalTokens) / float64(stored.TotalTokens))
	}
	session.ReplaceUsage(recomputed)
}

// recomputeUsage estimates the usage a conversation corresponds to by summing
// the prompt the model received at each assistant step. It is the honest
// fallback when a stored total is corrupt, not a replacement for the provider's
// own number.
func recomputeUsage(messages []provider.Message) provider.Usage {
	var usage provider.Usage
	for index, message := range messages {
		if message.Role != provider.RoleAssistant {
			continue
		}
		usage.PromptTokens += EstimateMessages(messages[:index])
		usage.CompletionTokens += estimateMessageTokens(message)
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	return usage
}

// fromJSON builds a live session from persisted state.
func fromJSON(state sessionJSON) *Session {
	created := state.CreatedAt
	if created.IsZero() {
		created = time.Now()
	}
	updated := state.UpdatedAt
	if updated.IsZero() {
		updated = created
	}
	return &Session{
		id:          state.ID,
		title:       state.Title,
		agent:       state.Agent,
		guest:       state.Guest,
		channelMeta: cloneChannelMeta(state.Channel),
		workspace:   state.Workspace,
		model:       state.Model,
		createdAt:   created,
		updatedAt:   updated,
		messages:    state.Messages,
		todos:       state.Todos,
		discovered:  state.Discovered,
		usage:       state.Usage,
		costUSD:     state.CostUSD,
		segments:    state.Segments,
		condensed:   state.Condensed,
		inFlight:    state.InFlight,
	}
}

// SessionSummary is the listing shown by /sessions.
type SessionSummary struct {
	ID    string
	Title string
	// Agent is the owning persona; empty reads as the default agent.
	Agent     string
	Model     string
	UpdatedAt time.Time
	Turns     int
	// Workspace is the folder the conversation ran in, so a resume can refuse
	// to carry one project's history into another.
	Workspace string
	// CostUSD and Tokens are what the conversation spent. A plan model has no
	// dollar figure, so a session with tokens and no cost reads as unpriced.
	CostUSD float64
	Tokens  int
	// Changes is the estimate of what the session did to files.
	Changes SessionChanges
	// Channel carries messaging peer identity when the session belongs to Telegram or WhatsApp.
	Channel *ChannelMeta
}

// sessionsDir resolves the directory a session file lives in, creating it
// when missing. An empty override means the shared sessions directory, which
// is where the default agent's conversations live.
func sessionsDir(override string) (string, error) {
	trimmed := strings.TrimSpace(override)
	if trimmed == "" {
		return config.SessionsDir()
	}
	if err := os.MkdirAll(trimmed, 0o700); err != nil {
		return "", fmt.Errorf("create sessions directory: %w", err)
	}
	return trimmed, nil
}

// ListSessions returns saved sessions, newest first.
func ListSessions() ([]SessionSummary, error) {
	return ListSessionsIn("")
}

// ListSessionsIn lists the saved sessions of one sessions directory.
func ListSessionsIn(dir string) ([]SessionSummary, error) {
	sessionsPath, err := sessionsDir(dir)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(sessionsPath)
	if err != nil {
		return nil, err
	}
	summaries := make([]SessionSummary, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(sessionsPath, entry.Name()))
		if err != nil {
			continue
		}
		var state sessionJSON
		if json.Unmarshal(data, &state) != nil {
			continue
		}
		session := fromJSON(state)
		summaries = append(summaries, SessionSummary{
			ID:        session.ID(),
			Title:     session.Title(),
			Agent:     session.Agent(),
			Model:     session.Model(),
			UpdatedAt: session.UpdatedAt(),
			Turns:     session.Turns(),
			Workspace: session.Workspace(),
			CostUSD:   state.CostUSD,
			Tokens:    state.Usage.TotalTokens,
			Changes:   SummarizeChanges(state.Messages),
			Channel:   cloneChannelMeta(state.Channel),
		})
	}
	sort.Slice(summaries, func(i, j int) bool { return summaries[i].UpdatedAt.After(summaries[j].UpdatedAt) })
	return summaries, nil
}

// LatestSessionFor returns the newest session owned by one agent in a sessions
// directory. A session stored before the agent registry existed has no agent
// and reads as the default agent's.
func LatestSessionFor(agentName, dir string) (SessionSummary, bool, error) {
	return LatestSessionIn(agentName, dir, "")
}

// LatestSessionIn is LatestSessionFor limited to one workspace. An empty
// workspace matches any. Comparing the cleaned, case-folded path keeps a
// Windows drive letter's case from splitting one folder into two.
func LatestSessionIn(agentName, dir, workspace string) (SessionSummary, bool, error) {
	want := normalizeWorkspace(workspace)
	summary, ok, err := latestSessionMatching(agentName, dir, func(s SessionSummary) bool {
		return want == "" || normalizeWorkspace(s.Workspace) == want
	})
	return summary, ok, err
}

func normalizeWorkspace(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}
	cleaned := filepath.Clean(trimmed)
	if runtime.GOOS == "windows" {
		cleaned = strings.ToLower(cleaned)
	}
	return cleaned
}

func latestSessionMatching(agentName, dir string, keep func(SessionSummary) bool) (SessionSummary, bool, error) {
	summaries, err := ListSessionsIn(dir)
	if err != nil {
		return SessionSummary{}, false, err
	}
	trimmed := strings.TrimSpace(agentName)
	if trimmed == "" {
		trimmed = "default"
	}
	for _, summary := range summaries {
		owner := strings.TrimSpace(summary.Agent)
		if owner == "" {
			owner = "default"
		}
		if owner == trimmed && keep(summary) {
			return summary, true, nil
		}
	}
	return SessionSummary{}, false, nil
}
