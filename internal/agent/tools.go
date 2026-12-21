package agent

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"

	"github.com/99apps-id/termixgo/internal/config"
	"github.com/99apps-id/termixgo/internal/provider"
	"github.com/99apps-id/termixgo/internal/search"
	"github.com/99apps-id/termixgo/internal/secrets"
	"github.com/99apps-id/termixgo/internal/skill"
)

// Result is what a tool returns.
type Result struct {
	// Output is the text sent back to the model.
	Output string
	// Display overrides the past-tense label detail in the UI.
	Display string
	// IsError marks the output as a failure.
	IsError bool
	// Plan, when set, replaces the plan and triggers a plan event.
	Plan []Todo
	// ApprovalMode, when set, switches the running turn's approval mode, which
	// is how an approved plan lets the same turn go on to make its changes.
	ApprovalMode ApprovalMode
	// Images, when set, are attached to the conversation so a vision model can
	// see them. read_image is the only producer.
	Images []provider.Image
	// SubagentUsage and SubagentCost carry a delegated run's tokens and spend,
	// and SubagentSpent says such a run actually happened. The loop folds them
	// into the parent turn so /cost, the session ledger and the cost budget
	// include delegated work instead of charging it to a discarded session.
	SubagentUsage     provider.Usage
	SubagentCost      float64
	SubagentCostKnown bool
	// SubagentProvider and SubagentModel name the model that did the
	// delegated work, carried from SubagentSpend so the usage event the loop
	// emits for the fold can attribute the tokens to that model.
	SubagentProvider string
	SubagentModel    string
	// SubagentUnpriced counts delegated runs nested inside this one whose
	// model had no price, so their dollars could not be folded. It is added to
	// the parent's own unpriced counter rather than collapsing CostKnown.
	SubagentUnpriced int
	// SubagentEditedCode says the delegated run edited verifiable code. The
	// loop folds it into the parent verify ledger so delegated edits demand
	// the same fresh verification as local ones.
	SubagentEditedCode bool
	SubagentSpent      bool
}

// Tool is one capability offered to the model.
type Tool interface {
	Name() string
	Aliases() []string
	Description() string
	Schema() map[string]any
	// Mutating reports whether the tool can change state, which is what
	// makes it subject to the approval policy.
	Mutating() bool
	// Risk classifies the mutation.
	Risk() Risk
	// Label is the present-tense phrase shown when the call starts.
	Label(args map[string]any) string
	// DoneLabel is the past-tense phrase shown when it finishes.
	DoneLabel(args map[string]any) string
	Run(ctx context.Context, env *Env, args map[string]any) (Result, error)
}

// Env is everything a tool needs from the running process.
type Env struct {
	Workspace string
	// AgentName and AgentHome identify the agent whose turn this is. The
	// system prompt reads SOUL.md and USER.md from AgentHome. Both are empty
	// for a run with no agent registry (a one-shot helper, a white-box test).
	AgentName       string
	AgentHome       string
	CallerName      string
	CallerChannel   string
	CallerChatID    string
	CallerChatName  string
	CallerAccount   string
	CallerSenderID  string
	CallerSenderAlt string
	CallerPhone     string
	CallerIsGroup   bool
	// Guest marks a non-operator turn: the tool registry is already reduced
	// and Secrets is nil, and the prompt says so plainly.
	Guest bool
	// Grounding is config.GroundingStrict when an answer without tool
	// evidence is challenged and marked.
	Grounding string
	// ToolDeny is the effective deny-list of this run. A subagent inherits it,
	// so a nested run cannot reach a tool its parent was denied.
	ToolDeny []string
	// DelegationMaxDepth and DelegationMaxChildren bound nested runs. Zero
	// means no extra cap beyond the runner's own.
	DelegationMaxDepth    int
	DelegationMaxChildren int
	Config                config.Config
	Secrets               *secrets.Store
	Skills                []skill.Skill
	Memory                *Memory
	Todos                 *TodoStore
	Trusted               bool
	// SessionAllowed carries this folder's answered trust gates: tools the
	// operator cleared with "session" or "always" at this folder's prompt.
	// The app re-seeds a fresh snapshot every turn, and needsApprovalFor
	// reads it - an answer that silences nothing is a dead promise.
	SessionAllowed map[string]bool
	// AlwaysAllowed carries the tool-level "allow always" answers. A policy
	// reads it; the folder gate deliberately does not, so an always-allowed
	// tool in an untrusted folder still asks. It lives here as well as on the
	// policy because a subagent builds its own policy and has nothing else to
	// inherit the answers from.
	AlwaysAllowed map[string]bool
	Depth         int

	// Processes owns the background processes. It is shared across turns
	// because a background process must outlive the turn that started it.
	Processes *ProcessManager
	// Subagents keeps subagent sessions for send_subagent and runs background
	// ones. Nil makes every subagent a one-shot foreground run.
	Subagents *SubagentPool
	// NoWake is set for a turn that cannot receive background notifications (a
	// chat turn): run_monitor refuses there instead of waking the wrong place.
	NoWake bool
	// Schedules holds the prompts schedule_task set for this process; they fire
	// as wakes. Nil disables session scheduling.
	Schedules *SessionScheduler
	// AddCronJob stores a durable cron job and returns a one-line summary. Nil
	// disables durable scheduling.
	AddCronJob func(name, spec, prompt string) (string, error)
	// Search provides full-text search over memory, journal and workspace.
	Search *search.Store
	// Journal records recurring tool failures for self-correction.
	Journal *ErrorJournal

	Emit Emitter
	// Approve blocks until the operator answers. Nil means deny.
	Approve func(ApprovalRequest) Decision
	// Ask blocks for a free-form answer with optional choices. Nil means the
	// ask_user tool is unavailable.
	Ask func(question string, options []string) (string, error)

	// RunSubagent is injected by the app; nil disables the subagent tool.
	// The type names a SubagentType; empty means the general worker. The
	// SubagentSpend it returns is the delegated run's tokens and dollars,
	// which the loop folds into the parent turn's accounting.
	RunSubagent func(ctx context.Context, subType, prompt string) (string, SubagentSpend, error)

	// SendChannel delivers a text message and/or file attachment to a
	// configured messaging channel (Telegram or WhatsApp).
	SendChannel func(ctx context.Context, req ChannelSendRequest) (string, error)

	// ListChannelChats lists Telegram and WhatsApp chats (admin, guest, group,
	// and pending pairing peers) with their identifying numbers, IDs, and summaries.
	ListChannelChats func(ctx context.Context, req ChannelChatListRequest) (string, error)

	// ReadChannelHistory reads the conversation transcript and peer metadata
	// for a specific Telegram or WhatsApp chat.
	ReadChannelHistory func(ctx context.Context, req ChannelHistoryRequest) (string, error)

	// ReviewPlan shows a finished plan to the operator and waits for the
	// verdict. Nil, or ErrPlanReviewUnsupported, makes submit_plan ask through
	// Ask instead.
	ReviewPlan func(plan string) (PlanReview, error)

	// Extract answers a question about one fetched page on the internal task
	// model, so web_fetch can return the answer instead of the whole page.
	// Nil means web_fetch always returns the page.
	Extract func(ctx context.Context, url, prompt, content string) (string, error)

	// ToolIndex lists every tool a run may load, so find_tools can search them
	// by keyword. It is set by the runner for the duration of one turn.
	ToolIndex []ToolIndexEntry
	// DiscoverTools marks tool names available for the next step. It is nil
	// when tool search is off, in which case every tool is already visible.
	DiscoverTools func(names []string)
}

// Registry indexes tools by name and alias.
type Registry struct {
	tools  []Tool
	byName map[string]Tool
}

// NewRegistry builds a registry from tools.
func NewRegistry(tools ...Tool) *Registry {
	registry := &Registry{tools: tools, byName: make(map[string]Tool, len(tools)*2)}
	for _, tool := range tools {
		registry.byName[strings.ToLower(tool.Name())] = tool
		for _, alias := range tool.Aliases() {
			if alias != "" {
				registry.byName[strings.ToLower(alias)] = tool
			}
		}
	}
	return registry
}

// DefaultRegistry returns the built-in tool set.
func DefaultRegistry() *Registry {
	tools := []Tool{
		&readFileTool{},
		&listDirectoryTool{},
		&writeFileTool{},
		&editTool{},
		&multiEditTool{},
		&applyPatchTool{},
		&undoEditTool{},
		&refactorRenameTool{},
		&createDirectoryTool{},
		&deleteFileTool{},
		&moveFileTool{},
		&grepTool{},
		&globTool{},
		&codeOutlineTool{},
		&symbolSearchTool{},
		&symbolReferencesTool{},
		&lspDefinitionTool{},
		&lspReferencesTool{},
		&lspHoverTool{},
		&lspSymbolsTool{},
		&lspDiagnosticsTool{},
		&lspRenameTool{},
		&repoMapTool{},
		&hypothesisVerifyTool{},
		&searchMemoryTool{},
		&sqliteQueryTool{},
		&runCommandTool{},
		&runChecksTool{},
		&checkDiagnosticsTool{},
		&auditCodeTool{},
		&generateTestsTool{},
		&backgroundTool{},
		&logsTool{},
		&waitTool{},
		&monitorTool{},
		&scheduleTaskTool{},
		&notebookReadTool{},
		&notebookEditTool{},
		&listProcessesTool{},
		&killTool{},
		&envGetTool{},
		&todoWriteTool{},
		&todoReadTool{},
		&submitPlanTool{},
		&artifactWriteTool{},
		&artifactReadTool{},
		&artifactListTool{},
		&envListTool{},
		&devServerTool{},
		&sshListConnectionsTool{},
		&sshConnectTool{},
		&sshRunCommandTool{},
		&sshActiveSessionTool{},
		&readPDFTool{},
		&listPoliciesTool{},
		&pinInvariantTool{},
		&listInvariantsTool{},
		&todoUpdateTool{},
		&rememberTool{},
		&useSkillTool{},
		&findSkillTool{},
		&installSkillTool{},
		&proposeSkillTool{},
		&askUserTool{},
		&webFetchTool{},
		&probeURLTool{},
		&webSearchTool{},
		&lookupTool{},
		&readImageTool{},
		&tlsInspectTool{},
		&httpHeadersAuditTool{},
		&dnsReconTool{},
		&portProbeTool{},
		&browserOpenTool{},
		&renderMermaidTool{},
		&renderMarkdownTool{},
		&browserScreenshotTool{},
		&browserDumpDOMTool{},
		&browserSessionOpenTool{},
		&browserSessionReadTool{},
		&browserSessionCloseTool{},
		&browserNavigateTool{},
		&browserReadTool{},
		&browserClickTool{},
		&browserTypeTool{},
		&browserPressTool{},
		&browserScrollTool{},
		&browserWaitForTool{},
		&browserEvalTool{},
		&browserTabsTool{},
		&browserCookiesTool{},
		&browserCloseTool{},
		&browserRunStepsTool{},
		&httpRequestTool{},
		&jwtInspectTool{},
		&secretScanTool{},
		&hashCalcTool{},
		&calcTool{},
		&reconcileTool{},
		&benfordTool{},
		&evidenceLogTool{},
		&webExtractTool{},
		&citeTool{},
		&waybackTool{},
		&archiveTool{},
		&encodingTool{},
		&findToolsTool{},
		&orchestrateTool{},
		&listPipelinesTool{},
		&githubCreatePRTool{},
		&githubGetPRTool{},
		&githubListPRsTool{},
		&githubReviewPRTool{},
		&githubCommentPRTool{},
		&githubMergePRTool{},
		&thinkTool{},
		&subagentTool{},
		&sendSubagentTool{},
		&subagentStatusTool{},
		&reviewChangesTool{},
		&gitStatusTool{},
		&gitDiffTool{},
		&gitLogTool{},
		&gitShowTool{},
		&gitBlameTool{},
		&gitAddTool{},
		&gitCommitTool{},
		&gitPushTool{},
		&gitPullTool{},
		&gitBranchTool{},
		&gitRestoreTool{},
		&gitWorktreeTool{},
		&gitStashTool{},
		&gitStashPopTool{},
		&gitStashListTool{},
		&gitConflictsTool{},
		&codeWorkerTool{},
		&parallelBatchTool{},
		&checkpointTool{},
		&rewindTool{},
		&sendChannelTool{},
		&listChannelChatsTool{},
		&readChannelHistoryTool{},
		&readDocumentTool{},
		&createOfficeDocumentTool{},
		&convertPDFToExcelTool{},
		&convertDocumentTool{},
		&generateImageTool{},
		&textToSpeechTool{},
	}
	tools = append(tools, DesktopTools()...)
	return NewRegistry(tools...)
}

// Lookup finds a tool by name or alias.
//
// A miss is retried through canonicalToolName first: models trained on other
// ecosystems emit "ReadFile", "git-diff" or "multiEdit", and the plain
// lowercase lookup drops all three into the unknown-tool error path even
// though each is one keystroke from a registered tool. Repairing the spelling
// here costs nothing when the name already matches.
func (r *Registry) Lookup(name string) (Tool, bool) {
	trimmed := strings.TrimSpace(name)
	if tool, ok := r.byName[strings.ToLower(trimmed)]; ok {
		return tool, true
	}
	if canonical := canonicalToolName(trimmed); canonical != strings.ToLower(trimmed) {
		if tool, ok := r.byName[canonical]; ok {
			return tool, true
		}
	}
	if idx := strings.LastIndexAny(trimmed, ":."); idx != -1 && idx+1 < len(trimmed) {
		base := trimmed[idx+1:]
		if tool, ok := r.Lookup(base); ok {
			return tool, true
		}
	}
	// Namespaced calls: the Muse backend qualifies inner tools as
	// muse__read_file or muse_read_file on the wire.
	for _, prefix := range []string{"muse__", "muse_"} {
		if lower := strings.ToLower(trimmed); strings.HasPrefix(lower, prefix) && len(trimmed) > len(prefix) {
			if tool, ok := r.Lookup(trimmed[len(prefix):]); ok {
				return tool, true
			}
		}
	}
	return nil, false
}

// canonicalToolName folds the spellings a model reaches for onto the
// registry shape: camelCase boundaries become underscores, hyphens, dots and
// spaces become underscores, and the result is lowercase.
func canonicalToolName(name string) string {
	var b strings.Builder
	b.Grow(len(name) + 4)
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'A' && c <= 'Z':
			if b.Len() > 0 {
				prev := name[i-1]
				if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') {
					b.WriteByte('_')
				}
			}
			b.WriteByte(c - 'A' + 'a')
		case c == '-' || c == ' ' || c == '.':
			b.WriteByte('_')
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// Without returns a new registry without the named tools. Aliases go with the
// tool, and a name that is not present is ignored, so a config entry that no
// longer matches a tool costs nothing.
func (r *Registry) Without(names ...string) *Registry {
	drop := make(map[string]bool, len(names))
	for _, name := range names {
		drop[strings.ToLower(strings.TrimSpace(name))] = true
	}
	kept := make([]Tool, 0, len(r.tools))
	for _, tool := range r.tools {
		if drop[strings.ToLower(tool.Name())] {
			continue
		}
		aliased := false
		for _, alias := range tool.Aliases() {
			if drop[strings.ToLower(alias)] {
				aliased = true
				break
			}
		}
		if aliased {
			continue
		}
		kept = append(kept, tool)
	}
	return NewRegistry(kept...)
}

// Only returns a new registry holding just the named tools. Aliases count:
// naming an alias keeps the tool it points at. It is how a one-shot run
// narrows the model to the tools the operator listed on the command line.
func (r *Registry) Only(names ...string) *Registry {
	keep := make(map[string]bool, len(names))
	for _, name := range names {
		if trimmed := strings.ToLower(strings.TrimSpace(name)); trimmed != "" {
			keep[trimmed] = true
		}
	}
	kept := make([]Tool, 0, len(r.tools))
	for _, tool := range r.tools {
		if keep[strings.ToLower(tool.Name())] {
			kept = append(kept, tool)
			continue
		}
		for _, alias := range tool.Aliases() {
			if keep[strings.ToLower(alias)] {
				kept = append(kept, tool)
				break
			}
		}
	}
	return NewRegistry(kept...)
}

// WithoutPrefix drops every tool whose name starts with prefix. It is how the
// guest registry loses all mcp_ tools without naming each server's tools.
func (r *Registry) WithoutPrefix(prefix string) *Registry {
	needle := strings.ToLower(strings.TrimSpace(prefix))
	if needle == "" {
		return r
	}
	kept := make([]Tool, 0, len(r.tools))
	for _, tool := range r.tools {
		if strings.HasPrefix(strings.ToLower(tool.Name()), needle) {
			continue
		}
		kept = append(kept, tool)
	}
	return NewRegistry(kept...)
}

// With returns a new registry holding this registry's tools plus the extras.
// A name that is already taken is skipped rather than replaced. The registry
// indexes by name, so letting a contributed tool displace a built-in one would
// be a silent hijack of that call; the qualified prefix an extension uses is
// what stops the collision happening in the first place.
func (r *Registry) With(extra ...Tool) *Registry {
	combined := make([]Tool, 0, len(r.tools)+len(extra))
	combined = append(combined, r.tools...)
	taken := make(map[string]bool, len(r.tools)+len(extra))
	claim := func(tool Tool) {
		taken[strings.ToLower(tool.Name())] = true
		for _, alias := range tool.Aliases() {
			if strings.TrimSpace(alias) != "" {
				taken[strings.ToLower(alias)] = true
			}
		}
	}
	for _, tool := range r.tools {
		claim(tool)
	}
	for _, tool := range extra {
		// An extra whose name OR alias collides with anything already
		// claimed is skipped whole: NewRegistry indexes aliases too, so an
		// alias equal to a built-in name would otherwise take over that
		// call while the name check stayed silent.
		collides := taken[strings.ToLower(tool.Name())]
		for _, alias := range tool.Aliases() {
			if strings.TrimSpace(alias) != "" && taken[strings.ToLower(alias)] {
				collides = true
				break
			}
		}
		if collides {
			continue
		}
		claim(tool)
		combined = append(combined, tool)
	}
	return NewRegistry(combined...)
}

// Tools returns the tools in registration order.
func (r *Registry) Tools() []Tool { return r.tools }

// Definitions lists the tool schemas offered to the model, sorted by name so
// the prompt prefix is stable across runs (which keeps prompt caching warm).
func (r *Registry) Definitions() []provider.ToolDef {
	definitions := make([]provider.ToolDef, 0, len(r.tools))
	for _, tool := range r.tools {
		definitions = append(definitions, provider.ToolDef{
			Name:        tool.Name(),
			Description: tool.Description(),
			Schema:      tool.Schema(),
		})
	}
	sort.Slice(definitions, func(i, j int) bool { return definitions[i].Name < definitions[j].Name })
	return definitions
}

// catalogEntry is the one-line tool listing used by /tools.
type catalogEntry struct {
	Name        string
	Description string
	Mutating    bool
}

// Catalog lists every tool with a short description.
func (r *Registry) Catalog() []catalogEntry {
	entries := make([]catalogEntry, 0, len(r.tools))
	for _, tool := range r.tools {
		entries = append(entries, catalogEntry{
			Name:        tool.Name(),
			Description: Shorten(tool.Description(), 70),
			Mutating:    tool.Mutating(),
		})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return entries
}

// argString reads the first present alias of a string argument.
func argString(args map[string]any, keys ...string) string {
	for _, key := range keys {
		value, ok := args[key]
		if !ok || value == nil {
			continue
		}
		switch typed := value.(type) {
		case string:
			if strings.TrimSpace(typed) != "" {
				return typed
			}
		case json.Number:
			return typed.String()
		default:
			text := strings.TrimSpace(toString(typed))
			if text != "" {
				return text
			}
		}
	}
	return ""
}

// argList reads an argument that may be a list or a single string.
func argList(args map[string]any, keys ...string) []string {
	for _, key := range keys {
		value, ok := args[key]
		if !ok || value == nil {
			continue
		}
		switch typed := value.(type) {
		case []any:
			out := make([]string, 0, len(typed))
			for _, item := range typed {
				if text := strings.TrimSpace(toString(item)); text != "" {
					out = append(out, text)
				}
			}
			return out
		case []string:
			return typed
		case string:
			parts := strings.Split(typed, ",")
			out := make([]string, 0, len(parts))
			for _, part := range parts {
				if text := strings.TrimSpace(part); text != "" {
					out = append(out, text)
				}
			}
			return out
		}
	}
	return nil
}

// argInt reads an integer argument, clamped to a range.
func argInt(args map[string]any, key string, fallback, min, max int) int {
	value, ok := args[key]
	if !ok || value == nil {
		return fallback
	}
	number := 0
	switch typed := value.(type) {
	case float64:
		number = int(typed)
	case int:
		number = typed
	case json.Number:
		parsed, err := typed.Int64()
		if err != nil {
			return fallback
		}
		number = int(parsed)
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(typed))
		if err != nil {
			return fallback
		}
		number = parsed
	default:
		return fallback
	}
	if number < min {
		return min
	}
	if max > 0 && number > max {
		return max
	}
	return number
}

// argBool reads a boolean argument.
func argBool(args map[string]any, key string, fallback bool) bool {
	value, ok := args[key]
	if !ok || value == nil {
		return fallback
	}
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(typed))
		if err != nil {
			return fallback
		}
		return parsed
	default:
		return fallback
	}
}

func toString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case nil:
		return ""
	case bool:
		if typed {
			return "true"
		}
		return "false"
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case json.Number:
		return typed.String()
	default:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return ""
		}
		return string(encoded)
	}
}
