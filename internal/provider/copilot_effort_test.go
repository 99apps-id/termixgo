package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestCopilotClaudeEffortIsNotSentToHaiku45 covers the 400 Copilot returned for
// claude-haiku-4.5 ("output_config.effort was provided, but the model does not
// support reasoning effort"): the older model gets no output_config, and a model
// that supports effort still gets it.
func TestCopilotClaudeEffortIsNotSentToHaiku45(t *testing.T) {
	for _, tc := range []struct {
		model      string
		wantEffort bool
	}{
		{"claude-haiku-4.5", false},
		{"claude-sonnet-5.5", true},
	} {
		var body map[string]any
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			raw, _ := io.ReadAll(request.Body)
			_ = json.Unmarshal(raw, &body)
			writer.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(writer, "data: {\"type\":\"message_stop\"}\n\n")
		}))
		client, err := newHTTPClient(Provider{ID: "github-copilot", Label: "GitHub Copilot", Kind: KindCopilot}, server.URL, "tok")
		if err != nil {
			server.Close()
			t.Fatalf("newHTTPClient: %v", err)
		}
		_ = client.Stream(context.Background(), ChatRequest{
			Model:    tc.model,
			Effort:   EffortHigh,
			Messages: []Message{{Role: RoleUser, Content: "hi"}},
		}, func(StreamEvent) error { return nil })
		server.Close()
		_, present := body["output_config"]
		if present != tc.wantEffort {
			t.Errorf("%s: output_config present = %v, want %v (body %v)", tc.model, present, tc.wantEffort, body)
		}
	}
}
