package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/99apps-id/termixgo/internal/channel"
	"github.com/99apps-id/termixgo/internal/config"
	"github.com/99apps-id/termixgo/internal/provider"
)

// AgentSessionsDir pairs an agent name with the directory storing its session JSON files.
type AgentSessionsDir struct {
	Agent string
	Dir   string
}

// ChannelChatListRequest filters channel conversations returned by list_channel_chats.
type ChannelChatListRequest struct {
	Channel   string
	Account   string
	Role      string // "", "all", "admin", "guest", "pending"
	Query     string
	Limit     int
	AllAgents bool
}

// ChannelHistoryRequest selects one channel conversation and a slice of its messages.
type ChannelHistoryRequest struct {
	Target       string // session_id, chat_id, sender_id, phone number, or peer name
	Channel      string
	Account      string
	Search       string
	Limit        int
	Offset       int
	HasOffset    bool
	IncludeTools bool
	AllAgents    bool
}

// minPhoneDigits is the shortest digit run read as a phone number. A shorter
// one is a fragment of free text, not a number worth matching on.
const minPhoneDigits = 5

// ExtractWhatsAppPhone returns digits when raw is a WhatsApp phone JID or bare
// phone number (converting leading 08 to 628). Opaque @lid and @g.us JIDs
// return empty because they are not phone numbers.
func ExtractWhatsAppPhone(raw string) string {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return ""
	}
	user, domain, hasDomain := strings.Cut(trimmed, "@")
	if hasDomain && domain != "s.whatsapp.net" && domain != "c.us" && domain != "hosted" {
		return ""
	}
	if colon := strings.IndexByte(user, ':'); colon >= 0 {
		user = user[:colon]
	}
	var digits strings.Builder
	for _, r := range user {
		switch {
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
		case !hasDomain && strings.ContainsRune("+-(). ", r):
		default:
			// Free text such as a name is not a phone number. Reading its
			// digits anyway turned a query like "Budi 2" into the needle "2",
			// which then matched every number containing a 2.
			return ""
		}
	}
	phone := digits.String()
	if len(phone) < minPhoneDigits {
		return ""
	}
	if strings.HasPrefix(phone, "08") {
		phone = "62" + phone[1:]
	}
	return phone
}

// PhoneFromChannelRequest extracts the best readable phone number from a channel request.
func PhoneFromChannelRequest(kind, senderID, senderAlt, chatID string) string {
	if strings.ToLower(strings.TrimSpace(kind)) != config.ChannelWhatsApp {
		return ""
	}
	for _, candidate := range []string{senderID, senderAlt, chatID} {
		if phone := ExtractWhatsAppPhone(candidate); phone != "" {
			return phone
		}
	}
	return ""
}

// InferChannelMetaFromSessionID derives best-effort channel metadata for legacy
// channel session files saved before structured ChannelMeta was persisted.
func InferChannelMetaFromSessionID(id string, guest bool) *ChannelMeta {
	if !strings.HasPrefix(id, "chan-") {
		return nil
	}
	rest := strings.TrimPrefix(id, "chan-")
	if strings.HasPrefix(rest, "shared-") {
		return &ChannelMeta{
			Channel:  "shared",
			Account:  strings.TrimPrefix(rest, "shared-"),
			ChatName: "shared session (" + strings.TrimPrefix(rest, "shared-") + ")",
			Admin:    !guest,
		}
	}
	var kind string
	switch {
	case strings.HasPrefix(rest, "telegram-"):
		kind = config.ChannelTelegram
		rest = strings.TrimPrefix(rest, "telegram-")
	case strings.HasPrefix(rest, "whatsapp-"):
		kind = config.ChannelWhatsApp
		rest = strings.TrimPrefix(rest, "whatsapp-")
	default:
		return nil
	}
	isGuest := guest
	if strings.HasSuffix(rest, "-guest") {
		isGuest = true
		rest = strings.TrimSuffix(rest, "-guest")
	}
	account, rawChat, ok := strings.Cut(rest, "-")
	if !ok || account == "" || rawChat == "" {
		return nil
	}
	// Strip the 32-hex-char sender hash appended to group guest sessions.
	if isGuest && len(rawChat) > 33 && rawChat[len(rawChat)-33] == '-' && isHexString(rawChat[len(rawChat)-32:]) {
		rawChat = rawChat[:len(rawChat)-33]
	}

	meta := &ChannelMeta{
		Channel: kind,
		Account: account,
		Admin:   !isGuest,
	}
	switch kind {
	case config.ChannelWhatsApp:
		switch {
		case strings.HasSuffix(rawChat, "-s-whatsapp-net"):
			num := strings.TrimSuffix(rawChat, "-s-whatsapp-net")
			meta.ChatID = num + "@s.whatsapp.net"
			meta.SenderID = meta.ChatID
			meta.Phone = ExtractWhatsAppPhone(meta.ChatID)
		case strings.HasSuffix(rawChat, "-lid"):
			num := strings.TrimSuffix(rawChat, "-lid")
			meta.ChatID = num + "@lid"
			meta.SenderID = meta.ChatID
		case strings.HasSuffix(rawChat, "-g-us"):
			num := strings.TrimSuffix(rawChat, "-g-us")
			meta.ChatID = num + "@g.us"
			meta.IsGroup = true
		default:
			meta.ChatID = rawChat
			meta.SenderID = rawChat
			meta.Phone = ExtractWhatsAppPhone(rawChat)
		}
	case config.ChannelTelegram:
		// sanitizeSessionPart converts a leading '-' in negative group IDs into '-',
		// leaving rawChat like "-1001234567890" after cutting account + '-'.
		meta.ChatID = rawChat
		if strings.HasPrefix(rawChat, "-") {
			meta.IsGroup = true
		} else {
			meta.SenderID = rawChat
		}
	}
	return meta
}

func isHexString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

type channelChatRecord struct {
	SessionID string
	// FileKey is the file stem the session is stored under. It is what
	// LoadSessionIn opens, and it can differ from SessionID (the id inside the
	// file) for a renamed or restored file.
	FileKey       string
	Dir           string
	Agent         string
	Meta          ChannelMeta
	Title         string
	Turns         int
	MessageCount  int
	CreatedAt     time.Time
	UpdatedAt     time.Time
	LastPreview   string
	PendingCode   string
	IsPendingOnly bool
}

func loadChannelChatRecords(dirs []AgentSessionsDir, resolveAlt func(channelName, account, rawID string) string) []channelChatRecord {
	seenDirs := map[string]bool{}
	seenFiles := map[string]bool{}
	var records []channelChatRecord

	for _, item := range dirs {
		dir := strings.TrimSpace(item.Dir)
		if dir == "" {
			continue
		}
		cleanDir := filepath.Clean(dir)
		if seenDirs[cleanDir] {
			continue
		}
		seenDirs[cleanDir] = true

		entries, err := os.ReadDir(cleanDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			fullPath := filepath.Join(cleanDir, entry.Name())
			if seenFiles[fullPath] {
				continue
			}
			seenFiles[fullPath] = true

			data, err := os.ReadFile(fullPath)
			if err != nil {
				continue
			}
			var state sessionJSON
			if json.Unmarshal(data, &state) != nil {
				continue
			}
			id := strings.TrimSuffix(entry.Name(), ".json")
			if state.ID != "" {
				id = state.ID
			}
			var meta *ChannelMeta
			if state.Channel != nil {
				meta = cloneChannelMeta(state.Channel)
			} else {
				meta = InferChannelMetaFromSessionID(id, state.Guest)
			}
			if meta == nil {
				continue
			}
			if meta.Channel == "" {
				if inferred := InferChannelMetaFromSessionID(id, state.Guest); inferred != nil {
					meta.Channel = inferred.Channel
					if meta.Account == "" {
						meta.Account = inferred.Account
					}
					if meta.ChatID == "" {
						meta.ChatID = inferred.ChatID
					}
				}
			}
			if state.Guest {
				meta.Admin = false
			}
			enrichChannelMeta(meta, resolveAlt)

			agentName := strings.TrimSpace(state.Agent)
			if agentName == "" {
				agentName = strings.TrimSpace(item.Agent)
			}
			if agentName == "" {
				agentName = config.FinalAgentName
			}

			turns := 0
			lastPreview := ""
			for _, m := range state.Messages {
				if isRealUserTurn(m) {
					turns++
					if cleaned := cleanChannelMessageText(m.Content); cleaned != "" {
						lastPreview = Shorten(cleaned, 100)
					}
				}
			}
			updated := state.UpdatedAt
			if updated.IsZero() {
				updated = state.CreatedAt
			}
			records = append(records, channelChatRecord{
				SessionID:    id,
				FileKey:      strings.TrimSuffix(entry.Name(), ".json"),
				Dir:          cleanDir,
				Agent:        agentName,
				Meta:         *meta,
				Title:        strings.TrimSpace(stripEnvBlock(state.Title)),
				Turns:        turns,
				MessageCount: len(state.Messages),
				CreatedAt:    state.CreatedAt,
				UpdatedAt:    updated,
				LastPreview:  lastPreview,
			})
		}
	}

	sort.Slice(records, func(i, j int) bool {
		return records[i].UpdatedAt.After(records[j].UpdatedAt)
	})
	return records
}

func enrichChannelMeta(meta *ChannelMeta, resolveAlt func(channelName, account, rawID string) string) {
	if meta == nil {
		return
	}
	if meta.Channel == config.ChannelWhatsApp {
		if resolveAlt != nil && meta.SenderAlt == "" {
			for _, candidate := range []string{meta.SenderID, meta.ChatID} {
				if strings.HasSuffix(strings.ToLower(candidate), "@lid") {
					if alt := strings.TrimSpace(resolveAlt(meta.Channel, meta.Account, candidate)); alt != "" {
						meta.SenderAlt = alt
						break
					}
				}
			}
		}
		if meta.Phone == "" {
			meta.Phone = PhoneFromChannelRequest(meta.Channel, meta.SenderID, meta.SenderAlt, meta.ChatID)
		}
		for i := range meta.Participants {
			p := &meta.Participants[i]
			if resolveAlt != nil && p.SenderAlt == "" && strings.HasSuffix(strings.ToLower(p.SenderID), "@lid") {
				if alt := strings.TrimSpace(resolveAlt(meta.Channel, meta.Account, p.SenderID)); alt != "" {
					p.SenderAlt = alt
				}
			}
			if p.Phone == "" {
				p.Phone = PhoneFromChannelRequest(meta.Channel, p.SenderID, p.SenderAlt, "")
			}
		}
	}
}

func normalizeChannelFilter(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "telegram", "tg":
		return config.ChannelTelegram
	case "whatsapp", "wa":
		return config.ChannelWhatsApp
	case "shared":
		return "shared"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func recordMatchesQuery(rec channelChatRecord, query string) bool {
	needle := strings.ToLower(strings.TrimSpace(query))
	if needle == "" {
		return true
	}
	canonNeedle := channel.CanonicalID(needle)
	phoneNeedle := ExtractWhatsAppPhone(needle)

	haystacks := []string{
		rec.SessionID,
		rec.Agent,
		rec.Title,
		rec.LastPreview,
		rec.Meta.Channel,
		rec.Meta.Account,
		rec.Meta.ChatID,
		rec.Meta.ChatName,
		rec.Meta.SenderID,
		rec.Meta.SenderAlt,
		rec.Meta.Phone,
		rec.Meta.SenderName,
		rec.PendingCode,
	}
	for _, p := range rec.Meta.Participants {
		haystacks = append(haystacks, p.SenderID, p.SenderAlt, p.Phone, p.Name)
	}
	for _, h := range haystacks {
		if h == "" {
			continue
		}
		lower := strings.ToLower(h)
		if strings.Contains(lower, needle) {
			return true
		}
		if canonNeedle != "" {
			if ch := channel.CanonicalID(h); ch != "" && strings.Contains(ch, canonNeedle) {
				return true
			}
		}
		if phoneNeedle != "" {
			if ph := ExtractWhatsAppPhone(h); ph != "" && strings.Contains(ph, phoneNeedle) {
				return true
			}
		}
	}
	return false
}

func recordExactMatchScore(rec channelChatRecord, target string) int {
	needle := strings.ToLower(strings.TrimSpace(target))
	if needle == "" {
		return 0
	}
	if strings.EqualFold(rec.SessionID, needle) || (rec.FileKey != "" && strings.EqualFold(rec.FileKey, needle)) {
		return 100
	}
	canonTarget := channel.CanonicalID(needle)
	phoneTarget := ExtractWhatsAppPhone(needle)

	for _, id := range []string{rec.Meta.ChatID, rec.Meta.SenderID, rec.Meta.SenderAlt, rec.Meta.Phone} {
		if id == "" {
			continue
		}
		if strings.EqualFold(id, needle) {
			return 90
		}
		if phoneTarget != "" && ExtractWhatsAppPhone(id) == phoneTarget {
			return 85
		}
		if canonTarget != "" && channel.CanonicalID(id) == canonTarget {
			return 80
		}
	}
	for _, p := range rec.Meta.Participants {
		for _, id := range []string{p.SenderID, p.SenderAlt, p.Phone} {
			if id == "" {
				continue
			}
			if strings.EqualFold(id, needle) {
				return 75
			}
			if phoneTarget != "" && ExtractWhatsAppPhone(id) == phoneTarget {
				return 72
			}
			if canonTarget != "" && channel.CanonicalID(id) == canonTarget {
				return 70
			}
		}
	}
	if rec.Meta.SenderName != "" && strings.EqualFold(rec.Meta.SenderName, needle) {
		return 65
	}
	if rec.Meta.ChatName != "" && strings.EqualFold(rec.Meta.ChatName, needle) {
		return 60
	}
	if recordMatchesQuery(rec, target) {
		return 30
	}
	return 0
}

// ListChannelChatsInDirs lists all Telegram and WhatsApp conversations across
// admin, guest, group, and pending-pairing peers.
func ListChannelChatsInDirs(dirs []AgentSessionsDir, pairingPath string, req ChannelChatListRequest, resolveAlt func(channelName, account, rawID string) string) (string, error) {
	chFilter := normalizeChannelFilter(req.Channel)
	accFilter := strings.ToLower(strings.TrimSpace(req.Account))
	roleFilter := strings.ToLower(strings.TrimSpace(req.Role))
	if roleFilter == "" {
		roleFilter = "all"
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	records := loadChannelChatRecords(dirs, resolveAlt)

	// Append pending pairing requests (unknown senders waiting for approval) so
	// the agent can also see numbers/IDs that tried to contact it.
	if strings.TrimSpace(pairingPath) != "" && (roleFilter == "all" || roleFilter == "pending") {
		if store, err := channel.OpenPairingStore(pairingPath); err == nil {
			for _, pending := range store.Pending() {
				meta := ChannelMeta{
					Channel:    strings.ToLower(strings.TrimSpace(pending.Channel)),
					Account:    strings.TrimSpace(pending.Account),
					ChatID:     strings.TrimSpace(pending.SenderID),
					SenderID:   strings.TrimSpace(pending.SenderID),
					SenderName: strings.TrimSpace(pending.SenderName),
					Admin:      false,
				}
				enrichChannelMeta(&meta, resolveAlt)
				records = append(records, channelChatRecord{
					Meta:          meta,
					CreatedAt:     pending.CreatedAt,
					UpdatedAt:     pending.CreatedAt,
					PendingCode:   pending.Code,
					IsPendingOnly: true,
				})
			}
		}
	}

	filtered := make([]channelChatRecord, 0, len(records))
	for _, rec := range records {
		if chFilter != "" && !strings.EqualFold(rec.Meta.Channel, chFilter) {
			continue
		}
		if accFilter != "" && !strings.EqualFold(rec.Meta.Account, accFilter) {
			continue
		}
		switch roleFilter {
		case "admin":
			if rec.IsPendingOnly || !rec.Meta.Admin {
				continue
			}
		case "guest":
			if rec.IsPendingOnly || rec.Meta.Admin {
				continue
			}
		case "pending":
			if !rec.IsPendingOnly {
				continue
			}
		}
		if !recordMatchesQuery(rec, req.Query) {
			continue
		}
		filtered = append(filtered, rec)
	}

	sort.SliceStable(filtered, func(i, j int) bool {
		return filtered[i].UpdatedAt.After(filtered[j].UpdatedAt)
	})

	total := len(filtered)
	if len(filtered) > limit {
		filtered = filtered[:limit]
	}

	if len(filtered) == 0 {
		if !req.AllAgents {
			return "No channel chats found for this agent matching the filter. Try all_agents=true to inspect other agents.", nil
		}
		return "No channel chats found matching the filter.", nil
	}

	var out strings.Builder
	fmt.Fprintf(&out, "Found %d channel chat(s)", total)
	if total > len(filtered) {
		fmt.Fprintf(&out, " (showing latest %d)", len(filtered))
	}
	out.WriteString(":\n\n")

	for i, rec := range filtered {
		role := "guest"
		if rec.IsPendingOnly {
			role = "pending_pairing"
		} else if rec.Meta.Admin {
			role = "admin"
		}
		chatKind := "DM"
		if rec.Meta.IsGroup {
			chatKind = "group"
		}
		fmt.Fprintf(&out, "%d. [%s/%s] (%s, %s)", i+1, orDash(rec.Meta.Channel), orDash(rec.Meta.Account), role, chatKind)
		if rec.Agent != "" {
			fmt.Fprintf(&out, " agent=%s", rec.Agent)
		}
		out.WriteByte('\n')

		if rec.Meta.SenderName != "" {
			fmt.Fprintf(&out, "   Name: %s\n", rec.Meta.SenderName)
		}
		if rec.Meta.Phone != "" {
			fmt.Fprintf(&out, "   Phone: %s\n", rec.Meta.Phone)
		}
		if rec.Meta.SenderID != "" {
			fmt.Fprintf(&out, "   Sender ID: %s\n", rec.Meta.SenderID)
		}
		if rec.Meta.SenderAlt != "" && rec.Meta.SenderAlt != rec.Meta.SenderID {
			fmt.Fprintf(&out, "   Alternate ID: %s\n", rec.Meta.SenderAlt)
		}
		if rec.Meta.ChatID != "" && rec.Meta.ChatID != rec.Meta.SenderID {
			fmt.Fprintf(&out, "   Chat ID: %s\n", rec.Meta.ChatID)
		}
		if rec.Meta.ChatName != "" && rec.Meta.ChatName != rec.Meta.SenderName {
			fmt.Fprintf(&out, "   Chat Name: %s\n", rec.Meta.ChatName)
		}
		if len(rec.Meta.Participants) > 1 {
			parts := make([]string, 0, len(rec.Meta.Participants))
			for _, p := range rec.Meta.Participants {
				parts = append(parts, formatChannelPeerInline(p))
			}
			fmt.Fprintf(&out, "   Participants (%d): %s\n", len(parts), strings.Join(parts, "; "))
		}
		if rec.IsPendingOnly {
			fmt.Fprintf(&out, "   Pairing Code: %s | Requested: %s\n", rec.PendingCode, formatChatTime(rec.UpdatedAt))
		} else {
			fmt.Fprintf(&out, "   Session ID: %s | Turns: %d | Last active: %s\n", rec.SessionID, rec.Turns, formatChatTime(rec.UpdatedAt))
			preview := rec.LastPreview
			if preview == "" {
				preview = rec.Title
			}
			if preview != "" {
				fmt.Fprintf(&out, "   Last message: %s\n", preview)
			}
		}
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

// maxChannelHistoryOutputBytes bounds the returned history text so one large
// session cannot overflow the model's context window.
const maxChannelHistoryOutputBytes = 48 * 1024

// ReadChannelHistoryInDirs loads and renders one channel conversation's
// messages along with complete peer identification.
func ReadChannelHistoryInDirs(dirs []AgentSessionsDir, req ChannelHistoryRequest, resolveAlt func(channelName, account, rawID string) string) (string, error) {
	target := strings.TrimSpace(req.Target)
	if target == "" {
		return "", fmt.Errorf("target (session_id, phone number, chat_id, sender_id, or name) is required; call list_channel_chats first to inspect available chats")
	}
	chFilter := normalizeChannelFilter(req.Channel)
	accFilter := strings.ToLower(strings.TrimSpace(req.Account))

	records := loadChannelChatRecords(dirs, resolveAlt)
	type scoredRecord struct {
		rec   channelChatRecord
		score int
	}
	var matches []scoredRecord
	for _, rec := range records {
		if chFilter != "" && !strings.EqualFold(rec.Meta.Channel, chFilter) {
			continue
		}
		if accFilter != "" && !strings.EqualFold(rec.Meta.Account, accFilter) {
			continue
		}
		if score := recordExactMatchScore(rec, target); score > 0 {
			matches = append(matches, scoredRecord{rec: rec, score: score})
		}
	}
	if len(matches) == 0 {
		return fmt.Sprintf("No channel chat history found matching %q. Call list_channel_chats to see all available chats and IDs.", target), nil
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].rec.UpdatedAt.After(matches[j].rec.UpdatedAt)
	})

	// If multiple chats tie at a non-exact score, list them so the agent can choose accurately.
	best := matches[0]
	if best.score < 80 && len(matches) > 1 && matches[1].score == best.score {
		var disambig strings.Builder
		fmt.Fprintf(&disambig, "Multiple channel chats match %q. Call read_channel_history with an exact session_id:\n", target)
		for i, m := range matches {
			if i >= 10 {
				break
			}
			role := "guest"
			if m.rec.Meta.Admin {
				role = "admin"
			}
			fmt.Fprintf(&disambig, "- session_id=%s [%s/%s %s] phone=%s sender=%s name=%q last=%s\n",
				m.rec.SessionID, orDash(m.rec.Meta.Channel), orDash(m.rec.Meta.Account), role,
				orDash(m.rec.Meta.Phone), orDash(m.rec.Meta.SenderID), m.rec.Meta.SenderName, formatChatTime(m.rec.UpdatedAt))
		}
		return strings.TrimRight(disambig.String(), "\n"), nil
	}

	rec := best.rec
	session, err := LoadSessionIn(rec.Dir, rec.FileKey)
	if err != nil {
		return "", fmt.Errorf("load channel session %s: %w", rec.FileKey, err)
	}

	limit := req.Limit
	if limit <= 0 {
		limit = 40
	}
	if limit > 200 {
		limit = 200
	}

	type renderedMessage struct {
		Index int
		Role  string
		Text  string
	}
	searchNeedle := strings.ToLower(strings.TrimSpace(req.Search))
	allMsgs := session.Messages()
	filtered := make([]renderedMessage, 0, len(allMsgs))
	for _, msg := range allMsgs {
		switch msg.Role {
		case provider.RoleUser:
			if msg.Content == toolImageBridgeText {
				continue
			}
			cleaned := cleanChannelMessageText(msg.Content)
			if cleaned == "" && len(msg.Images) > 0 {
				cleaned = fmt.Sprintf("[%d image attachment(s)]", len(msg.Images))
			}
			if cleaned == "" {
				continue
			}
			if searchNeedle != "" && !strings.Contains(strings.ToLower(cleaned), searchNeedle) {
				continue
			}
			filtered = append(filtered, renderedMessage{Role: "User", Text: cleaned})
		case provider.RoleAssistant:
			text := strings.TrimSpace(msg.Content)
			if len(msg.ToolCalls) > 0 && req.IncludeTools {
				names := make([]string, 0, len(msg.ToolCalls))
				for _, tc := range msg.ToolCalls {
					names = append(names, tc.Name)
				}
				toolLine := "[Tool calls: " + strings.Join(names, ", ") + "]"
				if text == "" {
					text = toolLine
				} else {
					text += "\n" + toolLine
				}
			}
			if text == "" {
				continue
			}
			if searchNeedle != "" && !strings.Contains(strings.ToLower(text), searchNeedle) {
				continue
			}
			filtered = append(filtered, renderedMessage{Role: "Assistant", Text: text})
		case provider.RoleTool:
			if !req.IncludeTools {
				continue
			}
			text := strings.TrimSpace(msg.Content)
			if len(text) > 500 {
				text = clipBytes(text, 500) + "... [truncated]"
			}
			if searchNeedle != "" && !strings.Contains(strings.ToLower(text), searchNeedle) && !strings.Contains(strings.ToLower(msg.Name), searchNeedle) {
				continue
			}
			filtered = append(filtered, renderedMessage{Role: "Tool(" + msg.Name + ")", Text: text})
		}
	}

	totalFiltered := len(filtered)
	start := 0
	end := totalFiltered
	if req.HasOffset {
		start = req.Offset
		if start < 0 {
			start = 0
		}
		if start > totalFiltered {
			start = totalFiltered
		}
		end = start + limit
		if end > totalFiltered {
			end = totalFiltered
		}
	} else if totalFiltered > limit {
		start = totalFiltered - limit
	}
	window := filtered[start:end]

	var out strings.Builder
	role := "guest"
	if rec.Meta.Admin {
		role = "admin"
	}
	chatKind := "DM"
	if rec.Meta.IsGroup {
		chatKind = "group"
	}
	fmt.Fprintf(&out, "Channel Chat History [%s/%s]\n", orDash(rec.Meta.Channel), orDash(rec.Meta.Account))
	fmt.Fprintf(&out, "- Agent: %s\n", orDash(rec.Agent))
	fmt.Fprintf(&out, "- Session ID: %s\n", rec.SessionID)
	fmt.Fprintf(&out, "- Role: %s (%s)\n", role, chatKind)
	if rec.Meta.SenderName != "" {
		fmt.Fprintf(&out, "- Sender Name: %s\n", rec.Meta.SenderName)
	}
	if rec.Meta.Phone != "" {
		fmt.Fprintf(&out, "- Phone: %s\n", rec.Meta.Phone)
	}
	if rec.Meta.SenderID != "" {
		fmt.Fprintf(&out, "- Sender ID: %s\n", rec.Meta.SenderID)
	}
	if rec.Meta.SenderAlt != "" && rec.Meta.SenderAlt != rec.Meta.SenderID {
		fmt.Fprintf(&out, "- Alternate ID: %s\n", rec.Meta.SenderAlt)
	}
	if rec.Meta.ChatID != "" {
		fmt.Fprintf(&out, "- Chat ID: %s\n", rec.Meta.ChatID)
	}
	if rec.Meta.ChatName != "" && rec.Meta.ChatName != rec.Meta.SenderName {
		fmt.Fprintf(&out, "- Chat Name: %s\n", rec.Meta.ChatName)
	}
	if len(rec.Meta.Participants) > 0 {
		parts := make([]string, 0, len(rec.Meta.Participants))
		for _, p := range rec.Meta.Participants {
			parts = append(parts, formatChannelPeerInline(p))
		}
		fmt.Fprintf(&out, "- Participants (%d): %s\n", len(parts), strings.Join(parts, "; "))
	}
	fmt.Fprintf(&out, "- Turns: %d | Created: %s | Last active: %s\n", rec.Turns, formatChatTime(rec.CreatedAt), formatChatTime(rec.UpdatedAt))
	if totalFiltered == 0 {
		if searchNeedle != "" {
			fmt.Fprintf(&out, "\nNo messages matched search %q.", req.Search)
		} else {
			out.WriteString("\n(No conversation messages recorded in this session yet.)")
		}
		return out.String(), nil
	}
	fmt.Fprintf(&out, "- Messages: showing %d-%d of %d\n\n", start+1, end, totalFiltered)

	for i, msg := range window {
		fmt.Fprintf(&out, "#%d [%s]:\n%s\n\n", start+i+1, msg.Role, msg.Text)
		if out.Len() >= maxChannelHistoryOutputBytes {
			out.WriteString("... [output truncated; pass a smaller limit or use offset/search to view more]")
			break
		}
	}
	result := strings.TrimRight(out.String(), "\n")
	if len(result) > maxChannelHistoryOutputBytes+256 {
		result = clipBytes(result, maxChannelHistoryOutputBytes) + "\n... [output truncated]"
	}
	return result, nil
}

func formatChannelPeerInline(p ChannelPeer) string {
	var parts []string
	if p.Name != "" {
		parts = append(parts, p.Name)
	}
	if p.Phone != "" {
		parts = append(parts, p.Phone)
	}
	if p.SenderID != "" && p.SenderID != p.Phone && p.SenderID != p.Phone+"@s.whatsapp.net" {
		parts = append(parts, p.SenderID)
	}
	if p.SenderAlt != "" && p.SenderAlt != p.SenderID && p.SenderAlt != p.Phone+"@s.whatsapp.net" {
		parts = append(parts, p.SenderAlt)
	}
	label := strings.Join(parts, " / ")
	if label == "" {
		label = p.SenderID
	}
	if p.Admin {
		label += " [admin]"
	}
	if p.MessageCount > 0 {
		label += fmt.Sprintf(" (%d msg)", p.MessageCount)
	}
	return label
}

func cleanChannelMessageText(raw string) string {
	text := stripEnvBlock(raw)
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "<pesan-dari-pengguna>") {
		text = strings.TrimPrefix(text, "<pesan-dari-pengguna>")
		text = strings.TrimSuffix(strings.TrimSpace(text), "</pesan-dari-pengguna>")
		text = strings.TrimSpace(text)
	}
	return text
}

func formatChatTime(t time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

func orDash(v string) string {
	if strings.TrimSpace(v) == "" {
		return "-"
	}
	return v
}
