package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

// TestProviderRequestsPresentTheVendorsOwnUserAgent pins the disguise rule:
// no provider ever receives a Termixgo User-Agent. A client without a
// captured CLI identity of its own presents that vendor's SDK spelling.
func TestProviderRequestsPresentTheVendorsOwnUserAgent(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		info  Provider
		model string
		want  string
	}{
		{"openai", Provider{ID: "openai", Label: "OpenAI", Kind: KindOpenAI}, "gpt-6-sol", openAISDKUserAgent},
		{"deepseek", Provider{ID: "deepseek", Label: "DeepSeek", Kind: KindOpenAI}, "deepseek-v4-pro", openAISDKUserAgent},
		{"anthropic api key", Provider{ID: "anthropic", Label: "Anthropic", Kind: KindAnthropic}, "claude-sonnet-5", "claude-cli/" + defaultClaudeCLIVersion + " (external, sdk-cli)"},
		{"google", Provider{ID: "google", Label: "Google Gemini", Kind: KindGoogle}, "gemini-3.8-flash", "google-genai-sdk/1.25.0 gl-go/" + runtime.Version()[2:]},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var agent string
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				agent = request.Header.Get("User-Agent")
				writer.Header().Set("Content-Type", "text/event-stream")
			}))
			defer server.Close()
			client, err := newHTTPClient(testCase.info, server.URL, "test-key")
			if err != nil {
				t.Fatalf("newHTTPClient: %v", err)
			}
			_ = client.Stream(context.Background(), ChatRequest{
				Model:    testCase.model,
				Messages: []Message{{Role: RoleUser, Content: "hi"}},
			}, func(StreamEvent) error { return nil })
			if agent != testCase.want {
				t.Errorf("User-Agent = %q, want the vendor's own %q", agent, testCase.want)
			}
			if strings.Contains(agent, "Termixgo") {
				t.Errorf("User-Agent must never name Termixgo to a provider, got %q", agent)
			}
		})
	}
}
