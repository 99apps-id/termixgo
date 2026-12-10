package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// openAIClient speaks the chat-completions streaming protocol, which also
// covers xAI, Groq, Cerebras, DeepSeek, Mistral, Qwen, Zhipu, OpenRouter,
// LM Studio, MLX, Ollama's compatible endpoint and any custom endpoint.
type openAIClient struct{ *httpClient }

// streamOptionsProviders are the servers known to accept the OpenAI
// stream_options field. Sending it to a server that rejects unknown fields
// would fail the whole request, so the rest go without.
var streamOptionsProviders = map[string]bool{
	"openai": true, "groq": true, "cerebras": true, "deepseek": true,
	"xai": true, "xai-oauth": true, "stepfun-plan": true,
	"mistral": true, "openrouter": true, "qwen": true, "zhipu": true,
}

func (c *openAIClient) Stream(ctx context.Context, req ChatRequest, emit func(StreamEvent) error) error {
	payload := map[string]any{
		"model":    req.Model,
		"stream":   true,
		"messages": c.encodeMessages(req),
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if len(req.Tools) > 0 {
		payload["tools"] = encodeOpenAITools(req.Tools)
		payload["tool_choice"] = "auto"
	}
	// Kimi and GLM spell the same field with their own value sets, so one
	// mapping function decides the value rather than the caller.
	if value := compatibleEffort(c.info.ID, req.Effort); value != "" {
		payload["reasoning_effort"] = value
	}
	if streamOptionsProviders[c.info.ID] {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	// OpenAI routes requests that share a prompt_cache_key to the same cache,
	// which is what keeps a long session's prefix hitting. Only OpenAI itself
	// is sent the field: a compatible server that rejects unknown fields
	// would fail the request.
	if c.info.ID == "openai" {
		payload["prompt_cache_key"] = promptCacheKey(c.SessionID())
	}

	headers := map[string]string{}
	key := c.currentKey()
	if key != "" {
		headers["Authorization"] = "Bearer " + key
	}
	extraHeaders(headers, c.info.ID)

	return c.streamWithURL(ctx, c.baseURL+"/chat/completions", headers, payload, emit)
}

func (c *openAIClient) streamWithURL(ctx context.Context, url string, headers map[string]string, payload map[string]any, emit func(StreamEvent) error) error {
	response, err := c.post(ctx, url, headers, payload)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	if rl := ParseOpenAIRateLimit(response.Header); rl != nil {
		_ = emit(StreamEvent{Type: EventRateLimit, RateLimit: rl})
	}

	// A local OpenAI-compatible server sometimes ignores stream:true and
	// answers one JSON body instead. The SSE reader sees no data frames in
	// that body and the step arrives empty, which the loop files as an idle
	// model after three tries. Sniff the first bytes rather than trusting the
	// Content-Type: some servers label the body text/plain.
	buffered := bufio.NewReader(response.Body)
	if looksLikeWholeJSON(buffered) {
		return c.decodeWholeResponse(buffered, emit)
	}

	reader := newSSEReader(buffered)
	accumulator := newToolCallAccumulator()
	thinkFilter := &thinkTagFilter{}
	// A server may repeat the request-wide usage on every chunk, so the increase
	// is emitted rather than each raw report: the agent sums what it is handed,
	// and forwarding repeats charged the same tokens once per chunk.
	usage := &cumulativeUsage{}
	// emitted and reasoned separate "the model was silent" from "the model
	// worked": a content filter is a named failure, not an idle step.
	emitted := false
	reasoned := false
	finishReason := ""
	for {
		payload, err := reader.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return wrapStreamError(c.info.Label, err)
		}
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var chunk openAIChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		if message, reported := inBandError(chunk.Error); reported {
			// A frame the server meant as a failure has to end the stream as a
			// failure. It carries no choices, so ignoring it handed the agent a
			// half-finished answer and a nil error, and the operator read a
			// rejected request as the model choosing to stop early.
			return fmt.Errorf("%s stream reported an error: %s", c.info.Label, message)
		}
		if chunk.Usage != nil {
			if err := emitOpenAIUsage(chunk.Usage, usage, emit); err != nil {
				return err
			}
		}
		for _, choice := range chunk.Choices {
			if choice.FinishReason != "" {
				finishReason = choice.FinishReason
			}
			if choice.FinishReason == "length" {
				if err := emit(StreamEvent{Type: EventIncomplete, IncompleteReason: "length"}); err != nil {
					return err
				}
			}
			delta := choice.Delta
			if thinking := delta.thinking(); thinking != "" {
				reasoned = true
				if err := emit(StreamEvent{Type: EventReasoningDelta, Text: thinking}); err != nil {
					return err
				}
				if delta.Content != "" {
					emitted = true
					if err := emit(StreamEvent{Type: EventTextDelta, Text: delta.Content}); err != nil {
						return err
					}
				}
			} else if delta.Content != "" {
				emitted = true
				if err := thinkFilter.process(delta.Content, emit); err != nil {
					return err
				}
			}
			for _, call := range delta.ToolCalls {
				accumulator.add(call)
			}
			if len(delta.ToolCalls) == 0 && delta.FunctionCall != nil {
				var td openAIToolDelta
				td.Function.Name = delta.FunctionCall.Name
				td.Function.RawArgs = delta.FunctionCall.Arguments
				td.Function.Parameters = delta.FunctionCall.Parameters
				accumulator.add(td)
			}
		}
	}

	// The withheld tag head reaches the end only when the tag never closes:
	// what could have been a tag is then ordinary text, and it is reported
	// as such instead of dropped.
	if err := thinkFilter.flush(emit); err != nil {
		return err
	}

	calls := accumulator.finish()
	if len(calls) > 0 {
		emitted = true
	}
	for _, call := range calls {
		if err := emit(StreamEvent{Type: EventToolCall, ToolCall: &call}); err != nil {
			return err
		}
	}
	if !emitted && !reasoned {
		switch finishReason {
		case "content_filter":
			return fmt.Errorf("the %s endpoint blocked the response (finish reason content_filter)", c.info.Label)
		case "length":
			return fmt.Errorf("the %s endpoint hit the output token limit before writing any text", c.info.Label)
		}
	}
	return nil
}

// looksLikeWholeJSON reports whether the body starts with a JSON document
// rather than an SSE frame. A server that ignored stream:true answers the
// whole completion at once, and treating it as SSE drops every byte.
func looksLikeWholeJSON(reader *bufio.Reader) bool {
	peek, err := reader.Peek(512)
	if err != nil && len(peek) == 0 {
		return false
	}
	trimmed := bytes.TrimSpace(peek)
	if len(trimmed) == 0 {
		return false
	}
	switch trimmed[0] {
	case '{', '[':
		return !bytes.HasPrefix(trimmed, []byte("data:"))
	}
	return false
}

// openAIUsage is the usage object of one chat-completion report.
type openAIUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
	// DeepSeek reports its disk cache through these two fields instead of
	// prompt_tokens_details: prompt_cache_hit_tokens is the part served from
	// the cache at a tenth of the full input rate, prompt_cache_miss_tokens
	// the part that was not. The hit count is the cache read; the miss count
	// is already inside prompt_tokens, so recording only the hit keeps the
	// cached part priced once.
	PromptCacheHitTokens  int `json:"prompt_cache_hit_tokens"`
	PromptCacheMissTokens int `json:"prompt_cache_miss_tokens"`
}

// emitOpenAIUsage folds one usage report into the cumulative tracker and emits
// the increase.
func emitOpenAIUsage(report *openAIUsage, usage *cumulativeUsage, emit func(StreamEvent) error) error {
	cached := 0
	if report.PromptTokensDetails != nil {
		cached = report.PromptTokensDetails.CachedTokens
	}
	if report.PromptCacheHitTokens > cached {
		cached = report.PromptCacheHitTokens
	}
	reasoningTokens := 0
	if report.CompletionTokensDetails != nil {
		reasoningTokens = report.CompletionTokensDetails.ReasoningTokens
	}
	step, ok := usage.step(Usage{
		PromptTokens:     report.PromptTokens,
		CompletionTokens: report.CompletionTokens,
		TotalTokens:      report.TotalTokens,
		CacheReadTokens:  cached,
		ReasoningTokens:  reasoningTokens,
	})
	if !ok {
		return nil
	}
	return emit(StreamEvent{Type: EventUsage, Usage: &step})
}

// wholeChatCompletion is a complete chat-completion body, which a server
// returns when it ignores stream:true and replies in one JSON document.
type wholeChatCompletion struct {
	Choices []struct {
		Message struct {
			Content          string            `json:"content"`
			ReasoningContent string            `json:"reasoning_content"`
			Reasoning        string            `json:"reasoning"`
			ToolCalls        []openAIToolDelta `json:"tool_calls"`
			FunctionCall     *struct {
				Name       string          `json:"name"`
				Arguments  json.RawMessage `json:"arguments"`
				Parameters json.RawMessage `json:"parameters"`
			} `json:"function_call"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *openAIUsage    `json:"usage"`
	Error json.RawMessage `json:"error"`
}

// decodeWholeResponse turns a non-streamed chat completion into the same
// stream events the SSE path emits.
func (c *openAIClient) decodeWholeResponse(body io.Reader, emit func(StreamEvent) error) error {
	raw, err := io.ReadAll(io.LimitReader(body, 32<<20))
	if err != nil {
		return wrapStreamError(c.info.Label, err)
	}
	var decoded wholeChatCompletion
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return fmt.Errorf("%s returned a body that is neither an event stream nor a chat completion", c.info.Label)
	}
	if message, reported := inBandError(decoded.Error); reported {
		return fmt.Errorf("%s stream reported an error: %s", c.info.Label, message)
	}
	usage := &cumulativeUsage{}
	if decoded.Usage != nil {
		if err := emitOpenAIUsage(decoded.Usage, usage, emit); err != nil {
			return err
		}
	}
	emitted := false
	reasoned := false
	for _, choice := range decoded.Choices {
		message := choice.Message
		if thinking := firstNonEmpty(message.ReasoningContent, message.Reasoning); thinking != "" {
			reasoned = true
			if err := emit(StreamEvent{Type: EventReasoningDelta, Text: thinking}); err != nil {
				return err
			}
		}
		if message.Content != "" {
			emitted = true
			if err := emit(StreamEvent{Type: EventTextDelta, Text: message.Content}); err != nil {
				return err
			}
		}
		calls := message.ToolCalls
		if len(calls) == 0 && message.FunctionCall != nil && strings.TrimSpace(message.FunctionCall.Name) != "" {
			var td openAIToolDelta
			td.Function.Name = message.FunctionCall.Name
			td.Function.RawArgs = message.FunctionCall.Arguments
			td.Function.Parameters = message.FunctionCall.Parameters
			calls = []openAIToolDelta{td}
		}
		for idx, call := range calls {
			emitted = true
			name := call.resolvedName()
			arguments := call.resolvedArguments()
			if strings.TrimSpace(arguments) == "" {
				arguments = "{}"
			}
			id := call.ID
			if strings.TrimSpace(id) == "" {
				id = fmt.Sprintf("call_%d", idx)
			}
			toolCall := ToolCall{ID: id, Name: name, Arguments: arguments}
			if err := emit(StreamEvent{Type: EventToolCall, ToolCall: &toolCall}); err != nil {
				return err
			}
		}
		if !emitted && !reasoned {
			switch choice.FinishReason {
			case "content_filter":
				return fmt.Errorf("the %s endpoint blocked the response (finish reason content_filter)", c.info.Label)
			case "length":
				return fmt.Errorf("the %s endpoint hit the output token limit before writing any text", c.info.Label)
			}
		}
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// encodeMessages flattens the shared message shape into chat-completions
// messages.
//
// SystemParts, when the caller supplied them, become separate system
// messages: the static prefix first, the dynamic working plan after. OpenAI
// and the compatible backends build their prefix cache over the message list
// in order, so one system block whose tail changes on every todo update
// invalidated the whole cached prefix each step; two blocks let the static
// head stay warm while only the small dynamic tail is re-billed.
func (c *openAIClient) encodeMessages(req ChatRequest) []map[string]any {
	messages := make([]map[string]any, 0, len(req.Messages)+2)
	if len(req.SystemParts) > 0 {
		for _, part := range req.SystemParts {
			if strings.TrimSpace(part) == "" {
				continue
			}
			messages = append(messages, map[string]any{"role": "system", "content": part})
		}
	} else if strings.TrimSpace(req.System) != "" {
		messages = append(messages, map[string]any{"role": "system", "content": req.System})
	}
	for _, message := range req.Messages {
		switch message.Role {
		case RoleAssistant:
			// A reasoning-only turn stores no text. Encoding it as
			// content:null with no tool_calls is rejected by strict
			// compatible backends (vLLM answers 400 "Assistant messages
			// must contain text, reasoning content, or tool_calls"), and
			// one such turn in history then fails every later request.
			// Null is only the shape for a tool-call turn.
			entry := map[string]any{"role": "assistant", "content": message.Content}
			if len(message.ToolCalls) > 0 {
				entry["content"] = nullable(message.Content)
				calls := make([]map[string]any, 0, len(message.ToolCalls))
				for _, call := range message.ToolCalls {
					arguments := call.Arguments
					if strings.TrimSpace(arguments) == "" {
						arguments = "{}"
					}
					calls = append(calls, map[string]any{
						"id":   call.ID,
						"type": "function",
						"function": map[string]any{
							"name":      call.Name,
							"arguments": arguments,
						},
					})
				}
				entry["tool_calls"] = calls
			}
			messages = append(messages, entry)
		case RoleTool:
			messages = append(messages, map[string]any{
				"role":         "tool",
				"tool_call_id": message.ToolID,
				"content":      message.Content,
			})
		case RoleUser:
			if len(message.Images) > 0 {
				messages = append(messages, map[string]any{"role": "user", "content": encodeVisionContent(message)})
				continue
			}
			messages = append(messages, map[string]any{"role": "user", "content": message.Content})
		}
	}
	return messages
}

func encodeVisionContent(message Message) []map[string]any {
	parts := make([]map[string]any, 0, len(message.Images)+1)
	if strings.TrimSpace(message.Content) != "" {
		parts = append(parts, map[string]any{"type": "text", "text": message.Content})
	}
	for _, image := range message.Images {
		parts = append(parts, map[string]any{
			"type": "image_url",
			"image_url": map[string]any{
				"url": "data:" + image.MediaType + ";base64," + image.Data,
			},
		})
	}
	return parts
}

func encodeOpenAITools(tools []ToolDef) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		schema := tool.Schema
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        tool.Name,
				"description": tool.Description,
				"parameters":  schema,
			},
		})
	}
	return out
}

func nullable(text string) any {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return text
}

// extraHeaders adds provider-specific headers that change routing or billing.
func extraHeaders(headers map[string]string, providerID string) {
	if providerID == "openrouter" {
		headers["HTTP-Referer"] = "https://github.com/99apps-id/termixgo"
		headers["X-Title"] = "Termixgo"
	}
}

// thinkTagFilter parses inline <think>...</think> tags emitted inside content
// deltas by open-source reasoning models (e.g. DeepSeek-R1, Qwen via Ollama)
// and emits thinking tokens as EventReasoningDelta.
type thinkTagFilter struct {
	inThink bool
	// carry holds a trailing run of bytes that could be the head of a tag
	// once the next chunk lands. Tags are matched against the joined stream,
	// so a split "<thi" | "nk>" no longer ships its tail as literal text,
	// and the same holds for the closing tag: the rest of the turn is never
	// misrouted into reasoning on a chunk boundary.
	carry string
}

// thinkTagPartialMax is the longest suffix withheld for more bytes: the tag
// head plus one byte of lookahead past the longest proper prefix.
const thinkTagPartialMax = len("</think>") - 1

// thinkTagHeadSuffix reports the longest suffix of text (up to
// thinkTagPartialMax bytes) that is a proper prefix of one of the two tags.
// Those bytes await the next chunk before anything can judge them.
func thinkTagHeadSuffix(text string) string {
	for _, tag := range []string{"<think>", "</think>"} {
		max := thinkTagPartialMax
		if len(text) < max {
			max = len(text)
		}
		for size := max; size > 0; size-- {
			if strings.HasPrefix(tag, text[len(text)-size:]) {
				return text[len(text)-size:]
			}
		}
	}
	return ""
}

// thinkTagEmitHead emits everything except a withheld tag-head suffix and
// stashes the suffix in the carry buffer.
func (f *thinkTagFilter) thinkTagEmitHead(remaining string, emit func(StreamEvent) error, kind StreamEventType) error {
	head := thinkTagHeadSuffix(remaining)
	if head != "" {
		f.carry = head
		remaining = remaining[:len(remaining)-len(head)]
	}
	if remaining == "" {
		return nil
	}
	return emit(StreamEvent{Type: kind, Text: remaining})
}

func (f *thinkTagFilter) process(text string, emit func(StreamEvent) error) error {
	if text == "" && f.carry == "" {
		return nil
	}
	remaining := f.carry + text
	f.carry = ""
	for len(remaining) > 0 {
		if !f.inThink {
			idx := strings.Index(remaining, "<think>")
			if idx == -1 {
				return f.thinkTagEmitHead(remaining, emit, EventTextDelta)
			}
			if idx > 0 {
				if err := emit(StreamEvent{Type: EventTextDelta, Text: remaining[:idx]}); err != nil {
					return err
				}
			}
			f.inThink = true
			remaining = remaining[idx+len("<think>"):]
		} else {
			idx := strings.Index(remaining, "</think>")
			if idx == -1 {
				return f.thinkTagEmitHead(remaining, emit, EventReasoningDelta)
			}
			if idx > 0 {
				if err := emit(StreamEvent{Type: EventReasoningDelta, Text: remaining[:idx]}); err != nil {
					return err
				}
			}
			f.inThink = false
			remaining = remaining[idx+len("</think>"):]
		}
	}
	return nil
}

// flush releases bytes withheld in the carry buffer. Without it the last
// chunk's trailing head of a tag the stream never completed would have been
// dropped without a sound instead of reported as the text it is.
func (f *thinkTagFilter) flush(emit func(StreamEvent) error) error {
	if f.carry == "" {
		return nil
	}
	carry := f.carry
	f.carry = ""
	if f.inThink {
		return emit(StreamEvent{Type: EventReasoningDelta, Text: carry})
	}
	return emit(StreamEvent{Type: EventTextDelta, Text: carry})
}

// openAIDelta is one streamed delta. reasoning_content is DeepSeek's field,
// reasoning is OpenRouter's; both mean "thinking".
type openAIDelta struct {
	Content          string            `json:"content"`
	ReasoningContent string            `json:"reasoning_content"`
	Reasoning        string            `json:"reasoning"`
	ToolCalls        []openAIToolDelta `json:"tool_calls"`
	FunctionCall     *struct {
		Name       string          `json:"name"`
		Arguments  json.RawMessage `json:"arguments"`
		Parameters json.RawMessage `json:"parameters"`
	} `json:"function_call"`
}

func (d openAIDelta) thinking() string {
	if d.ReasoningContent != "" {
		return d.ReasoningContent
	}
	return d.Reasoning
}

type openAIToolFunctionDelta struct {
	Name       string          `json:"name"`
	Arguments  string          `json:"arguments"`
	RawArgs    json.RawMessage `json:"-"`
	Parameters json.RawMessage `json:"-"`
	Input      json.RawMessage `json:"-"`
}

func (f *openAIToolFunctionDelta) UnmarshalJSON(data []byte) error {
	var wire struct {
		Name       string          `json:"name"`
		Arguments  json.RawMessage `json:"arguments"`
		Parameters json.RawMessage `json:"parameters"`
		Input      json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	f.Name = wire.Name
	f.RawArgs = wire.Arguments
	f.Parameters = wire.Parameters
	f.Input = wire.Input
	f.Arguments = decodeRawArgumentFragment(wire.Arguments)
	return nil
}

type openAIToolDelta struct {
	Index      int                     `json:"index"`
	HasIndex   bool                    `json:"-"`
	ID         string                  `json:"id"`
	Type       string                  `json:"type"`
	Name       string                  `json:"name"`
	Arguments  json.RawMessage         `json:"arguments"`
	Parameters json.RawMessage         `json:"parameters"`
	Input      json.RawMessage         `json:"input"`
	Function   openAIToolFunctionDelta `json:"function"`
}

func (d *openAIToolDelta) UnmarshalJSON(data []byte) error {
	var wire struct {
		Index      *int                    `json:"index"`
		ID         string                  `json:"id"`
		Type       string                  `json:"type"`
		Name       string                  `json:"name"`
		Arguments  json.RawMessage         `json:"arguments"`
		Parameters json.RawMessage         `json:"parameters"`
		Input      json.RawMessage         `json:"input"`
		Function   openAIToolFunctionDelta `json:"function"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Index != nil {
		d.Index = *wire.Index
		d.HasIndex = true
	}
	d.ID = wire.ID
	d.Type = wire.Type
	d.Name = wire.Name
	d.Arguments = wire.Arguments
	d.Parameters = wire.Parameters
	d.Input = wire.Input
	d.Function = wire.Function
	return nil
}

func (d openAIToolDelta) resolvedName() string {
	if d.Function.Name != "" {
		return d.Function.Name
	}
	return d.Name
}

func (d openAIToolDelta) resolvedArguments() string {
	if d.Function.Arguments != "" {
		return d.Function.Arguments
	}
	for _, raw := range []json.RawMessage{
		d.Function.RawArgs,
		d.Function.Parameters,
		d.Function.Input,
		d.Arguments,
		d.Parameters,
		d.Input,
	} {
		if s := decodeRawArgumentFragment(raw); s != "" {
			return s
		}
	}
	return ""
}

// decodeRawArgumentFragment extracts a string fragment from a JSON value that
// may be a JSON string (standard OpenAI delta) or a direct JSON object/array
// (non-standard OpenAI-compatible gateways).
func decodeRawArgumentFragment(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	if strings.HasPrefix(trimmed, `"`) {
		var str string
		if err := json.Unmarshal(raw, &str); err == nil {
			return str
		}
	}
	return trimmed
}

type openAIChunk struct {
	Choices []struct {
		Delta        openAIDelta `json:"delta"`
		FinishReason string      `json:"finish_reason"`
	} `json:"choices"`
	// Error is kept raw on purpose. A gateway reports a failure inside a 200
	// response as a stream frame, and it does not agree on the shape: OpenRouter
	// and most inference hosts send an object, some send a bare string, and a
	// server that adds no error member sends nothing at all. Decoding it into a
	// struct would make the string form a parse failure, which is then skipped
	// exactly like the frame this is meant to catch.
	Error json.RawMessage `json:"error"`
	Usage *openAIUsage    `json:"usage"`
}

// inBandError reads the error member of a stream frame, if the frame carried
// one.
func inBandError(raw json.RawMessage) (string, bool) {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return "", false
	}
	var message struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		// Code is raw because a host may send it as a string or as a number, and
		// failing the whole decode over that would drop the message with it.
		Code json.RawMessage `json:"code"`
	}
	if json.Unmarshal([]byte(text), &message) == nil {
		joined := strings.TrimSpace(message.Message)
		if joined == "" {
			joined = text
		}
		for _, detail := range []string{message.Type, strings.Trim(string(message.Code), `"`)} {
			if trimmed := strings.TrimSpace(detail); trimmed != "" && trimmed != "null" {
				joined += " (" + trimmed + ")"
			}
		}
		return clipRunes(joined, 500), true
	}
	var plain string
	if json.Unmarshal([]byte(text), &plain) == nil && strings.TrimSpace(plain) != "" {
		return clipRunes(strings.TrimSpace(plain), 500), true
	}
	return clipRunes(text, 500), true
}
