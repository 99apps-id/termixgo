package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/99apps-id/termixgo/internal/config"
)

func TestExtractWhatsAppPhoneRejectsFreeText(t *testing.T) {
	cases := map[string]string{
		"628123456789@s.whatsapp.net":    "628123456789",
		"628123456789:12@s.whatsapp.net": "628123456789",
		"+62 812-3456-789":               "628123456789",
		"08123456789":                    "628123456789",
		"Budi 2":                         "",
		"budi":                           "",
		"2":                              "",
		"1234":                           "",
		"123456789012345@lid":            "",
		"120363@g.us":                    "",
	}
	for input, want := range cases {
		if got := ExtractWhatsAppPhone(input); got != want {
			t.Errorf("ExtractWhatsAppPhone(%q) = %q, want %q", input, got, want)
		}
	}
}

// A name query must not turn into a digit needle that matches every number.
func TestChannelListQueryByNameDoesNotMatchNumbersByDigit(t *testing.T) {
	dir := t.TempDir()
	for _, spec := range []struct{ id, phone, name string }{
		{"chan-whatsapp-default-628111222333-s-whatsapp-net-guest", "628111222333", "Ayu"},
		{"chan-whatsapp-default-628777888999-s-whatsapp-net-guest", "628777888999", "Budi"},
	} {
		s, err := NewSessionWithID("default", spec.id, t.TempDir(), "m")
		if err != nil {
			t.Fatal(err)
		}
		s.SetStoreDir(dir)
		s.SetGuest(true)
		s.RecordChannelPeer(ChannelMeta{Channel: config.ChannelWhatsApp, Account: "default", ChatID: spec.phone + "@s.whatsapp.net", SenderID: spec.phone + "@s.whatsapp.net", Phone: spec.phone, SenderName: spec.name})
		s.AddUser("halo")
		if err := s.Save(); err != nil {
			t.Fatal(err)
		}
	}
	out, err := ListChannelChatsInDirs([]AgentSessionsDir{{Agent: "default", Dir: dir}}, "", ChannelChatListRequest{Query: "Budi 2"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "Ayu") {
		t.Errorf("the digit in a name query matched an unrelated number:\n%s", out)
	}
}

// A session file whose stem differs from the id inside it is still listed, so
// reading it must work by the file it was found in.
func TestReadChannelHistoryLoadsByFileNotByEmbeddedID(t *testing.T) {
	dir := t.TempDir()
	s, err := NewSessionWithID("default", "chan-whatsapp-default-628555666777-s-whatsapp-net-guest", t.TempDir(), "m")
	if err != nil {
		t.Fatal(err)
	}
	s.SetStoreDir(dir)
	s.SetGuest(true)
	s.RecordChannelPeer(ChannelMeta{Channel: config.ChannelWhatsApp, Account: "default", ChatID: "628555666777@s.whatsapp.net", SenderID: "628555666777@s.whatsapp.net", Phone: "628555666777", SenderName: "Citra"})
	s.AddUser("pesan rahasia citra")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, s.ID()+".json"), filepath.Join(dir, "restored-copy.json")); err != nil {
		t.Fatal(err)
	}
	out, err := ReadChannelHistoryInDirs([]AgentSessionsDir{{Agent: "default", Dir: dir}}, ChannelHistoryRequest{Target: "628555666777"}, nil)
	if err != nil {
		t.Fatalf("ReadChannelHistoryInDirs: %v", err)
	}
	if !strings.Contains(out, "pesan rahasia citra") {
		t.Errorf("history not read:\n%s", out)
	}
}
