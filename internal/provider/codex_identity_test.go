package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newCodexTestClient(t *testing.T, baseURL string) *codexClient {
	t.Helper()
	client, err := newHTTPClient(Provider{ID: "openai-codex", Label: "Codex", Kind: KindOpenAI}, baseURL, "oauth-token")
	if err != nil {
		t.Fatalf("newHTTPClient: %v", err)
	}
	codex, ok := client.(*codexClient)
	if !ok {
		t.Fatalf("client = %T, want *codexClient", client)
	}
	return codex
}

const codexCompletedStream = "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n"

// TestCodexClientMetadataMirrorsTheTurnHeader pins the body field the real
// client sends beside its headers. Codex 0.146.0 and 0.174.0 were captured
// sending it with the same ids as the headers, and the turn metadata JSON
// repeated as one of its values; 0.179.0 sends the same set.
func TestCodexClientMetadataMirrorsTheTurnHeader(t *testing.T) {
	var header string
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		header = request.Header.Get("X-Codex-Turn-Metadata")
		raw, _ := io.ReadAll(request.Body)
		_ = json.Unmarshal(raw, &body)
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(writer, codexCompletedStream)
	}))
	defer server.Close()

	err := newCodexTestClient(t, server.URL).Stream(context.Background(), ChatRequest{
		Model:    "gpt-5.6-sol",
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	}, func(StreamEvent) error { return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}

	metadata, _ := body["client_metadata"].(map[string]any)
	for _, key := range []string{"session_id", "thread_id", "turn_id", "root_turn_id", "x-codex-installation-id", "x-codex-turn-metadata", "x-codex-window-id"} {
		if value, _ := metadata[key].(string); value == "" {
			t.Errorf("client_metadata lacks %s: %v", key, metadata)
		}
	}
	if metadata["x-codex-turn-metadata"] != header {
		t.Errorf("client_metadata turn metadata = %v, want the header value %q", metadata["x-codex-turn-metadata"], header)
	}
	if metadata["turn_id"] != metadata["root_turn_id"] || !strings.HasSuffix(fmt.Sprint(metadata["x-codex-window-id"]), ":0") {
		t.Errorf("client_metadata ids = %v", metadata)
	}
	var turn map[string]any
	if err := json.Unmarshal([]byte(header), &turn); err != nil || turn["turn_id"] != metadata["turn_id"] {
		t.Errorf("header turn id = %v, want the body's %v (err %v)", turn["turn_id"], metadata["turn_id"], err)
	}
}

// TestCodexDropsClientMetadataTheBackendRefuses keeps an optional identity
// field from costing the turn: a 400 that names it repeats the request without.
func TestCodexDropsClientMetadataTheBackendRefuses(t *testing.T) {
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		raw, _ := io.ReadAll(request.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		bodies = append(bodies, body)
		if _, present := body["client_metadata"]; present {
			writer.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(writer, `{"error":{"message":"Unknown parameter: 'client_metadata'."}}`)
			return
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(writer, codexCompletedStream)
	}))
	defer server.Close()

	err := newCodexTestClient(t, server.URL).Stream(context.Background(), ChatRequest{
		Model:    "gpt-5.6-sol",
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	}, func(StreamEvent) error { return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("requests = %d, want the refused one and its repeat", len(bodies))
	}
	if _, present := bodies[1]["client_metadata"]; present {
		t.Errorf("the repeat still carries client_metadata: %v", bodies[1])
	}
	if bodies[1]["prompt_cache_key"] == nil {
		t.Errorf("the repeat lost prompt_cache_key, which the backend did not refuse: %v", bodies[1])
	}
}
