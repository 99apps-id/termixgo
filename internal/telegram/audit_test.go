package telegram

import (
	"context"
	"strings"
	"testing"

	"github.com/99apps-id/termixgo/internal/config"
)

func TestRequestFromPopulatesFullNameAndGroupTitle(t *testing.T) {
	bot := New("123:abc", nil)
	bot.SetAccount("sales", config.ChannelAccount{Enabled: true}, nil)

	dm := &Message{
		Chat: Chat{ID: 101, Type: "private", FirstName: "Siti", LastName: "Rahma", Username: "siti_r"},
		From: &User{ID: 101, FirstName: "Siti", LastName: "Rahma", Username: "siti_r"},
		Text: "halo",
	}
	reqDM := bot.requestFrom(dm)
	if reqDM.SenderName != "Siti Rahma (@siti_r)" {
		t.Errorf("SenderName = %q, want %q", reqDM.SenderName, "Siti Rahma (@siti_r)")
	}
	if reqDM.ChatName != "Siti Rahma (@siti_r)" {
		t.Errorf("ChatName = %q, want %q", reqDM.ChatName, "Siti Rahma (@siti_r)")
	}

	noUsername := &Message{
		Chat: Chat{ID: -100777, Type: "supergroup", Title: "Tim Finance"},
		From: &User{ID: 202, FirstName: "Andi", LastName: "Wijaya"},
		Text: "cek laporan",
	}
	reqGroup := bot.requestFrom(noUsername)
	if reqGroup.SenderName != "Andi Wijaya" {
		t.Errorf("group SenderName = %q, want %q", reqGroup.SenderName, "Andi Wijaya")
	}
	if reqGroup.ChatName != "Tim Finance" {
		t.Errorf("group ChatName = %q, want %q", reqGroup.ChatName, "Tim Finance")
	}
}

func TestSetPolicySourceAllowsNewlyApprovedSenderWithoutRestart(t *testing.T) {
	agent := &scriptedAgent{answer: "halo kembali"}
	bot, _ := pairedBot(t, agent)

	livePolicy := config.ChannelAccount{
		Enabled:  true,
		DMPolicy: config.DMPolicyPairing,
	}
	bot.SetAccount("default", livePolicy, nil)
	bot.SetPolicySource(func() (config.ChannelAccount, bool) {
		return livePolicy, true
	})

	msg := &Message{Chat: Chat{ID: 88, Type: "private"}, From: &User{ID: 88, FirstName: "Tamu"}, Text: "halo"}
	bot.handleMessage(context.Background(), msg)
	if agent.promptCount() != 0 {
		t.Fatalf("unapproved sender should not run agent, got %d", agent.promptCount())
	}

	// Simulate CLI `termixgo channel pairing approve` adding 88 to AllowFrom.
	livePolicy.AllowFrom = []string{"88"}
	bot.handleMessage(context.Background(), msg)
	if agent.promptCount() != 1 {
		t.Fatalf("approved sender under DMPolicyPairing must run agent without restart, got %d", agent.promptCount())
	}
}

func TestButtonsKeyboardSkipsOverlongCallbackData(t *testing.T) {
	longID := strings.Repeat("a", 70)
	kb := buttonsKeyboard(modelSelectPrefix, []string{"Short", "TooLong"}, []string{"gpt-5", longID})
	if len(kb.InlineKeyboard) != 1 || len(kb.InlineKeyboard[0]) != 1 {
		t.Fatalf("expected only the valid button, got %+v", kb.InlineKeyboard)
	}
	if kb.InlineKeyboard[0][0].CallbackData != modelSelectPrefix+"gpt-5" {
		t.Errorf("unexpected callback data: %q", kb.InlineKeyboard[0][0].CallbackData)
	}
}
