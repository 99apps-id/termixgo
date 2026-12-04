package app

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/99apps-id/termixgo/internal/agent"
	"github.com/99apps-id/termixgo/internal/agenthome"
	"github.com/99apps-id/termixgo/internal/channel"
	"github.com/99apps-id/termixgo/internal/config"
	"github.com/99apps-id/termixgo/internal/provider"
	"github.com/99apps-id/termixgo/internal/secrets"
	"github.com/99apps-id/termixgo/internal/telegram"
	"github.com/99apps-id/termixgo/internal/whatsapp"
)

// ChannelStatus is one account's runtime state, for the status views.
type ChannelStatus struct {
	Channel string
	Account string
	Agent   string
	Enabled bool
	State   string
}

// ErrNoChannelsEnabled reports that the assistant started with no active channel accounts.
var ErrNoChannelsEnabled = errors.New("no channel accounts are enabled")

// channelRuntime is one running account.
type channelRuntime struct {
	id     channel.AccountID
	cancel context.CancelFunc
	bot    *telegram.Bot
	waBot  *whatsapp.Bot
	status string
	// send posts one message to one chat on this account, which is what a
	// scheduled job's explicit target uses.
	send     func(ctx context.Context, chatID, text string) error
	sendFile func(ctx context.Context, chatID, filename string, data []byte, caption string) error
}

// StartChannels starts every enabled account of every configured channel.
// A broken account is reported and skipped: one bad token must not stop the
// other agents from answering.
func (a *App) StartChannels() error {
	cfg := a.Config()
	var problems []string
	started := 0
	for _, name := range cfg.EnabledTelegramAccounts() {
		if err := a.StartChannel(config.ChannelTelegram, name); err != nil {
			problems = append(problems, fmt.Sprintf("telegram/%s: %v", name, err))
			continue
		}
		started++
	}
	for _, name := range cfg.EnabledWhatsAppAccounts() {
		if err := a.StartChannel(config.ChannelWhatsApp, name); err != nil {
			problems = append(problems, fmt.Sprintf("whatsapp/%s: %v", name, err))
			continue
		}
		started++
	}
	switch {
	case started == 0 && len(problems) == 0:
		return ErrNoChannelsEnabled
	case started == 0:
		return fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return nil
}

// StartChannel starts one account.
func (a *App) StartChannel(kind, name string) error {
	kind = strings.ToLower(strings.TrimSpace(kind))
	name = strings.TrimSpace(name)
	if name == "" {
		name = config.FinalAgentName
	}
	key := channel.AccountID{Channel: kind, Account: name}

	a.mu.Lock()
	if _, running := a.channels[key]; running {
		a.mu.Unlock()
		return nil
	}
	a.mu.Unlock()

	var startErr error
	switch kind {
	case config.ChannelTelegram:
		startErr = a.startTelegramAccount(name)
	case config.ChannelWhatsApp:
		startErr = a.startWhatsAppAccount(name)
	default:
		startErr = fmt.Errorf("unknown channel %q", kind)
	}

	a.mu.Lock()
	if startErr != nil {
		if a.channelProblems == nil {
			a.channelProblems = map[channel.AccountID]string{}
		}
		a.channelProblems[key] = "error: " + startErr.Error()
	} else if a.channelProblems != nil {
		delete(a.channelProblems, key)
	}
	a.mu.Unlock()
	return startErr
}

// StopChannel stops one account, if it is running.
func (a *App) StopChannel(kind, name string) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	name = strings.TrimSpace(name)
	if name == "" {
		name = config.FinalAgentName
	}
	key := channel.AccountID{Channel: kind, Account: name}

	a.mu.Lock()
	runtime := a.channels[key]
	delete(a.channels, key)
	if kind == config.ChannelTelegram && name == config.FinalAgentName {
		a.bot = nil
		a.botCancel = nil
		a.botStatus = ""
	}
	a.mu.Unlock()

	if runtime != nil && runtime.cancel != nil {
		runtime.cancel()
	}
}

// StopChannels stops every running account.
func (a *App) StopChannels() {
	a.mu.Lock()
	keys := make([]channel.AccountID, 0, len(a.channels))
	for key := range a.channels {
		keys = append(keys, key)
	}
	outboxCancel := a.outboxCancel
	a.outboxCancel = nil
	a.mu.Unlock()
	if outboxCancel != nil {
		outboxCancel()
	}
	for _, key := range keys {
		a.StopChannel(key.Channel, key.Account)
	}
}

// ChannelStatuses lists every configured account with its runtime state.
func (a *App) ChannelStatuses() []ChannelStatus {
	cfg := a.Config()
	a.mu.Lock()
	runtimes := make(map[channel.AccountID]*channelRuntime, len(a.channels))
	for key, runtime := range a.channels {
		runtimes[key] = runtime
	}
	problems := make(map[channel.AccountID]string, len(a.channelProblems))
	for key, prob := range a.channelProblems {
		problems[key] = prob
	}
	a.mu.Unlock()

	var statuses []ChannelStatus
	for name, entry := range cfg.Channels.Telegram.Accounts {
		key := channel.AccountID{Channel: config.ChannelTelegram, Account: name}
		state := "off"
		if !entry.Enabled {
			state = "disabled"
		} else if runtime, ok := runtimes[key]; ok {
			state = runtime.status
		} else if prob, ok := problems[key]; ok && prob != "" {
			state = prob
		} else if !a.store.Has(secrets.TelegramAccountTokenKey(name)) {
			state = "no token"
		} else if entry.ChatID != 0 {
			state = "paired, not running"
		} else {
			state = "not paired"
		}
		statuses = append(statuses, ChannelStatus{
			Channel: config.ChannelTelegram, Account: name,
			Agent: entry.AgentName(name), Enabled: entry.Enabled, State: state,
		})
	}
	for name, entry := range cfg.Channels.WhatsApp.Accounts {
		key := channel.AccountID{Channel: config.ChannelWhatsApp, Account: name}
		state := "not linked"
		if !entry.Enabled {
			state = "disabled"
		} else if runtime, ok := runtimes[key]; ok {
			state = runtime.status
		} else if prob, ok := problems[key]; ok && prob != "" {
			state = prob
		} else if agentName := entry.AgentName(name); whatsAppLinked(a.Config(), agentName, name) {
			state = "linked, not running"
		}
		statuses = append(statuses, ChannelStatus{
			Channel: config.ChannelWhatsApp, Account: name,
			Agent: entry.AgentName(name), Enabled: entry.Enabled, State: state,
		})
	}
	sort.Slice(statuses, func(i, j int) bool {
		if statuses[i].Channel != statuses[j].Channel {
			return statuses[i].Channel < statuses[j].Channel
		}
		return statuses[i].Account < statuses[j].Account
	})
	return statuses
}

// whatsAppLinked reports whether the device store file of one account exists.
// It reads the same path the login command writes, so the status view agrees
// with what `channel status` prints.
func whatsAppLinked(cfg config.Config, agentName, account string) bool {
	paths, err := agenthome.Resolve(agentName, cfg.Agent(agentName).Workspace)
	if err == nil {
		path := whatsapp.SessionPath(paths.Home, account)
		if whatsapp.HasLinkedDevice(path) {
			return true
		}
	}
	for _, fallback := range whatsapp.FallbackSessionPaths(account) {
		if whatsapp.HasLinkedDevice(fallback) {
			return true
		}
	}
	return false
}

// RedactForChannel removes secret-shaped text and every stored secret value
// from an answer before it leaves for a chat. The scan is the last line of
// defence: a model that echoes a key from a file must not leak it.
func (a *App) RedactForChannel(text string) string {
	known := []string{}
	if a.store != nil {
		for _, key := range a.store.Keys() {
			known = append(known, channel.SecretValues(a.store.Get(key))...)
		}
	}
	return channel.Redact(text, known)
}

func telegramStreamEvent(event agent.Event) (telegram.StreamEvent, bool) {
	switch event.Kind {
	case agent.EventTurnStart:
		return telegram.StreamEvent{Kind: "turn-start"}, true
	case agent.EventThinking:
		if event.Text == "" {
			return telegram.StreamEvent{}, false
		}
		return telegram.StreamEvent{Kind: "thinking", Text: event.Text}, true
	case agent.EventText:
		if event.Text == "" {
			return telegram.StreamEvent{}, false
		}
		return telegram.StreamEvent{Kind: "text", Text: event.Text}, true
	case agent.EventToolStart:
		label := event.ToolLabel
		if label == "" && event.ToolName != "" {
			label = "Running " + event.ToolName + "..."
		}
		return telegram.StreamEvent{Kind: "tool-start", Text: label, ToolName: event.ToolName}, true
	case agent.EventToolEnd:
		label := event.ToolLabel
		if label == "" && event.ToolName != "" {
			label = "Ran " + event.ToolName
		}
		return telegram.StreamEvent{Kind: "tool-end", Text: label, ToolName: event.ToolName, ToolOK: event.ToolOK}, true
	case agent.EventNotice:
		if strings.TrimSpace(event.Text) == "" {
			return telegram.StreamEvent{}, false
		}
		return telegram.StreamEvent{Kind: "notice", Text: event.Text}, true
	case agent.EventError:
		if event.Err == nil {
			return telegram.StreamEvent{}, false
		}
		return telegram.StreamEvent{Kind: "error", Text: event.Err.Error()}, true
	default:
		return telegram.StreamEvent{}, false
	}
}

func (a *App) runChannelTurn(ctx context.Context, agentName string, session *agent.Session, interactor Interactor, prompt string, images []provider.Image, guest bool, maxSteps int, costBudgetUSD float64, request channel.Request, callerChannel, callerAccount string, voice bool, progress func(string), onStream func(telegram.StreamEvent)) (string, error) {
	notice := ""
	stopReason := ""
	// The emitter also runs on the process manager's goroutine, so the
	// captured notice and stop reason are guarded rather than plain vars.
	var captureMu sync.Mutex
	var channelObserver func(agent.Event)
	if progress != nil || onStream != nil {
		if progress != nil {
			// The opening line is part of the contract: the caller shows it at
			// once, before the first event arrives.
			progress("Working...")
		}
		channelObserver = func(event agent.Event) {
			switch {
			case event.Kind == agent.EventNotice && strings.TrimSpace(event.Text) != "":
				captureMu.Lock()
				notice = event.Text
				captureMu.Unlock()
			case event.Kind == agent.EventError && event.Err != nil:
				captureMu.Lock()
				notice = event.Err.Error()
				captureMu.Unlock()
			case event.Kind == agent.EventTurnEnd:
				captureMu.Lock()
				stopReason = event.StopReason
				captureMu.Unlock()
			}
			if onStream != nil {
				if ev, ok := telegramStreamEvent(event); ok {
					onStream(ev)
				}
			}
			if progress != nil {
				if line := telegramProgressLine(event); line != "" {
					progress(line)
				}
			}
		}
	}
	if len(images) > 0 {
		shrunkImages := make([]provider.Image, len(images))
		copy(shrunkImages, images)
		for i := range shrunkImages {
			if strings.HasPrefix(strings.ToLower(shrunkImages[i].MediaType), "image/") {
				if raw, err := base64.StdEncoding.DecodeString(shrunkImages[i].Data); err == nil {
					if shrunk, changed := agent.ShrinkImage(raw); changed {
						shrunkImages[i].Data = base64.StdEncoding.EncodeToString(shrunk)
						shrunkImages[i].MediaType = "image/png"
					}
				}
			}
		}
		images = shrunkImages
	}
	options := runOptions{
		images:          images,
		session:         session,
		agentName:       agentName,
		callerName:      request.SenderName,
		callerChannel:   callerChannel,
		callerChatID:    request.ChatID,
		callerChatName:  request.ChatName,
		callerAccount:   callerAccount,
		callerSenderID:  request.SenderID,
		callerSenderAlt: request.SenderAlt,
		callerPhone:     agent.PhoneFromChannelRequest(request.Channel, request.SenderID, request.SenderAlt, request.ChatID),
		callerIsGroup:   request.IsGroup,
		interactor:      interactor,
		guest:           guest,
		maxSteps:        maxSteps,
		costBudgetUSD:   costBudgetUSD,
		priority:        PriorityChannel,
		observer:        channelObserver,
	}
	mark := session.MessageCount()
	if err := a.runWithOptions(ctx, prompt, options); err != nil {
		if !voice || ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrBusy) || session.ToolCallCountSince(mark) > 0 {
			return "", err
		}
		options.modelOverride = a.VoiceModel()
		if options.modelOverride == "" {
			return "", err
		}
		if channelObserver != nil {
			channelObserver(agent.Event{Kind: agent.EventNotice, Text: fmt.Sprintf("Falling back to voice model (%s)...", options.modelOverride)})
		}
		if retryErr := a.runWithOptions(ctx, prompt, options); retryErr != nil {
			return "", fmt.Errorf("primary voice turn failed (%v), fallback failed: %w", err, retryErr)
		}
	}
	answer := strings.TrimSpace(session.LastAssistantTextSince(mark))

	// Strict grounding: an answer with no tool call behind it is challenged
	// once, and an answer that still has none is marked rather than passed off
	// as verified. A guest run is always strict.
	grounding := a.Config().AgentGrounding(agentName)
	if guest {
		grounding = config.GroundingStrict
	}
	if evidenceRetryNeeded(grounding, answer, session.ToolCallCountSince(mark)) {
		retryMark := session.MessageCount()
		if err := a.runWithOptions(ctx, prompt+"\n\n"+evidenceReminder, options); err == nil {
			if second := strings.TrimSpace(session.LastAssistantTextSince(retryMark)); second != "" {
				answer = second
			}
		}
		if evidenceRetryNeeded(grounding, answer, session.ToolCallCountSince(retryMark)) {
			answer += "\n\n" + unverifiedNote
		}
	}
	if answer != "" {
		return agent.CollapseRepeatedProse(answer), nil
	}
	captureMu.Lock()
	capturedNotice := notice
	capturedStop := stopReason
	captureMu.Unlock()
	if capturedNotice != "" && !guest {
		return capturedNotice, nil
	}
	return emptyTurnMessage(capturedStop), nil
}

// emptyTurnMessage describes a turn that produced no answer, naming the stop
// reason when one is known. A channel must never deliver a blank reply that
// reads as the bot ignoring the message, and "(no output)" at the bridge is a
// last resort, so the reason travels from the loop instead.
func emptyTurnMessage(stopReason string) string {
	switch strings.TrimSpace(stopReason) {
	case "loop-guard":
		return "The run stopped because the model kept repeating itself without making progress. Send a clearer instruction to continue."
	case "step-cap":
		return "The run paused at the step budget before writing an answer. Reply \"continue\" to pick up where it stopped."
	case "cost-cap":
		return "The run stopped at the cost budget before writing an answer. Raise costBudgetUsd or reply to continue."
	case "aborted":
		return "The run was stopped before it wrote an answer."
	case "error":
		return "The run failed before writing an answer; see the notice above for the provider error."
	}
	return "The run finished without writing an answer. Reply to continue."
}

// evidenceReminder is the one retry's instruction: demand evidence, and accept
// an honest "not found" as the answer.
const evidenceReminder = "Pengingat bukti: dukung setiap klaim faktual dengan hasil tool (sebut path dan baris, atau URL). Bila tidak ada bukti, katakan tidak ditemukan dan sebutkan apa yang sudah dicoba. Jangan mengarang."

// unverifiedNote marks an answer that stayed unsupported after the retry.
const unverifiedNote = "Catatan: jawaban ini belum diverifikasi dengan sumber."

// evidenceRetryNeeded reports whether a strict-grounding answer must be
// challenged: it carries more than a greeting, the turn consulted no tool, and
// it is not already an honest "not found".
func evidenceRetryNeeded(grounding, answer string, toolCalls int) bool {
	if grounding != config.GroundingStrict || toolCalls > 0 {
		return false
	}
	trimmed := strings.TrimSpace(answer)
	if len(trimmed) < 25 {
		return false
	}
	lowered := strings.ToLower(trimmed)
	for _, honest := range []string{
		"tidak menemukan", "tidak tahu", "tidak ada bukti", "tidak bisa memastikan",
		"saya adalah", "nama saya", "namaku", "i am", "my name is", "termixgo", "anes",
		"asisten", "bantuan apa", "ada yang bisa dibantu",
	} {
		if strings.Contains(lowered, honest) {
			return false
		}
	}
	return true
}

// setChannelStatus records the latest state of one running account.
func (a *App) setChannelStatus(key channel.AccountID, state string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if runtime, ok := a.channels[key]; ok {
		runtime.status = state
	}
	if key.Channel == config.ChannelTelegram && key.Account == config.FinalAgentName {
		a.botStatus = state
	}
	if state != "" && state != "connected" && state != "connecting" {
		fmt.Fprintf(os.Stderr, "channel %s/%s: %s\n", key.Channel, key.Account, state)
	}
}

// dropChannelRuntime removes an account that stopped on its own, so a retry
// can start it again.
func (a *App) dropChannelRuntime(key channel.AccountID) {
	a.mu.Lock()
	runtime := a.channels[key]
	delete(a.channels, key)
	if key.Channel == config.ChannelTelegram && key.Account == config.FinalAgentName && (runtime == nil || a.bot == runtime.bot) {
		a.bot = nil
		a.botCancel = nil
	}
	a.mu.Unlock()
}

// pairingStore opens the pairing file once per process.
func (a *App) pairingStore() *channel.PairingStore {
	a.mu.Lock()
	if a.pairing != nil {
		store := a.pairing
		a.mu.Unlock()
		return store
	}
	a.mu.Unlock()

	path, err := channel.DefaultPairingPath()
	if err != nil {
		return nil
	}
	store, err := channel.OpenPairingStore(path)
	if err != nil {
		return nil
	}
	a.mu.Lock()
	if a.pairing == nil {
		a.pairing = store
	}
	store = a.pairing
	a.mu.Unlock()
	return store
}

// startTelegramAccount starts one Telegram bot with its own bridge, policy and
// cursor. The default account also keeps the pre-registry fields in step, which
// is what the terminal status view and the scheduler read.
func (a *App) startTelegramAccount(name string) error {
	cfg := a.Config()
	entry, ok := cfg.TelegramAccount(name)
	if !ok {
		return fmt.Errorf("no telegram account %q", name)
	}
	if !entry.Enabled {
		return fmt.Errorf("telegram/%s is disabled; run 'termixgo channel on telegram %s' first", name, name)
	}
	token := strings.TrimSpace(a.store.Get(secrets.TelegramAccountTokenKey(name)))
	if token == "" {
		return fmt.Errorf("telegram/%s has no token; run 'termixgo channel login telegram %s <token>'", name, name)
	}

	bridge := &telegramBridge{app: a, name: name, account: entry}
	bot := telegram.New(token, bridge)
	bridge.bot = bot
	bot.SetAccount(name, entry.ChannelAccount, a.pairingStore())
	bot.SetPolicySource(channelPolicySource(config.ChannelTelegram, name))
	// The bot redacts every outbound line, including progress and error text
	// that never passed through the answer path, with the live secret store.
	bot.SetRedactor(a.RedactForChannel)
	bot.Pair(entry.ChatID, entry.OwnerUserID)
	bot.SetPairingCode(entry.PairingCode)
	// The confirmed update id lives beside the rest of the state, scoped to
	// this bot id and account, so two bots never share a cursor.
	if id := telegram.BotIDFromToken(token); id != "" {
		if _, err := config.EnsureHome(); err == nil {
			if path, err := config.HomePath(telegram.CursorFileName(id, name)); err == nil {
				bot.SetCursorPath(path)
			}
		}
	}
	bot.OnPaired = func(chatID, ownerUserID int64) {
		if name == config.FinalAgentName {
			_ = a.SetTelegramChat(chatID, ownerUserID)
			return
		}
		_ = a.UpdateConfig(func(c *config.Config) {
			current, exists := c.TelegramAccount(name)
			if !exists {
				return
			}
			current.ChatID = chatID
			current.OwnerUserID = ownerUserID
			current.PairingCode = ""
			if chatID != 0 {
				current.Enabled = true
			}
			c.Channels.Telegram.Accounts[name] = current
		})
	}

	key := channel.AccountID{Channel: config.ChannelTelegram, Account: name}
	bot.Log = func(line string) {
		a.setChannelStatus(key, "error: "+line)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runtime := &channelRuntime{id: key, cancel: cancel, bot: bot, status: "connecting"}
	runtime.send = func(ctx context.Context, chatID, text string) error {
		id, err := strconv.ParseInt(strings.TrimSpace(chatID), 10, 64)
		if err != nil {
			return fmt.Errorf("telegram chat id %q is not a number", chatID)
		}
		return bot.SendTo(ctx, id, text)
	}
	runtime.sendFile = func(ctx context.Context, chatID, filename string, data []byte, caption string) error {
		id, err := strconv.ParseInt(strings.TrimSpace(chatID), 10, 64)
		if err != nil {
			return fmt.Errorf("telegram chat id %q is not a number", chatID)
		}
		return bot.SendFileTo(ctx, id, filename, data, caption)
	}
	a.mu.Lock()
	if a.channels == nil {
		a.channels = map[channel.AccountID]*channelRuntime{}
	}
	a.channels[key] = runtime
	if name == config.FinalAgentName {
		a.bot = bot
		a.botCancel = cancel
		a.botStatus = "connecting"
	}
	a.mu.Unlock()
	a.ensureOutboxWatcher()

	go func() {
		lockName := fmt.Sprintf("poller-%s-%s.lock", key.Channel, key.Account)
		lock, lockPID, lockErr := config.TryAcquireInstanceLock(lockName)
		if errors.Is(lockErr, config.ErrAlreadyLocked) {
			a.setChannelStatus(key, fmt.Sprintf("active in background (PID %d)", lockPID))
			return
		}
		if lockErr != nil {
			a.setChannelStatus(key, "lock error: "+lockErr.Error())
			return
		}
		defer lock.Release()

		notifier, alertErr := a.ensureGatewayNotifier()
		if alertErr != nil {
			a.emit(agent.Event{Kind: agent.EventNotice, Text: "Gateway alert queue unavailable: " + alertErr.Error()})
		} else {
			notifier.record(a, key, "starting")
		}
		bot.SetLifecycleObserver(func(state string) {
			if notifier != nil {
				notifier.record(a, key, state)
			}
		})
		if _, err := bot.Verify(ctx); err != nil {
			if notifier != nil && ctx.Err() == nil {
				notifier.record(a, key, "offline")
			}
			a.setChannelStatus(key, "token rejected: "+err.Error())
			a.dropChannelRuntime(key)
			return
		}
		status := "connected"
		if bot.Paired() {
			status = "paired"
		} else if strings.TrimSpace(bot.PairingCode()) != "" {
			status = "waiting for pairing"
		}
		a.setChannelStatus(key, status)
		if err := bot.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			if notifier != nil {
				notifier.record(a, key, "offline")
			}
			a.setChannelStatus(key, "stopped: "+err.Error())
		}
		// The loop exited on its own (token rejected, conflict, network
		// down): drop the runtime so a retry can start it again instead of
		// reporting a live account that no longer polls.
		a.dropChannelRuntime(key)
	}()
	return nil
}

// telegramBridge is the app side of one Telegram account: it owns the per-chat
// session and the approval route, and forwards the turn to the shared runner.
type telegramBridge struct {
	app     *App
	name    string
	account config.TelegramAccount
	bot     *telegram.Bot
}

// RunPrompt runs one turn for one chat. The session is the chat's own, never
// the operator's terminal conversation.
func (b *telegramBridge) RunPrompt(ctx context.Context, request channel.Request, prompt string, progress func(string)) (string, error) {
	return b.runPrompt(ctx, request, prompt, nil, false, progress, nil)
}

// RunPromptStream runs one turn for one chat and pushes structured stream events
// (thinking, text deltas, tool starts/ends) for live Telegram streaming.
func (b *telegramBridge) RunPromptStream(ctx context.Context, request channel.Request, prompt string, onEvent func(telegram.StreamEvent)) (string, error) {
	return b.runPrompt(ctx, request, prompt, nil, false, nil, onEvent)
}

func (b *telegramBridge) runPrompt(ctx context.Context, request channel.Request, prompt string, images []provider.Image, voice bool, progress func(string), onEvent func(telegram.StreamEvent)) (string, error) {
	session, err := b.session(request)
	if err != nil {
		return "", err
	}
	recordChannelSessionPeer(session, config.ChannelTelegram, b.name, request)
	guest, maxSteps, budget := b.limits(request)
	answer, err := b.app.runChannelTurn(ctx, b.account.AgentName(b.name), session, b.interactorFor(request), b.promptFor(request, prompt), images, guest, maxSteps, budget, request, "Telegram", b.name, voice, progress, onEvent)
	if errors.Is(err, ErrBusy) {
		return "", channel.ErrBusy
	}
	if err != nil {
		return "", err
	}
	return b.app.RedactForChannel(answer), nil
}

// promptFor wraps a guest's message as data. The operator's own messages are
// instructions and stay as typed.
func (b *telegramBridge) promptFor(request channel.Request, prompt string) string {
	if request.Admin {
		return prompt
	}
	return channel.WrapUntrusted(prompt)
}

// RunPromptWithImage is RunPrompt with an image attached for a vision model.
func (b *telegramBridge) RunPromptWithImage(ctx context.Context, request channel.Request, prompt, mediaType, data string, progress func(string)) (string, error) {
	return b.runPrompt(ctx, request, prompt, []provider.Image{{MediaType: mediaType, Data: data}}, false, progress, nil)
}

// RunPromptWithImageStream is RunPromptWithImage with live stream events.
func (b *telegramBridge) RunPromptWithImageStream(ctx context.Context, request channel.Request, prompt, mediaType, data string, onEvent func(telegram.StreamEvent)) (string, error) {
	return b.runPrompt(ctx, request, prompt, []provider.Image{{MediaType: mediaType, Data: data}}, false, nil, onEvent)
}

// Steer forwards a steering message into an active turn in this chat.
func (b *telegramBridge) Steer(request channel.Request, prompt string) bool {
	id := channelSessionKey(config.ChannelTelegram, b.name, b.account.ChannelAccount, request)
	// A guest's steer is data like any guest prompt, never a raw instruction.
	return b.app.SteerSession(id, b.promptFor(request, prompt))
}

// IsRunning reports whether a turn is active for this chat.
func (b *telegramBridge) IsRunning(request channel.Request) bool {
	id := channelSessionKey(config.ChannelTelegram, b.name, b.account.ChannelAccount, request)
	return b.app.IsSessionSteerable(id)
}

// StopChat cancels the turn in flight for this chat.
func (b *telegramBridge) StopChat(request channel.Request) bool {
	id := channelSessionKey(config.ChannelTelegram, b.name, b.account.ChannelAccount, request)
	return b.app.StopSession(id)
}

// TranscribeAudio forwards voice/audio bytes to the app's configured STT engine.
func (b *telegramBridge) TranscribeAudio(ctx context.Context, data []byte, filename string) (string, error) {
	return b.app.TranscribeAudio(ctx, data, filename)
}

// RunVoicePrompt runs a voice-originated turn for one chat, falling back to the
// configured voice model when the primary model fails.
func (b *telegramBridge) RunVoicePrompt(ctx context.Context, request channel.Request, prompt string, progress func(string)) (string, error) {
	return b.runPrompt(ctx, request, prompt, nil, true, progress, nil)
}

// RunVoicePromptStream runs a voice-originated turn with live stream events.
func (b *telegramBridge) RunVoicePromptStream(ctx context.Context, request channel.Request, prompt string, onEvent func(telegram.StreamEvent)) (string, error) {
	return b.runPrompt(ctx, request, prompt, nil, true, nil, onEvent)
}

// ActiveProviders lists the providers configured and ready to use right now.
func (b *telegramBridge) ActiveProviders() []provider.Provider {
	return b.app.ActiveProviders()
}

// ModelsForProvider lists catalogue and custom models for a provider.
func (b *telegramBridge) ModelsForProvider(providerID string) []provider.Model {
	return b.app.ModelsForProvider(providerID)
}

// CostInfo renders the token and dollar spend for the chat's session.
func (b *telegramBridge) CostInfo(request channel.Request, lang string) string {
	session, err := b.session(request)
	if err != nil {
		return b.app.sessionCostInfo(nil, lang)
	}
	return b.app.sessionCostInfo(session, lang)
}

// PlanInfo renders the active plan/todos for the chat's session.
func (b *telegramBridge) PlanInfo(request channel.Request, lang string) string {
	session, err := b.session(request)
	if err != nil {
		return b.app.sessionPlanInfo(nil, lang)
	}
	return b.app.sessionPlanInfo(session, lang)
}

// CompactSession condenses earlier turns of the chat's session into a brief.
func (b *telegramBridge) CompactSession(ctx context.Context, request channel.Request, lang string) string {
	session, err := b.session(request)
	if err != nil {
		return b.app.compactChannelSession(ctx, nil, lang)
	}
	return b.app.compactChannelSession(ctx, session, lang)
}

// limits bounds a guest turn: an operator's run uses the configured ceilings,
// a guest run the account's own, which are tighter by default.
func (b *telegramBridge) limits(request channel.Request) (bool, int, float64) {
	if request.Admin {
		return false, 0, 0
	}
	limits := b.account.EffectiveGuestLimits()
	return true, limits.MaxSteps, limits.CostBudgetUSD
}

// NewSession resets one chat's conversation: the file is rewritten empty, so
// the next turn loads a fresh session with the same id.
func (b *telegramBridge) NewSession(request channel.Request) {
	session, err := b.freshSession(request)
	if err != nil {
		return
	}
	session.SetTodos(nil)
	_ = session.Save()
}

func (b *telegramBridge) Stop() { b.app.Stop() }

func (b *telegramBridge) Model() string { return b.app.ModelLabel() }

func (b *telegramBridge) SetModel(query string) (string, error) { return b.app.SetModel(query) }

func (b *telegramBridge) RemoveCustomModel(modelID string) (bool, error) {
	return b.app.RemoveCustomModel(modelID)
}

func (b *telegramBridge) RemoveSecret(providerID string) error {
	return b.app.RemoveSecret(providerID)
}

func (b *telegramBridge) Models() string { return b.app.AvailableModelsText("en") }

func (b *telegramBridge) ModelsFor(lang string) string { return b.app.AvailableModelsText(lang) }

func (b *telegramBridge) GitDiff(ctx context.Context) (string, error) {
	diff, err := b.app.GitDiff(ctx)
	if err != nil {
		return "", err
	}
	return b.app.RedactForChannel(diff), nil
}

func (b *telegramBridge) Status() string { return b.app.Status() }

func (b *telegramBridge) Workspace() string {
	return b.app.AgentWorkspace(b.account.AgentName(b.name))
}

func (b *telegramBridge) interactorFor(request channel.Request) Interactor {
	if b.bot == nil || !request.Admin {
		return nil
	}
	var chatID int64
	if id, err := strconv.ParseInt(request.ChatID, 10, 64); err == nil {
		chatID = id
	}
	return &telegramInteractor{bot: b.bot, chat: chatID}
}

// session loads the chat's session, or starts one with the chat's stable id.
func (b *telegramBridge) session(request channel.Request) (*agent.Session, error) {
	agentName := b.account.AgentName(b.name)
	dir, err := agenthome.SessionsDirFor(agentName)
	if err != nil {
		return nil, err
	}
	id := channelSessionKey(config.ChannelTelegram, b.name, b.account.ChannelAccount, request)
	if loaded, err := agent.LoadSessionIn(dir, id); err == nil {
		loaded.SetAgent(agentName)
		loaded.SetGuest(!request.Admin)
		return loaded, nil
	}
	session, err := agent.NewSessionWithID(agentName, id, b.app.AgentWorkspace(agentName), b.app.CurrentModel().ID)
	if err != nil {
		return nil, err
	}
	session.SetGuest(!request.Admin)
	session.SetStoreDir(dir)
	return session, nil
}

func (b *telegramBridge) freshSession(request channel.Request) (*agent.Session, error) {
	agentName := b.account.AgentName(b.name)
	dir, err := agenthome.SessionsDirFor(agentName)
	if err != nil {
		return nil, err
	}
	id := channelSessionKey(config.ChannelTelegram, b.name, b.account.ChannelAccount, request)
	session, err := agent.NewSessionWithID(agentName, id, b.app.AgentWorkspace(agentName), b.app.CurrentModel().ID)
	if err != nil {
		return nil, err
	}
	session.SetGuest(!request.Admin)
	session.SetStoreDir(dir)
	return session, nil
}

// channelSessionID is the stable session id of one chat: the transport, the
// account and the chat, folded onto the characters a session file name accepts.
func channelSessionID(kind, account, chatID string) string {
	return "chan-" + sanitizeSessionPart(kind) + "-" + sanitizeSessionPart(account) + "-" + sanitizeSessionPart(chatID)
}

// channelSessionKey resolves the session id for one chat. An account that
// names a sharedSession joins its operator's 1:1 chats into that one named
// conversation across channels and accounts (the file still lives under the
// serving agent, so two agents never share). Guests and group chats always
// keep their own per-chat history, so one stranger never reads another's and
// a group's words never enter the operator's private context.
func channelSessionKey(kind, account string, policy config.ChannelAccount, request channel.Request) string {
	if name := strings.TrimSpace(policy.SharedSession); name != "" && request.Admin && !request.IsGroup {
		return "chan-shared-" + sanitizeSessionPart(name)
	}
	return channelSessionIDFor(kind, account, request)
}

func sanitizeSessionPart(value string) string {
	var builder strings.Builder
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			builder.WriteRune(r)
		default:
			builder.WriteByte('-')
		}
	}
	out := builder.String()
	if len(out) > 64 {
		out = out[:64]
	}
	if strings.Trim(out, "-") == "" {
		out = "chat"
	}
	return out
}

// sessionCostInfo formats token and dollar spend for one channel session.
func (a *App) sessionCostInfo(session *agent.Session, lang string) string {
	if session == nil {
		if lang == "id" {
			return "Belum ada sesi aktif."
		}
		return "No active session."
	}
	usage := session.Usage()
	cost := session.Cost()
	turns := session.Turns()
	model := a.CurrentModel()
	modelName := a.ModelLabel()
	if modelName == "" {
		modelName = model.ID
	}
	if lang == "id" {
		lines := []string{
			fmt.Sprintf("Sesi: %s (%d giliran)", session.ID(), turns),
			fmt.Sprintf("Model aktif: %s", orNone(modelName)),
			fmt.Sprintf("Token masuk: %d", usage.PromptTokens),
			fmt.Sprintf("Token keluar: %d", usage.CompletionTokens),
			fmt.Sprintf("Total token: %d", usage.TotalTokens),
		}
		if cost > 0 {
			lines = append(lines, fmt.Sprintf("Estimasi biaya: $%.4f USD", cost))
		} else {
			lines = append(lines, "Estimasi biaya: $0.0000 USD (atau paket langganan)")
		}
		return strings.Join(lines, "\n")
	}
	lines := []string{
		fmt.Sprintf("Session: %s (%d turn(s))", session.ID(), turns),
		fmt.Sprintf("Active model: %s", orNone(modelName)),
		fmt.Sprintf("Prompt tokens: %d", usage.PromptTokens),
		fmt.Sprintf("Completion tokens: %d", usage.CompletionTokens),
		fmt.Sprintf("Total tokens: %d", usage.TotalTokens),
	}
	if cost > 0 {
		lines = append(lines, fmt.Sprintf("Estimated cost: $%.4f USD", cost))
	} else {
		lines = append(lines, "Estimated cost: $0.0000 USD (or subscription plan)")
	}
	return strings.Join(lines, "\n")
}

// sessionPlanInfo formats the active plan/todos for one channel session.
func (a *App) sessionPlanInfo(session *agent.Session, lang string) string {
	var todos []agent.Todo
	// Only the chat's own plan: falling back to the terminal's store showed the
	// operator's terminal plan in a chat that had none.
	if session != nil {
		todos = session.Todos()
	}
	if len(todos) == 0 {
		if lang == "id" {
			return "Belum ada rencana (plan) aktif pada sesi ini."
		}
		return "No active plan in this session."
	}
	done := 0
	lines := make([]string, 0, len(todos)+1)
	for index, item := range todos {
		mark := "[ ]"
		switch item.Status {
		case "completed":
			mark = "[x]"
			done++
		case "in_progress":
			mark = "[>]"
		}
		lines = append(lines, fmt.Sprintf("%d. %s %s", index+1, mark, item.Title))
	}
	header := fmt.Sprintf("Plan (%d/%d complete):", done, len(todos))
	if lang == "id" {
		header = fmt.Sprintf("Rencana (%d/%d selesai):", done, len(todos))
	}
	return header + "\n" + strings.Join(lines, "\n")
}

// compactChannelSession manually condenses a channel session's history.
func (a *App) compactChannelSession(ctx context.Context, session *agent.Session, lang string) string {
	ok, err := a.ForceCompactSession(ctx, session)
	if err != nil {
		if lang == "id" {
			return "Gagal meringkas riwayat percakapan: " + err.Error()
		}
		return "Could not compact session history: " + err.Error()
	}
	if !ok {
		if lang == "id" {
			return "Riwayat percakapan belum perlu diringkas."
		}
		return "Session history did not need compaction."
	}
	if lang == "id" {
		return "Riwayat percakapan berhasil diringkas untuk menghemat ruang konteks."
	}
	return "Condensed earlier turns into a brief to free up context space."
}

// maxChannelAttachmentBytes caps outgoing channel attachments at 50 MB.
const maxChannelAttachmentBytes = 50 * 1024 * 1024

// SendChannel delivers a message and/or file attachment from the active workspace
// to Telegram or WhatsApp.
func (a *App) SendChannel(ctx context.Context, req agent.ChannelSendRequest) (string, error) {
	return a.sendChannelFrom(ctx, a.Workspace(), req)
}

func (a *App) sendChannelFrom(ctx context.Context, workspace string, req agent.ChannelSendRequest) (string, error) {
	kind := normalizeChannelKind(req.Channel)
	if kind == "" {
		return "", fmt.Errorf("unknown channel %q; use \"telegram\" or \"whatsapp\"", req.Channel)
	}
	message := a.RedactForChannel(strings.TrimSpace(req.Message))
	filePath := strings.TrimSpace(req.FilePath)
	if filePath == "" && message == "" {
		return "", errors.New("provide at least one of file_path or message")
	}

	var fileData []byte
	var filename string
	if filePath != "" {
		resolvedPath := filePath
		if !filepath.IsAbs(resolvedPath) {
			base := strings.TrimSpace(workspace)
			if base == "" {
				base = a.Workspace()
			}
			resolvedPath = filepath.Join(base, resolvedPath)
		}
		info, err := os.Stat(resolvedPath)
		if err != nil {
			return "", fmt.Errorf("attachment file %q: %w", req.FilePath, err)
		}
		if info.IsDir() {
			return "", fmt.Errorf("attachment path %q is a directory, not a file", req.FilePath)
		}
		if info.Size() > maxChannelAttachmentBytes {
			return "", fmt.Errorf("attachment %q is %d bytes (limit %d bytes)", req.FilePath, info.Size(), maxChannelAttachmentBytes)
		}
		data, err := os.ReadFile(resolvedPath)
		if err != nil {
			return "", fmt.Errorf("read attachment %q: %w", req.FilePath, err)
		}
		fileData = data
		filename = filepath.Base(resolvedPath)
	}

	switch kind {
	case config.ChannelTelegram:
		return a.sendTelegramChannel(ctx, req.Account, req.Recipient, filename, fileData, message)
	case config.ChannelWhatsApp:
		return a.sendWhatsAppChannel(ctx, req.Account, req.Recipient, filename, fileData, message)
	default:
		return "", fmt.Errorf("unsupported channel %q", kind)
	}
}

func normalizeChannelKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "telegram", "tg":
		return config.ChannelTelegram
	case "whatsapp", "wa":
		return config.ChannelWhatsApp
	default:
		return ""
	}
}

func (a *App) sendTelegramChannel(ctx context.Context, rawAccount, rawRecipient, filename string, fileData []byte, message string) (string, error) {
	cfg := a.Config()
	account := strings.TrimSpace(rawAccount)
	if account == "" {
		account = config.FinalAgentName
	}
	entry, ok := cfg.TelegramAccount(account)
	if !ok {
		for name, acc := range cfg.Channels.Telegram.Accounts {
			account = name
			entry = acc
			ok = true
			if acc.Enabled {
				break
			}
		}
	}

	key := channel.AccountID{Channel: config.ChannelTelegram, Account: account}
	a.mu.Lock()
	runtime := a.channels[key]
	a.mu.Unlock()

	var chatID int64
	if strings.TrimSpace(rawRecipient) != "" {
		parsed, err := strconv.ParseInt(strings.TrimSpace(rawRecipient), 10, 64)
		if err != nil {
			return "", fmt.Errorf("telegram recipient %q must be a numeric chat ID", rawRecipient)
		}
		chatID = parsed
	} else {
		if ok && entry.ChatID != 0 {
			chatID = entry.ChatID
		} else if account == config.FinalAgentName && cfg.Telegram.ChatID != 0 {
			chatID = cfg.Telegram.ChatID
		} else if ok && entry.OwnerUserID != 0 {
			chatID = entry.OwnerUserID
		} else if account == config.FinalAgentName && cfg.Telegram.OwnerUserID != 0 {
			chatID = cfg.Telegram.OwnerUserID
		} else if runtime != nil && runtime.bot != nil {
			chatID, _ = runtime.bot.Pairing()
		}
		if chatID == 0 && ok {
			for _, admin := range entry.Admins {
				if parsed, err := strconv.ParseInt(strings.TrimSpace(admin), 10, 64); err == nil && parsed != 0 {
					chatID = parsed
					break
				}
			}
		}
	}
	if chatID == 0 {
		return "", fmt.Errorf("no Telegram chat ID is configured for telegram/%s; pass recipient or pair the Telegram bot first", account)
	}

	chatIDStr := strconv.FormatInt(chatID, 10)
	if len(fileData) > 0 {
		if runtime != nil && runtime.sendFile != nil {
			if err := runtime.sendFile(ctx, chatIDStr, filename, fileData, message); err != nil {
				return "", err
			}
			return fmt.Sprintf("Sent attachment %q (%d bytes) to telegram/%s (chat %d).", filename, len(fileData), account, chatID), nil
		}
		token := a.telegramTokenFor(account)
		if token == "" {
			return "", fmt.Errorf("no token stored for telegram/%s", account)
		}
		client := telegram.NewClient(token)
		if _, err := client.SendFile(ctx, chatID, filename, fileData, message); err != nil {
			return "", err
		}
		return fmt.Sprintf("Sent attachment %q (%d bytes) to telegram/%s (chat %d).", filename, len(fileData), account, chatID), nil
	}

	if runtime != nil && runtime.send != nil {
		if err := runtime.send(ctx, chatIDStr, message); err != nil {
			return "", err
		}
		return fmt.Sprintf("Sent message to telegram/%s (chat %d).", account, chatID), nil
	}
	token := a.telegramTokenFor(account)
	if token == "" {
		return "", fmt.Errorf("no token stored for telegram/%s", account)
	}
	client := telegram.NewClient(token)
	limit := entry.EffectiveTextChunkLimit()
	for _, chunk := range channel.Chunk(message, limit) {
		if _, err := client.SendMarkdown(ctx, chatID, chunk, nil); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("Sent message to telegram/%s (chat %d).", account, chatID), nil
}

func (a *App) telegramTokenFor(account string) string {
	if a.store == nil {
		return ""
	}
	if tok := strings.TrimSpace(a.store.Get(secrets.TelegramAccountTokenKey(account))); tok != "" {
		return tok
	}
	return strings.TrimSpace(a.store.Get(secrets.TelegramTokenKey()))
}

func (a *App) sendWhatsAppChannel(ctx context.Context, rawAccount, rawRecipient, filename string, fileData []byte, message string) (string, error) {
	cfg := a.Config()
	account := strings.TrimSpace(rawAccount)
	if account == "" {
		account = config.FinalAgentName
	}
	entry, ok := cfg.WhatsAppAccount(account)
	if !ok {
		for name, acc := range cfg.Channels.WhatsApp.Accounts {
			account = name
			entry = acc
			ok = true
			if acc.Enabled {
				break
			}
		}
	}

	recipient := whatsapp.NormalizeJID(rawRecipient)
	if recipient == "" && ok {
		recipient = defaultWhatsAppRecipient(entry)
	}

	key := channel.AccountID{Channel: config.ChannelWhatsApp, Account: account}
	a.mu.Lock()
	runtime := a.channels[key]
	a.mu.Unlock()

	if recipient == "" && runtime != nil && runtime.waBot != nil {
		if self := strings.TrimSpace(runtime.waBot.SelfID()); self != "" {
			recipient = whatsapp.NormalizeJID(whatsapp.PhoneFromJID(self))
		}
	}
	if recipient == "" {
		return "", fmt.Errorf("no WhatsApp recipient configured for whatsapp/%s; pass recipient phone number (for example \"628123456789\") or configure an admin on the account", account)
	}

	// 1. If the WhatsApp bot is running and connected in this process, send directly.
	if runtime != nil && (runtime.waBot == nil || runtime.waBot.Connected()) {
		if len(fileData) > 0 && runtime.sendFile != nil {
			if err := runtime.sendFile(ctx, recipient, filename, fileData, message); err != nil {
				return "", err
			}
			return fmt.Sprintf("Sent attachment %q (%d bytes) to whatsapp/%s (%s).", filename, len(fileData), account, recipient), nil
		}
		if len(fileData) == 0 && runtime.send != nil {
			if err := runtime.send(ctx, recipient, message); err != nil {
				return "", err
			}
			return fmt.Sprintf("Sent message to whatsapp/%s (%s).", account, recipient), nil
		}
	}

	// 2. If another process (such as `termixgo serve`) owns the live WhatsApp
	// connection, hand the delivery to it through the local outbox directory.
	if handled, err := a.deliverViaOutbox(ctx, config.ChannelWhatsApp, account, recipient, filename, fileData, message); handled {
		if err != nil {
			return "", err
		}
		if len(fileData) > 0 {
			return fmt.Sprintf("Sent attachment %q (%d bytes) to whatsapp/%s (%s).", filename, len(fileData), account, recipient), nil
		}
		return fmt.Sprintf("Sent message to whatsapp/%s (%s).", account, recipient), nil
	}

	// 3. Otherwise, start the WhatsApp account in this process and wait briefly
	// for the connection to come up.
	if runtime == nil {
		if err := a.StartChannel(config.ChannelWhatsApp, account); err != nil {
			return "", err
		}
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		runtime = a.channels[key]
		a.mu.Unlock()
		if runtime != nil && (runtime.waBot == nil || runtime.waBot.Connected()) {
			break
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	if runtime == nil {
		return "", fmt.Errorf("whatsapp/%s is not running", account)
	}
	if len(fileData) > 0 {
		if runtime.sendFile == nil {
			return "", fmt.Errorf("whatsapp/%s does not support file attachments", account)
		}
		if err := runtime.sendFile(ctx, recipient, filename, fileData, message); err != nil {
			return "", err
		}
		return fmt.Sprintf("Sent attachment %q (%d bytes) to whatsapp/%s (%s).", filename, len(fileData), account, recipient), nil
	}
	if runtime.send == nil {
		return "", fmt.Errorf("whatsapp/%s is not ready to send", account)
	}
	if err := runtime.send(ctx, recipient, message); err != nil {
		return "", err
	}
	return fmt.Sprintf("Sent message to whatsapp/%s (%s).", account, recipient), nil
}

func defaultWhatsAppRecipient(entry config.ChannelAccount) string {
	candidates := append([]string(nil), entry.Admins...)
	candidates = append(candidates, entry.AllowFrom...)
	// Prefer a standard phone number (such as 628...) or @s.whatsapp.net JID
	// over an opaque 15-digit LID when selecting the default recipient.
	for _, raw := range candidates {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasSuffix(trimmed, "@lid") {
			continue
		}
		if strings.HasSuffix(trimmed, "@s.whatsapp.net") {
			return trimmed
		}
		if len(trimmed) <= 14 {
			return whatsapp.NormalizeJID(trimmed)
		}
	}
	if len(candidates) > 0 {
		return whatsapp.NormalizeJID(candidates[0])
	}
	return ""
}

type channelOutboxRequest struct {
	ID        string `json:"id"`
	Channel   string `json:"channel"`
	Account   string `json:"account"`
	Recipient string `json:"recipient"`
	Filename  string `json:"filename,omitempty"`
	Data      []byte `json:"data,omitempty"`
	Message   string `json:"message,omitempty"`
}

type channelOutboxResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

func outboxDir() (string, error) {
	dir, err := config.HomePath("channel-outbox")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

func (a *App) ensureOutboxWatcher() {
	a.mu.Lock()
	if a.outboxCancel != nil {
		a.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.outboxCancel = cancel
	a.mu.Unlock()

	go func() {
		ticker := time.NewTicker(350 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.processOutboxFiles(ctx)
			}
		}
	}()
}

func (a *App) processOutboxFiles(ctx context.Context) {
	dir, err := outboxDir()
	if err != nil {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, "res-") && strings.HasSuffix(name, ".json") {
			if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > 24*time.Hour {
				_ = os.Remove(filepath.Join(dir, name))
			}
			continue
		}
		if !strings.HasPrefix(name, "req-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		reqPath := filepath.Join(dir, name)
		raw, err := os.ReadFile(reqPath)
		if err != nil {
			continue
		}
		var req channelOutboxRequest
		if err := json.Unmarshal(raw, &req); err != nil || req.ID == "" || name != "req-"+req.ID+".json" {
			_ = os.Remove(reqPath)
			continue
		}
		key := channel.AccountID{Channel: req.Channel, Account: req.Account}
		a.mu.Lock()
		runtime := a.channels[key]
		a.mu.Unlock()
		if runtime == nil || (runtime.waBot != nil && !runtime.waBot.Connected()) {
			continue
		}
		// Only the process that removes the pending request owns the send.
		if err := os.Remove(reqPath); err != nil {
			continue
		}
		var sendErr error
		if len(req.Data) > 0 {
			if runtime.sendFile != nil {
				sendErr = runtime.sendFile(ctx, req.Recipient, req.Filename, req.Data, req.Message)
			} else {
				sendErr = fmt.Errorf("%s/%s does not support file delivery", req.Channel, req.Account)
			}
		} else if runtime.send != nil {
			sendErr = runtime.send(ctx, req.Recipient, req.Message)
		} else {
			sendErr = fmt.Errorf("%s/%s is not ready", req.Channel, req.Account)
		}
		res := channelOutboxResponse{OK: sendErr == nil}
		if sendErr != nil {
			res.Error = sendErr.Error()
		}
		if encoded, err := json.Marshal(res); err == nil {
			resPath := filepath.Join(dir, "res-"+req.ID+".json")
			_ = os.WriteFile(resPath, encoded, 0o600)
		}
	}
}

func (a *App) deliverViaOutbox(ctx context.Context, ch, account, recipient, filename string, fileData []byte, message string) (bool, error) {
	dir, err := outboxDir()
	if err != nil {
		return false, nil
	}
	id := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	req := channelOutboxRequest{
		ID:        id,
		Channel:   ch,
		Account:   account,
		Recipient: recipient,
		Filename:  filename,
		Data:      fileData,
		Message:   message,
	}
	encoded, err := json.Marshal(req)
	if err != nil {
		return false, nil
	}
	reqPath := filepath.Join(dir, "req-"+id+".json")
	resPath := filepath.Join(dir, "res-"+id+".json")
	// Publish only complete JSON, including when an attachment is large.
	tempPath := reqPath + ".tmp"
	defer os.Remove(tempPath)
	if err := os.WriteFile(tempPath, encoded, 0o600); err != nil {
		return false, nil
	}
	if err := os.Rename(tempPath, reqPath); err != nil {
		return false, nil
	}
	defer func() {
		_ = os.Remove(reqPath)
		_ = os.Remove(resPath)
	}()

	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	poll := time.NewTicker(150 * time.Millisecond)
	defer poll.Stop()
	claimed := false
	for {
		if raw, err := os.ReadFile(resPath); err == nil {
			var res channelOutboxResponse
			if err := json.Unmarshal(raw, &res); err == nil {
				if !res.OK {
					return true, errors.New(res.Error)
				}
				return true, nil
			}
		}
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case <-timeout.C:
			if claimed {
				return true, errors.New("channel delivery was claimed but its outcome is unknown")
			}
			if err := os.Remove(reqPath); err == nil {
				return false, nil
			} else if !errors.Is(err, os.ErrNotExist) {
				return true, fmt.Errorf("withdraw channel delivery: %w", err)
			}
			claimed = true
			timeout.Reset(time.Minute)
		case <-poll.C:
		}
	}
}

// Group guests each own their history and turn controls. Private chats and
// operator sessions retain their existing IDs.
func channelSessionIDFor(kind, account string, request channel.Request) string {
	id := channelSessionID(kind, account, request.ChatID)
	if !request.Admin {
		if request.IsGroup {
			digest := sha256.Sum256([]byte(request.SenderID))
			return fmt.Sprintf("%s-%x-guest", id, digest[:16])
		}
		return id + "-guest"
	}
	return id
}

func recordChannelSessionPeer(session *agent.Session, kind, account string, request channel.Request) {
	if session == nil {
		return
	}
	if strings.TrimSpace(request.Channel) != "" {
		kind = request.Channel
	}
	if strings.TrimSpace(request.Account) != "" {
		account = request.Account
	}
	session.RecordChannelPeer(agent.ChannelMeta{
		Channel:    kind,
		Account:    account,
		ChatID:     request.ChatID,
		ChatName:   request.ChatName,
		IsGroup:    request.IsGroup,
		SenderID:   request.SenderID,
		SenderAlt:  request.SenderAlt,
		Phone:      agent.PhoneFromChannelRequest(kind, request.SenderID, request.SenderAlt, request.ChatID),
		SenderName: request.SenderName,
		Admin:      request.Admin,
	})
}

// channelPolicySource reloads a channel account's policy from config.json when
// the file changes, so pairing approvals and allowlist/admin updates made by a
// separate CLI process take effect without restarting the running bot.
func channelPolicySource(kind, account string) func() (config.ChannelAccount, bool) {
	var mu sync.Mutex
	var previous os.FileInfo
	var cached config.ChannelAccount
	var cachedOK bool
	return func() (config.ChannelAccount, bool) {
		mu.Lock()
		defer mu.Unlock()
		path, err := config.Path()
		if err != nil {
			return config.ChannelAccount{}, false
		}
		info, err := os.Stat(path)
		if err != nil {
			return config.ChannelAccount{}, false
		}
		if previous != nil && previous.ModTime() == info.ModTime() && previous.Size() == info.Size() && os.SameFile(previous, info) {
			return cached, cachedOK
		}
		cfg, err := config.Load()
		if err != nil {
			return config.ChannelAccount{}, false
		}
		switch kind {
		case config.ChannelTelegram:
			entry, ok := cfg.TelegramAccount(account)
			cached, cachedOK = entry.ChannelAccount, ok
		case config.ChannelWhatsApp:
			entry, ok := cfg.WhatsAppAccount(account)
			cached, cachedOK = entry, ok
		default:
			cached, cachedOK = config.ChannelAccount{}, false
		}
		previous = info
		return cached, cachedOK
	}
}

func (a *App) agentSessionsDirs(agentName string, allAgents bool) []agent.AgentSessionsDir {
	cfg := a.Config()
	var dirs []agent.AgentSessionsDir
	add := func(name string) {
		clean := strings.TrimSpace(name)
		if clean == "" {
			clean = config.FinalAgentName
		}
		if dir, err := agenthome.SessionsDirFor(clean); err == nil && dir != "" {
			dirs = append(dirs, agent.AgentSessionsDir{Agent: clean, Dir: dir})
		}
	}
	if allAgents {
		add(config.FinalAgentName)
		names := make([]string, 0, len(cfg.Agents))
		for name := range cfg.Agents {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			add(name)
		}
		for _, acc := range cfg.Channels.Telegram.Accounts {
			add(acc.Agent)
		}
		for _, acc := range cfg.Channels.WhatsApp.Accounts {
			add(acc.Agent)
		}
		return dirs
	}
	add(agentName)
	return dirs
}

func (a *App) channelAltResolver(ctx context.Context) func(channelName, account, rawID string) string {
	return func(channelName, account, rawID string) string {
		if !strings.EqualFold(channelName, config.ChannelWhatsApp) {
			return ""
		}
		key := channel.AccountID{Channel: config.ChannelWhatsApp, Account: strings.TrimSpace(account)}
		if key.Account == "" {
			key.Account = config.FinalAgentName
		}
		a.mu.Lock()
		runtime := a.channels[key]
		a.mu.Unlock()
		if runtime != nil && runtime.waBot != nil {
			return runtime.waBot.ResolveAltJID(ctx, rawID)
		}
		return ""
	}
}

func (a *App) listChannelChatsFor(ctx context.Context, agentName string, req agent.ChannelChatListRequest) (string, error) {
	dirs := a.agentSessionsDirs(agentName, req.AllAgents)
	pairingPath, _ := channel.DefaultPairingPath()
	return agent.ListChannelChatsInDirs(dirs, pairingPath, req, a.channelAltResolver(ctx))
}

func (a *App) readChannelHistoryFor(ctx context.Context, agentName string, req agent.ChannelHistoryRequest) (string, error) {
	dirs := a.agentSessionsDirs(agentName, req.AllAgents)
	return agent.ReadChannelHistoryInDirs(dirs, req, a.channelAltResolver(ctx))
}
