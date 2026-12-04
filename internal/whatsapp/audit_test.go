package whatsapp

import (
	"context"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"github.com/99apps-id/termixgo/internal/channel"
	"github.com/99apps-id/termixgo/internal/config"
)

func TestSenderLanguageDoesNotMisclassifyLIDAsIndonesian(t *testing.T) {
	reqUSWithLID := channel.Request{
		SenderID:  "629876543210123@lid",
		SenderAlt: "14155551234@s.whatsapp.net",
	}
	if got := SenderLanguage(reqUSWithLID); got != "en" {
		t.Errorf("SenderLanguage(US phone with 62...@lid) = %q, want en", got)
	}

	reqIDViaAlt := channel.Request{
		SenderID:  "119876543210123@lid",
		SenderAlt: "628123456789@s.whatsapp.net",
	}
	if got := SenderLanguage(reqIDViaAlt); got != "id" {
		t.Errorf("SenderLanguage(ID phone in SenderAlt) = %q, want id", got)
	}
}

func TestNormalizeJIDHandlesLegacyCUSAndDeviceSuffix(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"0812-3456-7890", "6281234567890@s.whatsapp.net"},
		{"6281234567890@c.us", "6281234567890@s.whatsapp.net"},
		{"6281234567890:12@s.whatsapp.net", "6281234567890@s.whatsapp.net"},
		{"123456-789012@g.us", "123456-789012@g.us"},
		{"123456789012345:2@lid", "123456789012345@lid"},
	}
	for _, tc := range cases {
		if got := NormalizeJID(tc.in); got != tc.want {
			t.Errorf("NormalizeJID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSetPolicySourceReloadsPairingAllowlistDynamically(t *testing.T) {
	agent := &fakeAgent{}
	bot := New(nil, agent)
	var replies []string
	bot.sendHook = func(chatID, text string) {
		replies = append(replies, text)
	}

	livePolicy := config.ChannelAccount{
		Enabled:  true,
		DMPolicy: config.DMPolicyPairing,
	}
	bot.SetAccount("default", livePolicy, nil)
	bot.SetPolicySource(func() (config.ChannelAccount, bool) {
		return livePolicy, true
	})

	evt := testEvent("halo", "628111@s.whatsapp.net")
	evt.Info.Chat = types.NewJID("628999", types.DefaultUserServer)
	evt.Info.Sender = types.NewJID("628999", types.DefaultUserServer)
	bot.handleMessage(context.Background(), evt)
	if len(agent.prompts) != 0 {
		t.Fatalf("unapproved sender should be blocked, prompts=%d", len(agent.prompts))
	}

	livePolicy.AllowFrom = []string{"628999@s.whatsapp.net"}
	bot.handleMessage(context.Background(), evt)
	if len(agent.prompts) != 1 {
		t.Fatalf("approved sender must run without bot restart, prompts=%d", len(agent.prompts))
	}
}

func TestRunDocumentImageBranchInvokesHook(t *testing.T) {
	agent := &fakeAgent{}
	bot := New(nil, agent)
	var replies []string
	bot.sendHook = func(chatID, text string) {
		replies = append(replies, text)
	}
	bot.downloadHook = func(ctx context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error) {
		return []byte("fake-png-bytes"), nil
	}
	policy := config.ChannelAccount{Enabled: true, Admins: []string{"628999"}}
	bot.SetAccount("default", policy, nil)

	hookCalled := false
	bot.SetInterceptor(func(ctx context.Context, payload channel.HookPayload) (*channel.HookResponse, error) {
		hookCalled = true
		if payload.MediaType != "image" {
			t.Errorf("MediaType = %q, want image", payload.MediaType)
		}
		return &channel.HookResponse{Action: channel.ActionReply, Reply: "hook-handled-image-doc"}, nil
	})

	req := channel.Request{
		Channel:  config.ChannelWhatsApp,
		Account:  "default",
		ChatID:   "628999@s.whatsapp.net",
		SenderID: "628999@s.whatsapp.net",
		Admin:    true,
	}
	doc := &waE2E.DocumentMessage{
		FileName: proto.String("receipt.png"),
		Mimetype: proto.String("image/png"),
		Caption:  proto.String("cek struk"),
	}
	bot.runDocument(context.Background(), req, doc, "", "id", policy)

	if !hookCalled {
		t.Fatal("expected inbound hook to be called for image document")
	}
	if len(agent.prompts) != 0 {
		t.Errorf("agent should not run when hook replies, got %d prompt(s)", len(agent.prompts))
	}
	if len(replies) != 1 || replies[0] != "hook-handled-image-doc" {
		t.Errorf("unexpected replies: %v", replies)
	}
}
