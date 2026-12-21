package whatsapp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/99apps-id/termixgo/internal/channel"
	"github.com/99apps-id/termixgo/internal/config"
)

// typingRefresh is how often the composing presence is renewed. WhatsApp drops
// the indicator quickly, so a long turn would otherwise look stopped.
const typingRefresh = 4 * time.Second

// ImageAgent is an agent that can receive an image or document prompt for a vision model.
type ImageAgent interface {
	RunPromptWithImage(ctx context.Context, request channel.Request, prompt, mediaType, data string, progress func(string)) (string, error)
}

// AudioTranscriber is an agent that can transcribe voice/audio bytes to text.
type AudioTranscriber interface {
	TranscribeAudio(ctx context.Context, data []byte, filename string) (string, error)
}

// VoicePromptRunner is an agent that can run a voice-originated prompt with a fallback model.
type VoicePromptRunner interface {
	RunVoicePrompt(ctx context.Context, request channel.Request, prompt string, progress func(string)) (string, error)
}

// ApprovalRouter answers an in-chat approval. A turn that needs the operator
// installs its own approval route on the bridge; the operator's next text
// reply in that chat answers it instead of starting a new turn.
type ApprovalRouter interface {
	// ResolveApproval delivers one inbound text to the pending approval of
	// the request's chat, reporting whether it consumed the message.
	ResolveApproval(request channel.Request, text string) bool
}

// SessionInspector is an optional interface that exposes per-chat session cost, plan, and compaction.
type SessionInspector interface {
	CostInfo(request channel.Request, lang string) string
	PlanInfo(request channel.Request, lang string) string
	CompactSession(ctx context.Context, request channel.Request, lang string) string
}

// WorkspaceProvider gives access to the workspace directory path.
type WorkspaceProvider interface {
	Workspace() string
}

// Bot serves one WhatsApp account: it normalizes inbound messages, applies the
// account policy, runs the turn through the bridge, and sends the answer.
//
// An operator chat also carries one progress message that is edited in place
// with the turn's tool lines, the same lines the terminal and Telegram show.
// A guest chat stays conversation only: no tool lines, no working card, no
// file paths. The account is a person's chat, so it reads like one.
type Bot struct {
	client *whatsmeow.Client
	agent  channel.Agent

	progressMu sync.Mutex
	progress   *progressTracker

	mu               sync.RWMutex
	account          string
	policy           config.ChannelAccount
	policySource     func() (config.ChannelAccount, bool)
	lookupUsers      func(context.Context, []types.JID) (map[types.JID]types.UserInfo, error)
	adminSource      func() []string
	adminLookupMu    sync.Mutex
	adminLookupAt    time.Time
	adminLookupList  string
	adminPhonesByLID map[types.JID]types.JID
	groupNameMu      sync.Mutex
	groupNames       map[string]cachedGroupName
	pairing          *channel.PairingStore
	selfIDs          map[string]bool
	limiter          *channel.GuestRateLimits
	lifecycle        func(string)
	logf             func(string)
	sendHook         func(chatID, text string)
	sendFileHook     func(chatID, filename string, data []byte, caption string)
	uploadHook       func(ctx context.Context, data []byte, mediaType whatsmeow.MediaType) (whatsmeow.UploadResponse, error)
	sendMessageHook  func(ctx context.Context, to types.JID, msg *waE2E.Message) error
	downloadHook     func(ctx context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error)
	interceptor      channel.MessageInterceptor
	hookURL          string
	hookSecret       string
	markReadHook     func(ctx context.Context, chat, sender types.JID, id types.MessageID)
	redactor         func(string) string
	handlers         sync.WaitGroup
}

// SetRedactor installs the outbound redactor. Nil keeps the pattern-only
// default, which strips token shapes before messages reach WhatsApp.
func (b *Bot) SetRedactor(redactor func(string) string) {
	b.mu.Lock()
	b.redactor = redactor
	b.mu.Unlock()
}

func (b *Bot) redact(text string) string {
	b.mu.RLock()
	redactor := b.redactor
	b.mu.RUnlock()
	if redactor != nil {
		return redactor(text)
	}
	return channel.Redact(text, nil)
}

// New builds the bot for one client and bridge.
func New(client *whatsmeow.Client, agent channel.Agent) *Bot {
	bot := &Bot{client: client, agent: agent}
	if client != nil {
		client.SetForceActiveDeliveryReceipts(true)
		bot.lookupUsers = client.GetUserInfo
	}
	return bot
}

// SetAccount installs the account identity, policy and pairing store.
func (b *Bot) SetAccount(name string, policy config.ChannelAccount, pairing *channel.PairingStore) {
	b.mu.Lock()
	b.account = strings.TrimSpace(name)
	b.policy = policy
	b.pairing = pairing
	b.limiter = channel.NewGuestRateLimits(policy)
	b.mu.Unlock()
}

// SetAdminSource reads the account's current grants before classifying a sender.
func (b *Bot) SetAdminSource(source func() []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.adminSource = source
}

// SetPolicySource installs a dynamic account policy loader so pairing approvals
// and allowlist/admin updates made by another CLI process take effect without
// restarting the bot.
func (b *Bot) SetPolicySource(source func() (config.ChannelAccount, bool)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.policySource = source
}

// SetInterceptor installs a native Go message interceptor.
func (b *Bot) SetInterceptor(interceptor channel.MessageInterceptor) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.interceptor = interceptor
}

// SetHookURL configures an HTTP endpoint to intercept messages before LLM.
func (b *Bot) SetHookURL(url, secret string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.hookURL = strings.TrimSpace(url)
	b.hookSecret = strings.TrimSpace(secret)
}

func (b *Bot) invokeHook(ctx context.Context, request channel.Request, prompt, mediaType string) (*channel.HookResponse, error) {
	b.mu.RLock()
	interceptor := b.interceptor
	hookURL := b.hookURL
	hookSecret := b.hookSecret
	policy := b.policy
	b.mu.RUnlock()

	if hookURL == "" {
		hookURL = policy.EffectiveHookURL("")
	}
	if hookSecret == "" {
		hookSecret = policy.EffectiveHookSecret("")
	}

	resp, err := channel.InvokeInboundHook(ctx, interceptor, hookURL, hookSecret, request, prompt, mediaType)
	if err != nil {
		b.logfLine("hook error: " + err.Error())
	}
	return resp, err
}

func (b *Bot) notifyHookTurnCompleted(ctx context.Context, request channel.Request, prompt, answer string) {
	b.mu.RLock()
	interceptor := b.interceptor
	hookURL := b.hookURL
	hookSecret := b.hookSecret
	policy := b.policy
	b.mu.RUnlock()

	if hookURL == "" {
		hookURL = policy.EffectiveHookURL("")
	}
	if hookSecret == "" {
		hookSecret = policy.EffectiveHookSecret("")
	}

	channel.NotifyTurnCompleted(ctx, interceptor, hookURL, hookSecret, request, prompt, answer)
}

// SetLogger receives diagnostic lines; nil discards them.
func (b *Bot) SetLogger(logf func(string)) {
	b.mu.Lock()
	b.logf = logf
	b.mu.Unlock()
}

// SetLifecycleObserver observes connection transitions; it is not called for
// an intentional context cancellation.
func (b *Bot) SetLifecycleObserver(observer func(string)) {
	b.mu.Lock()
	b.lifecycle = observer
	b.mu.Unlock()
}

func (b *Bot) reportLifecycle(ctx context.Context, state string) {
	if ctx.Err() != nil {
		return
	}
	b.mu.RLock()
	observer := b.lifecycle
	b.mu.RUnlock()
	if observer != nil {
		observer(state)
	}
}

func lifecycleState(event any) string {
	switch event.(type) {
	case *events.Connected:
		return "online"
	case *events.Disconnected, *events.ConnectFailure, *events.StreamError, *events.TemporaryBan, *events.ClientOutdated, *events.LoggedOut:
		return "offline"
	default:
		return ""
	}
}

// Run registers the event handlers and keeps the connection until the context
// ends. whatsmeow reconnects on its own; a logout is reported and left for the
// operator to relink.
func (b *Bot) Run(ctx context.Context) error {
	if b.client == nil {
		return fmt.Errorf("no WhatsApp client")
	}
	b.client.SetForceActiveDeliveryReceipts(true)
	b.refreshSelf()
	b.client.AddEventHandler(func(evt any) {
		if state := lifecycleState(evt); state != "" {
			b.reportLifecycle(ctx, state)
		}
		switch event := evt.(type) {
		case *events.Message:
			b.handlers.Add(1)
			go func() {
				defer b.handlers.Done()
				defer func() {
					if recovered := recover(); recovered != nil {
						b.logfLine(fmt.Sprintf("recovered from panic while handling a WhatsApp message: %v", recovered))
					}
				}()
				b.handleMessage(ctx, event)
			}()
		case *events.Connected:
			b.refreshSelf()
			_ = b.client.SendPresence(ctx, types.PresenceAvailable)
		case *events.LoggedOut:
			b.logfLine("logged out; run 'termixgo channel login whatsapp " + b.accountName() + "'")
		}
	})
	if err := b.client.Connect(); err != nil {
		b.reportLifecycle(ctx, "offline")
		return fmt.Errorf("connect WhatsApp: %w", err)
	}
	_ = b.client.SendPresence(ctx, types.PresenceAvailable)
	<-ctx.Done()
	b.handlers.Wait()
	b.client.Disconnect()
	return ctx.Err()
}

// SelfID is the linked number as a JID string, or "" before login.
func (b *Bot) SelfID() string {
	if b.client == nil || b.client.Store == nil || b.client.Store.ID == nil {
		return ""
	}
	return b.client.Store.ID.String()
}

func (b *Bot) accountName() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.account
}

func (b *Bot) policySnapshot() config.ChannelAccount {
	b.mu.RLock()
	policy := b.policy
	source := b.policySource
	b.mu.RUnlock()
	if source != nil {
		if latest, ok := source(); ok {
			return latest
		}
	}
	return policy
}

func (b *Bot) logfLine(line string) {
	b.mu.RLock()
	logf := b.logf
	b.mu.RUnlock()
	if logf != nil {
		logf(line)
	}
}

// refreshSelf records the account's own JIDs, which is what a group mention is
// matched against. Both the phone-number form and the LID form are kept: a
// mention may arrive in either.
func (b *Bot) refreshSelf() {
	if b.client == nil || b.client.Store == nil {
		return
	}
	set := map[string]bool{}
	if b.client.Store.ID != nil {
		set[channel.SenderKey(config.ChannelWhatsApp, b.client.Store.ID.String())] = true
	}
	if !b.client.Store.LID.IsEmpty() {
		set[channel.SenderKey(config.ChannelWhatsApp, b.client.Store.LID.String())] = true
	}
	b.mu.Lock()
	b.selfIDs = set
	b.mu.Unlock()
}

func (b *Bot) isSelf(senderID string) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	key := channel.SenderKey(config.ChannelWhatsApp, senderID)
	return key != "" && b.selfIDs[key]
}

func (b *Bot) handleMessage(ctx context.Context, evt *events.Message) {
	if evt == nil {
		return
	}
	if evt.Info.IsFromMe {
		// Ignore outbound messages to other chats, or messages sent by this companion bot instance.
		selfUser := ""
		selfDevice := uint16(0)
		if b.client != nil && b.client.Store != nil && b.client.Store.ID != nil {
			selfUser = b.client.Store.ID.User
			selfDevice = b.client.Store.ID.Device
		}
		isSelfChat := (selfUser != "" && evt.Info.Chat.User == selfUser) || b.isSelf(evt.Info.Chat.String())
		isOwnDevice := selfDevice != 0 && evt.Info.Sender.Device == selfDevice
		if !isSelfChat || isOwnDevice {
			return
		}
	}

	rawMsg := unwrapMessage(evt.Message)
	if rawMsg == nil {
		return
	}
	imageMsg := rawMsg.GetImageMessage()
	docMsg := rawMsg.GetDocumentMessage()
	audioMsg := rawMsg.GetAudioMessage()
	quoted := quotedText(rawMsg)

	request := b.requestFrom(evt)
	if imageMsg != nil {
		request.Text = strings.TrimSpace(imageMsg.GetCaption())
	} else if docMsg != nil {
		request.Text = strings.TrimSpace(docMsg.GetCaption())
	}

	if imageMsg == nil && docMsg == nil && audioMsg == nil && strings.TrimSpace(request.Text) == "" {
		return
	}

	policy := b.policySnapshot()
	b.mu.RLock()
	adminSource := b.adminSource
	b.mu.RUnlock()
	if adminSource != nil {
		policy.Admins = adminSource()
	}
	if evt.Info.Sender.Server == types.HiddenUserServer && request.SenderAlt == "" {
		request.SenderAlt = b.adminPhoneForLID(ctx, evt.Info.Sender.ToNonAD(), policy.Admins)
	}
	decision := channel.Decide(policy, request)
	if b.isSelf(request.SenderID) || (request.SenderAlt != "" && b.isSelf(request.SenderAlt)) {
		// The account's own number is the operator.
		if !request.IsGroup {
			decision = channel.Decision{Allow: true, Admin: true, Reason: "operator"}
		} else {
			decision.Admin = true
		}
	}
	if !decision.Allow {
		if b.mayPair(policy, request) {
			b.markRead(ctx, evt)
			b.reply(ctx, request.ChatID, b.pairingPrompt(request))
			return
		}
		b.logfLine("ignored message from " + request.SenderID + " (" + decision.Reason + ")")
		return
	}
	b.markRead(ctx, evt)
	lang := SenderLanguage(request)
	request.Admin = decision.Admin
	if !decision.Admin {
		b.mu.RLock()
		limiter := b.limiter
		b.mu.RUnlock()
		cmdText, isCommand := channel.ExtractCommandText(request.Text)
		command, _ := splitCommand(cmdText)
		control := isCommand && (command == "stop" || command == "cancel")
		if !control && limiter != nil && !limiter.AllowInbound(request.SenderID, time.Now()) {
			if !limiter.AllowNotice(request.SenderID, time.Now()) {
				return
			}
			if lang == "id" {
				b.reply(ctx, request.ChatID, "Terlalu banyak pesan. Coba lagi sebentar ya.")
			} else {
				b.reply(ctx, request.ChatID, "Too many messages. Please try again in a moment.")
			}
			return
		}
		if !control {
			ctx = channel.WithGuestOutbound(ctx, limiter, request.SenderID)
		}
	}

	if imageMsg != nil || docMsg != nil || audioMsg != nil {
		if !decision.Admin {
			if lang == "id" {
				b.reply(ctx, request.ChatID, "Maaf, pengiriman media dan dokumen hanya untuk operator.")
			} else {
				b.reply(ctx, request.ChatID, "Sorry, sending media and documents is restricted to the operator.")
			}
			return
		}
		if imageMsg != nil {
			b.runImage(ctx, request, imageMsg, quoted, lang, policy)
			return
		}
		if docMsg != nil {
			b.runDocument(ctx, request, docMsg, quoted, lang, policy)
			return
		}
		if audioMsg != nil {
			b.runAudio(ctx, request, audioMsg, quoted, lang, policy)
			return
		}
	}

	if cmdText, isCmd := channel.ExtractCommandText(request.Text); isCmd {
		cmdName, _ := splitCommand(cmdText)
		if decision.Admin && (cmdName == "stop" || cmdName == "cancel") {
			if router, ok := b.agent.(ApprovalRouter); ok {
				if hasPending, ok := b.agent.(interface{ HasPendingApproval(channel.Request) bool }); ok && hasPending.HasPendingApproval(request) {
					router.ResolveApproval(request, "n")
					return
				}
			}
		}
		isGuestAllowed := cmdName == "help" || cmdName == "start" || cmdName == "menu" ||
			cmdName == "status" || cmdName == "new" || cmdName == "reset" || cmdName == "clear" || cmdName == "stop" || cmdName == "cancel"
		if !decision.Admin && !isGuestAllowed {
			if lang == "id" {
				b.reply(ctx, request.ChatID, "Maaf, perintah itu hanya untuk operator.")
			} else {
				b.reply(ctx, request.ChatID, "Sorry, that command is restricted to the operator.")
			}
			return
		}
		request.Text = cmdText
		b.handleCommand(ctx, request)
		return
	}

	// An operator's reply to a pending approval answers it.
	if router, ok := b.agent.(ApprovalRouter); ok && decision.Admin {
		if router.ResolveApproval(request, request.Text) {
			return
		}
		if hasPending, ok := b.agent.(interface{ HasPendingApproval(channel.Request) bool }); ok && hasPending.HasPendingApproval(request) {
			if lang == "id" {
				b.reply(ctx, request.ChatID, "Sedang menunggu persetujuan. Balas y (sekali), s (sesi), a (selalu), n (tolak), atau kirim /stop untuk membatalkan.")
			} else {
				b.reply(ctx, request.ChatID, "Waiting for approval. Reply y (once), s (session), a (always), n (deny), or /stop to cancel.")
			}
			return
		}
	}

	prompt := channel.FormatQuotedPrompt(quoted, request.Text)

	if hookResp, _ := b.invokeHook(ctx, request, prompt, ""); hookResp != nil {
		switch strings.ToLower(strings.TrimSpace(hookResp.Action)) {
		case channel.ActionReply:
			if hookResp.Reply != "" && !hookResp.Silent {
				for _, chunk := range channel.Chunk(hookResp.Reply, policy.EffectiveTextChunkLimit()) {
					b.reply(ctx, request.ChatID, chunk)
				}
			}
			return
		case channel.ActionDrop, channel.ActionIgnore:
			return
		case channel.ActionModify:
			if hookResp.Prompt != "" {
				prompt = hookResp.Prompt
			}
		default:
			if hookResp.Prompt != "" {
				prompt = hookResp.Prompt
			}
		}
	}

	// If a run is in flight for this chat, steer it!
	if steerable, ok := b.agent.(interface {
		IsRunning(channel.Request) bool
		Steer(channel.Request, string) bool
	}); ok && steerable.IsRunning(request) {
		if steerable.Steer(request, prompt) {
			if lang == "id" {
				b.reply(ctx, request.ChatID, "Pesan arahan (steer) diterima. Agent akan menyesuaikan tindakannya.")
			} else {
				b.reply(ctx, request.ChatID, "Steer message accepted. The agent will adjust its next steps.")
			}
			return
		}
	}

	done := make(chan struct{})
	go b.keepTyping(ctx, request.ChatID, done)
	answer, err := b.agent.RunPrompt(ctx, request, prompt, b.channelProgress(ctx, request))
	close(done)
	if err != nil {
		b.reply(ctx, request.ChatID, naturalError(err, lang))
		return
	}
	b.notifyHookTurnCompleted(ctx, request, prompt, answer)
	if channel.Silent(answer) {
		return
	}
	for _, chunk := range channel.Chunk(answer, policy.EffectiveTextChunkLimit()) {
		b.reply(ctx, request.ChatID, chunk)
	}
}

func (b *Bot) downloadMedia(ctx context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error) {
	b.mu.RLock()
	hook := b.downloadHook
	b.mu.RUnlock()
	if hook != nil {
		return hook(ctx, msg)
	}
	if b.client == nil {
		return nil, errors.New("no whatsapp client available")
	}
	return b.client.Download(ctx, msg)
}

// runImage downloads an image and runs vision inference through the agent.
func (b *Bot) runImage(ctx context.Context, request channel.Request, imageMsg *waE2E.ImageMessage, quoted, lang string, policy config.ChannelAccount) {
	prompt := strings.TrimSpace(imageMsg.GetCaption())
	if prompt == "" {
		if lang == "id" {
			prompt = "Jelaskan gambar ini dan berikan informasi atau tindakan penting terkait gambar tersebut."
		} else {
			prompt = "Describe this image and act on anything notable in it."
		}
	}
	prompt = channel.FormatQuotedPrompt(quoted, prompt)
	data, err := b.downloadMedia(ctx, imageMsg)
	if err != nil {
		if lang == "id" {
			b.reply(ctx, request.ChatID, "Gagal mengunduh gambar: "+err.Error())
		} else {
			b.reply(ctx, request.ChatID, "Could not download image: "+err.Error())
		}
		return
	}

	mediaType := imageMsg.GetMimetype()
	if mediaType == "" {
		mediaType = "image/jpeg"
	}

	fileName := fmt.Sprintf("wa_%d.jpg", time.Now().UnixNano())
	if strings.Contains(mediaType, "png") {
		fileName = fmt.Sprintf("wa_%d.png", time.Now().UnixNano())
	}
	if wp, ok := b.agent.(WorkspaceProvider); ok && wp.Workspace() != "" {
		if savedName, rel, saved := channel.SaveUpload(wp.Workspace(), fileName, data); saved {
			prompt = fmt.Sprintf("[Image uploaded: %s saved to %s]\n\n%s", savedName, rel, prompt)
		}
	}

	encoded := base64.StdEncoding.EncodeToString(data)
	if hookResp, _ := b.invokeHook(ctx, request, prompt, "image"); hookResp != nil {
		switch strings.ToLower(strings.TrimSpace(hookResp.Action)) {
		case channel.ActionReply:
			if hookResp.Reply != "" && !hookResp.Silent {
				for _, chunk := range channel.Chunk(hookResp.Reply, policy.EffectiveTextChunkLimit()) {
					b.reply(ctx, request.ChatID, chunk)
				}
			}
			return
		case channel.ActionDrop, channel.ActionIgnore:
			return
		case channel.ActionModify:
			if hookResp.Prompt != "" {
				prompt = hookResp.Prompt
			}
		default:
			if hookResp.Prompt != "" {
				prompt = hookResp.Prompt
			}
		}
	}

	// If a run is in flight for this chat, steer it!
	if steerable, ok := b.agent.(interface {
		IsRunning(channel.Request) bool
		Steer(channel.Request, string) bool
	}); ok && steerable.IsRunning(request) {
		if steerable.Steer(request, prompt) {
			if lang == "id" {
				b.reply(ctx, request.ChatID, "Pesan arahan (steer) diterima. Agent akan menyesuaikan tindakannya.")
			} else {
				b.reply(ctx, request.ChatID, "Steer message accepted. The agent will adjust its next steps.")
			}
			return
		}
	}

	done := make(chan struct{})
	go b.keepTyping(ctx, request.ChatID, done)
	var answer string
	var runErr error
	if imgAgent, ok := b.agent.(ImageAgent); ok {
		answer, runErr = imgAgent.RunPromptWithImage(ctx, request, prompt, mediaType, encoded, b.channelProgress(ctx, request))
	} else {
		answer, runErr = b.agent.RunPrompt(ctx, request, prompt, b.channelProgress(ctx, request))
	}
	close(done)

	if runErr != nil {
		b.reply(ctx, request.ChatID, naturalError(runErr, lang))
		return
	}
	b.notifyHookTurnCompleted(ctx, request, prompt, answer)
	if channel.Silent(answer) {
		return
	}
	for _, chunk := range channel.Chunk(answer, policy.EffectiveTextChunkLimit()) {
		b.reply(ctx, request.ChatID, chunk)
	}
}

// runDocument downloads a document file and inspects it via vision or workspace tools.
func (b *Bot) runDocument(ctx context.Context, request channel.Request, docMsg *waE2E.DocumentMessage, quoted, lang string, policy config.ChannelAccount) {
	prompt := strings.TrimSpace(docMsg.GetCaption())
	mimeType := strings.ToLower(docMsg.GetMimetype())
	fileName := filepath.Base(docMsg.GetFileName())
	if fileName == "." || fileName == "/" || fileName == "" {
		fileName = "uploaded_document"
	}

	data, err := b.downloadMedia(ctx, docMsg)
	if err != nil {
		if lang == "id" {
			b.reply(ctx, request.ChatID, "Gagal mengunduh dokumen: "+err.Error())
		} else {
			b.reply(ctx, request.ChatID, "Could not download document: "+err.Error())
		}
		return
	}

	if strings.HasPrefix(mimeType, "image/") || isImageExtension(fileName) {
		if prompt == "" {
			if lang == "id" {
				prompt = "Jelaskan gambar ini dan berikan informasi atau tindakan penting terkait gambar tersebut."
			} else {
				prompt = "Describe this image and act on anything notable in it."
			}
		}
		prompt = channel.FormatQuotedPrompt(quoted, prompt)
		if wp, ok := b.agent.(WorkspaceProvider); ok && wp.Workspace() != "" {
			if savedName, rel, saved := channel.SaveUpload(wp.Workspace(), fileName, data); saved {
				prompt = fmt.Sprintf("[Image uploaded: %s saved to %s]\n\n%s", savedName, rel, prompt)
			}
		}
		encoded := base64.StdEncoding.EncodeToString(data)
		mediaType := mimeType
		if mediaType == "" {
			mediaType = "image/jpeg"
		}
		if hookResp, _ := b.invokeHook(ctx, request, prompt, "image"); hookResp != nil {
			switch strings.ToLower(strings.TrimSpace(hookResp.Action)) {
			case channel.ActionReply:
				if hookResp.Reply != "" && !hookResp.Silent {
					for _, chunk := range channel.Chunk(hookResp.Reply, policy.EffectiveTextChunkLimit()) {
						b.reply(ctx, request.ChatID, chunk)
					}
				}
				return
			case channel.ActionDrop, channel.ActionIgnore:
				return
			case channel.ActionModify:
				if hookResp.Prompt != "" {
					prompt = hookResp.Prompt
				}
			default:
				if hookResp.Prompt != "" {
					prompt = hookResp.Prompt
				}
			}
		}
		done := make(chan struct{})
		go b.keepTyping(ctx, request.ChatID, done)
		var answer string
		var runErr error
		if imgAgent, ok := b.agent.(ImageAgent); ok {
			answer, runErr = imgAgent.RunPromptWithImage(ctx, request, prompt, mediaType, encoded, b.channelProgress(ctx, request))
		} else {
			answer, runErr = b.agent.RunPrompt(ctx, request, prompt, b.channelProgress(ctx, request))
		}
		close(done)
		if runErr != nil {
			b.reply(ctx, request.ChatID, naturalError(runErr, lang))
			return
		}
		b.notifyHookTurnCompleted(ctx, request, prompt, answer)
		if channel.Silent(answer) {
			return
		}
		for _, chunk := range channel.Chunk(answer, policy.EffectiveTextChunkLimit()) {
			b.reply(ctx, request.ChatID, chunk)
		}
		return
	}

	uploadRelPath := filepath.ToSlash(filepath.Join(".termixgo", "uploads", fileName))
	savedToWorkspace := false
	if wp, ok := b.agent.(WorkspaceProvider); ok && wp.Workspace() != "" {
		if savedName, rel, saved := channel.SaveUpload(wp.Workspace(), fileName, data); saved {
			fileName = savedName
			uploadRelPath = rel
			savedToWorkspace = true
		}
	}

	var builder strings.Builder
	if savedToWorkspace {
		fmt.Fprintf(&builder, "[Document uploaded: %s saved to %s]\n\n", fileName, uploadRelPath)
	} else {
		fmt.Fprintf(&builder, "[Document uploaded: %s (%d bytes)]\n\n", fileName, len(data))
	}

	isPDF := mimeType == "application/pdf" || strings.HasSuffix(strings.ToLower(fileName), ".pdf")
	if isPDF && isPDFVisionModel(b.agent.Model()) {
		if prompt != "" {
			builder.WriteString(channel.FormatQuotedPrompt(quoted, prompt))
		} else {
			defaultPrompt := "Please inspect and analyze this uploaded PDF document."
			if lang == "id" {
				defaultPrompt = "Tolong periksa dan analisa dokumen PDF yang diunggah ini."
			}
			builder.WriteString(channel.FormatQuotedPrompt(quoted, defaultPrompt))
		}
		pdfPrompt := builder.String()
		if hookResp, _ := b.invokeHook(ctx, request, pdfPrompt, "document"); hookResp != nil {
			switch strings.ToLower(strings.TrimSpace(hookResp.Action)) {
			case channel.ActionReply:
				if hookResp.Reply != "" && !hookResp.Silent {
					for _, chunk := range channel.Chunk(hookResp.Reply, policy.EffectiveTextChunkLimit()) {
						b.reply(ctx, request.ChatID, chunk)
					}
				}
				return
			case channel.ActionDrop, channel.ActionIgnore:
				return
			case channel.ActionModify:
				if hookResp.Prompt != "" {
					pdfPrompt = hookResp.Prompt
				}
			default:
				if hookResp.Prompt != "" {
					pdfPrompt = hookResp.Prompt
				}
			}
		}
		encoded := base64.StdEncoding.EncodeToString(data)
		done := make(chan struct{})
		go b.keepTyping(ctx, request.ChatID, done)
		var answer string
		var runErr error
		if imgAgent, ok := b.agent.(ImageAgent); ok {
			answer, runErr = imgAgent.RunPromptWithImage(ctx, request, pdfPrompt, "application/pdf", encoded, b.channelProgress(ctx, request))
		} else {
			answer, runErr = b.agent.RunPrompt(ctx, request, pdfPrompt, b.channelProgress(ctx, request))
		}
		close(done)
		if runErr != nil {
			b.reply(ctx, request.ChatID, naturalError(runErr, lang))
			return
		}
		b.notifyHookTurnCompleted(ctx, request, pdfPrompt, answer)
		if channel.Silent(answer) {
			return
		}
		for _, chunk := range channel.Chunk(answer, policy.EffectiveTextChunkLimit()) {
			b.reply(ctx, request.ChatID, chunk)
		}
		return
	}

	if utf8.Valid(data) && len(data) <= 64*1024 {
		builder.WriteString("File content:\n```\n")
		builder.WriteString(string(data))
		builder.WriteString("\n```\n\n")
	}

	if prompt != "" {
		builder.WriteString(channel.FormatQuotedPrompt(quoted, prompt))
	} else {
		defaultPrompt := "Please inspect the uploaded document and proceed."
		if lang == "id" {
			defaultPrompt = "Silakan periksa dokumen yang diunggah dan lanjutkan."
		}
		builder.WriteString(channel.FormatQuotedPrompt(quoted, defaultPrompt))
	}

	finalPrompt := builder.String()
	if hookResp, _ := b.invokeHook(ctx, request, finalPrompt, "document"); hookResp != nil {
		switch strings.ToLower(strings.TrimSpace(hookResp.Action)) {
		case channel.ActionReply:
			if hookResp.Reply != "" && !hookResp.Silent {
				for _, chunk := range channel.Chunk(hookResp.Reply, policy.EffectiveTextChunkLimit()) {
					b.reply(ctx, request.ChatID, chunk)
				}
			}
			return
		case channel.ActionDrop, channel.ActionIgnore:
			return
		case channel.ActionModify:
			if hookResp.Prompt != "" {
				finalPrompt = hookResp.Prompt
			}
		default:
			if hookResp.Prompt != "" {
				finalPrompt = hookResp.Prompt
			}
		}
	}

	done := make(chan struct{})
	go b.keepTyping(ctx, request.ChatID, done)
	answer, err := b.agent.RunPrompt(ctx, request, finalPrompt, b.channelProgress(ctx, request))
	close(done)
	if err != nil {
		b.reply(ctx, request.ChatID, naturalError(err, lang))
		return
	}
	b.notifyHookTurnCompleted(ctx, request, finalPrompt, answer)
	if channel.Silent(answer) {
		return
	}
	for _, chunk := range channel.Chunk(answer, policy.EffectiveTextChunkLimit()) {
		b.reply(ctx, request.ChatID, chunk)
	}
}

// runAudio downloads a WhatsApp voice note or audio clip, transcribes it, and runs the turn.
func (b *Bot) runAudio(ctx context.Context, request channel.Request, audioMsg *waE2E.AudioMessage, quoted, lang string, policy config.ChannelAccount) {
	transcriber, ok := b.agent.(AudioTranscriber)
	if !ok {
		if lang == "id" {
			b.reply(ctx, request.ChatID, "Transkripsi pesan suara belum didukung oleh agent ini.")
		} else {
			b.reply(ctx, request.ChatID, "Voice transcription is not supported by this agent.")
		}
		return
	}
	data, err := b.downloadMedia(ctx, audioMsg)
	if err != nil {
		if lang == "id" {
			b.reply(ctx, request.ChatID, "Gagal mengunduh pesan suara: "+err.Error())
		} else {
			b.reply(ctx, request.ChatID, "Could not download voice note: "+err.Error())
		}
		return
	}
	ext := ".ogg"
	mimeType := strings.ToLower(audioMsg.GetMimetype())
	switch {
	case strings.Contains(mimeType, "mp4"), strings.Contains(mimeType, "m4a"), strings.Contains(mimeType, "aac"):
		ext = ".m4a"
	case strings.Contains(mimeType, "mpeg"), strings.Contains(mimeType, "mp3"):
		ext = ".mp3"
	case strings.Contains(mimeType, "wav"):
		ext = ".wav"
	}
	fileName := fmt.Sprintf("voice_%d%s", time.Now().UnixNano(), ext)

	done := make(chan struct{})
	go b.keepTyping(ctx, request.ChatID, done)
	transcript, err := transcriber.TranscribeAudio(ctx, data, fileName)
	if err != nil {
		b.logfLine("voice transcription failed: " + err.Error())
		close(done)
		if lang == "id" {
			b.reply(ctx, request.ChatID, "Saya belum bisa mentranskripsikan pesan suara. Tolong kirim ulang sebagai teks.")
		} else {
			b.reply(ctx, request.ChatID, "I couldn't transcribe the audio. Please send your message again as text.")
		}
		return
	}
	transcript = strings.TrimSpace(transcript)
	if transcript == "" {
		close(done)
		if lang == "id" {
			b.reply(ctx, request.ChatID, "Tidak ada ucapan yang terdeteksi pada pesan suara.")
		} else {
			b.reply(ctx, request.ChatID, "No speech detected in the voice note.")
		}
		return
	}
	prompt := channel.FormatQuotedPrompt(quoted, transcript)

	if hookResp, _ := b.invokeHook(ctx, request, prompt, "audio"); hookResp != nil {
		close(done)
		switch strings.ToLower(strings.TrimSpace(hookResp.Action)) {
		case channel.ActionReply:
			if hookResp.Reply != "" && !hookResp.Silent {
				for _, chunk := range channel.Chunk(hookResp.Reply, policy.EffectiveTextChunkLimit()) {
					b.reply(ctx, request.ChatID, chunk)
				}
			}
			return
		case channel.ActionDrop, channel.ActionIgnore:
			return
		case channel.ActionModify:
			if hookResp.Prompt != "" {
				prompt = hookResp.Prompt
			}
		default:
			if hookResp.Prompt != "" {
				prompt = hookResp.Prompt
			}
		}
		done = make(chan struct{})
		go b.keepTyping(ctx, request.ChatID, done)
	}

	var answer string
	var runErr error
	if vr, ok := b.agent.(VoicePromptRunner); ok {
		answer, runErr = vr.RunVoicePrompt(ctx, request, prompt, b.channelProgress(ctx, request))
	} else {
		answer, runErr = b.agent.RunPrompt(ctx, request, prompt, b.channelProgress(ctx, request))
	}
	close(done)
	if runErr != nil {
		b.reply(ctx, request.ChatID, naturalError(runErr, lang))
		return
	}
	b.notifyHookTurnCompleted(ctx, request, prompt, answer)
	if channel.Silent(answer) {
		return
	}
	for _, chunk := range channel.Chunk(answer, policy.EffectiveTextChunkLimit()) {
		b.reply(ctx, request.ChatID, chunk)
	}
}

type cachedGroupName struct {
	name      string
	fetchedAt time.Time
}

// requestFrom normalizes one WhatsApp message into the shared request.
func (b *Bot) requestFrom(evt *events.Message) channel.Request {
	info := evt.Info
	senderAlt := ""
	if !info.SenderAlt.IsEmpty() {
		senderAlt = info.SenderAlt.ToNonAD().String()
	} else if b.client != nil && b.client.Store != nil && b.client.Store.LIDs != nil {
		lookupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if alt, err := b.client.Store.GetAltJID(lookupCtx, info.Sender.ToNonAD()); err == nil && !alt.IsEmpty() {
			senderAlt = alt.ToNonAD().String()
		}
		cancel()
	}
	isGroup := info.IsGroup || info.Chat.Server == types.GroupServer
	senderName := strings.TrimSpace(info.PushName)
	if senderName == "" {
		senderName = b.contactDisplayName(info.Sender.ToNonAD(), senderAlt)
	}
	chatName := ""
	if isGroup {
		chatName = b.groupDisplayName(info.Chat.ToNonAD())
	} else {
		chatName = senderName
	}
	rawMsg := unwrapMessage(evt.Message)
	request := channel.Request{
		Channel:    config.ChannelWhatsApp,
		Account:    b.accountName(),
		ChatID:     info.Chat.ToNonAD().String(),
		ChatName:   chatName,
		IsGroup:    isGroup,
		SenderID:   info.Sender.ToNonAD().String(),
		SenderAlt:  senderAlt,
		SenderName: senderName,
		Text:       messageText(rawMsg),
	}
	request.MentionsBot = b.mentionsSelf(rawMsg)
	return request
}

func (b *Bot) contactDisplayName(jid types.JID, alt string) string {
	if b.client == nil || b.client.Store == nil || b.client.Store.Contacts == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	candidates := []types.JID{jid}
	if altJID, err := types.ParseJID(alt); err == nil && !altJID.IsEmpty() {
		candidates = append(candidates, altJID.ToNonAD())
	}
	for _, candidate := range candidates {
		if candidate.IsEmpty() {
			continue
		}
		contact, err := b.client.Store.Contacts.GetContact(ctx, candidate)
		if err != nil || !contact.Found {
			continue
		}
		for _, name := range []string{contact.FullName, contact.PushName, contact.BusinessName, contact.FirstName} {
			if trimmed := strings.TrimSpace(name); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func (b *Bot) groupDisplayName(groupJID types.JID) string {
	if b.client == nil || groupJID.IsEmpty() || groupJID.Server != types.GroupServer {
		return ""
	}
	key := groupJID.String()
	b.groupNameMu.Lock()
	if cached, ok := b.groupNames[key]; ok && time.Since(cached.fetchedAt) < 10*time.Minute {
		b.groupNameMu.Unlock()
		return cached.name
	}
	b.groupNameMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	info, err := b.client.GetGroupInfo(ctx, groupJID)
	name := ""
	if err == nil && info != nil {
		name = strings.TrimSpace(info.Name)
	}
	b.groupNameMu.Lock()
	if b.groupNames == nil {
		b.groupNames = make(map[string]cachedGroupName)
	}
	b.groupNames[key] = cachedGroupName{name: name, fetchedAt: time.Now()}
	b.groupNameMu.Unlock()
	return name
}

// ResolveAltJID looks up a local phone/LID mapping in the whatsmeow store so
// peer listings can display a phone number alongside an opaque @lid JID.
func (b *Bot) ResolveAltJID(ctx context.Context, rawJID string) string {
	if b == nil || b.client == nil || b.client.Store == nil || b.client.Store.LIDs == nil {
		return ""
	}
	jid, err := types.ParseJID(strings.TrimSpace(rawJID))
	if err != nil || jid.IsEmpty() {
		return ""
	}
	if ctx == nil {
		ctx = context.Background()
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	alt, err := b.client.Store.GetAltJID(lookupCtx, jid.ToNonAD())
	if err != nil || alt.IsEmpty() {
		return ""
	}
	return alt.ToNonAD().String()
}

// A LID-only message on a newly linked device may have no local phone
// mapping. Resolve the configured phones through WhatsApp, once per account
// per minute even when many unknown senders arrive together.
func (b *Bot) adminPhoneForLID(ctx context.Context, lid types.JID, admins []string) string {
	if b.lookupUsers == nil || len(admins) == 0 {
		return ""
	}
	b.adminLookupMu.Lock()
	defer b.adminLookupMu.Unlock()
	list := strings.Join(admins, "\x00")
	if list != b.adminLookupList || time.Since(b.adminLookupAt) >= time.Minute {
		b.adminLookupAt, b.adminLookupList = time.Now(), list
		b.adminPhonesByLID = nil
		var phones []types.JID
		for _, admin := range admins {
			key := channel.SenderKey(config.ChannelWhatsApp, admin)
			if phone, err := types.ParseJID(key); err == nil && phone.Server == types.DefaultUserServer && phone.User != "" {
				phones = append(phones, phone)
			}
		}
		if len(phones) > 0 {
			lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			users, err := b.lookupUsers(lookupCtx, phones)
			if err != nil {
				b.logfLine("WhatsApp admin phone lookup unavailable")
				return ""
			}
			b.adminPhonesByLID = make(map[types.JID]types.JID, len(phones))
			for _, phone := range phones {
				if alternate := users[phone].LID; alternate.Server == types.HiddenUserServer && alternate.User != "" {
					b.adminPhonesByLID[alternate.ToNonAD()] = phone
				}
			}
		}
	}
	return b.adminPhonesByLID[lid].String()
}

// mentionsSelf reports whether the message names this account, in either the
// phone-number or the LID form.
func (b *Bot) mentionsSelf(msg *waE2E.Message) bool {
	contextInfo := mentionContext(unwrapMessage(msg))
	if contextInfo == nil {
		return false
	}
	b.mu.RLock()
	self := b.selfIDs
	b.mu.RUnlock()
	for _, mentioned := range contextInfo.GetMentionedJID() {
		if self[channel.SenderKey(config.ChannelWhatsApp, mentioned)] {
			return true
		}
	}
	if contextInfo.GetQuotedMessage() != nil && self[channel.SenderKey(config.ChannelWhatsApp, contextInfo.GetParticipant())] {
		return true
	}
	return false
}

func mentionContext(msg *waE2E.Message) *waE2E.ContextInfo {
	msg = unwrapMessage(msg)
	if msg == nil {
		return nil
	}
	if extended := msg.GetExtendedTextMessage(); extended != nil {
		return extended.GetContextInfo()
	}
	if image := msg.GetImageMessage(); image != nil {
		return image.GetContextInfo()
	}
	if document := msg.GetDocumentMessage(); document != nil {
		return document.GetContextInfo()
	}
	if audio := msg.GetAudioMessage(); audio != nil {
		return audio.GetContextInfo()
	}
	return nil
}

// quotedText extracts the text or caption of a replied-to WhatsApp message.
func quotedText(msg *waE2E.Message) string {
	ctxInfo := mentionContext(msg)
	if ctxInfo == nil || ctxInfo.GetQuotedMessage() == nil {
		return ""
	}
	quoted := unwrapMessage(ctxInfo.GetQuotedMessage())
	if text := messageText(quoted); text != "" {
		return text
	}
	if image := quoted.GetImageMessage(); image != nil {
		return strings.TrimSpace(image.GetCaption())
	}
	if document := quoted.GetDocumentMessage(); document != nil {
		return strings.TrimSpace(document.GetCaption())
	}
	return ""
}

// messageText is the text a message carries, or "" when it carries none.
func messageText(msg *waE2E.Message) string {
	msg = unwrapMessage(msg)
	if msg == nil {
		return ""
	}
	if text := strings.TrimSpace(msg.GetConversation()); text != "" {
		return text
	}
	if extended := msg.GetExtendedTextMessage(); extended != nil {
		return strings.TrimSpace(extended.GetText())
	}
	return ""
}

// mayPair reports whether an unknown DM sender should receive a pairing code.
func (b *Bot) mayPair(policy config.ChannelAccount, request channel.Request) bool {
	if request.IsGroup || config.NormalizeDMPolicy(policy.DMPolicy) != config.DMPolicyPairing {
		return false
	}
	b.mu.RLock()
	store := b.pairing
	b.mu.RUnlock()
	return store != nil
}

// SenderLanguage reports the chat language from the sender's phone prefix,
// which is the one identity a linked-device chat reliably carries. Opaque
// WhatsApp LIDs (@lid) and group JIDs (@g.us) are not phone numbers and are
// skipped so a random LID starting with "62" is not misclassified.
func SenderLanguage(request channel.Request) string {
	for _, candidate := range []string{request.SenderID, request.SenderAlt} {
		phone := phoneDigitsIfPhoneJID(candidate)
		if strings.HasPrefix(phone, "62") {
			return "id"
		}
	}
	return "en"
}

func phoneDigitsIfPhoneJID(raw string) string {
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
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		}
	}
	return digits.String()
}

func (b *Bot) pairingPrompt(request channel.Request) string {
	b.mu.RLock()
	store := b.pairing
	b.mu.RUnlock()
	pending, created := store.Request(config.ChannelWhatsApp, request.Account, request.SenderID, request.SenderName)
	if created {
		b.logfLine("pairing request from " + request.SenderID + " (" + pending.Code + ")")
	}
	if SenderLanguage(request) == "id" {
		return "Halo! Percakapan ini belum diizinkan. Sandi pairing kamu: " + pending.Code +
			"\nMinta operator menyetujui dengan: termixgo channel pairing approve " + pending.Code
	}
	return "Hello! This conversation is not yet authorized. Your pairing code: " + pending.Code +
		"\nAsk the operator to approve with: termixgo channel pairing approve " + pending.Code
}

// Connected reports whether the underlying WhatsApp client is connected
// or a test hook is installed.
func (b *Bot) Connected() bool {
	if b == nil {
		return false
	}
	b.mu.RLock()
	hasHook := b.sendHook != nil || b.sendFileHook != nil
	b.mu.RUnlock()
	if hasHook {
		return true
	}
	return b.client != nil && b.client.IsConnected()
}

// NormalizeJID converts a phone number or JID string into a standard WhatsApp JID.
func NormalizeJID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if user, domain, ok := strings.Cut(trimmed, "@"); ok {
		domain = strings.ToLower(strings.TrimSpace(domain))
		if colon := strings.IndexByte(user, ':'); colon > 0 && domain != types.GroupServer {
			user = user[:colon]
		}
		if domain == "c.us" {
			domain = types.DefaultUserServer
		}
		return user + "@" + domain
	}
	var digits strings.Builder
	for _, r := range trimmed {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		}
	}
	num := digits.String()
	if strings.HasPrefix(num, "08") {
		num = "62" + num[1:]
	}
	if num == "" {
		return trimmed
	}
	return num + "@s.whatsapp.net"
}

// SendTo posts one message to one chat, chunked to the account's limit. It is
// how a scheduled job reaches a chat outside the normal turn.
func (b *Bot) SendTo(ctx context.Context, chatID, text string) error {
	chatID = NormalizeJID(chatID)
	b.mu.RLock()
	hook := b.sendHook
	b.mu.RUnlock()
	formatted := formatWhatsApp(b.redact(text))
	if hook != nil {
		for _, chunk := range channel.Chunk(formatted, b.policySnapshot().EffectiveTextChunkLimit()) {
			if err := channel.WaitGuestOutbound(ctx); err != nil {
				return err
			}
			hook(chatID, chunk)
		}
		return nil
	}
	if b.client == nil {
		return errors.New("no WhatsApp client available")
	}
	jid, err := types.ParseJID(chatID)
	if err != nil {
		return fmt.Errorf("bad chat id %q: %w", chatID, err)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	for _, chunk := range channel.Chunk(formatted, b.policySnapshot().EffectiveTextChunkLimit()) {
		if err := channel.WaitGuestOutbound(ctx); err != nil {
			return err
		}
		if _, err := b.client.SendMessage(ctx, jid, &waE2E.Message{Conversation: proto.String(chunk)}); err != nil {
			return err
		}
	}
	return nil
}

// SendFileTo uploads and sends an image, audio/voice note, or document to one WhatsApp chat.
func (b *Bot) SendFileTo(ctx context.Context, chatID, filename string, data []byte, caption string) error {
	if err := channel.WaitGuestOutbound(ctx); err != nil {
		return err
	}
	chatID = NormalizeJID(chatID)
	filename = filepath.Base(strings.TrimSpace(filename))
	if filename == "" || filename == "." || filename == "/" {
		filename = "attachment"
	}
	formattedCaption := formatWhatsApp(b.redact(strings.TrimSpace(caption)))
	b.mu.RLock()
	hook := b.sendFileHook
	uploadHook := b.uploadHook
	sendMsgHook := b.sendMessageHook
	b.mu.RUnlock()
	if hook != nil {
		hook(chatID, filename, data, formattedCaption)
		return nil
	}
	if b.client == nil && (uploadHook == nil || sendMsgHook == nil) {
		return errors.New("no WhatsApp client available")
	}
	jid, err := types.ParseJID(chatID)
	if err != nil {
		return fmt.Errorf("bad chat id %q: %w", chatID, err)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
	}
	upload := func(mediaType whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
		if uploadHook != nil {
			return uploadHook(ctx, data, mediaType)
		}
		return b.client.Upload(ctx, data, mediaType)
	}
	sendMsg := func(msg *waE2E.Message) error {
		if sendMsgHook != nil {
			return sendMsgHook(ctx, jid, msg)
		}
		_, err := b.client.SendMessage(ctx, jid, msg)
		return err
	}
	mimeType := detectMimeType(filename, data)
	if isImageExtension(filename) {
		up, err := upload(whatsmeow.MediaImage)
		if err != nil {
			return fmt.Errorf("upload WhatsApp image: %w", err)
		}
		imgMsg := &waE2E.ImageMessage{
			URL:           proto.String(up.URL),
			DirectPath:    proto.String(up.DirectPath),
			MediaKey:      up.MediaKey,
			FileEncSHA256: up.FileEncSHA256,
			FileSHA256:    up.FileSHA256,
			FileLength:    proto.Uint64(up.FileLength),
			Mimetype:      proto.String(mimeType),
		}
		if formattedCaption != "" {
			imgMsg.Caption = proto.String(formattedCaption)
		}
		return sendMsg(&waE2E.Message{ImageMessage: imgMsg})
	}
	if isAudioExtension(filename) {
		up, err := upload(whatsmeow.MediaAudio)
		if err != nil {
			return fmt.Errorf("upload WhatsApp audio: %w", err)
		}
		isPTT := isVoiceNoteExtension(filename)
		audioMime := channel.AudioMimeType(filename)
		if audioMime == "" {
			audioMime = mimeType
		}
		audioMsg := &waE2E.AudioMessage{
			URL:           proto.String(up.URL),
			DirectPath:    proto.String(up.DirectPath),
			MediaKey:      up.MediaKey,
			FileEncSHA256: up.FileEncSHA256,
			FileSHA256:    up.FileSHA256,
			FileLength:    proto.Uint64(up.FileLength),
			Mimetype:      proto.String(audioMime),
			PTT:           proto.Bool(isPTT),
		}
		if secs := channel.AudioDurationSeconds(filename, data); secs > 0 {
			audioMsg.Seconds = proto.Uint32(secs)
		}
		if isPTT {
			if wf := channel.AudioWaveform(data); len(wf) > 0 {
				audioMsg.Waveform = wf
			}
		}
		if err := sendMsg(&waE2E.Message{AudioMessage: audioMsg}); err != nil {
			return err
		}
		if formattedCaption != "" {
			for _, chunk := range channel.Chunk(formattedCaption, b.policySnapshot().EffectiveTextChunkLimit()) {
				if err := channel.WaitGuestOutbound(ctx); err != nil {
					return err
				}
				if err := sendMsg(&waE2E.Message{Conversation: proto.String(chunk)}); err != nil {
					return err
				}
			}
		}
		return nil
	}
	up, err := upload(whatsmeow.MediaDocument)
	if err != nil {
		return fmt.Errorf("upload WhatsApp document: %w", err)
	}
	docMsg := &waE2E.DocumentMessage{
		URL:           proto.String(up.URL),
		DirectPath:    proto.String(up.DirectPath),
		MediaKey:      up.MediaKey,
		FileEncSHA256: up.FileEncSHA256,
		FileSHA256:    up.FileSHA256,
		FileLength:    proto.Uint64(up.FileLength),
		Mimetype:      proto.String(mimeType),
		FileName:      proto.String(filename),
		Title:         proto.String(filename),
	}
	if formattedCaption != "" {
		docMsg.Caption = proto.String(formattedCaption)
	}
	return sendMsg(&waE2E.Message{DocumentMessage: docMsg})
}

func detectMimeType(filename string, data []byte) string {
	if ext := strings.ToLower(filepath.Ext(filename)); ext != "" {
		if m := mime.TypeByExtension(ext); m != "" {
			if semi := strings.Index(m, ";"); semi > 0 {
				return strings.TrimSpace(m[:semi])
			}
			return m
		}
	}
	if len(data) > 0 {
		m := http.DetectContentType(data)
		if semi := strings.Index(m, ";"); semi > 0 {
			return strings.TrimSpace(m[:semi])
		}
		return m
	}
	return "application/octet-stream"
}

// reply sends one message. A failure is logged, never surfaced to the chat.
func (b *Bot) reply(ctx context.Context, chatID, text string) {
	if err := channel.WaitGuestOutbound(ctx); err != nil {
		b.logfLine("waiting for guest outbound quota: " + err.Error())
		return
	}
	b.mu.RLock()
	hook := b.sendHook
	b.mu.RUnlock()
	formatted := formatWhatsApp(b.redact(text))
	if hook != nil {
		hook(chatID, formatted)
		return
	}
	if b.client == nil {
		b.logfLine("no client to reply: " + formatted)
		return
	}
	jid, err := types.ParseJID(chatID)
	if err != nil {
		b.logfLine("bad chat id " + chatID + ": " + err.Error())
		return
	}
	sendCtx := ctx
	var cancel context.CancelFunc
	if sendCtx == nil || sendCtx.Err() != nil {
		sendCtx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
	} else if _, hasDeadline := sendCtx.Deadline(); !hasDeadline {
		sendCtx, cancel = context.WithTimeout(sendCtx, 30*time.Second)
		defer cancel()
	}
	_, err = b.client.SendMessage(sendCtx, jid, &waE2E.Message{Conversation: proto.String(formatted)})
	if err != nil {
		b.logfLine("send failed: " + err.Error())
	}
}

// keepTyping holds the composing indicator while the turn runs. An operator
// chat also carries the edited progress message; a guest sees typing only.
func (b *Bot) keepTyping(ctx context.Context, chatID string, done <-chan struct{}) {
	if b.client == nil {
		return
	}
	jid, err := types.ParseJID(chatID)
	if err != nil {
		return
	}
	compose := func() {
		_ = b.client.SendChatPresence(ctx, jid, types.ChatPresenceComposing, types.ChatPresenceMediaText)
	}
	compose()
	ticker := time.NewTicker(typingRefresh)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			pauseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = b.client.SendChatPresence(pauseCtx, jid, types.ChatPresencePaused, types.ChatPresenceMediaText)
			cancel()
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			compose()
		}
	}
}

// channelProgress renews the composing presence whenever a progress event
// arrives, and for an operator chat it also mirrors the line onto the chat's
// progress message, so a WhatsApp operator watches tool calls the way the
// terminal and Telegram show them. A guest chat never sees a tool line.
func (b *Bot) channelProgress(ctx context.Context, request channel.Request) func(string) {
	return func(line string) {
		if b.client != nil && request.ChatID != "" {
			if jid, err := types.ParseJID(request.ChatID); err == nil {
				_ = b.client.SendChatPresence(ctx, jid, types.ChatPresenceComposing, types.ChatPresenceMediaText)
			}
		}
		if request.Admin {
			b.progressTracker().show(ctx, request.ChatID, line)
		}
	}
}

// progressTracker keeps one editable progress message per chat: the first
// real status line of a turn sends it, later lines edit it in place, and the
// opening "Working..." signal of the next turn clears the previous message ID
// without sending a placeholder message. Send and edit are fields so the
// sequencing is testable without a linked device.
type progressTracker struct {
	mu   sync.Mutex
	ids  map[string]types.MessageID
	send func(ctx context.Context, chatID, text string) (types.MessageID, error)
	edit func(ctx context.Context, chatID string, id types.MessageID, text string) error
}

func (t *progressTracker) show(ctx context.Context, chatID, line string) {
	if t == nil || chatID == "" || strings.TrimSpace(line) == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ids == nil {
		t.ids = map[string]types.MessageID{}
	}
	if strings.TrimSpace(line) == "Working..." {
		delete(t.ids, chatID)
		return
	}
	if id, ok := t.ids[chatID]; ok && t.edit != nil {
		if err := t.edit(ctx, chatID, id, line); err == nil {
			return
		}
		delete(t.ids, chatID)
	}
	if t.send == nil {
		return
	}
	if id, err := t.send(ctx, chatID, line); err == nil && id != "" {
		t.ids[chatID] = id
	}
}

// progressTracker returns the bot's tracker, building it on first use. Bots
// assembled by hand in tests have none until a progress line arrives, and a
// bot without a client gets one whose sends simply never happen.
func (b *Bot) progressTracker() *progressTracker {
	b.progressMu.Lock()
	defer b.progressMu.Unlock()
	if b.progress == nil {
		b.progress = &progressTracker{
			ids:  map[string]types.MessageID{},
			send: b.sendProgressMessage,
			edit: b.editProgressMessage,
		}
	}
	return b.progress
}

func (b *Bot) sendProgressMessage(ctx context.Context, chatID, text string) (types.MessageID, error) {
	if b.client == nil {
		return "", errors.New("no WhatsApp client available")
	}
	jid, err := types.ParseJID(NormalizeJID(chatID))
	if err != nil {
		return "", err
	}
	resp, err := b.client.SendMessage(ctx, jid, &waE2E.Message{Conversation: proto.String(text)})
	if err != nil {
		return "", err
	}
	return resp.ID, nil
}

func (b *Bot) editProgressMessage(ctx context.Context, chatID string, id types.MessageID, text string) error {
	if b.client == nil {
		return errors.New("no WhatsApp client available")
	}
	jid, err := types.ParseJID(NormalizeJID(chatID))
	if err != nil {
		return err
	}
	_, err = b.client.SendMessage(ctx, jid, b.client.BuildEdit(jid, id, &waE2E.Message{Conversation: proto.String(text)}))
	return err
}

// markRead acknowledges an incoming message as read on WhatsApp.
func (b *Bot) markRead(ctx context.Context, evt *events.Message) {
	if evt == nil {
		return
	}
	b.mu.RLock()
	hook := b.markReadHook
	b.mu.RUnlock()
	if hook != nil {
		hook(ctx, evt.Info.Chat, evt.Info.Sender, evt.Info.ID)
		return
	}
	if b.client == nil {
		return
	}
	_ = b.client.MarkRead(ctx, []types.MessageID{evt.Info.ID}, time.Now(), evt.Info.Chat, evt.Info.Sender)
}

// naturalError turns a failure into one human sentence. Tool names, paths and
// internal errors never reach a chat.
func naturalError(err error, lang ...string) string {
	return channel.NaturalError(err, lang...)
}

func unwrapMessage(msg *waE2E.Message) *waE2E.Message {
	if msg == nil {
		return nil
	}
	if ephem := msg.GetEphemeralMessage(); ephem != nil && ephem.GetMessage() != nil {
		return unwrapMessage(ephem.GetMessage())
	}
	if vo := msg.GetViewOnceMessage(); vo != nil && vo.GetMessage() != nil {
		return unwrapMessage(vo.GetMessage())
	}
	if vo2 := msg.GetViewOnceMessageV2(); vo2 != nil && vo2.GetMessage() != nil {
		return unwrapMessage(vo2.GetMessage())
	}
	if vo2ext := msg.GetViewOnceMessageV2Extension(); vo2ext != nil && vo2ext.GetMessage() != nil {
		return unwrapMessage(vo2ext.GetMessage())
	}
	if docCap := msg.GetDocumentWithCaptionMessage(); docCap != nil && docCap.GetMessage() != nil {
		return unwrapMessage(docCap.GetMessage())
	}
	return msg
}

func isImageExtension(name string) bool {
	return channel.IsImageExtension(name)
}

func isAudioExtension(name string) bool {
	return channel.IsAudioExtension(name)
}

func isVoiceNoteExtension(name string) bool {
	return channel.IsVoiceNoteExtension(name)
}

func isPDFVisionModel(modelID string) bool {
	return channel.IsPDFVisionModel(modelID)
}

func isAuthError(err error) bool {
	return channel.IsAuthError(err)
}

// DiffProvider is an optional interface that an agent may implement to provide workspace diffs.
type DiffProvider interface {
	GitDiff(ctx context.Context) (string, error)
}

func (b *Bot) handleCommand(ctx context.Context, request channel.Request) {
	command, argument := splitCommand(request.Text)
	lang := SenderLanguage(request)
	switch command {
	case "help", "menu", "start":
		b.sendReply(ctx, request.ChatID, b.helpText(lang))
	case "models":
		if lister, ok := b.agent.(interface{ ModelsFor(string) string }); ok {
			b.sendReply(ctx, request.ChatID, lister.ModelsFor(lang))
		} else {
			b.sendReply(ctx, request.ChatID, b.agent.Models())
		}
	case "model":
		if strings.TrimSpace(argument) == "" {
			current := b.agent.Model()
			if lang == "id" {
				b.sendReply(ctx, request.ChatID, "Model aktif saat ini: "+current+"\n\nKetik /model <nama> untuk beralih model.\nContoh: /model stepfun, /model muse, /model antigravity.\nKetik /models untuk melihat semua model.")
			} else {
				b.sendReply(ctx, request.ChatID, "Current active model: "+current+"\n\nType /model <name> to switch models.\nExamples: /model stepfun, /model muse, /model antigravity.\nType /models to view all available models.")
			}
			return
		}
		updated, err := b.agent.SetModel(argument)
		if err != nil {
			if lang == "id" {
				b.sendReply(ctx, request.ChatID, "Gagal mengganti model: "+err.Error())
			} else {
				b.sendReply(ctx, request.ChatID, "Failed to switch model: "+err.Error())
			}
			return
		}
		if lang == "id" {
			b.sendReply(ctx, request.ChatID, "Model berhasil diubah ke: "+updated)
		} else {
			b.sendReply(ctx, request.ChatID, "Model successfully switched to: "+updated)
		}
	case "status":
		if !request.Admin {
			status := "Your guest session is active."
			if lang == "id" {
				status = "Sesi tamu Anda aktif."
			}
			b.sendReply(ctx, request.ChatID, status)
			return
		}
		b.sendReply(ctx, request.ChatID, "Role: admin\n"+b.agent.Status())
	case "cost":
		if inspector, ok := b.agent.(SessionInspector); ok {
			b.sendReply(ctx, request.ChatID, inspector.CostInfo(request, lang))
			return
		}
		b.sendReply(ctx, request.ChatID, b.agent.Status())
	case "plan":
		if inspector, ok := b.agent.(SessionInspector); ok {
			b.sendReply(ctx, request.ChatID, inspector.PlanInfo(request, lang))
			return
		}
		if lang == "id" {
			b.sendReply(ctx, request.ChatID, "Belum ada rencana (plan) aktif pada sesi ini.")
		} else {
			b.sendReply(ctx, request.ChatID, "No active plan in this session.")
		}
	case "compact":
		if inspector, ok := b.agent.(SessionInspector); ok {
			b.sendReply(ctx, request.ChatID, inspector.CompactSession(ctx, request, lang))
			return
		}
		if lang == "id" {
			b.sendReply(ctx, request.ChatID, "Fitur ringkas sesi tidak didukung oleh agent ini.")
		} else {
			b.sendReply(ctx, request.ChatID, "Session compaction is not supported by this agent.")
		}
	case "new", "reset", "clear":
		b.agent.NewSession(request)
		if lang == "id" {
			b.sendReply(ctx, request.ChatID, "Sesi percakapan baru telah dimulai.")
		} else {
			b.sendReply(ctx, request.ChatID, "A new conversation session has been started.")
		}
	case "stop", "cancel":
		if stopper, ok := b.agent.(interface{ StopChat(channel.Request) bool }); ok {
			if stopper.StopChat(request) {
				if lang == "id" {
					b.sendReply(ctx, request.ChatID, "Perintah berhenti dikirim ke proses sesi ini.")
				} else {
					b.sendReply(ctx, request.ChatID, "Stop signal sent to the process in this session.")
				}
			} else {
				if lang == "id" {
					b.sendReply(ctx, request.ChatID, "Tidak ada proses yang sedang berjalan di sesi ini.")
				} else {
					b.sendReply(ctx, request.ChatID, "No process is currently running in this session.")
				}
			}
			return
		}
		if !request.Admin {
			if lang == "id" {
				b.sendReply(ctx, request.ChatID, "Tidak ada proses yang bisa dihentikan di sesi ini.")
			} else {
				b.sendReply(ctx, request.ChatID, "No process can be stopped in this session.")
			}
			return
		}
		b.agent.Stop()
		if lang == "id" {
			b.sendReply(ctx, request.ChatID, "Perintah berhenti dikirim ke proses yang sedang berjalan.")
		} else {
			b.sendReply(ctx, request.ChatID, "Stop signal sent to the running process.")
		}
	case "diff":
		diffProv, ok := b.agent.(DiffProvider)
		if !ok {
			if lang == "id" {
				b.sendReply(ctx, request.ChatID, "Fitur diff tidak didukung oleh agent ini.")
			} else {
				b.sendReply(ctx, request.ChatID, "Diff feature is not supported by this agent.")
			}
			return
		}
		diff, err := diffProv.GitDiff(ctx)
		if err != nil {
			if lang == "id" {
				b.sendReply(ctx, request.ChatID, "Gagal membaca git diff: "+err.Error())
			} else {
				b.sendReply(ctx, request.ChatID, "Failed to read git diff: "+err.Error())
			}
			return
		}
		trimmed := strings.TrimSpace(diff)
		if trimmed == "" {
			if lang == "id" {
				b.sendReply(ctx, request.ChatID, "Tidak ada perubahan git di workspace.")
			} else {
				b.sendReply(ctx, request.ChatID, "No git changes in workspace.")
			}
			return
		}
		if len(trimmed) > 3000 {
			if lang == "id" {
				trimmed = trimmed[:3000] + "\n... (dipotong karena terlalu panjang)"
			} else {
				trimmed = trimmed[:3000] + "\n... (truncated because too long)"
			}
		}
		b.sendReply(ctx, request.ChatID, "```diff\n"+trimmed+"\n```")
	default:
		if lang == "id" {
			b.sendReply(ctx, request.ChatID, "Perintah /"+command+" tidak dikenal. Ketik /menu atau /help untuk melihat daftar perintah.")
		} else {
			b.sendReply(ctx, request.ChatID, "Unknown command /"+command+". Type /menu or /help to view available commands.")
		}
	}
}

func (b *Bot) sendReply(ctx context.Context, chatID, text string) {
	for _, chunk := range channel.Chunk(text, b.policySnapshot().EffectiveTextChunkLimit()) {
		b.reply(ctx, chatID, chunk)
	}
}

func (b *Bot) helpText(lang ...string) string {
	l := "id"
	if len(lang) > 0 {
		l = lang[0]
	}
	if l == "id" {
		return strings.Join([]string{
			"Daftar Perintah Slash Termixgo:",
			"",
			"/models - Lihat daftar model yang terdaftar dan siap digunakan",
			"/model <nama> - Ganti model aktif (misal: /model stepfun, /model muse, /model antigravity)",
			"/status - Status runtime dan resource agent",
			"/cost - Lihat pemakaian token dan estimasi biaya sesi",
			"/plan - Lihat daftar rencana tugas (plan) pada sesi aktif",
			"/compact - Ringkas riwayat percakapan untuk menghemat konteks",
			"/new atau /reset - Mulai percakapan sesi baru",
			"/stop - Hentikan proses yang sedang berjalan",
			"/diff - Lihat perubahan git di workspace",
			"/help atau /menu - Menampilkan menu bantuan ini",
		}, "\n")
	}
	return strings.Join([]string{
		"Termixgo Slash Commands:",
		"",
		"/models - List registered and ready-to-use models",
		"/model <name> - Switch active model (e.g. /model stepfun, /model muse, /model antigravity)",
		"/status - Agent runtime and resource status",
		"/cost - View session token usage and estimated cost",
		"/plan - View the active task plan in this session",
		"/compact - Condense earlier conversation turns to save context",
		"/new or /reset - Start a fresh conversation session",
		"/stop - Stop currently running process",
		"/diff - View git changes in workspace",
		"/help or /menu - Show this help menu",
	}, "\n")
}

func splitCommand(text string) (string, string) {
	return channel.SplitCommand(text)
}
