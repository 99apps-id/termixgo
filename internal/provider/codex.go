package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
)

// codexCLIVersion is the Codex CLI release whose identity the ChatGPT backend
// expects. It gates access to the newer models, so it is sent in both the
// User-Agent and the version header. 0.179.0 is the latest published @openai/codex
// (17 December 2026); the installed CLI's exec request was captured on a local
// endpoint and carries the same body fields and header set as 0.174.0 apart
// from the version-bearing values and the exec-mode originator.
const codexCLIVersion = "0.179.0"

// codexClient speaks the Responses API served by the ChatGPT backend for a
// Codex login. It is not chat-completions: the request carries input items and
// the stream is a typed event feed, so it needs its own encoder and decoder.
type codexClient struct {
	*httpClient

	threadMu sync.Mutex
	thread   string
}

// threadID is the conversation id the Codex client puts on its session and
// thread headers, one UUID for the life of the client so the backend sees one
// conversation instead of a new one per step.
func (c *codexClient) threadID() string {
	c.threadMu.Lock()
	defer c.threadMu.Unlock()
	if c.thread == "" {
		c.thread = uuidV7()
	}
	return c.thread
}

func (c *codexClient) Stream(ctx context.Context, req ChatRequest, emit func(StreamEvent) error) error {
	input := encodeResponsesInput(req)
	// The Responses API takes one instructions string, so the parts are joined
	// in order. The static prefix still leads, which is the part a prefix
	// cache keys on; only the small dynamic tail changes between steps.
	instructions := strings.TrimSpace(req.System)
	if len(req.SystemParts) > 0 {
		instructions = strings.TrimSpace(joinSystemParts(req.SystemParts))
	}
	var tools []map[string]any
	if len(req.Tools) > 0 {
		tools = encodeResponsesTools(req.Tools)
	}
	payload := map[string]any{
		"model":  req.Model,
		"stream": true,
		"store":  false,
		"input":  input,
	}
	if instructions != "" {
		payload["instructions"] = instructions
	}
	if len(tools) > 0 {
		payload["tools"] = tools
		payload["tool_choice"] = "auto"
	}
	// The reasoning controls travel as one object, the shape the reference
	// client sends: the effort level, plus the summary request that makes
	// the model's thinking stream back as summary deltas. Without the
	// summary a reasoning step can arrive with no visible output at all and
	// read as an idle step to the agent loop. The encrypted-content include
	// is what lets the next step hand this step's reasoning items back,
	// which a store: false backend cannot fetch on its own. A lite model
	// rejects this arrangement and is rewritten by applyResponsesLite
	// instead, so the two shapes must not both be written.
	//
	// PlainReasoning is the fallback shape. The agent loop asks for it after
	// the backend cut a step at its output limit without returning any text,
	// tool call or reasoning summary, which is what a model that cannot carry
	// the summary does: it spends the whole output budget on reasoning and
	// hands back an empty step every time. Repeating that request would be cut
	// identically, so the retry keeps the effort but drops the summary and the
	// include. The effort stays inside the reasoning object: this backend
	// rejects the older top-level reasoning_effort spelling.
	if !isCodexResponsesLiteModel(req.Model) {
		if req.PlainReasoning {
			reasoning := map[string]any{}
			if effort := compatibleEffortFor(c.info.ID, req.Model, req.Effort); effort != "" {
				reasoning["effort"] = effort
			}
			if len(reasoning) > 0 {
				payload["reasoning"] = reasoning
			}
		} else {
			reasoning := map[string]any{"summary": "auto"}
			if effort := compatibleEffortFor(c.info.ID, req.Model, req.Effort); effort != "" {
				reasoning["effort"] = effort
			}
			payload["reasoning"] = reasoning
			payload["include"] = []string{"reasoning.encrypted_content"}
		}
	}
	if isCodexResponsesLiteModel(req.Model) {
		applyResponsesLite(payload, input, tools, instructions, codexEffort(req.Model, req.Effort))
	}

	key := c.currentKey()
	thread := c.threadID()
	turn := uuidV7()
	turnMetadata := codexTurnMetadata(thread, turn)
	headers := map[string]string{
		"Authorization": "Bearer " + key,
		"Accept":        "text/event-stream",
		"Originator":    codexOriginator,
		"User-Agent":    codexUserAgent(),
		"Version":       codexCLIVersion,
		"Session-Id":    thread,
		"Thread-Id":     thread,
		// The client names each request, which the backend logs beside the
		// turn metadata below.
		"X-Client-Request-Id":   thread,
		"X-Codex-Window-Id":     thread + ":0",
		"X-Codex-Turn-Metadata": turnMetadata,
		// The working Termigo desktop client sends this on every ChatGPT
		// request. Without it the backend answers some of the catalogue's
		// models (a reserve id, a virtual review id) with an incomplete
		// response carrying zero output tokens, while the same request with
		// the header answers normally.
		"OpenAI-Beta": "responses=experimental",
	}
	if isCodexResponsesLiteModel(req.Model) {
		headers["X-Openai-Internal-Codex-Responses-Lite"] = "true"
	}
	if strings.TrimSpace(c.accountID) != "" {
		headers["ChatGPT-Account-ID"] = c.accountID
	}

	// The reference client keys the backend's prompt cache on the
	// conversation, which keeps a long session's prefix on one cache. A
	// backend that refuses the field gets the request again without it.
	payload["prompt_cache_key"] = thread
	// client_metadata repeats the ids and the turn metadata of the headers in the
	// body, which is where the reference client puts them too.
	payload["client_metadata"] = codexClientMetadata(thread, turn, turnMetadata)
	response, err := c.post(ctx, c.baseURL+"/responses", headers, payload)
	// A field the backend refuses by name is dropped and the request repeated, so
	// an optional identity field can never cost the turn.
	for _, field := range []string{"prompt_cache_key", "client_metadata"} {
		if err != nil && rejectsField(err, field) {
			delete(payload, field)
			response, err = c.post(ctx, c.baseURL+"/responses", headers, payload)
		}
	}
	if err != nil {
		return err
	}
	defer response.Body.Close()

	if rl := ParseOpenAIRateLimit(response.Header); rl != nil {
		_ = emit(StreamEvent{Type: EventRateLimit, RateLimit: rl})
	}
	return decodeResponsesStream(c.info.Label, response.Body, withResponseToolNames(req.Tools, emit))
}

// decodeResponsesStream turns the OpenAI Responses event feed into StreamEvents.
// The Codex client and the Copilot /responses route share it.
func decodeResponsesStream(label string, body io.Reader, emit func(StreamEvent) error) error {
	reader := newSSEReader(body)
	usage := &cumulativeUsage{}
	// Muse finalizes a function call's arguments in a dedicated
	// response.function_call_arguments.done event, and the output_item.done
	// item can carry them empty. Track the arguments per item id so the tool
	// call is emitted with the full JSON; a blank string stored in history is
	// replayed as an invalid `arguments` and Meta rejects the next turn with
	// HTTP 400.
	finalArgs := map[string]string{}
	deltaArgs := map[string]*strings.Builder{}
	for {
		payload, err := reader.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return wrapStreamError(label, err)
		}
		if strings.TrimSpace(payload) == "" {
			continue
		}
		var event responsesEvent
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			continue
		}
		switch event.Type {
		case "response.output_text.delta":
			if event.Delta != "" {
				if err := emit(StreamEvent{Type: EventTextDelta, Text: event.Delta}); err != nil {
					return err
				}
			}
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			if event.Delta != "" {
				if err := emit(StreamEvent{Type: EventReasoningDelta, Text: event.Delta}); err != nil {
					return err
				}
			}
		case "response.function_call_arguments.delta":
			if event.ItemID != "" && event.Delta != "" {
				if deltaArgs[event.ItemID] == nil {
					deltaArgs[event.ItemID] = &strings.Builder{}
				}
				deltaArgs[event.ItemID].WriteString(event.Delta)
			}
		case "response.function_call_arguments.done":
			if event.ItemID != "" {
				args := event.Arguments
				if strings.TrimSpace(args) == "" {
					if b := deltaArgs[event.ItemID]; b != nil {
						args = b.String()
					}
				}
				finalArgs[event.ItemID] = args
			}
		case "response.output_item.done":
			// A reasoning item is kept whole: with store: false the backend
			// cannot look its own reasoning back up, so the loop stores the
			// item and the encoder hands it back on the next step.
			if event.Item != nil && event.Item.Type == "reasoning" {
				item := ReasoningItem{ID: event.Item.ID, EncryptedContent: event.Item.EncryptedContent}
				for _, part := range event.Item.Summary {
					item.Summary = append(item.Summary, part.Text)
				}
				if err := emit(StreamEvent{Type: EventReasoningItem, ReasoningItem: &item}); err != nil {
					return err
				}
			}
			if event.Item != nil && event.Item.Type == "function_call" && event.Item.Name != "" {
				arguments := event.Item.Arguments
				if strings.TrimSpace(arguments) == "" {
					if id := event.Item.ID; id != "" {
						if args, ok := finalArgs[id]; ok && strings.TrimSpace(args) != "" {
							arguments = args
						} else if b := deltaArgs[id]; b != nil {
							arguments = b.String()
						}
					}
				}
				// A namespaced tool call may carry the namespace in a
				// separate field, so the bare name would resolve to an
				// unknown tool. Join them: muse + read_file.
				name := event.Item.Name
				if event.Item.Namespace != "" {
					name = event.Item.Namespace + "." + name
				}
				call := ToolCall{ID: event.Item.CallID, Name: name, Arguments: arguments}
				if err := emit(StreamEvent{Type: EventToolCall, ToolCall: &call}); err != nil {
					return err
				}
			}
		case "response.completed", "response.incomplete":
			// An incomplete response still bills, so its usage is harvested
			// below like a completed one; but it is not a finished step. It
			// means the backend cut the generation off. A cut at the output
			// ceiling (max_output_tokens) is reported as an EventIncomplete
			// after the usage so the loop can continue the truncated step
			// from its partial output; any other reason (a content filter)
			// still ends the stream in an error naming the reason instead
			// of looking like a model that silently produced nothing,
			// which the agent loop would count as an idle step.
			if event.Response != nil && event.Response.Usage != nil {
				raw := event.Response.Usage
				var cached, reasoning int
				if raw.InputTokensDetails != nil {
					cached = raw.InputTokensDetails.CachedTokens
				}
				if raw.OutputTokensDetails != nil {
					reasoning = raw.OutputTokensDetails.ReasoningTokens
				}
				if step, ok := usage.step(Usage{
					PromptTokens:     raw.InputTokens,
					CompletionTokens: raw.OutputTokens,
					TotalTokens:      raw.TotalTokens,
					CacheReadTokens:  cached,
					ReasoningTokens:  reasoning,
				}); ok {
					if err := emit(StreamEvent{Type: EventUsage, Usage: &step}); err != nil {
						return err
					}
				}
			}
			if event.Type == "response.incomplete" {
				reason := "unspecified"
				if event.Response != nil && event.Response.IncompleteDetails != nil && event.Response.IncompleteDetails.Reason != "" {
					reason = event.Response.IncompleteDetails.Reason
				}
				if reason == "max_output_tokens" {
					// The backend's own per-response output ceiling cut
					// the generation; neither client sets that ceiling, so
					// a reasoning-heavy step can hit it on a healthy run.
					// The partial step stays valid: report it and let the
					// loop continue from what arrived instead of failing
					// the whole run.
					if err := emit(StreamEvent{Type: EventIncomplete, IncompleteReason: reason}); err != nil {
						return err
					}
				} else {
					return wrapStreamError(label, fmt.Errorf("the Responses backend ended the response incomplete (%s) before the step finished", reason))
				}
			}
		case "response.subscription_usage":
			// Only Meta sends this event. It is the gauge's source, so it is
			// recorded here and never reaches the agent loop.
			if event.Subscription != nil {
				recordMuseSubscription(*event.Subscription)
			}
		case "response.failed", "error":
			return wrapStreamError(label, fmt.Errorf("the Responses backend reported a failure: %s", event.message()))
		}
	}
	return nil
}

func encodeResponsesInput(req ChatRequest) []map[string]any {
	items := make([]map[string]any, 0, len(req.Messages))
	seenToolOutputs := make(map[string]struct{})
	for _, message := range req.Messages {
		switch message.Role {
		case RoleUser:
			items = append(items, map[string]any{
				"type":    "message",
				"role":    "user",
				"content": responsesUserContent(message),
			})
		case RoleAssistant:
			// The step's reasoning items go back before its words and
			// calls: they are the thought that produced them, and a
			// stateless backend has no other way to recover it.
			for _, item := range message.ReasoningItems {
				// A thinking block another vendor wrote is not a Responses item.
				if item.Kind != "" {
					continue
				}
				// An item another backend issued with no encrypted
				// content and an id this API cannot carry (Meta joins
				// two ids with a colon) cannot be resumed here: the
				// backend rejects the whole request over its id, so
				// the item is dropped instead of replayed.
				if strings.TrimSpace(item.EncryptedContent) == "" && !validResponsesID(item.ID) {
					continue
				}
				items = append(items, reasoningItemInput(item))
			}
			if strings.TrimSpace(message.Content) != "" {
				items = append(items, map[string]any{
					"type":    "message",
					"role":    "assistant",
					"content": []map[string]any{{"type": "output_text", "text": message.Content}},
				})
			}
			for _, call := range message.ToolCalls {
				items = append(items, map[string]any{
					"type":      "function_call",
					"call_id":   call.ID,
					"name":      responsesFunctionName(call.Name),
					"arguments": responsesArguments(call.Arguments),
				})
			}
		case RoleTool:
			// An output with no call id correlates with nothing: the
			// backend rejects the whole history over it, so it is
			// dropped instead of poisoning every later step.
			if message.ToolID == "" {
				continue
			}
			if _, seen := seenToolOutputs[message.ToolID]; seen {
				continue
			}
			seenToolOutputs[message.ToolID] = struct{}{}
			items = append(items, map[string]any{
				"type":    "function_call_output",
				"call_id": message.ToolID,
				"output":  message.Content,
			})
		}
	}
	return items
}

// responsesArguments returns wire-safe arguments for a Responses function_call
// item. The model sometimes emits a half-built or plain-text argument string,
// which the stream decoder keeps verbatim in the history; Meta replays are
// validated and answered with 400 "`arguments` must be valid JSON". Blank or
// broken arguments degrade to an empty object (the tool error already
// recorded in the history explains why) instead of failing every later turn.
// reasoningItemInput renders a stored reasoning item back into a Responses
// input item, in the shape the backend issued it: id and encrypted content
// are what let it pick the thought up again, the summary rides along as it
// originally did.
func reasoningItemInput(item ReasoningItem) map[string]any {
	out := map[string]any{"type": "reasoning", "encrypted_content": item.EncryptedContent}
	if validResponsesID(item.ID) {
		out["id"] = item.ID
	}
	// The summary key is required on a replayed reasoning item even when
	// the backend issued the item without summary parts: omitting it makes
	// the backend reject the whole request ("Missing required parameter:
	// 'input[N].summary'"). An empty array is the accepted shape.
	summary := make([]map[string]any, 0, len(item.Summary))
	for _, text := range item.Summary {
		summary = append(summary, map[string]any{"type": "summary_text", "text": text})
	}
	out["summary"] = summary
	return out
}

func responsesArguments(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !json.Valid([]byte(trimmed)) {
		return "{}"
	}
	return trimmed
}

func responsesUserContent(message Message) []map[string]any {
	parts := make([]map[string]any, 0, len(message.Images)+1)
	if strings.TrimSpace(message.Content) != "" {
		parts = append(parts, map[string]any{"type": "input_text", "text": message.Content})
	}
	for _, image := range message.Images {
		parts = append(parts, map[string]any{
			"type":      "input_image",
			"image_url": "data:" + image.MediaType + ";base64," + image.Data,
		})
	}
	if len(parts) == 0 {
		parts = append(parts, map[string]any{"type": "input_text", "text": ""})
	}
	return parts
}

func validResponsesID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

func withResponseToolNames(tools []ToolDef, emit func(StreamEvent) error) func(StreamEvent) error {
	aliases := make(map[string]string, len(tools))
	for _, tool := range tools {
		wireName := responsesFunctionName(tool.Name)
		if _, exists := aliases[wireName]; !exists {
			aliases[wireName] = tool.Name
		}
		// Namespaced backends qualify the wire name: muse.read_file,
		// muse__read_file, muse_read_file. Map the qualified forms too so
		// the agent registry sees the plain tool name.
		for _, qualified := range []string{"muse." + wireName, "muse__" + wireName, "muse_" + wireName} {
			if _, exists := aliases[qualified]; !exists {
				aliases[qualified] = tool.Name
			}
		}
	}
	return func(event StreamEvent) error {
		if event.ToolCall != nil {
			if internalName, ok := aliases[event.ToolCall.Name]; ok {
				event.ToolCall.Name = internalName
			}
		}
		return emit(event)
	}
}

func responsesFunctionName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	clean := b.String()
	if clean == "" {
		return "unknown_tool"
	}
	return clean
}

func encodeResponsesTools(tools []ToolDef) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		schema := tool.Schema
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, map[string]any{
			"type":        "function",
			"name":        responsesFunctionName(tool.Name),
			"description": tool.Description,
			"parameters":  schema,
		})
	}
	return out
}

// applyResponsesLite rewrites a request for the responses-lite models. They
// carry tools and instructions as input prefix items and reject the top-level
// tools and instructions fields; the reference executor does the same.
func applyResponsesLite(payload map[string]any, input []map[string]any, tools []map[string]any, instructions string, effort string) {
	if tools == nil {
		tools = []map[string]any{}
	}
	prefix := []map[string]any{{"type": "additional_tools", "role": "developer", "tools": tools}}
	if instructions != "" {
		prefix = append(prefix, map[string]any{
			"type":    "message",
			"role":    "developer",
			"content": []map[string]any{{"type": "input_text", "text": instructions}},
		})
	}
	payload["input"] = append(prefix, input...)
	delete(payload, "instructions")
	delete(payload, "tools")
	payload["tool_choice"] = "auto"
	payload["parallel_tool_calls"] = false
	// The lite models reject a top-level reasoning_effort, so the level has to
	// travel inside the reasoning object; medium is the reference default when
	// the operator set none. The mapped value is used directly: assigning to
	// a shadowing variable declared in the if header assigned to a copy that
	// died at the end of the block, and the raw operator level (including an
	// empty one) went on the wire untouched.
	mapped := effort
	if mapped == "" {
		mapped = "medium"
	}
	payload["reasoning"] = map[string]any{"effort": mapped, "context": "all_turns", "summary": "auto"}
	payload["include"] = []string{"reasoning.encrypted_content"}
}

// responsesEvent is the subset of the event feed the client needs.
type responsesEvent struct {
	Type  string `json:"type"`
	Delta string `json:"delta"`
	// ItemID and Arguments arrive on the response.function_call_arguments.*
	// events, which carry the finalized tool arguments separately from the
	// output item.
	ItemID    string `json:"item_id"`
	Arguments string `json:"arguments"`
	// Subscription is Meta Muse's usage reading, which closes every stream.
	Subscription *museSubscription `json:"subscription"`
	Error        *struct {
		Message string `json:"message"`
	} `json:"error"`
	Item *struct {
		ID               string `json:"id"`
		Type             string `json:"type"`
		CallID           string `json:"call_id"`
		Name             string `json:"name"`
		Namespace        string `json:"namespace"`
		Arguments        string `json:"arguments"`
		EncryptedContent string `json:"encrypted_content"`
		Summary          []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"summary"`
	} `json:"item"`
	Response *struct {
		Usage *struct {
			InputTokens        int `json:"input_tokens"`
			OutputTokens       int `json:"output_tokens"`
			TotalTokens        int `json:"total_tokens"`
			InputTokensDetails *struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"input_tokens_details"`
			OutputTokensDetails *struct {
				ReasoningTokens int `json:"reasoning_tokens"`
			} `json:"output_tokens_details"`
		} `json:"usage"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
	} `json:"response"`
}

func (e responsesEvent) message() string {
	if e.Error != nil && strings.TrimSpace(e.Error.Message) != "" {
		return e.Error.Message
	}
	return e.Type
}

func isCodexResponsesLiteModel(model string) bool {
	m := strings.ToLower(model)
	// The live backend-api/codex/models catalogue and the Codex VSCode client
	// mark every current model as use_responses_lite, including gpt-reserve,
	// codex-auto-review and the daybreak ids. gpt-5.5 is the one current model
	// the newer client carries as false, and the retired legacy generations
	// predate the shape, so those keep the plain request.
	for _, plain := range []string{"gpt-5.5", "gpt-5.4", "gpt-5.3", "gpt-5.2", "gpt-5.1", "gpt-5-codex"} {
		if strings.Contains(m, plain) {
			return false
		}
	}
	return true
}
