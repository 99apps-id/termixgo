package app

import (
	"context"
	"strings"
	"testing"

	"github.com/99apps-id/termixgo/internal/agent"
	"github.com/99apps-id/termixgo/internal/channel"
	"github.com/99apps-id/termixgo/internal/config"
)

func TestAppChannelHistoryVisibilityAndGuestIsolation(t *testing.T) {
	application := newTestApp(t)

	// Persist one admin Telegram chat and one guest WhatsApp chat using the real bridges.
	waBridge := &whatsappBridge{
		app:     application,
		name:    config.FinalAgentName,
		account: config.ChannelAccount{Enabled: true, Agent: config.FinalAgentName},
	}
	guestReq := channel.Request{
		Channel:    config.ChannelWhatsApp,
		Account:    config.FinalAgentName,
		ChatID:     "628777888999@s.whatsapp.net",
		ChatName:   "Rina Customer",
		SenderID:   "628777888999@s.whatsapp.net",
		SenderName: "Rina Customer",
		Admin:      false,
	}
	guestSess, err := waBridge.session(guestReq)
	if err != nil {
		t.Fatalf("waBridge.session: %v", err)
	}
	recordChannelSessionPeer(guestSess, config.ChannelWhatsApp, config.FinalAgentName, guestReq)
	guestSess.AddUser(channel.WrapUntrusted("Halo kak, pesanan saya nomor #INV-99 sudah dikirim?"))
	guestSess.AddAssistant("Halo Rina, pesanan #INV-99 sedang dalam pengiriman.", "", nil, nil)
	if err := guestSess.Save(); err != nil {
		t.Fatalf("guestSess.Save: %v", err)
	}

	tgBridge := &telegramBridge{
		app:     application,
		name:    config.FinalAgentName,
		account: config.TelegramAccount{ChannelAccount: config.ChannelAccount{Enabled: true, Agent: config.FinalAgentName}},
	}
	adminReq := channel.Request{
		Channel:    config.ChannelTelegram,
		Account:    config.FinalAgentName,
		ChatID:     "450913223",
		ChatName:   "Admin Utama",
		SenderID:   "450913223",
		SenderName: "Admin Utama",
		Admin:      true,
	}
	adminSess, err := tgBridge.session(adminReq)
	if err != nil {
		t.Fatalf("tgBridge.session: %v", err)
	}
	recordChannelSessionPeer(adminSess, config.ChannelTelegram, config.FinalAgentName, adminReq)
	adminSess.AddUser("Cek status server hari ini")
	adminSess.AddAssistant("Semua layanan berjalan normal.", "", nil, nil)
	if err := adminSess.Save(); err != nil {
		t.Fatalf("adminSess.Save: %v", err)
	}

	// Operator tool environment can list both admin and guest chats and read guest history by phone.
	opEnv := application.envFor(config.FinalAgentName)
	listTool, ok := application.toolsFor(config.FinalAgentName, false).Lookup("list_channel_chats")
	if !ok {
		t.Fatal("operator registry missing list_channel_chats")
	}
	listRes, err := listTool.Run(context.Background(), opEnv, map[string]any{})
	if err != nil || listRes.IsError {
		t.Fatalf("list_channel_chats failed: res=%+v err=%v", listRes, err)
	}
	for _, want := range []string{"628777888999", "Rina Customer", "450913223", "Admin Utama", "#INV-99"} {
		if !strings.Contains(listRes.Output, want) {
			t.Errorf("operator list_channel_chats missing %q:\n%s", want, listRes.Output)
		}
	}

	readTool, ok := application.toolsFor(config.FinalAgentName, false).Lookup("read_channel_history")
	if !ok {
		t.Fatal("operator registry missing read_channel_history")
	}
	readRes, err := readTool.Run(context.Background(), opEnv, map[string]any{"target": "08777888999"})
	if err != nil || readRes.IsError {
		t.Fatalf("read_channel_history failed: res=%+v err=%v", readRes, err)
	}
	if !strings.Contains(readRes.Output, "#INV-99") || !strings.Contains(readRes.Output, "Rina Customer") {
		t.Errorf("read_channel_history output unexpected:\n%s", readRes.Output)
	}

	// Guest registry MUST NOT expose list_channel_chats or read_channel_history.
	guestTools := application.toolsFor(config.FinalAgentName, true)
	for _, denied := range []string{"list_channel_chats", "read_channel_history", "whatsapp_chats", "telegram_history"} {
		if _, found := guestTools.Lookup(denied); found {
			t.Errorf("guest registry must not expose %q", denied)
		}
	}
}

func TestSendTelegramChannelFallsBackToConfiguredAdminID(t *testing.T) {
	application := newTestApp(t)
	if err := application.UpdateConfig(func(cfg *config.Config) {
		cfg.Channels.Telegram.Accounts = map[string]config.TelegramAccount{
			config.FinalAgentName: {
				ChannelAccount: config.ChannelAccount{
					Enabled: true,
					Admins:  []string{"777888999"},
				},
			},
		}
	}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}

	var gotChat, gotText string
	application.mu.Lock()
	application.channels = map[channel.AccountID]*channelRuntime{
		{Channel: config.ChannelTelegram, Account: config.FinalAgentName}: {
			send: func(ctx context.Context, chatID, text string) error {
				gotChat, gotText = chatID, text
				return nil
			},
		},
	}
	application.mu.Unlock()

	if _, err := application.SendChannel(context.Background(), agent.ChannelSendRequest{
		Channel: "telegram",
		Message: "halo admin",
	}); err != nil {
		t.Fatalf("SendChannel(telegram): %v", err)
	}
	if gotChat != "777888999" || gotText != "halo admin" {
		t.Errorf("unexpected telegram send: chat=%q text=%q", gotChat, gotText)
	}
}
