package telegram

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/99apps-id/termixgo/internal/channel"
	"github.com/99apps-id/termixgo/internal/config"
	"github.com/99apps-id/termixgo/internal/provider"
)

// scriptedAgent is a fully controlled bridge target, which is what the command
// routing needs: every branch has to be reachable on demand.
type scriptedAgent struct {
	mu              sync.Mutex
	status          string
	model           string
	answer          string
	runErr          error
	setErr          error
	prompts         []string
	newCalls        int
	stopCalls       int
	lastMediaType   string
	lastImageData   string
	progressLines   []string
	diffOutput      string
	diffErr         error
	transcribeText  string
	transcribeErr   error
	workspace       string
	activeProviders []provider.Provider
}

func (a *scriptedAgent) ActiveProviders() []provider.Provider {
	return a.activeProviders
}

func (a *scriptedAgent) TranscribeAudio(ctx context.Context, data []byte, filename string) (string, error) {
	return a.transcribeText, a.transcribeErr
}

func (a *scriptedAgent) RunVoicePrompt(ctx context.Context, request channel.Request, prompt string, progress func(string)) (string, error) {
	return a.RunPrompt(ctx, request, prompt, progress)
}

func (a *scriptedAgent) Workspace() string {
	return a.workspace
}

func (a *scriptedAgent) GitDiff(ctx context.Context) (string, error) {
	return a.diffOutput, a.diffErr
}

func (a *scriptedAgent) RunPrompt(ctx context.Context, request channel.Request, prompt string, progress func(string)) (string, error) {
	a.mu.Lock()
	a.prompts = append(a.prompts, prompt)
	a.mu.Unlock()
	if progress != nil {
		if len(a.progressLines) > 0 {
			for _, line := range a.progressLines {
				progress(line)
			}
		} else {
			// Twice, so a test can prove the edit throttle works.
			progress("Reading main.go")
			progress("Running tests")
		}
	}
	return a.answer, a.runErr
}

func (a *scriptedAgent) RunPromptWithImage(ctx context.Context, request channel.Request, prompt, mediaType, data string, progress func(string)) (string, error) {
	a.mu.Lock()
	a.prompts = append(a.prompts, prompt)
	a.lastMediaType = mediaType
	a.lastImageData = data
	a.mu.Unlock()
	if progress != nil {
		progress("Reading the image")
	}
	return a.answer, a.runErr
}

func (a *scriptedAgent) imageCall() (string, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastMediaType, a.lastImageData
}

func (a *scriptedAgent) Stop() {
	a.mu.Lock()
	a.stopCalls++
	a.mu.Unlock()
}

func (a *scriptedAgent) NewSession(request channel.Request) {
	a.mu.Lock()
	a.newCalls++
	a.mu.Unlock()
}

func (a *scriptedAgent) Model() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.model
}

func (a *scriptedAgent) SetModel(query string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.setErr != nil {
		return "", a.setErr
	}
	a.model = query
	return query, nil
}

func (a *scriptedAgent) Status() string { return a.status }

func (a *scriptedAgent) Models() string { return "available models" }

func (a *scriptedAgent) firstPrompt() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.prompts) == 0 {
		return ""
	}
	return a.prompts[0]
}

func (a *scriptedAgent) promptCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.prompts)
}

func (a *scriptedAgent) newSessionCalls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.newCalls
}

func (a *scriptedAgent) stopCallsCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stopCalls
}

// pairedBot builds a bot already attached to one chat, with a fake API.
func pairedBot(t *testing.T, agent Agent) (*Bot, *recordingAPI) {
	t.Helper()
	api := newRecordingAPI(t)
	bot := New("123:abc", agent)
	bot.client = api.client()
	bot.Pair(7, 9)
	return bot, api
}

func TestGroupGuestStopOnlyAffectsOwnTurn(t *testing.T) {
	agent := &stopChatMockAgent{stopChatResult: true}
	bot, _ := pairedBot(t, agent)
	decision := make(chan string, 1)
	bot.approvals = map[string]*PendingApproval{"pending": {ChatID: -100, Decision: decision}}
	request := channel.Request{ChatID: "-100", SenderID: "42", IsGroup: true}
	msg := &Message{Chat: Chat{ID: -100, Type: "supergroup"}}
	bot.handleGuestMessage(t.Context(), request, msg, "/stop", true)
	if len(decision) != 0 || agent.stopChatCalls != 1 {
		t.Fatal("guest stop must target its own turn while the admin approval stays pending")
	}
}

func TestGroupChatSenderNeedsIndividualIdentity(t *testing.T) {
	agent := &scriptedAgent{}
	bot, _ := pairedBot(t, agent)
	bot.SetAccount("sales", config.ChannelAccount{Enabled: true, GroupPolicy: config.GroupPolicyAll}, nil)
	group := Chat{ID: -100, Type: "supergroup"}
	for _, msg := range []*Message{
		{Chat: group}, {Chat: group, From: &User{}}, {Chat: group, From: &User{ID: 42}, SenderChat: &group},
	} {
		msg.Text = "/new"
		bot.handleMessage(t.Context(), msg)
	}
	if agent.newCalls != 0 {
		t.Fatal("messages without an individual sender cannot reset a conversation")
	}
}

// message is one incoming owner message.
func message(text string) *Message {
	return &Message{
		Chat: Chat{ID: 7, Type: "private"},
		From: &User{ID: 9},
		Text: text,
	}
}

func lastText(t *testing.T, api *recordingAPI, method string) string {
	t.Helper()
	calls := api.calls(method)
	if len(calls) == 0 {
		t.Fatalf("no %s call was made", method)
	}
	text, _ := calls[len(calls)-1]["text"].(string)
	return text
}

// TestUnpairedBotOnlyAcceptsPair is the gate that stops a stranger who finds
// the bot from driving the agent.
func TestUnpairedBotOnlyAcceptsPair(t *testing.T) {
	api := newRecordingAPI(t)
	bot := New("123:abc", &scriptedAgent{})
	bot.client = api.client()
	bot.SetPairingCode("123456")

	bot.handleMessage(context.Background(), message("/help"))
	if !strings.Contains(lastText(t, api, "sendMessage"), "not paired yet") {
		t.Errorf("an unpaired bot must refuse other commands, got %q", lastText(t, api, "sendMessage"))
	}

	bot.handleMessage(context.Background(), message("/pair 000000"))
	if !strings.Contains(lastText(t, api, "sendMessage"), "Wrong pairing code") {
		t.Errorf("a wrong code must be refused, got %q", lastText(t, api, "sendMessage"))
	}
	if bot.Paired() {
		t.Errorf("a wrong code must not pair the chat")
	}

	bot.handleMessage(context.Background(), message("/pair 123456"))
	if chatID, owner := bot.Pairing(); chatID != 7 || owner != 9 {
		t.Fatalf("a correct code should pair the owner, got chat %d owner %d", chatID, owner)
	}
	if !strings.Contains(lastText(t, api, "sendMessage"), "Paired.") {
		t.Errorf("reply = %q, want a confirmation", lastText(t, api, "sendMessage"))
	}
}

func TestPairingWithoutACodeIsRefused(t *testing.T) {
	api := newRecordingAPI(t)
	bot := New("123:abc", &scriptedAgent{})
	bot.client = api.client()

	bot.handleMessage(context.Background(), message("/pair 123456"))
	if !strings.Contains(lastText(t, api, "sendMessage"), "No pairing code") {
		t.Errorf("reply = %q, want it to send the operator to /setup", lastText(t, api, "sendMessage"))
	}
	if bot.Paired() {
		t.Errorf("nothing should have paired")
	}
}

func TestPairingPersistsThroughTheCallback(t *testing.T) {
	api := newRecordingAPI(t)
	bot := New("123:abc", &scriptedAgent{})
	bot.client = api.client()
	bot.SetPairingCode("654321")
	var pairedChat, pairedOwner int64
	bot.OnPaired = func(chatID, ownerUserID int64) {
		pairedChat, pairedOwner = chatID, ownerUserID
	}

	bot.handleMessage(context.Background(), message("/pair 654321"))
	if pairedChat != 7 || pairedOwner != 9 {
		t.Errorf("OnPaired got (%d, %d), want (7, 9)", pairedChat, pairedOwner)
	}
}

// TestGroupChatWithNoPinnedOwnerFailsClosed is the safety rule for a chat type
// whose sender identity is not trustworthy: with no pinned owner the bot only
// answers a private chat.
func TestGroupChatWithNoPinnedOwnerFailsClosed(t *testing.T) {
	agent := &scriptedAgent{answer: "secret"}
	bot, api := pairedBot(t, agent)
	bot.Pair(7, 0)

	bot.handleMessage(context.Background(), &Message{
		Chat: Chat{ID: 7, Type: "group"},
		From: &User{ID: 9},
		Text: "run the agent",
	})
	if api.called("sendMessage") {
		t.Errorf("a group without a pinned owner must not be answered")
	}

	// The same chat as a private one is allowed, because then the sender is
	// verifiable.
	bot.handleMessage(context.Background(), &Message{
		Chat: Chat{ID: 7, Type: "private"},
		From: &User{ID: 9},
		Text: "run the agent",
	})
	if !api.called("sendMessage") {
		t.Errorf("a private chat should be answered")
	}
}

func TestPairedBotSilencesAStranger(t *testing.T) {
	agent := &scriptedAgent{answer: "secret"}
	bot, api := pairedBot(t, agent)

	bot.handleMessage(context.Background(), &Message{
		Chat: Chat{ID: 7, Type: "private"},
		From: &User{ID: 404},
		Text: "/status",
	})
	if api.called("sendMessage") {
		t.Errorf("a stranger must get no reply at all")
	}
	if agent.promptCount() != 0 {
		t.Errorf("a stranger must not reach the agent")
	}

	// A message from another chat is refused too.
	bot.handleMessage(context.Background(), &Message{
		Chat: Chat{ID: 8, Type: "private"},
		From: &User{ID: 9},
		Text: "/status",
	})
	if api.called("sendMessage") {
		t.Errorf("a message from a different chat must be refused")
	}
}

// TestOwnerCommands walks every command the bot answers without running the
// agent, which is what the operator reaches for while a turn is in flight.
func TestOwnerCommands(t *testing.T) {
	cases := []struct {
		name    string
		text    string
		want    string
		check   func(t *testing.T, agent *scriptedAgent, bot *Bot)
		prepare func(bot *Bot)
	}{
		{
			name: "help",
			text: "/help",
			want: "/run <prompt>",
		},
		{
			name: "start is an alias for help",
			text: "/start",
			want: "companion bot",
		},
		{
			name: "status",
			text: "/status",
			want: "the status line",
		},
		{
			name: "already paired",
			text: "/pair anything",
			want: "Already paired",
		},
		{
			name: "model without an argument opens the picker",
			text: "/model",
			want: "Current model: test-model",
		},
		{
			name: "model with an argument switches",
			text: "/model gpt-5.4",
			want: "Model is now gpt-5.4.",
			check: func(t *testing.T, agent *scriptedAgent, bot *Bot) {
				if agent.Model() != "gpt-5.4" {
					t.Errorf("model = %q, want the new one", agent.Model())
				}
			},
		},
		{
			name:    "a model that cannot be selected is reported",
			text:    "/model nope",
			want:    "no key for that provider",
			prepare: func(bot *Bot) { bot.agent.(*scriptedAgent).setErr = errors.New("no key for that provider") },
		},
		{
			name: "new session",
			text: "/new",
			want: "Started a new session.",
			check: func(t *testing.T, agent *scriptedAgent, bot *Bot) {
				if agent.newSessionCalls() != 1 {
					t.Errorf("NewSession called %d times, want 1", agent.newSessionCalls())
				}
			},
		},
		{
			name: "stop",
			text: "/stop",
			want: "Stopping the running turn.",
			check: func(t *testing.T, agent *scriptedAgent, bot *Bot) {
				if agent.stopCallsCount() != 1 {
					t.Errorf("Stop called %d times, want 1", agent.stopCallsCount())
				}
			},
		},
		{
			name: "unpair",
			text: "/unpair",
			want: "Unpaired.",
			check: func(t *testing.T, agent *scriptedAgent, bot *Bot) {
				if chatID, owner := bot.Pairing(); chatID != 0 || owner != 0 {
					t.Errorf("the pairing should be cleared, got chat %d owner %d", chatID, owner)
				}
			},
		},
		{
			name: "run without a prompt shows usage",
			text: "/run",
			want: "Usage: /run <prompt>",
		},
		{
			name: "an unknown command is named",
			text: "/frobnicate",
			want: "Unknown command",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			agent := &scriptedAgent{status: "the status line", model: "test-model", answer: "done"}
			bot, api := pairedBot(t, agent)
			if testCase.prepare != nil {
				testCase.prepare(bot)
			}

			bot.handleMessage(context.Background(), message(testCase.text))
			got := lastText(t, api, "sendMessage")
			if !strings.Contains(got, testCase.want) {
				t.Errorf("reply = %q, want it to contain %q", got, testCase.want)
			}
			if testCase.check != nil {
				testCase.check(t, agent, bot)
			}
		})
	}
}

// TestBareTextIsAPrompt is the main way the bot is used: no slash, just talk.
func TestBareTextIsAPrompt(t *testing.T) {
	agent := &scriptedAgent{answer: "the answer", model: "test-model"}
	bot, _ := pairedBot(t, agent)

	bot.handleMessage(context.Background(), message("  what does main.go do?  "))

	if got := agent.firstPrompt(); got != "what does main.go do?" {
		t.Errorf("prompt = %q, want it trimmed", got)
	}
}

// TestPlainTextStartingWithACommandWordIsAPrompt pins the routing rule: only a
// leading slash makes a command. A sentence that opens with "run", "new" or
// "stop" is the operator talking, and treating it as that command either
// dropped its first word or silently reset the session.
func TestPlainTextStartingWithACommandWordIsAPrompt(t *testing.T) {
	for _, phrase := range []string{"run the tests", "new project please", "stop the server"} {
		t.Run(phrase, func(t *testing.T) {
			agent := &scriptedAgent{answer: "done", model: "test-model"}
			bot, _ := pairedBot(t, agent)

			bot.handleMessage(context.Background(), message(phrase))

			if got := agent.firstPrompt(); got != phrase {
				t.Errorf("prompt = %q, want the whole sentence %q", got, phrase)
			}
			if calls := agent.newSessionCalls(); calls != 0 {
				t.Errorf("NewSession was called %d times; a plain sentence must not reset the session", calls)
			}
			if calls := agent.stopCallsCount(); calls != 0 {
				t.Errorf("Stop was called %d times; a plain sentence must not stop the turn", calls)
			}
		})
	}
}

// TestMessageWithNoTextIsIgnored covers a sticker, a voice note or a document:
// there is no prompt in it, so the agent must not run an empty turn that the
// model then answers from the previous context.
func TestMessageWithNoTextIsIgnored(t *testing.T) {
	agent := &scriptedAgent{answer: "done", model: "test-model"}
	bot, api := pairedBot(t, agent)

	bot.handleMessage(context.Background(), &Message{
		Chat: Chat{ID: 7, Type: "private"},
		From: &User{ID: 9},
	})

	if count := agent.promptCount(); count != 0 {
		t.Errorf("the agent ran %d prompts for a message with no text", count)
	}
	if calls := api.calls("sendMessage"); len(calls) != 0 {
		t.Errorf("a message with no text should not draw a reply, got %d", len(calls))
	}
}

// TestGroupCommandSuffixIsStripped covers the "@botname" Telegram appends to
// commands in a group, which would otherwise read as an unknown command.
func TestGroupCommandSuffixIsStripped(t *testing.T) {
	command, rest := splitCommand("/model@termixgo_bot gpt-5.4")
	if command != "model" || rest != "gpt-5.4" {
		t.Errorf("splitCommand = (%q, %q)", command, rest)
	}
	if command, _ := splitCommand("/status@termixgo_bot"); command != "status" {
		t.Errorf("command = %q, want status", command)
	}
}

// TestRunPromptMirrorsProgressIntoOneCard walks the progress path: one message
// is sent, progress edits it, and the answer replaces it at the end.
func TestRunPromptMirrorsProgressIntoOneCard(t *testing.T) {
	agent := &scriptedAgent{answer: "the final answer", model: "test-model"}
	bot, api := pairedBot(t, agent)

	bot.handleMessage(context.Background(), message("/run inspect the parser"))

	if got := agent.firstPrompt(); got != "inspect the parser" {
		t.Errorf("prompt = %q", got)
	}
	sent := api.calls("sendMessage")
	if len(sent) != 1 {
		t.Fatalf("sendMessage called %d times, want one message", len(sent))
	}
	first, _ := sent[0]["text"].(string)
	if strings.Contains(first, "Working...") {
		t.Errorf("first message = %q, must not start with Working...", first)
	}
	final := first
	if edits := api.calls("editMessageText"); len(edits) > 0 {
		final, _ = edits[len(edits)-1]["text"].(string)
	}
	if !strings.Contains(final, "Reading main.go\nRunning tests\n\nthe final answer") {
		t.Errorf("final message = %q, want both progress lines and the answer", final)
	}
	if !api.called("sendChatAction") {
		t.Errorf("the typing indicator should be shown")
	}
}

func TestCardRetainsMostRecentActivityAboveAnswer(t *testing.T) {
	lines := make([]string, 0, 30)
	for index := 0; index < 30; index++ {
		lines = append(lines, fmt.Sprintf("step %02d", index))
	}
	agent := &scriptedAgent{answer: "done", progressLines: lines}
	bot, api := pairedBot(t, agent)

	bot.runPrompt(context.Background(), 7, channel.Request{Admin: true, ChatID: "7"}, "do the thing")

	var final string
	if edits := api.calls("editMessageText"); len(edits) > 0 {
		final, _ = edits[len(edits)-1]["text"].(string)
	} else if sent := api.calls("sendMessage"); len(sent) > 0 {
		final, _ = sent[0]["text"].(string)
	} else {
		t.Fatalf("no card message was sent")
	}
	if want := "... (25 earlier lines omitted)\nstep 25\nstep 26\nstep 27\nstep 28\nstep 29\n\ndone"; !strings.Contains(final, want) {
		t.Errorf("final card = %q, want %q", final, want)
	}
}

// TestLongAnswerGoesOnTheCardAndAsFollowUps covers the answer that does not fit
// one message: the card becomes the first part and the rest arrive as new
// messages, so the whole answer is delivered with activity only on the first message.
func TestLongAnswerGoesOnTheCardAndAsFollowUps(t *testing.T) {
	var builder strings.Builder
	for index := 0; index < 800; index++ {
		fmt.Fprintf(&builder, "line %d of a long answer\n", index)
	}
	answer := builder.String()
	if len(answer) <= telegramChunkLimit {
		t.Fatalf("the fixture must exceed the chunk limit")
	}
	agent := &scriptedAgent{answer: answer, progressLines: []string{"step one"}}
	bot, api := pairedBot(t, agent)

	bot.runPrompt(context.Background(), 7, channel.Request{Admin: true, ChatID: "7"}, "do it")

	sent := api.calls("sendMessage")
	if len(sent) < 2 {
		t.Fatalf("the answer tail should arrive as follow-up messages, got %d sendMessage call(s)", len(sent))
	}
	card, _ := sent[0]["text"].(string)
	if edits := api.calls("editMessageText"); len(edits) > 0 {
		card, _ = edits[len(edits)-1]["text"].(string)
	}
	if len(card) > telegramChunkLimit {
		t.Errorf("the card is %d bytes, over the chunk limit", len(card))
	}
	if !strings.Contains(card, "step one") {
		t.Errorf("the first card must retain the activity:\n%s", card)
	}
}

func TestReplySplitsLongMessageWithoutTruncation(t *testing.T) {
	var builder strings.Builder
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&builder, "row %03d: payload line that fills multiple telegram messages\n", i)
	}
	full := strings.TrimRight(builder.String(), "\n")
	if len(full) <= messageLimit {
		t.Fatalf("fixture must exceed Telegram messageLimit (%d), got %d", messageLimit, len(full))
	}
	bot, api := pairedBot(t, &scriptedAgent{})
	bot.reply(context.Background(), 7, full)

	sent := api.calls("sendMessage")
	if len(sent) < 2 {
		t.Fatalf("expected long reply to split into multiple messages, got %d", len(sent))
	}
	parts := make([]string, 0, len(sent))
	for i, msg := range sent {
		text, _ := msg["text"].(string)
		if strings.Contains(text, "[truncated]") {
			t.Errorf("chunk %d was truncated: %q", i, text)
		}
		if len(text) > telegramChunkLimit {
			t.Errorf("chunk %d len=%d exceeds %d", i, len(text), telegramChunkLimit)
		}
		parts = append(parts, text)
	}
	if joined := strings.Join(parts, "\n"); joined != full {
		t.Errorf("reassembled reply does not match original (got %d bytes, want %d bytes)", len(joined), len(full))
	}
}

func TestRunPromptSaysSoWhenThereIsNoOutput(t *testing.T) {
	agent := &scriptedAgent{answer: "   "}
	bot, api := pairedBot(t, agent)

	bot.runPrompt(context.Background(), 7, channel.Request{Admin: true, ChatID: "7"}, "say nothing")

	var final string
	if edits := api.calls("editMessageText"); len(edits) > 0 {
		final, _ = edits[len(edits)-1]["text"].(string)
	} else if sent := api.calls("sendMessage"); len(sent) > 0 {
		final, _ = sent[len(sent)-1]["text"].(string)
	} else {
		t.Fatalf("no message was sent")
	}
	if !strings.Contains(final, "(no output)") {
		t.Errorf("final message = %q, want the placeholder", final)
	}
}

func TestRunPromptReportsAFailedTurn(t *testing.T) {
	agent := &scriptedAgent{runErr: errors.New("provider is down")}
	bot, api := pairedBot(t, agent)

	bot.runPrompt(context.Background(), 7, channel.Request{Admin: true, ChatID: "7"}, "hello")

	var final string
	if edits := api.calls("editMessageText"); len(edits) > 0 {
		final, _ = edits[len(edits)-1]["text"].(string)
	} else if sent := api.calls("sendMessage"); len(sent) > 0 {
		final, _ = sent[len(sent)-1]["text"].(string)
	} else {
		t.Fatalf("no message was sent")
	}
	if !strings.Contains(final, "Run failed") {
		t.Errorf("final message = %q, want the failure prefix", final)
	}
}

// TestRunPromptFallsBackToANewMessageWhenTheCardFails covers a client that
// cannot send the progress message at all: the answer must still be delivered.
func TestRunPromptFallsBackToANewMessageWhenTheCardFails(t *testing.T) {
	// A client pointing at a dead port fails every call, which is how the
	// send-a-card path is skipped.
	bot := New("123:abc", &scriptedAgent{answer: "still delivered"})
	bot.client = newClientAt("123:abc", "http://127.0.0.1:9")
	bot.Pair(7, 9)

	var logged []string
	bot.Log = func(line string) { logged = append(logged, line) }

	// Every call fails, so the only observable effect is the log line and that
	// the call returns rather than hanging.
	done := make(chan struct{})
	go func() {
		defer close(done)
		bot.runPrompt(context.Background(), 7, channel.Request{Admin: true, ChatID: "7"}, "hello")
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("a failing client must not hang the prompt")
	}
	if len(logged) == 0 {
		t.Errorf("a failed send should be logged")
	}
}

func TestRunPromptRefusesASecondRun(t *testing.T) {
	agent := &scriptedAgent{answer: "done"}
	bot, api := pairedBot(t, agent)
	bot.running = true

	bot.runPrompt(context.Background(), 7, channel.Request{Admin: true, ChatID: "7"}, "hello")

	got := lastText(t, api, "sendMessage")
	if !strings.Contains(got, "already in progress") {
		t.Errorf("reply = %q, want it to refuse", got)
	}
	if agent.promptCount() != 0 {
		t.Errorf("the agent must not have been asked to run")
	}
}

func TestReplyLogsAFailureWithoutPanicking(t *testing.T) {
	bot := New("123:abc", &scriptedAgent{})
	bot.client = newClientAt("123:abc", "http://127.0.0.1:9")

	var logged []string
	bot.Log = func(line string) { logged = append(logged, line) }
	bot.reply(context.Background(), 7, "hello")

	if len(logged) == 0 {
		t.Errorf("a failed reply should be logged")
	}
	// A nil logger must be tolerated, because the bot runs without one in the
	// plain CLI.
	bot.Log = nil
	bot.reply(context.Background(), 7, "hello")
}

func TestDiffCommandSendsDiff(t *testing.T) {
	agent := &scriptedAgent{diffOutput: "+ line added\n- line removed"}
	bot, api := pairedBot(t, agent)

	bot.handleMessage(context.Background(), message("/diff"))
	got := lastText(t, api, "sendMessage")
	if !strings.Contains(got, "+ line added") {
		t.Errorf("expected diff in message, got %q", got)
	}
}

func TestDiffCommandReportsNoChanges(t *testing.T) {
	agent := &scriptedAgent{diffOutput: ""}
	bot, api := pairedBot(t, agent)

	bot.handleMessage(context.Background(), message("/diff"))
	got := lastText(t, api, "sendMessage")
	if !strings.Contains(got, "No git changes") {
		t.Errorf("expected no changes message, got %q", got)
	}
}

func TestRequestApprovalReceivesCallback(t *testing.T) {
	agent := &scriptedAgent{}
	bot, api := pairedBot(t, agent)

	go func() {
		// Wait for sendMessage to be called, then answer callback
		time.Sleep(50 * time.Millisecond)
		bot.handleCallback(context.Background(), &CallbackQuery{
			ID:   "cb_1",
			From: &User{ID: 9},
			Data: "appr:once:1",
			Message: &Message{
				Chat:      Chat{ID: 7},
				MessageID: 101,
			},
		})
	}()

	decision, err := bot.RequestApproval(context.Background(), "run_command", "npm test", "high")
	if err != nil {
		t.Fatalf("RequestApproval: %v", err)
	}
	if decision != "once" {
		t.Errorf("decision = %q, want once", decision)
	}
	if !api.called("answerCallbackQuery") {
		t.Errorf("answerCallbackQuery should be called")
	}
}

func TestRequestApprovalAnsweredByText(t *testing.T) {
	agent := &scriptedAgent{}
	bot, _ := pairedBot(t, agent)

	go func() {
		time.Sleep(50 * time.Millisecond)
		bot.handleMessage(context.Background(), &Message{
			Chat: Chat{ID: 7},
			From: &User{ID: 9},
			Text: "y",
		})
	}()

	decision, err := bot.RequestApprovalInChat(context.Background(), 7, "delete_file", "old.txt", "high")
	if err != nil {
		t.Fatalf("RequestApprovalInChat: %v", err)
	}
	if decision != "once" {
		t.Errorf("decision = %q, want once", decision)
	}
	if agent.promptCount() != 0 {
		t.Errorf("approval text reply must not start an agent turn, got count: %d", agent.promptCount())
	}
}

func TestRunPromptDeletesStatusCardOnSilent(t *testing.T) {
	agent := &scriptedAgent{answer: "[SILENT]"}
	bot, api := pairedBot(t, agent)

	bot.runPrompt(context.Background(), 7, channel.Request{Admin: true, ChatID: "7"}, "do silent work")

	sent := api.calls("sendMessage")
	if len(sent) > 0 && !api.called("deleteMessage") {
		t.Errorf("deleteMessage should have been called when a progress card was sent before [SILENT]")
	}
	for _, msg := range sent {
		text, _ := msg["text"].(string)
		if strings.Contains(text, "Working...") || strings.Contains(text, "[SILENT]") {
			t.Errorf("unexpected message text for silent response: %q", text)
		}
	}
	for _, edit := range api.calls("editMessageText") {
		text, _ := edit["text"].(string)
		if strings.Contains(text, "[SILENT]") {
			t.Errorf("status card should not be edited to [SILENT], got %q", text)
		}
	}
}

func TestGuestCanRunPromptWithRunCommand(t *testing.T) {
	agent := &scriptedAgent{answer: "guest answer"}
	bot, api := pairedBot(t, agent)
	bot.SetAccount("default", config.ChannelAccount{
		Enabled:     true,
		DMPolicy:    config.DMPolicyOpen,
		GroupPolicy: config.GroupPolicyAll,
	}, nil)

	// Guest sender (not owner 9)
	guestMsg := &Message{
		Chat: Chat{ID: 7, Type: "private"},
		From: &User{ID: 888},
		Text: "/run test prompt for guest",
	}

	bot.handleMessage(context.Background(), guestMsg)

	if agent.firstPrompt() != "test prompt for guest" {
		t.Errorf("agent prompt = %q, want 'test prompt for guest'", agent.firstPrompt())
	}
	if !api.called("sendMessage") {
		t.Errorf("sendMessage should have been called")
	}
	if len(api.calls("sendMessage")) != 1 || !strings.Contains(lastText(t, api, "sendMessage"), "guest answer") || api.called("editMessageText") {
		t.Error("a guest should receive only the final answer")
	}
}

func (a *scriptedAgent) CostInfo(request channel.Request, lang string) string {
	return "Total tokens: 321"
}

func (a *scriptedAgent) PlanInfo(request channel.Request, lang string) string {
	return "Plan (1/2 complete)"
}

func (a *scriptedAgent) CompactSession(ctx context.Context, request channel.Request, lang string) string {
	return "Condensed earlier turns"
}

func TestCaptionMentionsQuotedReplyAndNewCommands(t *testing.T) {
	agent := &scriptedAgent{answer: "done", model: "test-model"}
	bot, api := pairedBot(t, agent)
	bot.setIdentity(User{ID: 99, Username: "termixgo_bot"})

	// 1. Caption mention detection on photo/document in group
	photoCaptionMention := &Message{
		Caption:         "please check @termixgo_bot",
		CaptionEntities: []MessageEntity{{Type: "mention", Offset: 13, Length: 13}},
	}
	if !bot.mentionsBot(photoCaptionMention) {
		t.Errorf("expected caption mention to count as mentioning the bot")
	}

	// 2. /cost, /plan, /compact commands
	for cmd, want := range map[string]string{
		"/cost":    "Total tokens: 321",
		"/plan":    "Plan (1/2 complete)",
		"/compact": "Condensed earlier turns",
	} {
		bot.handleMessage(context.Background(), message(cmd))
		if got := lastText(t, api, "sendMessage"); !strings.Contains(got, want) {
			t.Errorf("%s reply = %q, want %q", cmd, got, want)
		}
	}

	// 3. Quoted message context forwarded into prompt
	quotedMsg := &Message{
		Chat:           Chat{ID: 7, Type: "private"},
		From:           &User{ID: 9},
		Text:           "what does this error mean?",
		ReplyToMessage: &Message{Text: "panic: nil pointer dereference"},
	}
	bot.handleMessage(context.Background(), quotedMsg)
	if got := agent.firstPrompt(); !strings.Contains(got, "panic: nil pointer dereference") || !strings.Contains(got, "what does this error mean?") {
		t.Errorf("expected quoted message in prompt, got %q", got)
	}
}
