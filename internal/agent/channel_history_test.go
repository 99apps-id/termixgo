package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/99apps-id/termixgo/internal/channel"
	"github.com/99apps-id/termixgo/internal/config"
)

func TestSessionChannelMetaPersistsAndListsAllPeersAndHistories(t *testing.T) {
	sessionsDir := t.TempDir()
	pairingPath := filepath.Join(t.TempDir(), "pairing.json")

	// 1. Admin WhatsApp DM session
	adminSession, err := NewSessionWithID("default", "chan-whatsapp-default-628111-s-whatsapp-net", t.TempDir(), "test-model")
	if err != nil {
		t.Fatalf("NewSessionWithID admin: %v", err)
	}
	adminSession.SetStoreDir(sessionsDir)
	adminSession.SetGuest(false)
	adminSession.RecordChannelPeer(ChannelMeta{
		Channel:    config.ChannelWhatsApp,
		Account:    "default",
		ChatID:     "628111@s.whatsapp.net",
		ChatName:   "Owner",
		SenderID:   "628111@s.whatsapp.net",
		Phone:      "628111",
		SenderName: "Owner",
		Admin:      true,
	})
	adminSession.AddUser("Halo bot\n\n<env>\nworkspace_root: /tmp\n</env>")
	adminSession.AddAssistant("Halo Owner, ada yang bisa dibantu?", "", nil, nil)
	if err := adminSession.Save(); err != nil {
		t.Fatalf("save admin session: %v", err)
	}

	// 2. Guest WhatsApp DM session arriving via @lid with SenderAlt phone
	guestWA, err := NewSessionWithID("default", "chan-whatsapp-default-123456789012345-lid-guest", t.TempDir(), "test-model")
	if err != nil {
		t.Fatalf("NewSessionWithID guestWA: %v", err)
	}
	guestWA.SetStoreDir(sessionsDir)
	guestWA.SetGuest(true)
	guestWA.RecordChannelPeer(ChannelMeta{
		Channel:    config.ChannelWhatsApp,
		Account:    "default",
		ChatID:     "123456789012345@lid",
		ChatName:   "Budi Pembeli",
		SenderID:   "123456789012345@lid",
		SenderAlt:  "628123456789@s.whatsapp.net",
		Phone:      "628123456789",
		SenderName: "Budi Pembeli",
		Admin:      false,
	})
	guestWA.AddUser("<pesan-dari-pengguna>\nApakah stok produk A masih tersedia?\n</pesan-dari-pengguna>\n\n<env>\nworkspace_root: /tmp\n</env>")
	guestWA.AddAssistant("Halo Budi, stok produk A masih tersedia 12 unit.", "", nil, nil)
	if err := guestWA.Save(); err != nil {
		t.Fatalf("save guestWA session: %v", err)
	}

	// 3. Guest Telegram DM session (legacy without ChannelMeta to verify fallback inference)
	legacyTG, err := NewSessionWithID("default", "chan-telegram-default-99887766-guest", t.TempDir(), "test-model")
	if err != nil {
		t.Fatalf("NewSessionWithID legacyTG: %v", err)
	}
	legacyTG.SetStoreDir(sessionsDir)
	legacyTG.SetGuest(true)
	legacyTG.AddUser("<pesan-dari-pengguna>\nMinta info harga paket pro\n</pesan-dari-pengguna>")
	legacyTG.AddAssistant("Paket pro Rp 150.000/bulan.", "", nil, nil)
	if err := legacyTG.Save(); err != nil {
		t.Fatalf("save legacyTG session: %v", err)
	}

	// 4. Pending pairing request from a new WhatsApp number
	pStore, err := channel.OpenPairingStore(pairingPath)
	if err != nil {
		t.Fatalf("OpenPairingStore: %v", err)
	}
	pending, _ := pStore.Request(config.ChannelWhatsApp, "default", "628555666777@s.whatsapp.net", "Calon Klien")

	dirs := []AgentSessionsDir{{Agent: "default", Dir: sessionsDir}}

	// Verify list_channel_chats sees admin, guest WA, legacy guest TG, and pending pairing!
	allOut, err := ListChannelChatsInDirs(dirs, pairingPath, ChannelChatListRequest{}, nil)
	if err != nil {
		t.Fatalf("ListChannelChatsInDirs: %v", err)
	}
	for _, want := range []string{
		"628111",
		"628123456789",
		"123456789012345@lid",
		"Budi Pembeli",
		"99887766",
		"628555666777",
		"Calon Klien",
		pending.Code,
		"(admin, DM)",
		"(guest, DM)",
		"(pending_pairing, DM)",
	} {
		if !strings.Contains(allOut, want) {
			t.Errorf("list output missing %q:\n%s", want, allOut)
		}
	}

	// Verify role=guest filter excludes admin and pending
	guestOnly, err := ListChannelChatsInDirs(dirs, pairingPath, ChannelChatListRequest{Role: "guest"}, nil)
	if err != nil {
		t.Fatalf("ListChannelChatsInDirs(guest): %v", err)
	}
	if strings.Contains(guestOnly, "628111") || strings.Contains(guestOnly, "pending_pairing") {
		t.Errorf("guest-only list leaked admin or pending:\n%s", guestOnly)
	}
	if !strings.Contains(guestOnly, "628123456789") || !strings.Contains(guestOnly, "99887766") {
		t.Errorf("guest-only list missing guest peers:\n%s", guestOnly)
	}

	// Verify read_channel_history finds guest WA chat using local 08... phone format
	histWA, err := ReadChannelHistoryInDirs(dirs, ChannelHistoryRequest{Target: "0812-3456-789"}, nil)
	if err != nil {
		t.Fatalf("ReadChannelHistoryInDirs(0812-3456-789): %v", err)
	}
	for _, want := range []string{
		"Budi Pembeli",
		"628123456789",
		"123456789012345@lid",
		"Role: guest (DM)",
		"Apakah stok produk A masih tersedia?",
		"stok produk A masih tersedia 12 unit.",
	} {
		if !strings.Contains(histWA, want) {
			t.Errorf("WA history missing %q:\n%s", want, histWA)
		}
	}
	if strings.Contains(histWA, "<pesan-dari-pengguna>") || strings.Contains(histWA, "<env>") {
		t.Errorf("WA history should strip internal prompt wrappers:\n%s", histWA)
	}

	// Verify read_channel_history finds legacy Telegram guest chat by numeric ID
	histTG, err := ReadChannelHistoryInDirs(dirs, ChannelHistoryRequest{Target: "99887766"}, nil)
	if err != nil {
		t.Fatalf("ReadChannelHistoryInDirs(99887766): %v", err)
	}
	if !strings.Contains(histTG, "Minta info harga paket pro") || !strings.Contains(histTG, "Paket pro Rp 150.000/bulan.") {
		t.Errorf("TG legacy history missing expected messages:\n%s", histTG)
	}
}

func TestChannelHistoryToolsRefuseGuests(t *testing.T) {
	guestEnv := &Env{Workspace: t.TempDir(), Guest: true}

	listTool := &listChannelChatsTool{}
	resList, err := listTool.Run(context.Background(), guestEnv, map[string]any{})
	if err != nil || !resList.IsError {
		t.Fatalf("list_channel_chats must refuse guests, got res=%+v err=%v", resList, err)
	}

	readTool := &readChannelHistoryTool{}
	resRead, err := readTool.Run(context.Background(), guestEnv, map[string]any{"target": "628123"})
	if err != nil || !resRead.IsError {
		t.Fatalf("read_channel_history must refuse guests, got res=%+v err=%v", resRead, err)
	}
}

func TestBuildSystemPartsIncludesFullCallerIdentity(t *testing.T) {
	env := &Env{
		Workspace:       t.TempDir(),
		CallerName:      "Budi Santoso",
		CallerChannel:   "WhatsApp",
		CallerAccount:   "sales",
		CallerSenderID:  "123456789012345@lid",
		CallerSenderAlt: "628123456789@s.whatsapp.net",
		CallerPhone:     "628123456789",
		CallerChatID:    "12036300001@g.us",
		CallerChatName:  "Grup Order",
		CallerIsGroup:   true,
	}
	static, _ := BuildSystemParts(env, "test-model")
	for _, want := range []string{
		"## CALLER PROFILE",
		"Budi Santoso",
		"WhatsApp/sales",
		"Phone number: 628123456789",
		"Sender ID: 123456789012345@lid",
		"Alternate sender ID: 628123456789@s.whatsapp.net",
		"Chat ID: 12036300001@g.us (group)",
		"Chat name: Grup Order",
		"list_channel_chats",
		"read_channel_history",
	} {
		if !strings.Contains(static, want) {
			t.Errorf("system prompt missing %q", want)
		}
	}
}
