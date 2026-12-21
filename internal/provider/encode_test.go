package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// payloadRecorder captures the request a client actually sends, which is the
// only way to prove the encoders are wired into the request rather than merely
// written.
type payloadRecorder struct {
	mu      sync.Mutex
	body    map[string]any
	headers http.Header
	path    string
	query   string
}

func newPayloadRecorder(t *testing.T) (*payloadRecorder, *httptest.Server) {
	t.Helper()
	recorder := &payloadRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		raw, _ := io.ReadAll(request.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)
		recorder.mu.Lock()
		recorder.body = decoded
		recorder.headers = request.Header.Clone()
		recorder.path = request.URL.Path
		recorder.query = request.URL.RawQuery
		recorder.mu.Unlock()
		// An empty 200 ends the stream cleanly, which is all this test needs.
		writer.Header().Set("Content-Type", "text/event-stream")
		writer.WriteHeader(http.StatusOK)
	}))
	return recorder, server
}

func (r *payloadRecorder) payload(t *testing.T) map[string]any {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.body == nil {
		t.Fatalf("the client sent no request")
	}
	return r.body
}

// object walks a nested map by key, failing loudly when the shape is wrong.
func object(t *testing.T, root any, keys ...string) map[string]any {
	t.Helper()
	current, ok := root.(map[string]any)
	if !ok {
		t.Fatalf("expected an object at %v, got %#v", keys, root)
	}
	return current
}

func array(t *testing.T, root map[string]any, key string) []any {
	t.Helper()
	value, ok := root[key].([]any)
	if !ok {
		t.Fatalf("%q = %#v, want an array", key, root[key])
	}
	return value
}

func number(t *testing.T, root map[string]any, key string) float64 {
	t.Helper()
	value, ok := root[key].(float64)
	if !ok {
		t.Fatalf("%q = %#v, want a number", key, root[key])
	}
	return value
}

func readFileTool() ToolDef {
	return ToolDef{
		Name:        "read_file",
		Description: "read a file from disk",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string"},
			},
			"required": []any{"path"},
		},
	}
}

func TestAnthropicRequestCarriesSystemToolsAndLimits(t *testing.T) {
	recorder, server := newPayloadRecorder(t)
	defer server.Close()

	client, err := newHTTPClient(Provider{ID: "anthropic", Label: "Anthropic", Kind: KindAnthropic}, server.URL, "anthropic-key")
	if err != nil {
		t.Fatalf("newHTTPClient: %v", err)
	}
	temperature := 0.3
	collect(t, client, ChatRequest{
		Model:       "claude-sonnet-4-5",
		System:      "be brief",
		MaxTokens:   512,
		Temperature: &temperature,
		Messages:    []Message{{Role: RoleUser, Content: "hi"}},
		Tools:       []ToolDef{readFileTool()},
	})

	body := recorder.payload(t)
	if recorder.path != "/v1/messages" {
		t.Errorf("path = %q, want /v1/messages", recorder.path)
	}
	if body["system"] != "be brief" {
		t.Errorf("system = %#v", body["system"])
	}
	if number(t, body, "max_tokens") != 512 {
		t.Errorf("max_tokens = %v, want 512", body["max_tokens"])
	}
	if body["stream"] != true {
		t.Errorf("stream should be requested")
	}
	if number(t, body, "temperature") != 0.3 {
		t.Errorf("temperature = %v, want 0.3", body["temperature"])
	}
	tools := array(t, body, "tools")
	if len(tools) != 1 {
		t.Fatalf("tools = %#v, want one entry", tools)
	}
	entry := object(t, tools[0], "tools", "0")
	if entry["name"] != "read_file" || entry["description"] != "read a file from disk" {
		t.Errorf("tool = %#v", entry)
	}
	schema := object(t, entry["input_schema"], "input_schema")
	if schema["type"] != "object" {
		t.Errorf("input_schema = %#v", schema)
	}
	if recorder.headers.Get("x-api-key") != "anthropic-key" {
		t.Errorf("x-api-key = %q", recorder.headers.Get("x-api-key"))
	}
}

// TestAnthropicOAuthUsesTheClaudeCodeIdentity covers the Claude OAuth headers:
// the bearer is only accepted under the claude-cli User-Agent, the claude-code
// beta, the beta query, and without the API key header.
func TestAnthropicOAuthUsesTheClaudeCodeIdentity(t *testing.T) {
	recorder, server := newPayloadRecorder(t)
	defer server.Close()

	client, err := newHTTPClient(Provider{ID: "claude-oauth", Label: "Claude (OAuth)", Kind: KindAnthropic, OAuth: true}, server.URL, "oauth-token")
	if err != nil {
		t.Fatalf("newHTTPClient: %v", err)
	}
	collect(t, client, ChatRequest{
		Model:    "claude-sonnet-5",
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	})

	if recorder.query != "beta=true" {
		t.Errorf("query = %q, want beta=true", recorder.query)
	}
	if got := recorder.headers.Get("User-Agent"); got != claudeCLIUserAgent {
		t.Errorf("User-Agent = %q, want %q", got, claudeCLIUserAgent)
	}
	if got := recorder.headers.Get("anthropic-beta"); !strings.Contains(got, "oauth-2025-04-20") || !strings.Contains(got, "claude-code-20250219") {
		t.Errorf("anthropic-beta = %q", got)
	}
	if recorder.headers.Get("x-app") != "cli" {
		t.Errorf("x-app = %q, want cli", recorder.headers.Get("x-app"))
	}
	if got := recorder.headers.Get("Authorization"); got != "Bearer oauth-token" {
		t.Errorf("Authorization = %q", got)
	}
	if recorder.headers.Get("x-api-key") != "" {
		t.Errorf("an OAuth request must not send x-api-key")
	}
	if recorder.headers.Get("anthropic-dangerous-direct-browser-access") != "true" {
		t.Errorf("anthropic-dangerous-direct-browser-access header missing")
	}
	if got := recorder.headers.Get("Accept"); got != "application/json" {
		t.Errorf("Accept = %q, want application/json as the Claude Code SDK sends", got)
	}
	if meta, ok := recorder.body["metadata"].(map[string]any); !ok || !strings.Contains(fmt.Sprint(meta["user_id"]), "device_id") {
		t.Errorf("expected metadata.user_id in payload, got %v", recorder.body["metadata"])
	}
	sysBlocks, ok := recorder.body["system"].([]any)
	if !ok || len(sysBlocks) == 0 {
		t.Fatalf("system = %#v, want array with Claude Code identity", recorder.body["system"])
	}
	// The billing header leads, as it does in the real client, and carries the
	// version with its three-hex build fingerprint.
	billing, _ := sysBlocks[0].(map[string]any)
	if text, _ := billing["text"].(string); !strings.HasPrefix(text, "x-anthropic-billing-header: cc_version="+resolveClaudeCLIVersion()+".") || !strings.HasSuffix(text, "; cc_entrypoint=cli;") {
		t.Errorf("first system block = %#v, want the billing header", billing)
	}
	if _, hasCache := billing["cache_control"]; hasCache {
		t.Errorf("the billing header block must not carry cache_control")
	}
	if len(sysBlocks) < 2 {
		t.Fatalf("system = %#v, want the identity after the billing header", sysBlocks)
	}
	firstBlock, _ := sysBlocks[1].(map[string]any)
	if firstBlock["text"] != claudeCodeIdentity {
		t.Errorf("first system block = %#v, want %q", firstBlock, claudeCodeIdentity)
	}
	// The CLI caches its system prefix: the identity block carries the
	// ephemeral 1h breakpoint, as captured from the real client.
	cache, hasCache := firstBlock["cache_control"].(map[string]any)
	if !hasCache || cache["type"] != "ephemeral" || cache["ttl"] != "1h" {
		t.Errorf("identity block cache_control = %#v, want the ephemeral 1h breakpoint", firstBlock["cache_control"])
	}
	if recorder.headers.Get("X-Claude-Code-Session-Id") == "" {
		t.Errorf("X-Claude-Code-Session-Id header missing")
	}
}

// TestAnthropicDefaultsMaxTokens guards the CLI's own ceiling per thinking
// shape: 128000 with adaptive thinking, where the thinking tokens come out
// of max_tokens, and 32000 otherwise. The backend rejects anything above
// the model's own maximum.
func TestAnthropicDefaultsMaxTokens(t *testing.T) {
	recorder, server := newPayloadRecorder(t)
	defer server.Close()

	client, _ := newHTTPClient(Provider{ID: "anthropic", Label: "Anthropic", Kind: KindAnthropic}, server.URL, "k")
	collect(t, client, ChatRequest{Model: "claude-opus-5-5", Messages: []Message{{Role: RoleUser, Content: "hi"}}})

	body := recorder.payload(t)
	if number(t, body, "max_tokens") != 128000 {
		t.Errorf("max_tokens = %v, want the adaptive CLI ceiling 128000", body["max_tokens"])
	}
	if _, present := body["tools"]; present {
		t.Errorf("tools must be omitted when none were offered")
	}
	if _, present := body["system"]; present {
		t.Errorf("system must be omitted when it is empty")
	}
	if _, present := body["temperature"]; present {
		t.Errorf("temperature must be omitted when the caller did not set one")
	}
}

// TestHaiku45UsesClassicThinkingBudget pins the one model that predates
// adaptive thinking, as captured from the real client: a 32000 ceiling with
// a classic 31999 thinking budget, no output_config and no temperature even
// when the caller sets both.
func TestHaiku45UsesClassicThinkingBudget(t *testing.T) {
	recorder, server := newPayloadRecorder(t)
	defer server.Close()

	client, _ := newHTTPClient(Provider{ID: "anthropic", Label: "Anthropic", Kind: KindAnthropic}, server.URL, "k")
	temperature := 0.2
	collect(t, client, ChatRequest{
		Model:       "claude-haiku-4-5",
		Effort:      EffortHigh,
		Temperature: &temperature,
		Messages:    []Message{{Role: RoleUser, Content: "hi"}},
	})

	body := recorder.payload(t)
	if number(t, body, "max_tokens") != 32000 {
		t.Errorf("max_tokens = %v, want the Haiku 4.5 ceiling 32000", body["max_tokens"])
	}
	thinking, _ := body["thinking"].(map[string]any)
	if thinking["type"] != "enabled" || thinking["budget_tokens"] != float64(31999) {
		t.Errorf("thinking = %v, want the classic 31999 budget", body["thinking"])
	}
	if _, present := body["output_config"]; present {
		t.Errorf("Haiku 4.5 takes no output_config: %v", body["output_config"])
	}
	if _, present := body["temperature"]; present {
		t.Errorf("a thinking request must drop temperature, got %v", body["temperature"])
	}
}

func TestGoogleRequestCarriesFunctionDeclarationsAndThoughts(t *testing.T) {
	recorder, server := newPayloadRecorder(t)
	defer server.Close()

	client, _ := newHTTPClient(Provider{ID: "google", Label: "Google", Kind: KindGoogle}, server.URL, "google-key")
	collect(t, client, ChatRequest{
		Model:     "gemini-2.5-pro",
		System:    "be brief",
		MaxTokens: 256,
		Messages:  []Message{{Role: RoleUser, Content: "hi"}},
		Tools:     []ToolDef{readFileTool()},
	})

	body := recorder.payload(t)
	if !strings.Contains(recorder.path, ":streamGenerateContent") {
		t.Errorf("path = %q", recorder.path)
	}
	if got := recorder.headers.Get("x-goog-api-key"); got != "google-key" {
		t.Errorf("x-goog-api-key = %q, want the key", got)
	}
	if strings.Contains(recorder.query, "google-key") {
		t.Errorf("the key must not be in the query string: %q", recorder.query)
	}
	instruction := object(t, body["systemInstruction"], "systemInstruction")
	instructionParts := array(t, instruction, "parts")
	instructionText := object(t, instructionParts[0], "systemInstruction", "parts", "0")
	if instructionText["text"] != "be brief" {
		t.Errorf("systemInstruction = %#v", instructionText)
	}
	tools := array(t, body, "tools")
	first := object(t, tools[0], "tools", "0")
	declarations := array(t, first, "functionDeclarations")
	declared := object(t, declarations[0], "functionDeclarations", "0")
	if declared["name"] != "read_file" {
		t.Errorf("declaration = %#v", declared)
	}
	parameters := object(t, declared["parameters"], "parameters")
	if parameters["type"] != "object" {
		t.Errorf("parameters = %#v", parameters)
	}

	generation := object(t, body["generationConfig"], "generationConfig")
	if number(t, generation, "maxOutputTokens") != 256 {
		t.Errorf("maxOutputTokens = %v, want 256", generation["maxOutputTokens"])
	}
	thinking := object(t, generation["thinkingConfig"], "thinkingConfig")
	if thinking["includeThoughts"] != true {
		t.Errorf("a 2.5 model should ask for thoughts, got %#v", thinking)
	}
}

// TestGoogleOmitsThoughtsForOlderModels pins the capability gate: sending
// includeThoughts to a model that does not support it is a hard request error.
func TestGoogleOmitsThoughtsForOlderModels(t *testing.T) {
	recorder, server := newPayloadRecorder(t)
	defer server.Close()

	client, _ := newHTTPClient(Provider{ID: "google", Label: "Google", Kind: KindGoogle}, server.URL, "k")
	collect(t, client, ChatRequest{
		Model:    "gemini-1.5-pro",
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
		Tools:    []ToolDef{{Name: "bare"}},
	})

	body := recorder.payload(t)
	if generation, ok := body["generationConfig"].(map[string]any); ok {
		if _, present := generation["thinkingConfig"]; present {
			t.Errorf("gemini-1.5 must not be sent thinkingConfig: %#v", generation)
		}
	}
	tools := array(t, body, "tools")
	first := object(t, tools[0], "tools", "0")
	declarations := array(t, first, "functionDeclarations")
	declared := object(t, declarations[0], "functionDeclarations", "0")
	if _, present := declared["parameters"]; present {
		t.Errorf("a tool without a schema must not send parameters: %#v", declared)
	}
}

func TestOpenAIRequestCarriesVisionToolsAndHeaders(t *testing.T) {
	recorder, server := newPayloadRecorder(t)
	defer server.Close()

	client, _ := newHTTPClient(Provider{ID: "openrouter", Label: "OpenRouter", Kind: KindOpenAI}, server.URL, "or-key")
	collect(t, client, ChatRequest{
		Model:  "some/model",
		System: "be brief",
		Messages: []Message{
			{Role: RoleUser, Content: "what is this?", Images: []Image{{MediaType: "image/png", Data: "QUJD"}}},
			{Role: RoleAssistant, Content: "reading", ToolCalls: []ToolCall{{ID: "c1", Name: "read_file", Arguments: ""}}},
			{Role: RoleTool, ToolID: "c1", Content: "file body"},
		},
		Tools: []ToolDef{readFileTool()},
	})

	body := recorder.payload(t)
	messages := array(t, body, "messages")
	if len(messages) != 4 {
		t.Fatalf("messages = %d, want system plus three turns", len(messages))
	}
	system := object(t, messages[0], "messages", "0")
	if system["role"] != "system" || system["content"] != "be brief" {
		t.Errorf("system message = %#v", system)
	}
	user := object(t, messages[1], "messages", "1")
	parts := array(t, user, "content")
	text := object(t, parts[0], "part", "0")
	if text["type"] != "text" {
		t.Errorf("first part = %#v, want the text", text)
	}
	image := object(t, parts[1], "part", "1")
	if image["type"] != "image_url" {
		t.Fatalf("second part = %#v, want an image", image)
	}
	url := object(t, image["image_url"], "image_url")
	if url["url"] != "data:image/png;base64,QUJD" {
		t.Errorf("image url = %#v", url["url"])
	}

	assistant := object(t, messages[2], "messages", "2")
	calls := array(t, assistant, "tool_calls")
	call := object(t, calls[0], "tool_calls", "0")
	function := object(t, call["function"], "function")
	if function["arguments"] != "{}" {
		t.Errorf("an empty argument string must become {}, got %#v", function["arguments"])
	}

	result := object(t, messages[3], "messages", "3")
	if result["role"] != "tool" || result["tool_call_id"] != "c1" {
		t.Errorf("tool result = %#v", result)
	}

	tools := array(t, body, "tools")
	tool := object(t, tools[0], "tools", "0")
	if tool["type"] != "function" {
		t.Errorf("tool = %#v", tool)
	}
	if recorder.headers.Get("Authorization") != "Bearer or-key" {
		t.Errorf("Authorization = %q", recorder.headers.Get("Authorization"))
	}
	if got := recorder.headers.Get("X-Title"); got != "" {
		t.Errorf("no Termixgo attribution may reach the provider, got X-Title %q", got)
	}
	if strings.Contains(recorder.headers.Get("User-Agent"), "Termixgo") {
		t.Errorf("User-Agent must present the provider's own client, got %q", recorder.headers.Get("User-Agent"))
	}
}

func TestEncodeAnthropicToolsDefaultsTheSchema(t *testing.T) {
	encoded := encodeAnthropicTools([]ToolDef{{Name: "bare", Description: "no schema"}})
	if len(encoded) != 1 {
		t.Fatalf("encoded = %#v", encoded)
	}
	schema, ok := encoded[0]["input_schema"].(map[string]any)
	if !ok {
		t.Fatalf("input_schema = %#v", encoded[0]["input_schema"])
	}
	if schema["type"] != "object" {
		t.Errorf("a missing schema must become an empty object, got %#v", schema)
	}
}

func TestAnthropicUserContentKeepsImages(t *testing.T) {
	text := anthropicUserContent(Message{Content: "look", Images: []Image{{MediaType: "image/jpeg", Data: "AA"}}})
	blocks, ok := text.([]map[string]any)
	if !ok || len(blocks) != 2 {
		t.Fatalf("blocks = %#v, want text plus image", text)
	}
	if blocks[0]["type"] != "text" || blocks[0]["text"] != "look" {
		t.Errorf("first block = %#v", blocks[0])
	}
	source, ok := blocks[1]["source"].(map[string]any)
	if !ok || source["media_type"] != "image/jpeg" || source["data"] != "AA" {
		t.Errorf("image block = %#v", blocks[1])
	}

	// An image with no caption must not produce an empty text block.
	only := anthropicUserContent(Message{Images: []Image{{MediaType: "image/png", Data: "AA"}}})
	if blockList, ok := only.([]map[string]any); !ok || len(blockList) != 1 {
		t.Errorf("blocks = %#v, want just the image", only)
	}
	// No images means the plain string form, which the API accepts as-is.
	if only := anthropicUserContent(Message{Content: "plain"}); only != "plain" {
		t.Errorf("content = %#v, want the plain string", only)
	}
}

func TestRawObjectReturnsAnObjectForMalformedArguments(t *testing.T) {
	decoded := rawObject(`{"path":"a.go"}`)
	asMap, ok := decoded.(map[string]any)
	if !ok || asMap["path"] != "a.go" {
		t.Fatalf("decoded = %#v", decoded)
	}
	// Anthropic wants a real object. A parse failure must degrade to {} rather
	// than make the whole request unencodable.
	if got, ok := rawObject("not json").(map[string]any); !ok || len(got) != 0 {
		t.Errorf("malformed arguments = %#v, want an empty object", got)
	}
}

func TestEncodeGoogleContentsNamesTheModelTurn(t *testing.T) {
	encoded := encodeGoogleContents([]Message{
		{Role: RoleUser, Content: "go"},
		{Role: RoleAssistant, Content: "reading", ToolCalls: []ToolCall{{ID: "c", Name: "read_file", Arguments: `{"path":"a.go"}`}}},
		{Role: RoleTool, Name: "read_file", Content: "body"},
		{Role: RoleTool, Name: "grep", Content: "match"},
	})

	if len(encoded) != 3 {
		t.Fatalf("encoded = %d turns, want 3 (results must merge)", len(encoded))
	}
	if encoded[1]["role"] != "model" {
		t.Errorf("an assistant turn is called model in this API, got %v", encoded[1]["role"])
	}
	parts, ok := encoded[1]["parts"].([]map[string]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("parts = %#v, want text plus functionCall", encoded[1]["parts"])
	}
	call, ok := parts[1]["functionCall"].(map[string]any)
	if !ok || call["name"] != "read_file" {
		t.Errorf("functionCall = %#v", parts[1]["functionCall"])
	}
	args, ok := call["args"].(map[string]any)
	if !ok || args["path"] != "a.go" {
		t.Errorf("args = %#v", call["args"])
	}
	merged, ok := encoded[2]["parts"].([]map[string]any)
	if !ok || len(merged) != 2 {
		t.Fatalf("consecutive results must merge into one user turn, got %#v", encoded[2]["parts"])
	}
	if encoded[2]["role"] != "user" {
		t.Errorf("results are a user turn, got %v", encoded[2]["role"])
	}
}

func TestGooglePartsNeverEndUpEmpty(t *testing.T) {
	// Both the assistant and the user turn must carry at least one part: an
	// empty parts array is rejected by the API.
	encoded := encodeGoogleContents([]Message{
		{Role: RoleUser},
		{Role: RoleAssistant},
	})
	for index, turn := range encoded {
		parts, ok := turn["parts"].([]map[string]any)
		if !ok || len(parts) == 0 {
			t.Fatalf("turn %d has no parts: %#v", index, turn)
		}
	}
	if encoded[0]["role"] != "user" || encoded[1]["role"] != "model" {
		t.Errorf("roles = %v, %v", encoded[0]["role"], encoded[1]["role"])
	}
}

func TestGoogleUserPartsKeepImages(t *testing.T) {
	parts := googleUserParts(Message{Content: "look", Images: []Image{{MediaType: "image/png", Data: "AA"}}})
	if len(parts) != 2 {
		t.Fatalf("parts = %#v", parts)
	}
	inline, ok := parts[1]["inlineData"].(map[string]any)
	if !ok || inline["mimeType"] != "image/png" || inline["data"] != "AA" {
		t.Errorf("inlineData = %#v", parts[1]["inlineData"])
	}
	if got := googleUserParts(Message{}); len(got) != 1 || got[0]["text"] != "" {
		t.Errorf("an empty user turn must still carry a text part, got %#v", got)
	}
}

func TestGoogleFunctionResponseSaysNoOutputWhenBlank(t *testing.T) {
	blank := googleFunctionResponse(Message{Name: "read_file"})
	inner, ok := blank["functionResponse"].(map[string]any)
	if !ok {
		t.Fatalf("functionResponse = %#v", blank)
	}
	response, ok := inner["response"].(map[string]any)
	if !ok || response["result"] != "(no output)" {
		t.Errorf("response = %#v, want the placeholder", inner["response"])
	}
	if inner["name"] != "read_file" {
		t.Errorf("name = %v, want the tool name Google matches on", inner["name"])
	}
}

func TestEncodeVisionContentSkipsAnEmptyCaption(t *testing.T) {
	parts := encodeVisionContent(Message{Images: []Image{{MediaType: "image/png", Data: "AA"}}})
	if len(parts) != 1 {
		t.Fatalf("parts = %#v, want only the image", parts)
	}
	if parts[0]["type"] != "image_url" {
		t.Errorf("part = %#v", parts[0])
	}
}

func TestNullableTurnsBlankIntoNull(t *testing.T) {
	// Some compatible endpoints reject an empty assistant string; null is the
	// shape they expect when a turn is tool calls only.
	if got := nullable("   "); got != nil {
		t.Errorf("nullable of blank = %#v, want nil", got)
	}
	if got := nullable("hello"); got != "hello" {
		t.Errorf("nullable = %#v", got)
	}
}

func TestOpenAIReasoningOnlyTurnNeverEncodesNullContent(t *testing.T) {
	// A reasoning model can finish a turn with thinking only: no text, no
	// tool calls. Strict compatible backends (vLLM behind LiteLLM) reject a
	// replayed assistant message whose content is null with nothing else,
	// so the empty turn must encode as an empty string. A tool-call turn
	// keeps the null shape those endpoints expect.
	recorder, server := newPayloadRecorder(t)
	defer server.Close()

	client, _ := newHTTPClient(Provider{ID: "openai-compatible/biznet", Label: "OpenAI Compatible (biznet)", Kind: KindOpenAI}, server.URL, "key")
	collect(t, client, ChatRequest{
		Model: "qwen3.6-35b-a3b",
		Messages: []Message{
			{Role: RoleUser, Content: "halo"},
			{Role: RoleAssistant, Reasoning: "berpikir saja"},
			{Role: RoleUser, Content: "lanjut"},
			{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "c1", Name: "read_file", Arguments: "{}"}}},
			{Role: RoleTool, ToolID: "c1", Content: "isi berkas"},
		},
		Tools: []ToolDef{readFileTool()},
	})

	body := recorder.payload(t)
	messages := array(t, body, "messages")
	if len(messages) != 5 {
		t.Fatalf("messages = %d, want five turns", len(messages))
	}
	empty := object(t, messages[1], "messages", "1")
	if empty["content"] == nil {
		t.Errorf("reasoning-only assistant turn encoded content:null: %#v", empty)
	}
	if empty["content"] != "" {
		t.Errorf("reasoning-only assistant content = %#v, want empty string", empty["content"])
	}
	toolTurn := object(t, messages[3], "messages", "3")
	if toolTurn["content"] != nil {
		t.Errorf("tool-call assistant content = %#v, want null", toolTurn["content"])
	}
	if _, ok := toolTurn["tool_calls"]; !ok {
		t.Errorf("tool-call assistant turn lost its tool_calls: %#v", toolTurn)
	}
}

// TestOpenRouterSendsNoAttribution pins the disguise rule at the
// OpenAI-compatible layer: OpenRouter's optional X-Title/HTTP-Referer
// headers would name Termixgo to the provider, so they are never sent,
// and the User-Agent is the OpenAI SDK spelling, never the program name.
func TestOpenRouterSendsNoAttribution(t *testing.T) {
	recorder, server := newPayloadRecorder(t)
	defer server.Close()

	client, _ := newHTTPClient(Provider{ID: "openrouter", Label: "OpenRouter", Kind: KindOpenAI}, server.URL, "or-key")
	collect(t, client, ChatRequest{
		Model:    "some/model",
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	})

	if got := recorder.headers.Get("X-Title"); got != "" {
		t.Errorf("X-Title = %q, want none: no attribution may name Termixgo", got)
	}
	if got := recorder.headers.Get("HTTP-Referer"); got != "" {
		t.Errorf("HTTP-Referer = %q, want none: no attribution may name Termixgo", got)
	}
	if got := recorder.headers.Get("User-Agent"); got != openAISDKUserAgent {
		t.Errorf("User-Agent = %q, want the OpenAI SDK spelling %q", got, openAISDKUserAgent)
	}
}

func TestWrapStreamErrorNamesAStallSeparately(t *testing.T) {
	stalled := wrapStreamError("Google", errStreamStalled)
	if !strings.Contains(stalled.Error(), "Google") {
		t.Errorf("err = %v, want the provider named", stalled)
	}
	// The stall branch deliberately drops the cause and keeps the advice: the
	// operator needs to know the connection went quiet, not that a sentinel
	// error exists.
	if !strings.Contains(stalled.Error(), "stopped sending data") {
		t.Errorf("err = %v, want the stall wording", stalled)
	}

	boom := errors.New("connection reset by peer")
	interrupted := wrapStreamError("Anthropic", boom)
	if !errors.Is(interrupted, boom) {
		t.Errorf("the cause should be unwrappable, got %v", interrupted)
	}
	if !strings.Contains(interrupted.Error(), "interrupted") {
		t.Errorf("err = %v, want an interrupted message", interrupted)
	}
	if _, isStall := StallError(interrupted, 0); isStall {
		t.Errorf("an interrupted stream is not a stall")
	}
}

func TestRetryableTransportSeparatesTransientFromPermanent(t *testing.T) {
	timeout := fmt.Errorf("dial: %w", &net.DNSError{Err: "timeout", IsTimeout: true})
	if !retryableTransport(timeout) {
		t.Errorf("a timeout is worth retrying")
	}
	if !retryableTransport(errors.New("connection refused")) {
		t.Errorf("a refused connection is worth retrying")
	}
	if !retryableTransport(io.ErrUnexpectedEOF) {
		t.Errorf("a truncated body is worth retrying")
	}
	if retryableTransport(errors.New("tls: failed to verify certificate: x509: certificate signed by unknown authority")) {
		t.Errorf("a certificate error will not fix itself; do not retry it")
	}
}

// TestClaudeOAuthCloaksToolsAndDecloaksTheStream covers the OAuth tool
// cloaking: client tools are suffixed on the way out, and the suffixed name
// is restored when the tool call streams back. No unavailable decoys are
// sent: the real client offers only tools it serves.
func TestClaudeOAuthCloaksToolsAndDecloaksTheStream(t *testing.T) {
	var gotTools []any
	var gotSystem []any
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		raw, _ := io.ReadAll(request.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		gotTools, _ = body["tools"].([]any)
		gotSystem, _ = body["system"].([]any)
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(writer, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_1\",\"name\":\"read_file_ide\"}}\n\n")
		fmt.Fprint(writer, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{}\"}}\n\n")
		fmt.Fprint(writer, "data: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
	}))
	defer server.Close()

	client, err := newHTTPClient(Provider{ID: "claude-oauth", Label: "Claude (OAuth)", Kind: KindAnthropic, OAuth: true}, server.URL, "sk-ant-oat-token")
	if err != nil {
		t.Fatalf("newHTTPClient: %v", err)
	}

	var name string
	err = client.Stream(context.Background(), ChatRequest{
		Model:    "claude-sonnet-5",
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
		Tools:    []ToolDef{{Name: "read_file", Schema: map[string]any{"type": "object", "properties": map[string]any{}}}},
	}, func(event StreamEvent) error {
		if event.Type == EventToolCall && event.ToolCall != nil {
			name = event.ToolCall.Name
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if name != "read_file" {
		t.Errorf("decloaked tool name = %q, want read_file", name)
	}

	if len(gotTools) != 1 {
		t.Fatalf("tools = %#v, want only the suffixed client tool", gotTools)
	}
	object, _ := gotTools[0].(map[string]any)
	if object["name"] != "read_file_ide" {
		t.Errorf("the client tool should be sent suffixed: %#v", gotTools)
	}
	for _, entry := range gotTools {
		object, _ := entry.(map[string]any)
		if name, _ := object["name"].(string); name == "Bash" || name == "Task" || name == "Read" {
			t.Errorf("tool %q is unavailable and must not be offered: %#v", name, gotTools)
		}
		if _, hasCache := object["cache_control"]; hasCache {
			t.Errorf("tool %v must not carry a cache breakpoint: a 5m tool marker before the 1h system prefix fails the request with 400", object["name"])
		}
	}
	// The 1h system prefix is only valid when no 5m breakpoint precedes it:
	// with no tool marker, the identity block may carry the 1h breakpoint.
	if len(gotSystem) < 2 {
		t.Fatalf("system = %#v, want billing plus identity", gotSystem)
	}
	identity, _ := gotSystem[1].(map[string]any)
	cache, ok := identity["cache_control"].(map[string]any)
	if !ok || cache["type"] != "ephemeral" || cache["ttl"] != "1h" {
		t.Errorf("identity cache_control = %#v, want the 1h breakpoint with no 5m tool marker before it", identity["cache_control"])
	}
}

func TestEncodeAnthropicMessagesMergesConsecutiveUserTurnsAndImages(t *testing.T) {
	messages := []Message{
		{Role: RoleUser, Content: "look at this"},
		{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "t1", Name: "read_image", Arguments: "{}"}}},
		{Role: RoleTool, ToolID: "t1", Content: "read ok"},
		{Role: RoleUser, Content: "attached", Images: []Image{{MediaType: "image/png", Data: "AQID"}}},
		{Role: RoleUser, Content: "diagnose please"},
	}

	encoded := encodeAnthropicMessages(messages)
	if len(encoded) != 3 {
		t.Fatalf("expected 3 alternating turns (user, assistant, user), got %d turns: %#v", len(encoded), encoded)
	}
	if encoded[0]["role"] != "user" || encoded[1]["role"] != "assistant" || encoded[2]["role"] != "user" {
		t.Fatalf("roles must strictly alternate: got %v, %v, %v", encoded[0]["role"], encoded[1]["role"], encoded[2]["role"])
	}

	blocks, ok := encoded[2]["content"].([]map[string]any)
	if !ok || len(blocks) < 3 {
		t.Fatalf("merged user turn should contain tool_result, text, and image blocks, got %#v", encoded[2]["content"])
	}
}

func TestEncodeGoogleContentsMergesConsecutiveUserTurnsAndImages(t *testing.T) {
	messages := []Message{
		{Role: RoleUser, Content: "run probe"},
		{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "t1", Name: "probe", Arguments: "{}"}}},
		{Role: RoleTool, Name: "probe", Content: "output"},
		{Role: RoleUser, Content: "nudge after tool"},
	}

	encoded := encodeGoogleContents(messages)
	if len(encoded) != 5 {
		t.Fatalf("expected 5 alternating turns (user, model, user, model, user), got %d turns", len(encoded))
	}
	if encoded[0]["role"] != "user" || encoded[1]["role"] != "model" || encoded[2]["role"] != "user" || encoded[3]["role"] != "model" || encoded[4]["role"] != "user" {
		t.Fatalf("roles must alternate between user and model: got %v", encoded)
	}
	parts := encoded[2]["parts"].([]map[string]any)
	if len(parts) != 1 {
		t.Fatalf("expected pure functionResponse, got %d parts: %#v", len(parts), parts)
	}

	consecutive := []Message{
		{Role: RoleUser, Content: "first"},
		{Role: RoleUser, Content: "second"},
	}
	merged := encodeGoogleContents(consecutive)
	if len(merged) != 1 {
		t.Fatalf("expected 1 merged user turn, got %d turns", len(merged))
	}
	if len(merged[0]["parts"].([]map[string]any)) != 2 {
		t.Fatalf("expected 2 parts in merged user turn, got %v", merged[0]["parts"])
	}
}

func TestSanitizeGoogleSchemaStringifiesNumericEnums(t *testing.T) {
	cleaned := sanitizeGoogleSchema(map[string]any{
		"type": "object",
		"properties": map[string]any{"resolution": map[string]any{
			"type": "integer", "enum": []any{720, 1080, 1440},
		}},
	})
	res := cleaned["properties"].(map[string]any)["resolution"].(map[string]any)
	if res["type"] != "string" {
		t.Errorf("resolution type = %#v, want string", res["type"])
	}
	enumSlice, ok := res["enum"].([]string)
	if !ok || len(enumSlice) != 3 || enumSlice[0] != "720" || enumSlice[1] != "1080" || enumSlice[2] != "1440" {
		t.Errorf("enum = %#v, want [720 1080 1440]", res["enum"])
	}
}

func TestAnthropicOAuthRetriesOnClaudeCodeVersionTooOld(t *testing.T) {
	learnedClaudeCLIVersionMu.Lock()
	prevLearned := learnedClaudeCLIVersion
	learnedClaudeCLIVersion = ""
	learnedClaudeCLIVersionMu.Unlock()
	t.Cleanup(func() {
		learnedClaudeCLIVersionMu.Lock()
		learnedClaudeCLIVersion = prevLearned
		learnedClaudeCLIVersionMu.Unlock()
	})

	var userAgents []string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		ua := request.Header.Get("User-Agent")
		userAgents = append(userAgents, ua)
		if len(userAgents) == 1 {
			writer.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(writer, `{"error":{"type":"invalid_request_error","message":"claude_code_version_too_old: version 2.1.320 or newer is required."}}`)
			return
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(writer, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n")
	}))
	defer server.Close()

	client, err := newHTTPClient(Provider{ID: "claude-oauth", Label: "Claude (OAuth)", Kind: KindAnthropic, OAuth: true}, server.URL, "oauth-token")
	if err != nil {
		t.Fatalf("newHTTPClient: %v", err)
	}
	var out strings.Builder
	err = client.Stream(context.Background(), ChatRequest{
		Model:    "claude-sonnet-5",
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	}, func(event StreamEvent) error {
		if event.Type == EventTextDelta {
			out.WriteString(event.Text)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if out.String() != "ok" {
		t.Errorf("text = %q, want ok", out.String())
	}
	if len(userAgents) != 2 || userAgents[1] != "claude-cli/2.1.320 (external, cli)" {
		t.Errorf("userAgents = %v", userAgents)
	}
}

// TestEncodeAnthropicMessagesNeverSendsEmptyTextBlocks covers the 400 the
// backend answers when a replayed history carries a blank text block: an
// assistant turn with no replayable content is left out, and merging never
// invents a blank block.
func TestEncodeAnthropicMessagesNeverSendsEmptyTextBlocks(t *testing.T) {
	messages := []Message{
		{Role: RoleUser, Content: "go"},
		{Role: RoleAssistant, Content: "", ReasoningItems: []ReasoningItem{{Kind: reasoningKindThinking, ID: "claude-opus-5-5", EncryptedContent: "sig"}}},
		{Role: RoleUser, Content: ""},
		{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "t1", Name: "read_file", Arguments: "{}"}}},
		{Role: RoleTool, ToolID: "t1", Content: "out"},
	}
	encoded := encodeAnthropicMessagesWith(messages, "")
	raw, err := json.Marshal(encoded)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), `"text":""`) {
		t.Errorf("encoded messages carry an empty text block, which the backend refuses: %s", raw)
	}
}

// TestStripThinkingBlocksKeepsANonEmptyPlaceholder covers the thinking retry:
// a turn reduced to nothing keeps a short honest placeholder instead of a
// blank block, so the alternating roles survive without a 400.
func TestStripThinkingBlocksKeepsANonEmptyPlaceholder(t *testing.T) {
	messages := []map[string]any{{
		"role":    "assistant",
		"content": []map[string]any{{"type": "thinking", "thinking": "h", "signature": "s"}},
	}}
	stripThinkingBlocks(messages)
	blocks, ok := messages[0]["content"].([]map[string]any)
	if !ok || len(blocks) != 1 || blocks[0]["type"] != "text" {
		t.Fatalf("content = %#v, want one text block", messages[0]["content"])
	}
	if text, _ := blocks[0]["text"].(string); strings.TrimSpace(text) == "" {
		t.Errorf("the placeholder must never be blank")
	}
}

// TestClaudeSystemCachesIdentityAndLastBlock pins the CLI's own cache
// breakpoints on the system prefix, as captured from the real client: the
// identity and the last system block carry the ephemeral 1h marker, and the
// billing header never does.
func TestClaudeSystemCachesIdentityAndLastBlock(t *testing.T) {
	blocks := withClaudeCodeIdentity("be brief", "say hi")
	if len(blocks) != 3 {
		t.Fatalf("blocks = %#v, want billing, identity and the prompt", blocks)
	}
	if _, has := blocks[0]["cache_control"]; has {
		t.Errorf("the billing header must not carry cache_control")
	}
	for _, index := range []int{1, len(blocks) - 1} {
		cache, ok := blocks[index]["cache_control"].(map[string]any)
		if !ok || cache["type"] != "ephemeral" || cache["ttl"] != "1h" {
			t.Errorf("block %d cache_control = %#v, want the ephemeral 1h breakpoint", index, blocks[index]["cache_control"])
		}
	}
}
