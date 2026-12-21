package telegram

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestClientDisguisesTheUserAgent pins the Bot API identity: every request
// carries the disguised Telegram bot client User-Agent, never the Termixgo
// name and never the Go default.
func TestClientDisguisesTheUserAgent(t *testing.T) {
	var agents []string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		agents = append(agents, request.Header.Get("User-Agent"))
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"ok":true,"result":true}`))
	}))
	defer server.Close()

	client := newClientAt("token", server.URL)
	if err := client.SendChatAction(context.Background(), 42, "typing"); err != nil {
		t.Fatalf("SendChatAction: %v", err)
	}
	if len(agents) != 1 || agents[0] != userAgent {
		t.Errorf("User-Agent = %v, want [%q]", agents, userAgent)
	}
	if strings.Contains(agents[0], "Termixgo") {
		t.Errorf("User-Agent must not name Termixgo to Telegram, got %q", agents[0])
	}
}
