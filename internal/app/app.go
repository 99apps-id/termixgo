// Package app wires the pieces together: configuration, secrets, providers,
// skills, the agent runner and the Telegram companion. The terminal UI and
// the bot both drive this one object, so a prompt means the same thing
// wherever it is typed.
package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/99apps-id/termixgo/internal/agent"
	"github.com/99apps-id/termixgo/internal/agenthome"
	"github.com/99apps-id/termixgo/internal/audit"
	"github.com/99apps-id/termixgo/internal/channel"
	"github.com/99apps-id/termixgo/internal/config"
	"github.com/99apps-id/termixgo/internal/cron"
	"github.com/99apps-id/termixgo/internal/mcp"
	"github.com/99apps-id/termixgo/internal/oauth"
	"github.com/99apps-id/termixgo/internal/proc"
	"github.com/99apps-id/termixgo/internal/provider"
	"github.com/99apps-id/termixgo/internal/sandbox"
	"github.com/99apps-id/termixgo/internal/search"
	"github.com/99apps-id/termixgo/internal/secrets"
	"github.com/99apps-id/termixgo/internal/skill"
	"github.com/99apps-id/termixgo/internal/telegram"
)

// eventBuffer is deep enough that a burst of tool output never blocks a run.
// A slow consumer (a piped one-shot, a paused terminal) can still fill it, so
// the UI and the one-shot printer reconcile the final answer from the session
// instead of trusting every delta to have arrived. The depth keeps that
// reconciliation rare without letting an idle app hold a large queue.
const eventBuffer = 2048

// mcpConnectTimeout bounds the MCP handshake and tool listing together. A server
// that hangs on startup must not stop the session from opening, so the whole
// attempt is capped rather than each server separately.
const mcpConnectTimeout = 20 * time.Second

// ErrBusy reports that a turn is already in flight. Callers surface it rather
// than queueing, so a second surface never appears to hang.
var ErrBusy = errors.New("a turn is already running; stop it first")

// ErrNoModel reports that onboarding has not finished.
var ErrNoModel = errors.New("no model is configured; run /setup to add a provider key and pick a model")

// Interactor is the UI side of the agent: approvals and questions. When it is
// nil, approvals are denied and questions fail, which is the safe default for
// a headless run.
type Interactor interface {
	Approve(request agent.ApprovalRequest) agent.Decision
	Ask(question string, options []string) (string, error)
}

// App is the shared, concurrency-safe application state.
type App struct {
	mu sync.Mutex

	cfg           config.Config
	store         *secrets.Store
	workspace     string
	currentFolder string

	trusted bool
	skills  []skill.Skill
	memory  *agent.Memory
	todos   *agent.TodoStore
	tools   *agent.Registry
	session *agent.Session

	// search is the full-text index behind search_memory. It is nil when the
	// index could not be opened, which only degrades that one tool to the
	// substring fallback rather than failing the session.
	search *search.Store

	// processes owns the background processes. It lives on the app, not on one
	// run's environment, because a dev server must outlive the turn that
	// started it.
	processes *agent.ProcessManager
	// subagents keeps subagent sessions for send_subagent and runs the
	// background ones; like processes it outlives any one turn.
	subagents *agent.SubagentPool
	// schedules are the prompts the model scheduled for this process.
	schedules *agent.SessionScheduler

	client    provider.Client
	model     provider.Model
	wireModel string
	// subagentClients caches one client per provider a subagent role maps to,
	// so a delegated role can run on a different model without rebuilding the
	// client (and its token refresher) on every spawn.
	subagentClients map[string]provider.Client
	// modelErr is why the configured model has no usable client. Without it the
	// only symptom was ErrNoModel, which read as "nothing is configured" even
	// when a model id was set but its key or endpoint was missing.
	modelErr error
	policy   *agent.ApprovalPolicy
	usage    provider.Usage
	// pricing is the resolved rate for the current model, and costKnown says
	// whether it is a real figure. Both are resolved when the model is chosen
	// rather than after the first usage event, so /cost is consistent from the
	// first moment. A local model is known-free, which is not "unknown".
	pricing   provider.Pricing
	costKnown bool
	// quotaTracker tracks 5-hour rolling usage and vendor rate limits.
	quotaTracker *QuotaTracker
	// quotaUnavailable names the providers whose usage endpoint answered
	// "none": their row in the strip reads n/a. quotaRun keeps two refreshes
	// from overlapping, and quotaClientFor lets a test stand in for the
	// network.
	quotaUnavailable map[string]bool
	quotaRowsMemo    []QuotaRow
	quotaRowsAt      time.Time
	quotaRowsVersion uint64
	quotaRun         quotaRefresh
	quotaClientFor   func(provider.Provider) (provider.Client, error)
	// ledgerMu serialises appends to the session usage ledger: the emit path
	// and the internal-task path can both record within one turn.
	ledgerMu sync.Mutex
	// turnStep counts the usage events of the turn in flight, which is the
	// step number a ledger record carries.
	turnStep int
	// turnPending holds the delegated runs folded into the turn in flight,
	// so the turn-end quota record can charge them to their own models
	// instead of to the parent's.
	turnPending []pendingSubagentUsage
	// turnDelegations counts the subagents started in the turn in flight,
	// which is the per-turn fan-out cap.
	turnDelegations int
	// turnStartCost is the session spend when the turn in flight began, so a
	// turn's own cost can be told apart from the session's running total.
	turnStartCost float64
	// costUSD is the estimated spend across the live session, mirrored from
	// the runner so the status bar and /cost can show it without a lookup.
	costUSD float64
	// costUnpriced counts delegated runs whose model had no price, so their
	// tokens are counted but their dollars are not. It is separate from
	// costKnown so one unpriced subagent does not erase the parent's measured
	// spend: the known dollars stay visible and the unmeasured part is named.
	costUnpriced int

	// ephemeral suppresses session files. A one-shot `termixgo run` must not
	// leave a conversation behind on every invocation.
	ephemeral bool

	interactor Interactor
	// observer is the stream sink for the turn that holds the slot, and
	// observerClaim is the token that releasing it is restricted to.
	observer      func(agent.Event)
	observerClaim int64

	events chan agent.Event
	runMu  sync.Mutex
	// runQueue admits one turn at a time with priority, so a heartbeat or a
	// scheduled job cannot make the operator wait and a chat message is queued
	// instead of refused outright. runMu stays the exclusion that Close and a
	// manual compaction observe.
	runQueue *runQueue
	cancel   context.CancelFunc
	running  bool
	// steer holds operator messages typed while a turn is running. The runner
	// drains it at each step boundary so a steer can change the course of the
	// turn in flight; whatever is left when the turn ends is returned to the
	// caller instead of being dropped.
	steer []string

	// ctxUsage caches the status line's context gauge. The gauge rebuilds the
	// system prompt (which reads the memory files from disk) and estimates the
	// whole history, and the TUI asks for it on every frame.
	ctxUsageMu  sync.Mutex
	ctxUsageKey string
	ctxUsageAt  time.Time
	ctxUsageVal string

	// measured is the newest request size the provider reported for the
	// live session: its prompt tokens, the session and model it belonged to,
	// and the message count when it was sent, so the gauge can add only what
	// came after.
	measured measuredContext

	activeRunsMu sync.Mutex
	activeRuns   map[string]*activeRun

	bot       *telegram.Bot
	botCancel context.CancelFunc
	botStatus string

	// activeAgent is the persona the terminal session talks to; agentSessions
	// remembers each agent's live conversation for this process; agentCtx
	// caches the per-workspace stores of every agent.
	activeAgent   string
	agentSessions map[string]*agent.Session
	agentCtx      map[string]*agentContext

	// channels is the runtime registry of every started account, and pairing
	// is the file of unknown DM senders waiting for the operator's answer.
	channels        map[channel.AccountID]*channelRuntime
	channelProblems map[channel.AccountID]string
	gatewayAlerts   *gatewayNotifier
	gatewayStopping bool
	pairing         *channel.PairingStore
	outboxCancel    context.CancelFunc

	// cronStore is the scheduled-job list. It is opened lazily so a terminal
	// session with no scheduler still pays nothing for it.
	cronStore *cron.Store
	// scheduler runs scheduled jobs and the heartbeat. It is started by
	// `serve`, which is the long-lived process.
	scheduler       *cron.Scheduler
	schedulerCancel context.CancelFunc
	schedulerStatus string
	// healthStatus is the periodic health watcher's last result, shown by
	// /status while `serve` runs.
	healthStatus string

	// mcp owns the connected MCP servers and the tools they contribute. It is
	// replaced rather than mutated on a reload, so a turn already in flight
	// keeps the registry it started with.
	mcp *mcp.Pool

	// journal records recurring tool failures so the agent can learn from them.
	journal *agent.ErrorJournal

	// audit is the metadata-only ledger of finished turns and tool calls. A
	// write failure never fails a turn, so it is best effort.
	audit *audit.Ledger

	// toolCalls ledgers finished tool calls for /cost. It lives beside usage
	// because money comes from the price table while the shape of a turn
	// comes from here.
	toolCalls map[string]*ToolStat

	// folderGranted holds this folder's trust-gate answers given during the
	// run: the operator's session grants, plus folder-always ones that also
	// persist to config. A snapshot rides on every turn's Env because the
	// folder gate in needsApprovalFor reads it - without that read "allow
	// session" and "always" evaporated and the same tool re-asked forever.
	folderGranted map[string]bool
}

// New loads the state for a workspace and prepares a session.
func New(workspace string) (*App, error) {
	absolute, err := os.Getwd()
	if err == nil && strings.TrimSpace(workspace) == "" {
		workspace = absolute
	}
	workspace = config.CleanFolder(workspace)

	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	// The default agent works in the launch directory unless the operator
	// configured a workspace for it; everything below is that agent's state.
	workspace = defaultAgentWorkspace(cfg, workspace)

	store, err := secrets.Load()
	if err != nil {
		return nil, err
	}
	skills, err := skill.Discover(workspace)
	if err != nil {
		skills = nil
	}

	instance := &App{
		cfg:             cfg,
		store:           store,
		workspace:       workspace,
		trusted:         cfg.IsTrusted(workspace),
		skills:          skills,
		memory:          agent.NewMemory(workspace),
		todos:           agent.NewTodoStore(),
		tools:           buildDefaultTools(cfg),
		runQueue:        newRunQueue(),
		processes:       agent.NewProcessManager(),
		subagents:       agent.NewSubagentPool(),
		schedules:       agent.NewSessionScheduler(),
		events:          make(chan agent.Event, eventBuffer),
		activeAgent:     cfg.ActiveAgent,
		agentSessions:   map[string]*agent.Session{},
		agentCtx:        map[string]*agentContext{},
		channels:        map[channel.AccountID]*channelRuntime{},
		channelProblems: map[channel.AccountID]string{},
	}
	journal, err := agent.NewErrorJournal(workspace)
	if err == nil {
		instance.journal = journal
	}
	if path, err := audit.DefaultPath(); err == nil {
		if ledger, err := audit.Open(path); err == nil {
			instance.audit = ledger
		}
	}
	// The manager outlives a turn, so its emitter is installed once here rather
	// than being handed a per-run environment.
	instance.processes.SetEmitter(instance.emit)
	instance.subagents.SetEmitter(instance.emit)
	instance.schedules.SetEmitter(instance.emit)
	instance.policy = &agent.ApprovalPolicy{
		Mode:           agent.ApprovalModeOrDefault(cfg),
		AlwaysAllowed:  stringSet(cfg.AlwaysAllowedTools),
		SessionAllowed: map[string]bool{},
		Memory:         instance.memory,
	}

	// The full-text index lives in the state directory inside the workspace,
	// which is where the error journal already is: the database is state, not
	// content, so it must not land in the files the model reads. A failure here
	// only degrades search_memory to its substring fallback.
	if store, err := search.OpenIn(workspace, filepath.Join(workspace, ".termixgo")); err == nil {
		instance.search = store
		agent.IndexLearnedContent(store, instance.memory, instance.journal)
	}

	// The default agent's context shares the stores above instead of opening a
	// second connection to the same index. A named active agent is built
	// lazily by agentSessionFor below.
	defaultHome, homeErr := config.HomePath(filepath.Join("agents", config.FinalAgentName))
	if homeErr != nil {
		defaultHome = ""
	} else {
		instance.memory.SetAgentHome(defaultHome)
	}
	instance.agentCtx[config.FinalAgentName] = &agentContext{
		name:      config.FinalAgentName,
		home:      defaultHome,
		workspace: workspace,
		memory:    instance.memory,
		journal:   instance.journal,
		search:    instance.search,
		skills:    instance.skills,
		trusted:   instance.trusted,
	}
	// A launch always starts a fresh conversation. The newest saved one used
	// to be loaded here without a word: the screen showed a new session while
	// the model read the old history and carried on with its pending work.
	// Resuming is explicit (--resume, /sessions, Ctrl+P).
	instance.session = instance.newSessionForAgent(cfg.ActiveAgent)

	instance.quotaTracker = NewQuotaTracker()
	// The rolling window survives a restart: without the state file a
	// restart in the middle of a provider's 5-hour window reset the local
	// gauge to zero. A load failure leaves an empty window, which is the
	// behaviour the tracker has always had, so it is not fatal.
	if statePath, err := config.HomePath("quota-state.json"); err == nil {
		instance.quotaTracker.SetStatePath(statePath)
		_ = instance.quotaTracker.LoadState()
	}

	// MCP servers are connected before the first turn so the model sees their
	// tools from the start. A server that fails is recorded and skipped: the
	// operator should not lose a working session to a broken server.
	instance.mcp = mcp.NewPool()
	instance.connectMCP(context.Background())

	if err := instance.restoreModel(); err != nil {
		// A missing or unusable model is not fatal: the UI sends the operator
		// to /setup, and every other feature still works. The reason is kept so
		// the bot and `serve` can name it instead of a bare ErrNoModel.
		instance.model = provider.Model{}
		instance.modelErr = err
	}
	return instance, nil
}

// connectMCP starts the configured MCP servers and folds their tools into the
// registry.
//
// It always builds a fresh registry from the built-ins, so a reload does not
// accumulate the tools of the previous attempt.
func (a *App) connectMCP(ctx context.Context) {
	// A server's environment can carry a token (GITHUB_PERSONAL_ACCESS_TOKEN).
	// It lives in the 0600 secret file, not config.json, which has no explicit
	// owner-only ACL on Windows; any pair already in the config is moved here
	// once.
	a.migrateMCPEnv()
	cfg := a.Config()
	enabled := make([]mcp.Options, 0, len(cfg.MCPServers))
	disabled := make([]mcp.Options, 0, len(cfg.MCPServers))
	for _, server := range cfg.MCPServers {
		options := mcp.Options{
			Name:          server.Name,
			Command:       server.Command,
			Args:          server.Args,
			URL:           server.URL,
			Transport:     server.Transport,
			Headers:       a.mcpHeadersFor(server.Name),
			Env:           a.mcpEnvFor(server.Name),
			Dir:           a.workspace,
			DisabledTools: server.DisabledTools,
		}
		if server.Disabled {
			disabled = append(disabled, options)
			continue
		}
		enabled = append(enabled, options)
	}

	pool := mcp.NewPool()
	// The handshake and the listing are bounded so a server that hangs cannot
	// stop the session from starting.
	connectCtx, cancel := context.WithTimeout(ctx, mcpConnectTimeout)
	pool.Connect(connectCtx, disabled, enabled)
	cancel()

	contributions := make([]agent.Tool, 0, len(pool.Tools()))
	for _, bound := range pool.Tools() {
		contributions = append(contributions, agent.NewMCPTool(agent.MCPToolSpec{
			Server:      bound.Server,
			Name:        bound.Name,
			RemoteName:  bound.Tool.Name,
			Description: bound.Tool.Description,
			Schema:      bound.Tool.InputSchema,
			ReadOnly:    bound.Tool.Annotations != nil && bound.Tool.Annotations.ReadOnlyHint,
			Call:        a.mcpCaller(bound.Name),
		}))
	}

	a.mu.Lock()
	previous := a.mcp
	a.mcp = pool
	a.tools = buildDefaultTools(a.cfg).With(contributions...)
	a.mu.Unlock()
	if previous != nil {
		previous.Close()
	}
}

// mcpCaller binds a contributed tool name to the pool, so the tool holds no
// reference to the pool itself and a reload cannot leave it calling a closed
// one.
func (a *App) mcpCaller(name string) func(ctx context.Context, args map[string]any) (string, bool, error) {
	return func(ctx context.Context, args map[string]any) (string, bool, error) {
		a.mu.Lock()
		pool := a.mcp
		a.mu.Unlock()
		if pool == nil {
			return "", false, errors.New("no MCP server is configured")
		}
		result, err := pool.Call(ctx, name, args)
		if err != nil {
			return "", false, err
		}
		return result.Text(), result.IsError, nil
	}
}

// MCPStatus reports the configured MCP servers for the operator.
func (a *App) MCPStatus() []mcp.ServerStatus {
	a.mu.Lock()
	pool := a.mcp
	a.mu.Unlock()
	if pool == nil {
		return nil
	}
	return pool.Status()
}

// ReloadMCP reconnects every MCP server, which is what an operator does after
// fixing a command line or installing the package a server was missing.
func (a *App) ReloadMCP(ctx context.Context) error {
	if a.Running() {
		return errors.New("a turn is running; stop it before reloading MCP servers")
	}
	a.connectMCP(ctx)
	if failures := a.mcp.Failures(); len(failures) > 0 {
		return fmt.Errorf("%d MCP server(s) failed: %w", len(failures), failures[0].Err)
	}
	return nil
}

// AddMCPServer saves an MCP server configuration. Its environment is a place
// for a token, so it goes to the secret file and is cleared from the config
// before the config is written.
func (a *App) AddMCPServer(server config.MCPServer) error {
	if len(server.Env) > 0 {
		env := a.mcpEnvFor(server.Name)
		for key, value := range server.Env {
			env[key] = value
		}
		if err := a.saveMCPEnv(server.Name, env); err != nil {
			return err
		}
		server.Env = nil
	}
	a.mu.Lock()
	a.cfg = a.cfg.WithMCPServer(server)
	cfg := a.cfg
	a.mu.Unlock()
	return config.Save(cfg)
}

// RemoveMCPServer deletes an MCP server by name.
func (a *App) RemoveMCPServer(name string) error {
	a.mu.Lock()
	newCfg, found := a.cfg.WithoutMCPServer(name)
	if !found {
		a.mu.Unlock()
		return fmt.Errorf("mcp server %q not found", name)
	}
	a.cfg = newCfg
	cfg := a.cfg
	a.mu.Unlock()
	return config.Save(cfg)
}

// SetMCPServerEnabled enables or disables an MCP server by name.
func (a *App) SetMCPServerEnabled(name string, enabled bool) error {
	a.mu.Lock()
	newCfg, found := a.cfg.SetMCPServerDisabled(name, !enabled)
	if !found {
		a.mu.Unlock()
		return fmt.Errorf("mcp server %q not found", name)
	}
	a.cfg = newCfg
	cfg := a.cfg
	a.mu.Unlock()
	return config.Save(cfg)
}

// restoreModel resolves the configured model and builds its client.
func (a *App) restoreModel() error {
	id := strings.TrimSpace(a.cfg.DefaultModel)
	if id == "" {
		return errors.New("no default model is configured")
	}
	resolved := a.resolveModelAlias(id)
	var model provider.Model
	var ok bool
	if provID := a.customModelProviderLocked(resolved); provID != "" {
		model = provider.Model{ID: resolved, Label: resolved, APIID: resolved, Provider: provID}
		ok = true
	}
	if !ok {
		model, ok = provider.ModelByID(resolved)
	}
	if !ok {
		if m, found := provider.ModelFromQuery(resolved); found {
			model = m
			ok = true
		}
	}
	if !ok {
		// A custom endpoint or a model added by hand keeps its provider from
		// the config, or falls back to the first key-based provider.
		model = provider.Model{ID: resolved, Label: resolved, APIID: resolved, Provider: a.guessProvider(resolved)}
	}
	if err := a.applyModel(model); err != nil {
		return err
	}
	a.recordCustomModelLocked(model.Provider, model.ID)
	return nil
}

func (a *App) guessProvider(modelID string) string {
	if provID := a.customModelProviderLocked(modelID); provID != "" {
		return provID
	}
	if index := strings.Index(modelID, ":"); index > 0 {
		return modelID[:index]
	}
	// A custom endpoint is configured by base URL, not by a catalog entry or a
	// key, so an unknown model id belongs to it when one is set. Without this
	// the id fell through to a key-based provider and the run failed with a
	// missing-key error even though the endpoint was configured.
	if endpoint := strings.TrimSpace(a.cfg.BaseURLs["openai-compatible"]); endpoint != "" {
		return "openai-compatible"
	}
	if a.store != nil && provider.KeySource(a.store, "openai-compatible") != "" {
		return "openai-compatible"
	}
	// Several named endpoints: take the first by name. Ranging over the map
	// picked a different endpoint from one run to the next.
	named := make([]string, 0, len(a.cfg.BaseURLs))
	for id, endpoint := range a.cfg.BaseURLs {
		if provider.IsCompatible(id) && id != provider.CompatibleID && strings.TrimSpace(endpoint) != "" {
			named = append(named, id)
		}
	}
	if len(named) > 0 {
		sort.Strings(named)
		return named[0]
	}
	if a.store != nil {
		for _, info := range provider.Providers() {
			if provider.IsCompatible(info.ID) && info.ID != provider.CompatibleID && provider.KeySource(a.store, info.ID) != "" {
				return info.ID
			}
		}
	}
	for _, candidate := range provider.Providers() {
		if candidate.NeedsKey && provider.HasKey(a.store, candidate.ID) {
			return candidate.ID
		}
	}
	return "openai"
}

func (a *App) customModelProviderLocked(modelID string) string {
	if a.cfg.CustomModels == nil {
		return ""
	}
	for provID, list := range a.cfg.CustomModels {
		if containsString(list, modelID) {
			return provID
		}
	}
	return ""
}

func (a *App) recordCustomModelLocked(providerID, modelID string) bool {
	providerID = strings.TrimSpace(providerID)
	modelID = strings.TrimSpace(modelID)
	if providerID == "" || modelID == "" {
		return false
	}
	for _, catalogModel := range provider.ModelsFor(providerID) {
		if catalogModel.ID == modelID {
			return false
		}
	}
	if a.cfg.CustomModels == nil {
		a.cfg.CustomModels = map[string][]string{}
	}
	if containsString(a.cfg.CustomModels[providerID], modelID) {
		return false
	}
	a.cfg.CustomModels[providerID] = append(a.cfg.CustomModels[providerID], modelID)
	return true
}

// applyModel validates a model, builds the client and records it.
func (a *App) applyModel(model provider.Model) error {
	info, ok := provider.ByID(model.Provider)
	if !ok {
		a.modelErr = fmt.Errorf("unknown provider %q", model.Provider)
		return a.modelErr
	}
	if info.NeedsKey && !provider.HasKey(a.store, info.ID) {
		if info.OAuth {
			a.modelErr = fmt.Errorf("%s needs a login; run 'termixgo login %s'", info.Label, info.ID)
			return a.modelErr
		}
		a.modelErr = fmt.Errorf("no API key for %s yet; run /setup", info.Label)
		return a.modelErr
	}
	client, err := provider.NewClient(info.ID, provider.BaseURLFor(a.cfg, info.ID), provider.ResolverFor(a.store))
	if err != nil {
		a.modelErr = err
		return err
	}
	if info.OAuth {
		if setter, ok := client.(interface{ SetForceKeyResolver(provider.KeyResolver) }); ok {
			setter.SetForceKeyResolver(provider.ForceResolverFor(a.store))
		}
		// A Codex request must name the ChatGPT account the token belongs to.
		if token, ok := provider.OAuthStore(a.store).Load(info.ID); ok {
			if setter, ok := client.(interface{ SetAccountID(string) }); ok {
				setter.SetAccountID(token.AccountID)
			}
		}
	}
	a.client = client
	a.model = model
	a.wireModel = provider.WireModel(a.cfg, model)
	a.pricing, a.costKnown = provider.PricedFor(a.cfg, model)
	if a.session != nil {
		a.session.SetModel(model.ID)
	}
	a.modelErr = nil
	// A newly selected model may belong to a different login, so fetch its
	// official quota in the background and skip providers that cannot
	// answer: the fetch is a no-op snapshot for them.
	go a.RefreshQuota(context.Background())
	return nil
}

// Events is the channel the UI pumps for agent activity.
func (a *App) Events() <-chan agent.Event { return a.events }

// Config returns a copy of the configuration.
func (a *App) Config() config.Config {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg
}

// Secrets returns the secret store.
func (a *App) Secrets() *secrets.Store { return a.store }

// Workspace is the canonical workspace root.
func (a *App) Workspace() string { return a.workspace }

// CurrentFolder is the folder shown in the UI. It defaults to the workspace
// root and can be changed with /cd without moving the actual workspace.
func (a *App) CurrentFolder() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.currentFolder != "" {
		return a.currentFolder
	}
	return a.workspace
}

// SetCurrentFolder changes the folder shown in the UI.
func (a *App) SetCurrentFolder(path string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.currentFolder = config.CleanFolder(path)
}

// Trusted reports the folder's trust state.
func (a *App) Trusted() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.trusted
}

// CurrentModel returns the selected model.
func (a *App) CurrentModel() provider.Model {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.model
}

// Model returns the model name for the Telegram Agent interface.
func (a *App) Model() string { return a.ModelLabel() }

// SetModel switches model by free text, for the Telegram Agent interface.
func (a *App) SetModel(query string) (string, error) {
	model, err := a.SetModelByQuery(query)
	if err != nil {
		return "", err
	}
	return model.Label, nil
}

// ModelLabel is the short model name for the status bar.
func (a *App) ModelLabel() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.model.Label != "" {
		return a.model.Label
	}
	return a.cfg.DefaultModel
}

// Session returns the live session.
func (a *App) Session() *agent.Session {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.session
}

// RewindLastTurn drops the most recent user turn and any replies after it from
// the live session, persists the session, and returns the popped user prompt.
func (a *App) RewindLastTurn() (string, bool, error) {
	session := a.Session()
	if session == nil {
		return "", false, nil
	}
	prompt, ok := session.PopLastTurn()
	if !ok {
		return "", false, nil
	}
	return prompt, true, session.Save()
}

// currentSession is the unlocked read used from inside a turn, where the
// caller has already decided the session cannot be swapped underneath it.
func (a *App) currentSession() *agent.Session {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.session
}

// Todos returns the plan store.
func (a *App) Todos() *agent.TodoStore { return a.todos }

// Skills returns the discovered skills.
func (a *App) Skills() []skill.Skill {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.skills
}

// Usage returns accumulated token usage.
func (a *App) Usage() provider.Usage {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.usage
}

// Cost returns the estimated spend of the live session, and whether a price
// was known for the model. A free local model reports known with zero.
func (a *App) Cost() (float64, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.costUSD, a.costKnown
}

// CostUnpriced returns how many delegated runs spent tokens without a known
// price. Zero is the common case; nonzero means the spend figure is a floor,
// not a ceiling, because those runs' dollars are untracked.
func (a *App) CostUnpriced() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.costUnpriced
}

// QuotaTracker returns the quota and rolling usage tracker.
func (a *App) QuotaTracker() *QuotaTracker {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.quotaTracker
}

// QuotaSnapshot returns the stored official quota snapshot for a provider.
func (a *App) QuotaSnapshot(providerID string) *provider.QuotaSnapshot {
	tracker := a.QuotaTracker()
	if tracker == nil {
		return nil
	}
	return tracker.Snapshot(providerID)
}

// RefreshQuota asks the active provider for its official usage windows and
// stores the snapshot on the tracker. A failed or unsupported fetch leaves
// the previous snapshot untouched so the gauge keeps showing the last known
// official numbers instead of blanking. It runs synchronously with a short
// timeout; callers that must not block a turn should run it in a goroutine.
func (a *App) RefreshQuota(ctx context.Context) *provider.QuotaSnapshot {
	a.mu.Lock()
	client := a.client
	providerID := a.model.Provider
	tracker := a.quotaTracker
	a.mu.Unlock()
	if client == nil || tracker == nil || providerID == "" {
		return nil
	}
	fetchCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	snap := client.FetchQuota(fetchCtx)
	if snap == nil || len(snap.Windows) == 0 {
		return tracker.Snapshot(providerID)
	}
	tracker.RecordSnapshot(providerID, snap)
	return snap
}

// SetInteractor installs the UI callbacks.
func (a *App) SetInteractor(interactor Interactor) {
	a.mu.Lock()
	a.interactor = interactor
	a.mu.Unlock()
}

// SetEphemeral controls whether a turn writes a session file. One-shot runs
// set it so repeated invocations do not accumulate sessions in CI.
func (a *App) SetEphemeral(ephemeral bool) {
	a.mu.Lock()
	a.ephemeral = ephemeral
	a.mu.Unlock()
	if ephemeral {
		a.session = a.newSessionForAgent(a.ActiveAgent())
	}
}

// Ephemeral reports whether session files are disabled.
func (a *App) Ephemeral() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ephemeral
}

// SetObserver installs a single agent-event observer for one turn and returns
// the claim that releases it. It is how the Telegram bridge follows a run
// without competing with the terminal UI for the event channel.
//
// The slot belongs to whoever claimed it, and a claim is refused rather than
// honoured out of turn. A caller that finds it occupied keeps running and
// simply streams nothing, which is the right outcome: the only such caller is a
// second surface whose turn is about to be refused as busy, because this slot
// guards the same single run that runMu does. Releasing is restricted to the
// holder for the same reason. Before that, a second inbound message installed
// its own observer, lost the run race, and cleared the slot on the way out, so
// the turn that was still streaming lost its sink: the chat sat on
// "Working..." and the prompt returned an empty answer.
//
// A claim of 0 means nothing was installed, and ClearObserver ignores it.
// Passing nil is a forced clear rather than a claim: it exists so a test can
// switch the slot off without holding one, and no run path should use it, since
// that is exactly the unowned release described above.
func (a *App) SetObserver(observer func(agent.Event)) int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	if observer == nil {
		a.observer = nil
		a.observerClaim = 0
		return 0
	}
	if a.observer != nil {
		return 0
	}
	a.observerClaim++
	a.observer = observer
	return a.observerClaim
}

// ClearObserver releases a claim on the observer slot. Only the holder of that
// claim can release it, and a claim of 0 releases nothing.
func (a *App) ClearObserver(claim int64) {
	if claim == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.observerClaim != claim {
		return
	}
	a.observer = nil
	a.observerClaim = 0
}

// AddUsage accumulates token usage into the app and the session.
func (a *App) AddUsage(usage provider.Usage) {
	a.mu.Lock()
	a.usage = a.usage.Add(usage)
	session := a.session
	a.mu.Unlock()
	if session != nil {
		session.AddUsage(usage)
	}
}

// SetTrust updates the folder trust state and persists it.
func (a *App) SetTrust(trusted bool) error {
	a.mu.Lock()
	a.trusted = trusted
	if trusted {
		a.cfg = a.cfg.Trust(a.workspace)
	} else {
		a.cfg = a.cfg.Untrust(a.workspace)
	}
	cfg := a.cfg
	a.mu.Unlock()
	return config.Save(cfg)
}

// UpdateConfig applies a change and persists it.
func (a *App) UpdateConfig(change func(cfg *config.Config)) error {
	a.mu.Lock()
	change(&a.cfg)
	a.cfg = a.cfg.WithRecent(a.workspace)
	a.replacePolicy(agent.ApprovalModeOrDefault(a.cfg))
	a.pricing, a.costKnown = provider.PricedFor(a.cfg, a.model)
	cfg := a.cfg
	a.mu.Unlock()
	return config.Save(cfg)
}

// replacePolicy installs a policy with a new mode while keeping the parts that
// are not about the mode. The caller holds a.mu.
//
// AlwaysAllowed and SessionAllowed survive a policy replacement, and so does
// Memory: it is where the loop records "the operator allowed this tool", so
// dropping it silently stopped the agent learning approval decisions after any
// config write.
func (a *App) replacePolicy(mode agent.ApprovalMode) {
	previous := a.policy
	policy := &agent.ApprovalPolicy{Mode: mode, Memory: a.memory}
	if previous != nil {
		policy.AlwaysAllowed = previous.AlwaysAllowed
		policy.SessionAllowed = previous.SessionAllowed
	}
	a.policy = policy
}

// Policy returns the live approval policy. The pointer is shared with the
// running turn on purpose: an "allow for this session" answer must be visible
// to the loop immediately. The read takes the lock so it does not race with the
// writer in AllowTool.
func (a *App) Policy() *agent.ApprovalPolicy {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.policy
}

// AllowTool permanently allows a tool across sessions. Both maps on the live
// policy are updated, so subagents inheriting AlwaysAllowed and turns reading
// SessionAllowed see the answer without waiting for a restart.
func (a *App) AllowTool(name string) {
	a.mu.Lock()
	a.policy.AllowSession(name)
	a.policy.AllowAlways(name)
	if !containsString(a.cfg.AlwaysAllowedTools, name) {
		a.cfg.AlwaysAllowedTools = append(append([]string{}, a.cfg.AlwaysAllowedTools...), name)
	}
	cfg := a.cfg
	a.mu.Unlock()
	_ = config.Save(cfg)
}

// resolveModelAlias maps friendly shorthand names to specific provider models.
func (a *App) resolveModelAlias(query string) string {
	q := strings.ToLower(strings.TrimSpace(query))
	switch q {
	case "stepfun", "step", "step-plan", "stepfun-plan", "step-3.7-flash", "step-3.7":
		if a.store != nil && (provider.HasKey(a.store, "stepfun-plan") || a.store.Has("provider:stepfun-plan")) && !provider.HasKey(a.store, "stepfun") && !a.store.Has("provider:stepfun") {
			return "stepfun-plan/step-5-preview"
		}
		if a.store != nil && (provider.HasKey(a.store, "stepfun-plan") || a.store.Has("provider:stepfun-plan")) && (q == "stepfun" || q == "step" || q == "stepfun-plan" || q == "step-plan") {
			return "stepfun-plan/step-5-preview"
		}
		return "step-3.7-flash"
	case "muse", "spark", "musespark", "muse-spark", "muse-spart-1.3", "muse-spart":
		return "muse-spark-1.3"
	case "antigravity", "ag", "gemini-antigravity", "gemini-3.8-flash", "gemini-3.8", "gemini-helium", "helium":
		if a.store != nil && (provider.HasKey(a.store, "antigravity") || a.store.Has("oauth:antigravity")) {
			return "antigravity-gemini-helium"
		}
		return "gemini-3.8-flash"
	case "gemini":
		return "gemini-3.8-flash"
	case "copilot", "github-copilot":
		return "copilot-gemini-3.8-flash"
	case "deepseek":
		return "deepseek-chat"
	case "qwen":
		return "qwen-max"
	case "codex", "openai-codex", "codex-sol", "codex-gpt-5.6":
		return "codex-gpt-5.6-sol"
	case "gpt-5.6-sol", "5.6-sol":
		if a.store != nil && provider.UsesOAuth("openai-codex") && provider.HasKey(a.store, "openai-codex") && !provider.HasKey(a.store, "openai") {
			return "codex-gpt-5.6-sol"
		}
		return "gpt-5.6-sol"
	case "openai-compatible", "compatible", "openai_compatible":
		if models := a.ModelsForProvider("openai-compatible"); len(models) > 0 {
			return "openai-compatible:" + models[len(models)-1].ID
		}
		return query
	default:
		return query
	}
}

// isPrimaryModel filters out redundant or older sub-variants for concise display.
func isPrimaryModel(m provider.Model, currentID string) bool {
	if m.ID == currentID {
		return true
	}
	id := strings.ToLower(m.ID)
	if strings.Contains(id, "-contributor") {
		return false
	}
	if strings.Contains(id, "-1.1") || strings.Contains(id, "-1.2") {
		return false
	}
	if strings.Contains(id, "-3.5") || strings.Contains(id, "-3.6") {
		return false
	}
	if strings.Contains(id, "gemini-3.7") {
		return false
	}
	if strings.Contains(id, "-0813") || strings.Contains(id, "-0731") {
		return false
	}
	if strings.Contains(id, "kimi-k2.") {
		return false
	}
	if strings.Contains(id, "glm-4.7") || strings.Contains(id, "glm-5.2") {
		return false
	}
	if strings.Contains(id, "qwen3.7") || strings.Contains(id, "qwen3.6") {
		return false
	}
	if strings.Contains(id, "grok-4.5") || strings.Contains(id, "grok-4.6") {
		return false
	}
	if strings.Contains(id, "claude-opus-5") && !strings.Contains(id, "5-5") && !strings.Contains(id, "5.5") {
		return false
	}
	if strings.Contains(id, "claude-sonnet-4") {
		return false
	}
	if id == "deepseek-v4-flash" {
		return false
	}
	return true
}

// AvailableModelsText formats the list of models for active/configured providers.
func (a *App) AvailableModelsText(lang ...string) string {
	language := "en"
	if len(lang) > 0 && lang[0] == "id" {
		language = "id"
	}
	providers := a.ActiveProviders()
	if len(providers) == 0 {
		if language == "id" {
			return "Belum ada provider model yang dikonfigurasi. Konfigurasi dengan 'termixgo secret <provider>' atau 'termixgo login <provider>'."
		}
		return "No model providers configured yet. Configure with 'termixgo secret <provider>' or 'termixgo login <provider>'."
	}
	var sb strings.Builder
	if language == "id" {
		sb.WriteString("Daftar Model yang Terdaftar & Siap Digunakan:\n\n")
	} else {
		sb.WriteString("Registered & Ready-to-Use Models:\n\n")
	}
	current := a.CurrentModel()
	for _, prov := range providers {
		models := a.ModelsForProvider(prov.ID)
		var filtered []provider.Model
		for _, m := range models {
			if isPrimaryModel(m, current.ID) {
				filtered = append(filtered, m)
			}
		}
		if len(filtered) == 0 {
			filtered = models
		}
		sb.WriteString("- " + prov.Label + " (" + prov.ID + "):\n")
		for _, m := range filtered {
			marker := "  - "
			if (m.Provider == current.Provider && m.ID == current.ID) || (m.Provider == current.Provider && m.APIID != "" && m.APIID == current.APIID) {
				if language == "id" {
					marker = "  * [AKTIF] "
				} else {
					marker = "  * [ACTIVE] "
				}
			}
			sb.WriteString(marker + m.ID)
			if m.Label != "" && m.Label != m.ID {
				sb.WriteString(" (" + m.Label + ")")
			}
			sb.WriteString("\n")
		}
		sb.WriteString("\n")
	}
	if language == "id" {
		sb.WriteString("Ketik /model <nama> untuk beralih.\nContoh cepat: /model stepfun, /model muse, /model antigravity")
	} else {
		sb.WriteString("Type /model <name> to switch.\nQuick examples: /model stepfun, /model muse, /model antigravity")
	}
	return strings.TrimSpace(sb.String())
}

// SetModelByQuery switches model from free text: a catalogue id, a label, a
// substring, or "provider:id" for anything not in the catalogue.
func (a *App) SetModelByQuery(query string) (provider.Model, error) {
	model, err := a.resolveModelQuery(query)
	if err != nil {
		return provider.Model{}, err
	}
	a.mu.Lock()
	err = a.applyModel(model)
	if err == nil {
		a.cfg.DefaultModel = model.ID
		a.recordCustomModelLocked(model.Provider, model.ID)
	}
	cfg := a.cfg
	a.mu.Unlock()
	if err != nil {
		return provider.Model{}, err
	}
	if saveErr := config.Save(cfg); saveErr != nil {
		return model, saveErr
	}
	return model, nil
}

// UseModelByQuery switches the model for this process only. It resolves the
// text exactly as SetModelByQuery does but writes nothing: a one-shot
// termixgo run --model x must not change the model the next terminal opens
// with.
func (a *App) UseModelByQuery(query string) (provider.Model, error) {
	model, err := a.resolveModelQuery(query)
	if err != nil {
		return provider.Model{}, err
	}
	a.mu.Lock()
	err = a.applyModel(model)
	a.mu.Unlock()
	if err != nil {
		return provider.Model{}, err
	}
	return model, nil
}

// UseEffort sets the reasoning effort for this process only.
func (a *App) UseEffort(effort string) error {
	trimmed := strings.ToLower(strings.TrimSpace(effort))
	if trimmed != "" && !config.ValidEffort(trimmed) {
		return fmt.Errorf("effort must be one of %s", strings.Join(config.EffortLevels, ", "))
	}
	a.mu.Lock()
	a.cfg.Effort = trimmed
	a.mu.Unlock()
	return nil
}

// resolveModelQuery turns free text into a model without applying it.
func (a *App) resolveModelQuery(query string) (provider.Model, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return provider.Model{}, errors.New("a model id is required")
	}
	resolved := a.resolveModelAlias(trimmed)
	var model provider.Model
	a.mu.Lock()
	customProv := a.customModelProviderLocked(resolved)
	a.mu.Unlock()
	if customProv != "" {
		model = provider.Model{ID: resolved, Provider: customProv, Label: resolved, APIID: resolved}
	} else if found, ok := provider.ModelFromQuery(resolved); ok {
		model = found
	}
	if model.ID == "" {
		// Keep the current provider and treat the text as a raw model id,
		// which is how a brand-new vendor model is used before the catalogue
		// knows it.
		current := a.CurrentModel()
		providerID := current.Provider
		if providerID == "" {
			providerID = a.guessProvider(resolved)
		}
		model = provider.Model{ID: resolved, Provider: providerID, Label: resolved, APIID: resolved}
	}
	return model, nil
}

// SetBaseURL stores a custom endpoint for a provider, so an OpenAI-compatible
// server or an account-scoped URL has somewhere to point. The address is
// validated before it is saved: a typo here fails every later request, and the
// operator would have to go looking for the cause.
func (a *App) SetBaseURL(providerID, rawURL string) error {
	endpoint, err := provider.NormalizeBaseURL(rawURL)
	if err != nil {
		return err
	}
	a.mu.Lock()
	if a.cfg.BaseURLs == nil {
		a.cfg.BaseURLs = map[string]string{}
	}
	a.cfg.BaseURLs[providerID] = endpoint
	cfg := a.cfg
	a.mu.Unlock()
	return config.Save(cfg)
}

// RemoveCustomModel deletes a custom or mistyped model from config across all providers.
func (a *App) RemoveCustomModel(modelID string) (bool, error) {
	trimmed := strings.TrimSpace(modelID)
	if trimmed == "" {
		return false, errors.New("model id is required")
	}
	removed := false
	err := a.UpdateConfig(func(cfg *config.Config) {
		if cfg.CustomModels == nil {
			return
		}
		for provID, list := range cfg.CustomModels {
			var kept []string
			for _, m := range list {
				if strings.EqualFold(m, trimmed) || strings.EqualFold(provID+":"+m, trimmed) {
					removed = true
				} else {
					kept = append(kept, m)
				}
			}
			if len(kept) == 0 {
				delete(cfg.CustomModels, provID)
			} else {
				cfg.CustomModels[provID] = kept
			}
		}
		if strings.EqualFold(cfg.DefaultModel, trimmed) {
			cfg.DefaultModel = ""
			removed = true
		}
	})
	return removed, err
}

// RemoveSecret deletes the stored API key or OAuth token for a provider.
func (a *App) RemoveSecret(providerID string) error {
	trimmed := strings.ToLower(strings.TrimSpace(providerID))
	if trimmed == "" {
		return errors.New("provider id is required")
	}
	a.mu.Lock()
	store := a.store
	a.mu.Unlock()
	if store == nil {
		return nil
	}
	_ = store.Delete(secrets.ProviderKey(trimmed))
	_ = oauth.NewStore(store).Delete(trimmed)
	_ = store.Delete(secrets.TelegramAccountTokenKey(trimmed))
	return nil
}

// SetApprovalMode changes the approval policy.
func (a *App) SetApprovalMode(mode config.ApprovalMode) error {
	if !config.ValidApprovalMode(mode) {
		return fmt.Errorf("approval mode must be one of ask, edits, all, plan")
	}
	a.mu.Lock()
	a.cfg.ApprovalMode = mode
	a.replacePolicy(agent.ApprovalMode(mode))
	cfg := a.cfg
	a.mu.Unlock()
	return config.Save(cfg)
}

// NewSession starts a fresh conversation for the active agent and clears the
// plan. The previous conversation stays on disk and is reachable from
// /sessions.
func (a *App) NewSession() {
	name := a.ActiveAgent()
	session := a.newSessionForAgent(name)
	a.mu.Lock()
	a.session = session
	if a.agentSessions != nil {
		a.agentSessions[name] = session
	}
	// A steer typed for the old conversation must not become the first
	// message of the new one.
	a.steer = nil
	a.mu.Unlock()
	a.todos.Set(nil)
}

// LoadSession replaces the live session. A session loaded from a named
// agent's directory is pinned to that directory so the next save lands beside
// the file it came from.
func (a *App) LoadSession(session *agent.Session) {
	if session == nil {
		return
	}
	if owner := strings.TrimSpace(session.Agent()); owner != "" && session.StoreDir() == "" {
		if dir, err := agenthome.SessionsDirFor(owner); err == nil {
			session.SetStoreDir(dir)
		}
	}
	a.mu.Lock()
	a.session = session
	a.mu.Unlock()
	a.todos.Set(agent.PruneFinished(session.Todos()))
}

// ResumeSession makes a saved session of the active agent the live one. An
// empty id or "last" picks the newest session of this workspace, so a
// continued run never lands in another project's history.
func (a *App) ResumeSession(id string) error {
	name := a.ActiveAgent()
	dir, err := agenthome.SessionsDirFor(name)
	if err != nil {
		return err
	}
	if id == "" || id == "last" || id == "latest" {
		summary, ok, err := agent.LatestSessionIn(name, dir, a.Workspace())
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("there is no saved session for this workspace to continue")
		}
		id = summary.ID
	}
	session, err := agent.LoadSessionIn(dir, id)
	if err != nil {
		return err
	}
	session.SetAgent(name)
	a.LoadSession(session)
	return nil
}

// Running reports whether a turn is in flight.
func (a *App) Running() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.running
}

// Stop cancels the running turn.
func (a *App) Stop() {
	a.mu.Lock()
	cancel := a.cancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Steer records an operator message for the turn in flight. A turn that has
// already stopped streaming cannot take it, so it stays queued for the caller
// to run as the next turn rather than being lost.
func (a *App) Steer(input string) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return
	}
	a.mu.Lock()
	a.steer = append(a.steer, trimmed)
	a.mu.Unlock()
}

// SteerCount reports how many steers are waiting to be taken.
func (a *App) SteerCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.steer)
}

// activeRun tracks one running turn keyed by its session or caller id.
type activeRun struct {
	key       string
	agentName string
	sessionID string
	cancel    context.CancelFunc
	mu        sync.Mutex
	steer     []string
	// closed is set once the loop has ended: nothing will read a later steer.
	closed bool
}

func (r *activeRun) closeSteer() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
}

// IsSessionRunning reports whether a turn is active for the given session or run key.
func (a *App) IsSessionRunning(runKey string) bool {
	a.activeRunsMu.Lock()
	defer a.activeRunsMu.Unlock()
	_, ok := a.activeRuns[runKey]
	return ok
}

// IsSessionSteerable reports whether a running turn can still read a steer. A
// run whose loop has ended is running but only condensing and saving.
func (a *App) IsSessionSteerable(runKey string) bool {
	a.activeRunsMu.Lock()
	run := a.activeRuns[runKey]
	a.activeRunsMu.Unlock()
	if run == nil {
		return false
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	return !run.closed
}

// SteerSession queues a steer message into the turn in flight for the given session.
func (a *App) SteerSession(runKey, input string) bool {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return false
	}
	a.activeRunsMu.Lock()
	run, ok := a.activeRuns[runKey]
	a.activeRunsMu.Unlock()
	if !ok || run == nil {
		return false
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.closed {
		return false
	}
	run.steer = append(run.steer, trimmed)
	return true
}

// StopSession cancels an active turn for the given session.
func (a *App) StopSession(runKey string) bool {
	a.activeRunsMu.Lock()
	run, ok := a.activeRuns[runKey]
	a.activeRunsMu.Unlock()
	if !ok || run == nil {
		return false
	}
	if run.cancel != nil {
		run.cancel()
		return true
	}
	return false
}

// HarnessProfile reports the harness the next turn will run under. An unset
// profile resolves to the critical default rather than to no harness at all.
func (a *App) HarnessProfile() agent.HarnessProfile {
	return agent.GetHarnessProfile(a.Config().HarnessProfile)
}

// SetHarnessProfile selects a harness profile, so the operator can trade
// thoroughness for speed without editing the config file by hand.
func (a *App) SetHarnessProfile(id string) (agent.HarnessProfile, error) {
	trimmed := strings.TrimSpace(id)
	profile, ok := agent.BuiltinHarnessProfiles[trimmed]
	if !ok {
		return agent.HarnessProfile{}, fmt.Errorf("unknown harness %q; try one of %s", trimmed, strings.Join(agent.HarnessProfileIDs(), ", "))
	}
	if err := a.UpdateConfig(func(cfg *config.Config) { cfg.HarnessProfile = profile.ID }); err != nil {
		return agent.HarnessProfile{}, err
	}
	return profile, nil
}

// TaskModel reports the model configured for an internal task, or "" when the
// active model is used.
func (a *App) TaskModel(kind string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	cfg := a.cfg
	if kind == agent.TaskTitle {
		return strings.TrimSpace(cfg.TitleModel)
	}
	return strings.TrimSpace(cfg.CompactionModel)
}

// SetTaskModel sets and saves the model for an internal task. A blank value
// clears it back to the active model.
func (a *App) SetTaskModel(kind, id string) error {
	trimmed := strings.TrimSpace(id)
	if trimmed != "" {
		if _, err := resolveSubagentModel(a.Config(), trimmed); err != nil {
			return err
		}
	}
	return a.UpdateConfig(func(cfg *config.Config) {
		if kind == agent.TaskTitle {
			cfg.TitleModel = trimmed
			return
		}
		cfg.CompactionModel = trimmed
	})
}

// SetEffort sets the session-wide reasoning effort and saves it. A level the
// build does not know is rejected here rather than sent on the wire, where the
// provider would answer 400 and lose the turn.
func (a *App) SetEffort(effort string) error {
	trimmed := strings.ToLower(strings.TrimSpace(effort))
	if trimmed != "" && !config.ValidEffort(trimmed) {
		return fmt.Errorf("effort must be one of %s, or empty for the provider default", strings.Join(config.EffortLevels, ", "))
	}
	return a.UpdateConfig(func(cfg *config.Config) { cfg.Effort = trimmed })
}

// EffortFor returns the reasoning effort in force for one model.
func (a *App) EffortFor(modelID string) string {
	return a.Config().EffortFor(modelID)
}

// taskClient resolves the client, model id and effort for an internal task.
//
// A configured task model that has no usable credential or endpoint is not an
// error the caller should surface: the task still has to run, and the active
// model is a correct fallback. Only an app with no working model at all fails.
func (a *App) taskClient(kind string) (provider.Client, string, string, error) {
	a.mu.Lock()
	activeClient := a.client
	activeModel := a.model
	wire := a.wireModel
	taskModel := ""
	if kind == agent.TaskTitle {
		taskModel = strings.TrimSpace(a.cfg.TitleModel)
	} else {
		taskModel = strings.TrimSpace(a.cfg.CompactionModel)
	}
	cfg := a.cfg
	a.mu.Unlock()

	if taskModel != "" {
		if client, model, err := a.subagentClient(taskModel); err == nil {
			return client, provider.WireModel(cfg, model), cfg.EffortFor(model.ID), nil
		}
	}
	if activeClient == nil {
		return nil, "", "", fmt.Errorf("%w: no model is configured for the %s task", ErrNoModel, kind)
	}
	return activeClient, wire, cfg.EffortFor(activeModel.ID), nil
}

// historyBudget is the token budget a request's history is trimmed to, from the
// active model's window. The stored transcript is bounded by the same number so
// that what is kept on disk matches what the model was reading.
func (a *App) historyBudget() int {
	a.mu.Lock()
	window := a.model.Window()
	a.mu.Unlock()
	return agent.HistoryBudget(window)
}

// PendingWindow returns the model's context window when the history has grown
// past the point where a brief of the older turns would pay for itself, and 0
// when it is still small enough to keep whole.
//
// The band is 60 to 85 percent of the history budget. Above the top the request
// itself has to be trimmed, and there is no room left to spend on a summary
// call; below the bottom the brief would cost more than the turns it replaces,
// so the plain trim is cheaper and just as correct.
func (a *App) PendingWindow() int {
	a.mu.Lock()
	session := a.session
	a.mu.Unlock()
	return a.pendingWindowFor(session)
}

func (a *App) pendingWindowFor(session *agent.Session) int {
	a.mu.Lock()
	window := a.model.Window()
	cfg := a.cfg
	a.mu.Unlock()
	if session == nil {
		return 0
	}
	if strings.TrimSpace(cfg.CompactionModel) == "" {
		// A dedicated model is the reason this is worth doing on its own; with
		// none configured the plain trim stays the whole story.
		return 0
	}
	budget := agent.HistoryBudget(window)
	if budget <= 0 {
		return 0
	}
	used := agent.EstimateMessages(session.Messages())
	if used < budget*3/5 || used > budget*85/100 {
		return 0
	}
	return window
}

// maybeCompactHistory runs the condensation call at most once per crossing.
//
// It is deliberately best effort: a summary that fails leaves the plain trim in
// charge, which is exactly what happened before this existed, so a provider
// hiccup degrades the session instead of stopping it.
func (a *App) maybeCompactHistory(ctx context.Context, session *agent.Session) {
	window := a.pendingWindowFor(session)
	if window == 0 {
		return
	}
	messages := session.Messages()
	start := agent.CurrentTurnStart(messages)
	if start < 1 {
		return
	}
	transcript := agent.RenderTranscript(messages[:start])
	if strings.TrimSpace(transcript) == "" {
		return
	}
	client, model, effort, err := a.taskClient(agent.TaskCompaction)
	if err != nil {
		return
	}
	brief, usage, err := agent.SummarizeHistory(ctx, client, model, effort, transcript)
	if err != nil {
		return
	}
	// The condensation call spent real tokens on its own model; record them
	// even when the brief turns out unusable, because the spend happened
	// either way.
	a.recordTaskUsage(session, agent.TaskCompaction, model, usage)
	if brief == "" {
		return
	}
	if session.InsertSummary(brief) {
		a.emit(agent.Event{Kind: agent.EventNotice, Text: "Condensed the earlier turns into a brief to keep the context small."})
	}
}

// ForceCompact manually condenses earlier session turns into a brief, reducing context size.
func (a *App) ForceCompact(ctx context.Context) (bool, error) {
	a.mu.Lock()
	session := a.session
	a.mu.Unlock()
	return a.ForceCompactSession(ctx, session)
}

// ForceCompactSession manually condenses earlier turns of the given session into a brief.
func (a *App) ForceCompactSession(ctx context.Context, session *agent.Session) (bool, error) {
	if !a.runQueue.tryAcquire(PriorityOperator) {
		return false, fmt.Errorf("cannot compact while a turn is in flight")
	}
	defer a.runQueue.release()
	if !a.runMu.TryLock() {
		return false, fmt.Errorf("cannot compact while a turn is in flight")
	}
	defer a.runMu.Unlock()

	if session == nil {
		return false, fmt.Errorf("no active session")
	}
	messages := session.Messages()
	start := agent.CurrentTurnStart(messages)
	if start < 1 {
		start = len(messages)
		if start < 2 {
			return false, fmt.Errorf("not enough history to compact")
		}
	}
	transcript := agent.RenderTranscript(messages[:start])
	if strings.TrimSpace(transcript) == "" {
		return false, fmt.Errorf("history transcript is empty")
	}
	client, model, effort, err := a.taskClient(agent.TaskCompaction)
	if err != nil {
		return false, fmt.Errorf("task client error: %w", err)
	}
	brief, usage, err := agent.SummarizeHistory(ctx, client, model, effort, transcript)
	if err != nil {
		return false, fmt.Errorf("compaction failed: %w", err)
	}
	a.recordTaskUsage(session, agent.TaskCompaction, model, usage)
	if brief == "" {
		return false, fmt.Errorf("compaction returned empty brief")
	}
	if session.InsertSummary(brief) {
		_ = session.Save()
		a.emit(agent.Event{Kind: agent.EventNotice, Text: "Manually condensed earlier turns into a brief."})
		return true, nil
	}
	return false, fmt.Errorf("could not insert summary into session")
}

// TakeSteer drains the steering queue and returns what was in it. Both the
// runner and the UI call this, so whichever gets there first owns the message
// and it is never run twice.
func (a *App) TakeSteer() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.steer) == 0 {
		return nil
	}
	taken := a.steer
	a.steer = nil
	return taken
}

// env builds the per-run tool environment for the active agent.
func (a *App) env() *agent.Env {
	return a.envFor(a.ActiveAgent())
}

// envFor builds the per-run tool environment for one agent: its workspace,
// persona files, memory, journal, search index and skills.
func (a *App) envFor(agentName string) *agent.Env {
	ctx := a.agentContextFor(agentName)
	cfg := a.Config()
	return &agent.Env{
		Workspace:  ctx.workspace,
		AgentName:  ctx.name,
		AgentHome:  ctx.home,
		Config:     cfg,
		Secrets:    a.store,
		Skills:     ctx.skills,
		Memory:     ctx.memory,
		Todos:      a.todos,
		Trusted:    ctx.trusted,
		Processes:  a.processes,
		Subagents:  a.subagents,
		Schedules:  a.schedules,
		AddCronJob: a.addCronJobSummary,
		// The journal is shared with the runner, which records into it, and read
		// back by search_memory, which is why the same store is passed here.
		Journal: ctx.journal,
		// The full-text index behind search_memory. Nil degrades that tool to
		// its substring fallback rather than failing the turn.
		Search:         ctx.search,
		Emit:           a.emit,
		Approve:        a.approve,
		SessionAllowed: a.folderGrantsFor(ctx.workspace),
		AlwaysAllowed:  stringSet(cfg.AlwaysAllowedTools),
		Ask:            a.ask,
		RunSubagent:    a.runSubagent,
		SendChannel: func(callCtx context.Context, req agent.ChannelSendRequest) (string, error) {
			return a.sendChannelFrom(callCtx, ctx.workspace, req)
		},
		ListChannelChats: func(callCtx context.Context, req agent.ChannelChatListRequest) (string, error) {
			return a.listChannelChatsFor(callCtx, ctx.name, req)
		},
		ReadChannelHistory: func(callCtx context.Context, req agent.ChannelHistoryRequest) (string, error) {
			return a.readChannelHistoryFor(callCtx, ctx.name, req)
		},
		Extract:    a.extractFromPage,
		ReviewPlan: a.reviewPlan,
	}
}

// PlanReviewer is an Interactor that can show a plan for approval in its own
// dialog. The terminal UI is one; a chat channel is reviewed by a question.
type PlanReviewer interface {
	ReviewPlan(plan string) (agent.PlanReview, error)
}

// reviewPlan shows a submitted plan to the operator, in the front end's plan
// dialog when it has one and as a two-answer question otherwise. An approval
// with a mode is saved, so the next turn is out of plan mode too; the running
// turn is switched by the tool result.
func (a *App) reviewPlan(plan string) (agent.PlanReview, error) {
	a.mu.Lock()
	interactor := a.interactor
	a.mu.Unlock()
	var review agent.PlanReview
	var err error
	if reviewer, ok := interactor.(PlanReviewer); ok {
		review, err = reviewer.ReviewPlan(plan)
	} else {
		review, err = agent.AskPlanReview(a.ask, plan)
	}
	if err == nil && review.Approved && review.Mode != "" {
		if saveErr := a.SetApprovalMode(config.ApprovalMode(review.Mode)); saveErr != nil {
			return review, nil
		}
	}
	return review, err
}

// extractFromPage answers a question about a fetched page on the internal
// task model (the compaction model when one is set, else the active one) and
// records the call in the session ledger under that model.
func (a *App) extractFromPage(ctx context.Context, url, prompt, content string) (string, error) {
	client, model, effort, err := a.taskClient(agent.TaskCompaction)
	if err != nil {
		return "", err
	}
	answer, usage, err := agent.ExtractFromPage(ctx, client, model, effort, url, prompt, content)
	a.recordTaskUsage(a.Session(), agent.TaskExtract, model, usage)
	return answer, err
}

// mcpEnvPrefix namespaces a server's environment inside the secret store, and
// mcpHeadersPrefix does the same for the HTTP headers of a remote server.
const (
	mcpEnvPrefix     = "mcp-env:"
	mcpHeadersPrefix = "mcp-headers:"
)

// mcpEnvFor returns a server's environment from the secret store.
func (a *App) mcpEnvFor(name string) map[string]string {
	return a.mcpSecretMap(mcpEnvPrefix, name)
}

// mcpHeadersFor returns a remote server's HTTP headers from the secret store.
func (a *App) mcpHeadersFor(name string) map[string]string {
	return a.mcpSecretMap(mcpHeadersPrefix, name)
}

// mcpSecretMap reads one JSON object from the secret store. The store is keyed
// by prefix and server name so a header and an environment value of the same
// name never collide.
func (a *App) mcpSecretMap(prefix, name string) map[string]string {
	values := map[string]string{}
	if a.store == nil {
		return values
	}
	raw := strings.TrimSpace(a.store.Get(prefix + strings.ToLower(strings.TrimSpace(name))))
	if raw == "" {
		return values
	}
	if err := json.Unmarshal([]byte(raw), &values); err != nil || values == nil {
		return map[string]string{}
	}
	return values
}

// saveMCPEnv stores a server's environment in the 0600 secret file.
func (a *App) saveMCPEnv(name string, env map[string]string) error {
	return a.saveMCPSecretMap(mcpEnvPrefix, name, env)
}

// saveMCPHeaders stores a remote server's headers in the 0600 secret file.
func (a *App) saveMCPHeaders(name string, headers map[string]string) error {
	return a.saveMCPSecretMap(mcpHeadersPrefix, name, headers)
}

func (a *App) saveMCPSecretMap(prefix, name string, values map[string]string) error {
	if a.store == nil {
		return errors.New("no secret store is available")
	}
	data, err := json.Marshal(values)
	if err != nil {
		return err
	}
	return a.store.Set(prefix+strings.ToLower(strings.TrimSpace(name)), string(data))
}

// migrateMCPEnv moves any environment a config.json still carries into the
// secret store and removes it from the config, so a token that was written to
// the world-readable file by an older version ends up owner-only.
func (a *App) migrateMCPEnv() {
	migrated := map[string]bool{}
	for _, server := range a.Config().MCPServers {
		if len(server.Env) == 0 && len(server.Headers) == 0 {
			continue
		}
		if len(server.Env) > 0 {
			env := a.mcpEnvFor(server.Name)
			for key, value := range server.Env {
				env[key] = value
			}
			if err := a.saveMCPEnv(server.Name, env); err != nil {
				continue
			}
		}
		if len(server.Headers) > 0 {
			headers := a.mcpHeadersFor(server.Name)
			for key, value := range server.Headers {
				headers[key] = value
			}
			if err := a.saveMCPHeaders(server.Name, headers); err != nil {
				continue
			}
		}
		migrated[strings.ToLower(strings.TrimSpace(server.Name))] = true
	}
	if len(migrated) == 0 {
		return
	}
	_ = a.UpdateConfig(func(c *config.Config) {
		for index := range c.MCPServers {
			if migrated[strings.ToLower(strings.TrimSpace(c.MCPServers[index].Name))] {
				c.MCPServers[index].Env = nil
				c.MCPServers[index].Headers = nil
			}
		}
	})
}

// isolatedEnv returns a per-run environment for a scheduled job. It shares the
// model, tools, secrets and search, but keeps a throwaway todo store and an
// emitter that does not fold usage into the operator's live session, so a
// background turn cannot rewrite the operator's plan or its spend.
func (a *App) isolatedEnv() *agent.Env {
	return a.isolatedEnvFor(a.ActiveAgent())
}

// isolatedEnvFor is isolatedEnv for one agent's workspace and persona.
func (a *App) isolatedEnvFor(agentName string) *agent.Env {
	base := a.envFor(agentName)
	base.Todos = agent.NewTodoStore()
	base.Emit = func(event agent.Event) {
		a.emitInto(event, false)
	}
	return base
}

// Processes exposes the background process manager.
func (a *App) Processes() *agent.ProcessManager { return a.processes }

// Shutdown stops everything the app started. The command calls it on exit so a
// dev server does not outlive the terminal that started it.
func (a *App) Shutdown() {
	a.StopScheduler()
	a.stopGatewayNotifier()
	a.StopChannels()
	a.StopTelegram()
	defer agent.CloseLanguageServers()
	// Cancel a turn in flight, then hold the single-run slot while the stores
	// it writes are closed. runOn takes the same slot for the whole turn, so a
	// turn that starts after this point is refused and one already running is
	// waited out. Without it a late write (a file snapshot, an edit backup,
	// the search index) landed after Close and raced a caller tearing the
	// workspace state directory down.
	a.Stop()
	if a.runQueue != nil {
		a.runQueue.close()
	}
	a.runMu.Lock()
	defer a.runMu.Unlock()

	if a.processes != nil {
		a.processes.Shutdown()
		a.subagents.StopAll()
		a.schedules.StopAll()
	}
	a.mu.Lock()
	pool := a.mcp
	a.mcp = nil
	store := a.search
	a.search = nil
	contexts := a.agentCtx
	a.agentCtx = map[string]*agentContext{}
	a.mu.Unlock()
	if pool != nil {
		pool.Close()
	}
	if store != nil {
		_ = store.Close()
	}
	// The default agent shares the store above; every other agent opened its
	// own index and that connection has to go with it.
	for _, ctx := range contexts {
		if ctx != nil && ctx.search != nil && ctx.search != store {
			_ = ctx.search.Close()
		}
	}
}

func (a *App) emit(event agent.Event) {
	a.emitInto(event, true)
}

// Emit broadcasts an agent event to the event stream.
func (a *App) Emit(event agent.Event) {
	a.emit(event)
}

// emitInto is the shared emit path. A scheduled run calls it with foldUsage
// false so its usage and spend never land on the operator's live session or
// app total; the throwaway session still accounts for itself.
func (a *App) emitInto(event agent.Event, foldUsage bool) {
	a.recordAudit(event)
	if event.Kind == agent.EventTurnStart {
		a.mu.Lock()
		a.turnStep = 0
		a.turnPending = nil
		a.turnStartCost = a.costUSD
		a.mu.Unlock()
	}
	if event.Kind == agent.EventProcessEnd {
		// A worker announced completion; forward it to chat so a 24/7
		// operator hears about it without watching the terminal. Delivery
		// runs off the emit path so a slow send never blocks a turn.
		go func(text string) {
			_ = a.Notify(context.Background(), text)
		}(event.Text)
	}
	if event.Kind == agent.EventRateLimit && event.RateLimit != nil {
		a.mu.Lock()
		tracker := a.quotaTracker
		prov := a.model.Provider
		a.mu.Unlock()
		if tracker != nil {
			tracker.RecordRateLimit(prov, event.RateLimit)
			if (prov == "qwen-token-plan" || prov == "stepfun-plan" || prov == "qwen" || prov == "stepfun") && (event.RateLimit.TokensLimit > 0 || event.RateLimit.RequestsLimit > 0) {
				var usedPct float64
				var resetAt *time.Time
				display := "Plan Quota"
				if event.RateLimit.TokensLimit > 0 && event.RateLimit.PercentTokensRemaining() >= 0 {
					usedPct = 100 - event.RateLimit.PercentTokensRemaining()
					resetAt = event.RateLimit.TokensReset
					display = "Token Quota"
				} else if event.RateLimit.RequestsLimit > 0 && event.RateLimit.PercentRequestsRemaining() >= 0 {
					usedPct = 100 - event.RateLimit.PercentRequestsRemaining()
					resetAt = event.RateLimit.RequestsReset
					display = "Request Quota"
				}
				snap := &provider.QuotaSnapshot{
					Provider:  prov,
					FetchedAt: time.Now(),
					Windows: []provider.QuotaWindow{
						{
							Key:         provider.QuotaSessionKey,
							DisplayName: display,
							UsedPercent: usedPct,
							ResetsAt:    resetAt,
						},
					},
				}
				tracker.RecordSnapshot(prov, snap)
			}
		}
	}
	if event.Kind == agent.EventTurnEnd {
		a.mu.Lock()
		tracker := a.quotaTracker
		prov := a.model.Provider
		mod := a.model.ID
		pending := a.turnPending
		a.turnPending = nil
		a.mu.Unlock()
		if tracker != nil && prov == "muse" {
			if snap := provider.MuseUsageSnapshot(); snap != nil {
				tracker.RecordSnapshot(prov, snap)
			}
		}
		if tracker != nil {
			// The turn total folds delegated spend in, but the quota window
			// belongs to the model that spent it: each delegated run is
			// recorded under its own provider and model, and the parent is
			// charged only what is left.
			for _, delegated := range pending {
				tracker.RecordUsage(delegated.provider, delegated.model, delegated.usage)
			}
			tracker.RecordUsage(prov, mod, subtractDelegated(event.Usage, pending))
		}
		// The turn just consumed real provider quota, so re-fetch the
		// official numbers in the background. The snapshot lands on the
		// tracker and the header gauge picks it up on the next render.
		// Ephemeral one-shot runs skip it: they exit immediately and the
		// extra request would only slow the answer.
		a.mu.Lock()
		ephemeral := a.ephemeral
		a.mu.Unlock()
		if !ephemeral {
			go a.RefreshQuota(context.Background())
		}
	}
	if foldUsage && event.Kind == agent.EventUsage {
		a.recordUsageEvent(event)
	}
	if foldUsage && event.Kind == agent.EventContext {
		a.recordMeasuredContext(event.Usage.PromptTokens)
	}
	if event.Kind == agent.EventToolEnd {
		a.recordToolResult(event.ToolName, event.ToolOK)
	}
	if foldUsage {
		switch event.Kind {
		case agent.EventUsage, agent.EventTurnEnd:
			// Every usage event carries the run's running total, so assigning is
			// correct and also repairs the value after a resumed session.
			a.mu.Lock()
			a.costUSD = event.CostUSD
			a.costKnown = event.CostKnown
			a.costUnpriced = event.CostUnpriced
			a.mu.Unlock()
		}
	}
	a.mu.Lock()
	observer := a.observer
	a.mu.Unlock()
	if observer != nil {
		observer(event)
	}
	if event.Kind == agent.EventWake {
		// A wake is the only thing that tells the model background work needs
		// it, so it is not a display event to drop: a stream of text deltas can
		// fill the buffer at the moment a subagent finishes. The sender is a
		// background goroutine, so waiting for room costs the run nothing; the
		// bound keeps it from waiting forever when no front end is reading.
		select {
		case a.events <- event:
		case <-time.After(wakeSendTimeout):
		}
		return
	}
	select {
	case a.events <- event:
	default:
		// Dropping a display event is better than blocking the run; the
		// final state is always reconciled by the UI.
	}
}

// wakeSendTimeout bounds how long a wake waits for room in the event buffer.
var wakeSendTimeout = 10 * time.Second

// recordAudit appends a metadata-only line for a finished tool call or turn.
// The ledger never carries a prompt, a result or a secret.
func (a *App) recordAudit(event agent.Event) {
	ledger := a.audit
	if ledger == nil {
		return
	}
	switch event.Kind {
	case agent.EventToolEnd:
		_ = ledger.Record(audit.Entry{
			Workspace: a.workspace,
			Kind:      "tool",
			Name:      event.ToolName,
			OK:        event.ToolOK,
			Millis:    event.ToolMillis,
		})
	case agent.EventTurnEnd:
		a.mu.Lock()
		model := a.model
		turnStartCost := a.turnStartCost
		a.mu.Unlock()
		sessionID := ""
		if session := a.currentSession(); session != nil {
			sessionID = session.ID()
		}
		entry := audit.Entry{
			Workspace:        a.workspace,
			Kind:             "turn",
			OK:               event.StopReason == "stop",
			StopReason:       event.StopReason,
			InputTokens:      event.Usage.PromptTokens,
			OutputTokens:     event.Usage.CompletionTokens,
			SessionID:        sessionID,
			Provider:         model.Provider,
			Model:            model.ID,
			BillingMode:      string(model.BillingMode()),
			AuthType:         string(model.BillingMode().AuthType()),
			TotalTokens:      event.Usage.TotalTokens,
			CacheReadTokens:  event.Usage.CacheReadTokens,
			CacheWriteTokens: event.Usage.CacheWriteTokens,
			ReasoningTokens:  event.Usage.ReasoningTokens,
		}
		// The event's cost is the session's running total, so the turn's own
		// cost is the part past where the turn began. An unpriced turn writes
		// no cost at all rather than a zero that reads as free.
		if event.CostKnown {
			if cost := event.CostUSD - turnStartCost; cost >= 0 {
				entry.CostUSD = &cost
			}
		}
		_ = ledger.Record(entry)
	}
}

// AuditTail returns the newest audit entries, oldest first.
func (a *App) AuditTail(limit int) ([]audit.Entry, error) {
	a.mu.Lock()
	ledger := a.audit
	a.mu.Unlock()
	if ledger == nil {
		return nil, nil
	}
	return ledger.Tail(limit)
}

// noteFolderDecision turns the operator's answer about a mutating tool into
// a folder-scoped grant, so the trust gate stops asking for a tool the
// operator has already cleared at this folder's prompt. Session answers live
// for the run; "always" additionally persists under this folder's config
// entry, which is a statement about the folder - the global tool list keeps
// its separate, weaker meaning.
func (a *App) noteFolderDecision(tool string, decision agent.Decision) {
	switch decision {
	case agent.DecisionAllowSession:
		a.recordFolderGrant(tool)
	case agent.DecisionAllowAlways:
		a.recordFolderGrant(tool)
		// Every surface must mean the same thing by "always". The terminal
		// writes the tool-level grant from its own answer; a channel answers
		// through this path, so it writes it here too, or an "Always" button
		// over Telegram would only silence the folder gate and the same tool
		// would ask again on the next turn.
		a.AllowTool(tool)
		_ = a.UpdateConfig(func(cfg *config.Config) {
			cfg.AllowInFolder(a.workspace, tool)
		})
	}
}

func (a *App) recordFolderGrant(tool string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.folderGranted == nil {
		a.folderGranted = map[string]bool{}
	}
	a.folderGranted[tool] = true
}

// folderGrants merges the persisted folder-always answers with the grants
// made during this run, for the workspace the app was launched in.
func (a *App) folderGrants() map[string]bool {
	return a.folderGrantsFor(a.workspace)
}

// folderGrantsFor is folderGrants for one folder. A fresh copy per turn keeps
// config edits and answers given mid-run visible to the next turn without
// sharing mutable state.
func (a *App) folderGrantsFor(folder string) map[string]bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	persisted := a.cfg.ToolsAllowedInFolder(folder)
	out := make(map[string]bool, len(persisted)+4)
	for _, name := range persisted {
		out[name] = true
	}
	for name, ok := range a.folderGranted {
		if ok {
			out[name] = true
		}
	}
	return out
}

func (a *App) approve(request agent.ApprovalRequest) agent.Decision {
	a.mu.Lock()
	interactor := a.interactor
	a.mu.Unlock()
	if interactor == nil {
		return agent.DecisionDeny
	}
	decision := interactor.Approve(request)
	a.noteFolderDecision(request.Tool, decision)
	return decision
}

func (a *App) ask(question string, options []string) (string, error) {
	a.mu.Lock()
	interactor := a.interactor
	a.mu.Unlock()
	if interactor == nil {
		return "", errors.New("the operator is not available for questions")
	}
	return interactor.Ask(question, options)
}

// runSubagent is the delegation path of the terminal's active agent.
func (a *App) runSubagent(ctx context.Context, subType, prompt string) (string, agent.SubagentSpend, error) {
	return a.runSubagentFor(ctx, a.env(), a.ActiveAgent(), false, subType, prompt)
}

// runSubagentFor runs one delegated task for a specific run. It applies the
// agent's delegation settings before any model call: a guest or a
// non-auto-approving agent asks the operator first, and the per-turn fan-out
// cap is a hard stop.
func (a *App) runSubagentFor(ctx context.Context, parent *agent.Env, agentName string, guest bool, subType, prompt string) (string, agent.SubagentSpend, error) {
	cfg := a.Config()
	children, _ := cfg.DelegationLimits(agentName)
	if guest || !cfg.DelegationAutoApprove(agentName) {
		req := agent.ApprovalRequest{
			Tool:   "subagent",
			Detail: strings.TrimSpace(subType) + ": " + strings.TrimSpace(prompt),
			Risk:   string(agent.RiskEdit),
		}
		decision := agent.DecisionDeny
		if parent != nil && parent.Approve != nil {
			decision = parent.Approve(req)
		} else {
			decision = a.approve(req)
		}
		if !decision.Allowed() {
			return "", agent.SubagentSpend{}, errors.New("the operator did not approve the delegation")
		}
	}
	a.mu.Lock()
	if children > 0 && a.turnDelegations >= children {
		a.mu.Unlock()
		return "", agent.SubagentSpend{}, fmt.Errorf("delegation limit reached: at most %d subagent(s) per turn", children)
	}
	a.turnDelegations++
	a.mu.Unlock()
	return a.runSubagentHead(ctx, parent, subType, prompt)
}

// runSubagentHead resolves the client and model, then runs the nested pass.
func (a *App) runSubagentHead(ctx context.Context, parent *agent.Env, subType, prompt string) (string, agent.SubagentSpend, error) {
	a.mu.Lock()
	client := a.client
	model := a.model
	primary := strings.TrimSpace(a.cfg.SubagentModels[strings.ToLower(strings.TrimSpace(subType))])
	if primary == "" && strings.ToLower(strings.TrimSpace(subType)) == "image" {
		primary = strings.TrimSpace(a.cfg.ImageModel)
	}
	fallbacks := append([]string(nil), a.cfg.SubagentFallbacks...)
	a.mu.Unlock()
	if client == nil {
		return "", agent.SubagentSpend{}, errors.New("no provider client is available")
	}

	// An explicit fallback chain is authoritative: a subagent stays on the
	// providers the operator listed and never silently lands on another one.
	if len(fallbacks) > 0 {
		var lastErr error
		seen := map[string]bool{}
		for _, query := range subagentChain(primary, fallbacks) {
			roleClient, roleModel, err := a.subagentClient(query)
			if err != nil {
				lastErr = err
				continue
			}
			key := roleModel.Provider + ":" + roleModel.ID
			if seen[key] {
				continue
			}
			seen[key] = true
			report, spend, runErr := agent.RunSubagent(ctx, parent, roleClient, roleModel, subType, prompt, agent.SubagentMaxSteps)
			if runErr == nil {
				return report, spend, nil
			}
			if !subagentFallback(runErr) {
				return "", spend, runErr
			}
			lastErr = runErr
		}
		if lastErr == nil {
			lastErr = errors.New("no subagent model is available")
		}
		return "", agent.SubagentSpend{}, lastErr
	}

	// No chain: the role model, then the active model.
	if primary != "" {
		if roleClient, roleModel, err := a.subagentClient(primary); err == nil && roleModel.ID != model.ID {
			report, spend, runErr := agent.RunSubagent(ctx, parent, roleClient, roleModel, subType, prompt, agent.SubagentMaxSteps)
			if runErr == nil {
				return report, spend, nil
			}
			if !subagentFallback(runErr) {
				return "", spend, runErr
			}
		}
	}
	return agent.RunSubagent(ctx, parent, client, model, subType, prompt, agent.SubagentMaxSteps)
}

// subagentChain is the role's model followed by the fallbacks, blank entries
// dropped, so the caller can iterate one ordered list.
func subagentChain(primary string, fallbacks []string) []string {
	chain := make([]string, 0, len(fallbacks)+1)
	if strings.TrimSpace(primary) != "" {
		chain = append(chain, primary)
	}
	for _, entry := range fallbacks {
		if strings.TrimSpace(entry) != "" {
			chain = append(chain, entry)
		}
	}
	return chain
}

// subagentClient resolves a subagent's configured model and returns a cached
// client for its provider.
func (a *App) subagentClient(query string) (provider.Client, provider.Model, error) {
	model, err := resolveSubagentModel(a.Config(), query)
	if err != nil {
		return nil, provider.Model{}, err
	}
	info, ok := provider.ByID(model.Provider)
	if !ok {
		return nil, provider.Model{}, fmt.Errorf("unknown provider %q", model.Provider)
	}
	if info.NeedsKey && provider.KeySource(a.store, info.ID) == "" {
		return nil, provider.Model{}, fmt.Errorf("%s has no credential", info.ID)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if cached, ok := a.subagentClients[info.ID]; ok {
		return cached, model, nil
	}
	client, err := provider.NewClient(info.ID, provider.BaseURLFor(a.cfg, info.ID), provider.ResolverFor(a.store))
	if err != nil {
		return nil, provider.Model{}, err
	}
	if info.OAuth {
		if setter, ok := client.(interface {
			SetForceKeyResolver(provider.KeyResolver)
		}); ok {
			setter.SetForceKeyResolver(provider.ForceResolverFor(a.store))
		}
		if token, ok := provider.OAuthStore(a.store).Load(info.ID); ok {
			if setter, ok := client.(interface{ SetAccountID(string) }); ok {
				setter.SetAccountID(token.AccountID)
			}
		}
	}
	if a.subagentClients == nil {
		a.subagentClients = map[string]provider.Client{}
	}
	a.subagentClients[info.ID] = client
	return client, model, nil
}

// resolveSubagentModel turns "provider:model" or "provider/model" or a
// catalogue id into a model.
func resolveSubagentModel(cfg config.Config, query string) (provider.Model, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return provider.Model{}, errors.New("the subagent model is empty")
	}
	if index := strings.Index(trimmed, ":"); index > 0 {
		if _, ok := provider.ByID(trimmed[:index]); ok {
			if model, ok := provider.ModelFromQuery(trimmed); ok {
				return model, nil
			}
		}
	}
	if model, ok := provider.ModelFromQuery(trimmed); ok {
		return model, nil
	}
	if index := strings.Index(trimmed, "/"); index > 0 {
		if _, ok := provider.ByID(trimmed[:index]); ok {
			wire := strings.TrimLeft(trimmed[index+1:], "/")
			return provider.Model{ID: trimmed, Provider: trimmed[:index], Label: wire, APIID: wire}, nil
		}
	}
	return provider.Model{}, fmt.Errorf("unknown subagent model %q", query)
}

// subagentFallback reports whether a delegated run failed in a way that another
// model can cover: a spent quota or a provider that is briefly unavailable.
func subagentFallback(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	for _, needle := range []string{
		"quota", "rate limit", "too many requests", "429", "402",
		"exhausted", "insufficient", "credit", "billing", "payment",
		"overloaded", "unavailable", "502", "503", "504",
	} {
		if strings.Contains(message, needle) {
			return true
		}
	}
	return false
}

// RunTurn runs one operator turn, streaming events to the UI.
func (a *App) RunTurn(ctx context.Context, input string) error {
	return a.runTurn(ctx, input)
}

// RunTurnWithImages runs a turn in the live conversation with attachments on
// the first user message. The terminal composer uses it so an image the
// operator attached reaches a vision model exactly the way a photo sent over a
// chat channel does.
func (a *App) RunTurnWithImages(ctx context.Context, input string, images []provider.Image) error {
	return a.runTurnWithImages(ctx, input, images)
}

// RunTurnWithTools runs one turn narrowed to the named tools, for
// `termixgo run --allow-tools/--deny-tools`. The lists apply to this turn
// only and are never saved.
func (a *App) RunTurnWithTools(ctx context.Context, input string, images []provider.Image, allow, deny []string) error {
	return a.runWithOptions(ctx, input, runOptions{images: images, toolsAllow: allow, toolsDeny: deny})
}

// runTurn is the single path a turn takes, whether it was typed in the TUI,
// sent over Telegram or passed to `termixgo run`. Sharing it keeps the model,
// budget, approval policy and tool wiring identical everywhere.
//
// The single-run slot is taken with TryLock rather than Lock: a second caller
// must be told the agent is busy instead of queueing behind a turn it cannot
// see, which is what let a Telegram prompt block the terminal indefinitely.
func (a *App) runTurn(ctx context.Context, input string) error {
	return a.runTurnWithImages(ctx, input, nil)
}

// runTurnWithImages is runTurn with images attached to the first user message,
// which is how an uploaded image reaches a vision model.
func (a *App) runTurnWithImages(ctx context.Context, input string, images []provider.Image) error {
	return a.runOn(ctx, input, images, nil)
}

// runOptions selects what one turn runs against. A nil session is the live
// operator conversation; a session passed in belongs to the caller (a
// scheduled job, one channel chat) and never becomes the operator's session.
type runOptions struct {
	modelOverride string
	images        []provider.Image
	session       *agent.Session
	// agentName is whose workspace, persona and model the turn uses. Empty
	// means the active terminal agent.
	agentName string
	// caller* identify who sent the request on WhatsApp or Telegram.
	callerName      string
	callerChannel   string
	callerChatID    string
	callerChatName  string
	callerAccount   string
	callerSenderID  string
	callerSenderAlt string
	callerPhone     string
	callerIsGroup   bool
	// interactor answers this run's approvals. A channel turn installs its
	// own, so a guest's approval lands in the operator's chat; the terminal
	// leaves it nil and keeps the UI's interactor.
	interactor Interactor
	// guest marks a non-operator turn: the admin-only tools are removed, the
	// approval policy always asks, and secrets are withheld.
	guest bool
	// maxSteps and costBudgetUSD override the configured ceilings for this
	// run, which is how one guest chat is bounded.
	maxSteps      int
	costBudgetUSD float64
	// toolsAllow and toolsDeny narrow the registry for one run, the way
	// Claude Code's --allowedTools does. They are never persisted: the next
	// turn offers the full set again.
	toolsAllow []string
	toolsDeny  []string
	// isolated marks a throwaway session: the turn runs, its answer returns,
	// and no session file is written.
	isolated bool
	// priority orders this caller against the other surfaces that share the
	// single run slot. Zero means the operator.
	priority RunPriority
	// observer receives agent events for this specific run directly, ensuring
	// progress streaming works even during concurrent runs across profiles.
	observer func(agent.Event)
}

// runOn is the single run path for a caller that only knows the session it
// owns. A non-nil session is a scheduled run that must not touch the
// operator's conversation, so it is never saved and its todos are not
// published.
func (a *App) runOn(ctx context.Context, input string, images []provider.Image, isolated *agent.Session) error {
	if isolated != nil {
		return a.runWithOptions(ctx, input, runOptions{images: images, session: isolated, isolated: true})
	}
	return a.runWithOptions(ctx, input, runOptions{images: images})
}

// runWithOptions is the single run path. Every caller goes through it so the
// model, budget, approval policy, tool wiring and agent context stay identical
// whether the turn came from the terminal, a channel or a schedule.
//
// A run is locked per session or channel profile so tasks across different
// channels (WhatsApp, Telegram, or different agent profiles) can execute
// concurrently without blocking each other. A terminal run keeps the exclusive
// slot, admitted by runQueue with priority: a scheduled job or the heartbeat can
// no longer make the operator's request bounce, and the operator waits a bounded
// time instead of being refused at once. runMu stays behind the queue as the
// exclusion that Close and ForceCompactSession observe for the whole turn.
func (a *App) runWithOptions(ctx context.Context, input string, opts runOptions) error {
	agentName := strings.TrimSpace(opts.agentName)
	if agentName == "" {
		agentName = a.ActiveAgent()
	}

	runKey := "terminal:" + agentName
	if opts.session != nil && opts.session.ID() != "" {
		runKey = opts.session.ID()
	} else {
		priority := opts.priority
		if priority == 0 {
			priority = PriorityOperator
		}
		release, err := a.acquireTurn(ctx, priority)
		if err != nil {
			return err
		}
		defer release()
		if !a.runMu.TryLock() {
			return ErrBusy
		}
		defer a.runMu.Unlock()
	}

	a.activeRunsMu.Lock()
	if a.activeRuns == nil {
		a.activeRuns = make(map[string]*activeRun)
	}
	if _, running := a.activeRuns[runKey]; running {
		a.activeRunsMu.Unlock()
		return ErrBusy
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	curRun := &activeRun{
		cancel:    cancel,
		key:       runKey,
		agentName: agentName,
		sessionID: runKey,
	}
	a.activeRuns[runKey] = curRun
	a.activeRunsMu.Unlock()

	defer func() {
		a.activeRunsMu.Lock()
		delete(a.activeRuns, runKey)
		a.activeRunsMu.Unlock()
	}()

	a.mu.Lock()
	a.turnDelegations = 0
	a.mu.Unlock()

	if opts.interactor != nil && opts.session == nil {
		a.mu.Lock()
		previous := a.interactor
		a.interactor = opts.interactor
		a.mu.Unlock()
		defer func() {
			a.mu.Lock()
			a.interactor = previous
			a.mu.Unlock()
		}()
	}

	client, currentModel, model := a.agentModel(agentName)
	if opts.modelOverride != "" {
		var err error
		client, currentModel, err = a.subagentClient(opts.modelOverride)
		if err != nil {
			return err
		}
		model = provider.WireModel(a.Config(), currentModel)
	}
	if client == nil {
		a.mu.Lock()
		modelErr := a.modelErr
		a.mu.Unlock()
		if modelErr != nil && agentName == a.ActiveAgent() {
			return fmt.Errorf("%w: %v", ErrNoModel, modelErr)
		}
		return ErrNoModel
	}
	window := currentModel.Window()
	price, costKnown := a.pricingFor(currentModel)

	if opts.session == nil {
		a.mu.Lock()
		a.running = true
		a.cancel = cancel
		a.mu.Unlock()
		defer func() {
			a.mu.Lock()
			a.cancel = nil
			a.running = false
			a.mu.Unlock()
		}()
	}

	runEnv := a.envForRun(agentName, opts.guest)
	if opts.session != nil {
		// A run that belongs to a caller keeps a throwaway todo store and an
		// emitter that does not fold its usage into the operator's live
		// session; the owned session still accounts for itself.
		runEnv = a.isolatedEnvForRun(agentName, opts.guest)
		// The store is the run's own, but the plan is the chat's: it starts
		// from what the session saved, so an item from the last turn can
		// still be checked off, and it is saved back when the turn ends.
		runEnv.Todos.Set(agent.PruneFinished(opts.session.Todos()))
	}
	if opts.observer != nil {
		origEmit := runEnv.Emit
		obs := opts.observer
		runEnv.Emit = func(event agent.Event) {
			obs(event)
			if origEmit != nil {
				origEmit(event)
			}
		}
	}
	runEnv.CallerName = opts.callerName
	runEnv.CallerChannel = opts.callerChannel
	runEnv.CallerChatID = opts.callerChatID
	runEnv.CallerChatName = opts.callerChatName
	runEnv.CallerAccount = opts.callerAccount
	runEnv.CallerSenderID = opts.callerSenderID
	runEnv.CallerSenderAlt = opts.callerSenderAlt
	runEnv.CallerPhone = opts.callerPhone
	runEnv.CallerIsGroup = opts.callerIsGroup

	if opts.interactor != nil {
		if ctxApprover, ok := opts.interactor.(interface {
			ApproveContext(context.Context, agent.ApprovalRequest) agent.Decision
		}); ok {
			runEnv.Approve = func(req agent.ApprovalRequest) agent.Decision {
				return ctxApprover.ApproveContext(runCtx, req)
			}
		} else {
			runEnv.Approve = func(req agent.ApprovalRequest) agent.Decision {
				return opts.interactor.Approve(req)
			}
		}
		if ask, ok := opts.interactor.(interface {
			Ask(string, []string) (string, error)
		}); ok {
			runEnv.Ask = ask.Ask
		}
		// A plan from a channel turn is reviewed in that chat, never in the
		// terminal, and its approval switches only this turn: the terminal's
		// saved approval mode is the operator's, not the chat's.
		interactor := opts.interactor
		ask := runEnv.Ask
		runEnv.ReviewPlan = func(plan string) (agent.PlanReview, error) {
			if reviewer, ok := interactor.(PlanReviewer); ok {
				return reviewer.ReviewPlan(plan)
			}
			if ask == nil {
				return agent.PlanReview{}, errors.New("this chat cannot review a plan")
			}
			return agent.AskPlanReview(ask, plan)
		}
	} else if opts.session != nil && opts.guest {
		runEnv.Approve = func(agent.ApprovalRequest) agent.Decision {
			return agent.DecisionDeny
		}
		runEnv.ReviewPlan = nil
	}

	// Delegation belongs to this run: its agent, guest state and ceilings.
	// Without this a channel turn of a named agent would delegate as the
	// terminal's active agent.
	runEnv.RunSubagent = func(runCtx context.Context, subType, prompt string) (string, agent.SubagentSpend, error) {
		return a.runSubagentFor(runCtx, runEnv, agentName, opts.guest, subType, prompt)
	}
	// A channel turn keeps one-shot subagents: a background worker's wake goes
	// to the terminal's event stream, never to the chat that started it, and a
	// chat must not continue a worker the terminal owns.
	if opts.session != nil {
		runEnv.Subagents = nil
		runEnv.Schedules = nil
		runEnv.NoWake = true
	}
	if opts.guest {
		runEnv.AddCronJob = nil
	}

	// A best-effort snapshot before the turn, so a bad edit can be undone
	// with /rewind. It never fails the turn: outside git, or when git is
	// slow, the turn simply runs without a new checkpoint.
	agent.AutoCheckpoint(runCtx, runEnv.Workspace)

	cfg := a.Config()
	runTools := a.toolsFor(agentName, opts.guest)
	// A one-shot run may narrow the registry to the tools the operator
	// named: the allow list wins first, then the deny list removes from
	// what is left. An allow list that matches nothing is refused rather
	// than sending a turn the model cannot act on.
	if len(opts.toolsAllow) > 0 {
		narrowed := runTools.Only(opts.toolsAllow...)
		if len(narrowed.Tools()) == 0 {
			return fmt.Errorf("none of --allow-tools matches a tool: %s", strings.Join(opts.toolsAllow, ", "))
		}
		runTools = narrowed
	}
	if len(opts.toolsDeny) > 0 {
		runTools = runTools.Without(opts.toolsDeny...)
	}
	runner := &agent.Runner{
		Client: client,
		Model:  model,
		Config: cfg,
		Env:    runEnv,
		Tools:  runTools,
		Policy: a.policyFor(agentName, opts.guest),
		// cfg.MaxSteps is the whole per-turn ceiling, so an interactive turn
		// pauses once, at the number the operator configured. A guest run may
		// carry a tighter ceiling.
		MaxSteps:      ceilingSteps(cfg.MaxSteps, opts.maxSteps),
		Harness:       cfg.HarnessProfile,
		ContextBudget: agent.HistoryBudget(window),
		Pricing:       price,
		CostKnown:     costKnown,
		CostBudgetUSD: ceilingBudget(cfg.CostBudgetUSD, opts.costBudgetUSD),
		Effort:        cfg.EffortFor(currentModel.ID),
		Steer: func() []string {
			var steers []string
			curRun.mu.Lock()
			if len(curRun.steer) > 0 {
				steers = append(steers, curRun.steer...)
				curRun.steer = nil
			}
			curRun.mu.Unlock()
			if opts.session == nil {
				if global := a.TakeSteer(); len(global) > 0 {
					steers = append(steers, global...)
				}
			}
			return steers
		},
		Journal: runEnv.Journal,
		// A registry past the inline cap switches to tool search for this turn
		// even when the operator did not ask for it: sending 400 schemas can
		// make a model answer with nothing at all, and the core set plus
		// find_tools still reaches every tool.
		ToolSearch: cfg.ToolSearchEnabled || shouldDeferTools(len(runTools.Tools())),
		TurnImages: opts.images,
	}
	session := opts.session
	if session == nil {
		session = a.currentSession()
	}
	// A saved turn is marked in flight and flushed at each durable point, so a
	// crash leaves a transcript the loader can close off instead of losing the
	// request and every tool result behind it. An isolated or ephemeral turn
	// keeps no file and pays nothing for this.
	if !opts.isolated && !a.Ephemeral() {
		session.BeginTurn()
		_ = session.Save()
		defer func() {
			session.EndTurn()
			_ = session.Save()
		}()
		runner.Persist = func() { _ = session.Save() }
	}
	err := runner.Run(runCtx, session, input)
	curRun.closeSteer()
	if err != nil {
		return err
	}
	if opts.session == nil {
		// The finished plan stays in the transcript; the store starts the next
		// task empty.
		remaining := agent.PruneFinished(a.todos.Items())
		a.todos.Set(remaining)
		session.SetTodos(remaining)
	} else {
		session.SetTodos(agent.PruneFinished(runEnv.Todos.Items()))
	}
	if opts.isolated || a.Ephemeral() {
		return nil
	}
	// Condensation runs between turns, never inside one: rewriting history
	// while the loop is reading it would change the conversation under the
	// model that is answering. It is best effort, so a failed call leaves the
	// plain trim in charge.
	a.maybeCompactHistory(ctx, session)
	// Naming happens after the turn, off the critical path, and is best effort:
	// a session keeps its derived title rather than losing it to a failed call.
	a.maybeNameSession(ctx, session)
	// The stored transcript is bounded by the same budget the request uses, and
	// this runs whatever the compaction setting is: bounding a session that has
	// no dedicated model is the point, since the plain trim only ever reached
	// the request while the file and the in-memory history kept growing.
	if !session.Condensed() && session.CompactStoredHistory(a.historyBudget()) {
		runEnv.Emit(agent.Event{
			Kind: agent.EventNotice,
			Text: "Condensed the stored transcript to the context budget so the session file and memory stay bounded. Older turns read as they already did for the model.",
		})
	}
	return session.Save()
}

// maybeNameSession asks the title model for a name. Only the first turn can
// name a session: after that the operator has seen the title and a silent
// rename would read as a different session.
//
// Like compaction, this runs only when a title model is configured. Falling
// back to the active model here would put a second request inside every session
// and delay the end of the first turn, which is a cost and a latency the
// operator never asked for; an explicit setting is the whole point of the
// feature.
func (a *App) maybeNameSession(ctx context.Context, session *agent.Session) {
	if session == nil || session.Turns() != 1 || strings.TrimSpace(session.Title()) != "" {
		return
	}
	if strings.TrimSpace(a.Config().TitleModel) == "" {
		return
	}
	transcript := agent.RenderTranscript(session.Messages())
	if strings.TrimSpace(transcript) == "" {
		return
	}
	client, model, effort, err := a.taskClient(agent.TaskTitle)
	if err != nil {
		return
	}
	title, usage, err := agent.SuggestTitle(ctx, client, model, effort, transcript)
	if err != nil {
		return
	}
	// The naming call is recorded under the title model even when it answers
	// nothing usable: the tokens were spent either way.
	a.recordTaskUsage(session, agent.TaskTitle, model, usage)
	if title == "" {
		return
	}
	session.SetTitle(title)
}

// GitDiff returns the current git diff of the workspace.
func (a *App) GitDiff(ctx context.Context) (string, error) {
	env := a.env()
	cmd := exec.CommandContext(ctx, "git", "diff")
	proc.Detach(cmd)
	cmd.Dir = env.Workspace
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git diff failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// RunPrompt runs one turn for the Telegram bridge, forwarding short progress
// lines and returning the final answer text.
func (a *App) RunPrompt(ctx context.Context, prompt string, progress func(string)) (string, error) {
	notice := ""
	stopReason := ""
	var captureMu sync.Mutex
	var progressObserver func(agent.Event)
	if progress != nil {
		// The opening line is part of the contract: the caller shows it at once,
		// before the first event arrives.
		progress("Working...")
		progressObserver = func(event agent.Event) {
			switch {
			case event.Kind == agent.EventNotice && strings.TrimSpace(event.Text) != "":
				captureMu.Lock()
				notice = event.Text
				captureMu.Unlock()
			case event.Kind == agent.EventError && event.Err != nil:
				captureMu.Lock()
				notice = event.Err.Error()
				captureMu.Unlock()
			case event.Kind == agent.EventTurnEnd:
				captureMu.Lock()
				stopReason = event.StopReason
				captureMu.Unlock()
			}
			if line := telegramProgressLine(event); line != "" {
				progress(line)
			}
		}
	}
	session := a.currentSession()
	mark := session.MessageCount()
	if err := a.runWithOptions(ctx, prompt, runOptions{observer: progressObserver}); err != nil {
		return "", err
	}
	// Report only what this turn produced. Falling back to the session's last
	// answer would send an earlier turn's reply again when the model said
	// nothing, which reads as the agent repeating itself.
	if answer := strings.TrimSpace(session.LastAssistantTextSince(mark)); answer != "" {
		return answer, nil
	}
	captureMu.Lock()
	capturedNotice := notice
	capturedStop := stopReason
	captureMu.Unlock()
	if capturedNotice != "" {
		return capturedNotice, nil
	}
	return emptyTurnMessage(capturedStop), nil
}

// RunPromptWithImage runs one turn with an image attached to the prompt, for a
// photo the operator sent. mediaType is a MIME type and data is base64.
func (a *App) RunPromptWithImage(ctx context.Context, prompt, mediaType, data string, progress func(string)) (string, error) {
	notice := ""
	stopReason := ""
	var captureMu sync.Mutex
	var progressObserver func(agent.Event)
	if progress != nil {
		progress("Working...")
		progressObserver = func(event agent.Event) {
			switch {
			case event.Kind == agent.EventNotice && strings.TrimSpace(event.Text) != "":
				captureMu.Lock()
				notice = event.Text
				captureMu.Unlock()
			case event.Kind == agent.EventError && event.Err != nil:
				captureMu.Lock()
				notice = event.Err.Error()
				captureMu.Unlock()
			case event.Kind == agent.EventTurnEnd:
				captureMu.Lock()
				stopReason = event.StopReason
				captureMu.Unlock()
			}
			if line := telegramProgressLine(event); line != "" {
				progress(line)
			}
		}
	}
	// A photo can be larger than a provider accepts. Scale it down before the
	// turn so it is not rejected, and so the oversized bytes never enter the
	// session, where every later turn would resend and fail on them.
	if raw, err := base64.StdEncoding.DecodeString(data); err == nil {
		if shrunk, changed := agent.ShrinkImage(raw); changed {
			data = base64.StdEncoding.EncodeToString(shrunk)
			mediaType = "image/png"
		}
	}
	images := []provider.Image{{MediaType: mediaType, Data: data}}
	session := a.currentSession()
	mark := session.MessageCount()
	if err := a.runWithOptions(ctx, prompt, runOptions{images: images, observer: progressObserver}); err != nil {
		return "", err
	}
	if answer := strings.TrimSpace(session.LastAssistantTextSince(mark)); answer != "" {
		return answer, nil
	}
	captureMu.Lock()
	capturedNotice := notice
	capturedStop := stopReason
	captureMu.Unlock()
	if capturedNotice != "" {
		return capturedNotice, nil
	}
	return emptyTurnMessage(capturedStop), nil
}

// RunVoicePrompt runs a turn initiated from a voice note. If the active model
// errors and a voice fallback model is configured, it retries with the voice model.
func (a *App) RunVoicePrompt(ctx context.Context, prompt string, progress func(string)) (string, error) {
	answer, err := a.RunPrompt(ctx, prompt, progress)
	if err == nil {
		return answer, nil
	}

	a.mu.Lock()
	voiceModelID := strings.TrimSpace(a.cfg.VoiceModel)
	maxSteps := a.cfg.MaxSteps
	a.mu.Unlock()

	if voiceModelID == "" {
		return "", err
	}

	if progress != nil {
		progress(fmt.Sprintf("Falling back to voice model (%s)...", voiceModelID))
	}

	roleClient, roleModel, clientErr := a.subagentClient(voiceModelID)
	if clientErr != nil {
		return "", fmt.Errorf("active turn failed (%v), and voice fallback model error: %w", err, clientErr)
	}

	report, spend, subErr := agent.RunSubagent(ctx, a.env(), roleClient, roleModel, string(agent.SubagentGeneral), prompt, maxSteps)
	if subErr != nil {
		return "", fmt.Errorf("active turn failed (%v), and voice fallback turn error: %w", err, subErr)
	}

	session := a.currentSession()
	session.AddUser(prompt)
	session.AddAssistant(report, "", nil, nil)
	// The voice fallback runs through RunSubagent, which emits through the
	// parent's Env.Emit (a.emitInto). That path already folds the delegated
	// usage, cost and ledger entries into the live session, so adding them
	// again here would double-count the fallback turn.
	a.AddUsage(spend.Usage)
	_ = session.Save()

	return report, nil
}

// VoiceModel returns the configured voice model.
func (a *App) VoiceModel() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg.VoiceModel
}

// SetVoiceModel sets and saves the voice model.
func (a *App) SetVoiceModel(model string) error {
	a.mu.Lock()
	a.cfg.VoiceModel = strings.TrimSpace(model)
	cfg := a.cfg
	a.mu.Unlock()
	return config.Save(cfg)
}

// ImageModel returns the configured image creation model.
func (a *App) ImageModel() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg.ImageModel
}

// SetImageModel sets and saves the image creation model and updates the image subagent role.
func (a *App) SetImageModel(model string) error {
	a.mu.Lock()
	trimmed := strings.TrimSpace(model)
	a.cfg.ImageModel = trimmed
	if a.cfg.SubagentModels == nil {
		a.cfg.SubagentModels = map[string]string{}
	}
	if trimmed != "" {
		a.cfg.SubagentModels["image"] = trimmed
	} else {
		delete(a.cfg.SubagentModels, "image")
	}
	cfg := a.cfg
	a.mu.Unlock()
	return config.Save(cfg)
}

// ModelsForProvider returns the provider's catalogue models plus any custom
// models the operator has configured or is currently running on that provider.
func (a *App) ModelsForProvider(providerID string) []provider.Model {
	models := provider.ModelsFor(providerID)
	seen := make(map[string]bool, len(models)+4)
	for _, m := range models {
		seen[m.ID] = true
	}

	a.mu.Lock()
	customList := append([]string(nil), a.cfg.CustomModels[providerID]...)
	current := a.model
	baseURL := strings.TrimSpace(a.cfg.BaseURLs[providerID])
	a.mu.Unlock()

	detail := "Custom model"
	if baseURL != "" {
		detail = baseURL
	}
	for _, id := range customList {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		models = append(models, provider.Model{
			ID:          id,
			Provider:    providerID,
			Label:       id,
			APIID:       id,
			Description: detail,
		})
	}
	if current.Provider == providerID && strings.TrimSpace(current.ID) != "" && !seen[current.ID] {
		label := current.Label
		if label == "" {
			label = current.ID
		}
		models = append(models, provider.Model{
			ID:          current.ID,
			Provider:    providerID,
			Label:       label,
			APIID:       current.WireID(),
			Description: detail,
		})
	}
	return models
}

// ActiveProviders lists the providers the operator can use right now: the
// current provider, providers with a stored key or login, or providers with a
// custom base URL or custom models configured.
func (a *App) ActiveProviders() []provider.Provider {
	a.mu.Lock()
	current := a.model.Provider
	store := a.store
	baseURLs := a.cfg.BaseURLs
	customModels := a.cfg.CustomModels
	a.mu.Unlock()

	var active []provider.Provider
	seen := make(map[string]bool)
	for _, info := range provider.Providers() {
		hasCatalog := len(provider.ModelsFor(info.ID)) > 0
		hasCustomModels := len(customModels[info.ID]) > 0
		hasKey := provider.KeySource(store, info.ID) != ""
		hasCustomURL := strings.TrimSpace(baseURLs[info.ID]) != ""
		if !hasCatalog && !hasCustomModels && info.ID != current && !provider.IsCompatible(info.ID) {
			continue
		}
		if info.ID == current {
			active = append(active, info)
			seen[info.ID] = true
			continue
		}
		if hasKey || hasCustomURL || hasCustomModels {
			active = append(active, info)
			seen[info.ID] = true
		}
	}
	// Synthesize named OpenAI-compatible endpoints so each registered
	// compatible server appears as its own provider.
	for id := range baseURLs {
		if !provider.IsCompatible(id) || id == provider.CompatibleID || seen[id] {
			continue
		}
		info, ok := provider.ByID(id)
		if !ok {
			continue
		}
		hasCustomModels := len(customModels[id]) > 0
		hasKey := provider.KeySource(store, id) != ""
		hasCustomURL := strings.TrimSpace(baseURLs[id]) != ""
		if !hasCustomModels && !hasKey && !hasCustomURL {
			continue
		}
		active = append(active, info)
		seen[id] = true
	}
	for id, models := range customModels {
		if !provider.IsCompatible(id) || id == provider.CompatibleID || seen[id] {
			continue
		}
		if len(models) == 0 {
			continue
		}
		info, ok := provider.ByID(id)
		if !ok {
			continue
		}
		active = append(active, info)
		seen[id] = true
	}
	return active
}

// telegramProgressLine renders one event as a short chat line.
func telegramProgressLine(event agent.Event) string {
	switch event.Kind {
	case agent.EventToolStart:
		if event.ToolLabel != "" {
			return event.ToolLabel
		}
		if event.ToolName != "" {
			return "Running " + event.ToolName + "..."
		}
	case agent.EventToolEnd:
		label := event.ToolLabel
		if label == "" && event.ToolName != "" {
			label = "Ran " + event.ToolName
		}
		if label != "" {
			if !event.ToolOK {
				return label + " (failed)"
			}
			return label
		}
	case agent.EventNotice:
		return event.Text
	case agent.EventError:
		if event.Err != nil {
			return event.Err.Error()
		}
	}
	return ""
}

// Status renders the short status block shared by /status and the bot.
func (a *App) Status() string {
	usage := a.Usage()
	done, total := a.todos.Progress()
	session := a.Session()
	trust := "untrusted"
	if a.Trusted() {
		trust = "trusted"
	}
	model := a.CurrentModel()
	activeAgent := a.ActiveAgent()
	agentLine := "agent: " + activeAgent
	if paths, err := agenthome.Resolve(activeAgent, a.Config().Agent(activeAgent).Workspace); err == nil {
		agentLine = fmt.Sprintf("agent: %s (%s)", activeAgent, paths.Workspace)
	}
	lines := []string{
		fmt.Sprintf("workspace: %s (%s)", a.workspace, trust),
		agentLine,
		fmt.Sprintf("model: %s (%s)", orNone(a.ModelLabel()), orNone(model.Provider)),
	}
	if plan, ok := model.Plan(); ok {
		lines = append(lines, fmt.Sprintf("billing: %s (%s, not dollars)", plan.Name, plan.CreditUnit))
	}
	lines = append(lines,
		fmt.Sprintf("approval: %s", a.Config().ApprovalMode),
		fmt.Sprintf("turn: %s", a.runQueueStatus()),
		fmt.Sprintf("context: %s", a.contextUsage()),
		fmt.Sprintf("session: %s, %d turn(s)", session.ID(), session.Turns()),
		fmt.Sprintf("plan: %d/%d complete", done, total),
		fmt.Sprintf("billed: %d in, %d out", usage.PromptTokens, usage.CompletionTokens),
	)
	if err := a.ModelError(); err != nil {
		lines = append(lines, "model problem: "+err.Error())
	}
	a.mu.Lock()
	botStatus := a.botStatus
	healthStatus := a.healthStatus
	a.mu.Unlock()
	if botStatus != "" {
		lines = append(lines, "telegram: "+botStatus)
	} else {
		lines = append(lines, "telegram: off")
	}
	if healthStatus != "" {
		lines = append(lines, "health alerts: "+healthStatus)
	}
	if line := sandbox.Describe(a.Config().Sandbox); line != "" {
		lines = append(lines, "sandbox: "+line)
	}
	return strings.Join(lines, "\n")
}

// HasModel reports whether a usable model is configured.
func (a *App) HasModel() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.client != nil
}

// ModelError reports why the configured model has no usable client. It is nil
// when the model is ready. The label can name a model while this is set: the
// id is configured, but its key or endpoint is missing.
func (a *App) ModelError() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.modelErr
}

// ContextUsage renders how much of the model's window the conversation is
// using, which is the number that explains an unexpected trim.
func (a *App) ContextUsage() string {
	session := a.Session()
	key := fmt.Sprintf("%s|%s|%d", session.ID(), a.CurrentModel().ID, session.MessageCount())
	a.ctxUsageMu.Lock()
	if key == a.ctxUsageKey && time.Since(a.ctxUsageAt) < contextUsageTTL {
		value := a.ctxUsageVal
		a.ctxUsageMu.Unlock()
		return value
	}
	a.ctxUsageMu.Unlock()
	value := a.contextUsage()
	a.ctxUsageMu.Lock()
	a.ctxUsageKey, a.ctxUsageAt, a.ctxUsageVal = key, time.Now(), value
	a.ctxUsageMu.Unlock()
	return value
}

// contextUsageTTL bounds how stale a cached gauge may be while the history is
// unchanged, so an edited memory file or a new tool still shows up.
const contextUsageTTL = 5 * time.Second

// measuredContext is one provider-reported request size.
type measuredContext struct {
	tokens    int
	sessionID string
	modelID   string
	mark      int
}

// recordMeasuredContext keeps the provider's count of the request a step
// just sent. The step's own answer and tool results are appended after this
// point, so they are added to the figure as an estimate until the next step
// measures again.
func (a *App) recordMeasuredContext(promptTokens int) {
	session := a.Session()
	if session == nil || promptTokens <= 0 {
		return
	}
	a.mu.Lock()
	a.measured = measuredContext{tokens: promptTokens, sessionID: session.ID(), modelID: a.model.ID, mark: session.MessageCount()}
	a.mu.Unlock()
	a.ctxUsageMu.Lock()
	a.ctxUsageKey = ""
	a.ctxUsageMu.Unlock()
}

func (a *App) contextUsage() string {
	session := a.Session()
	model := a.CurrentModel()
	a.mu.Lock()
	measured := a.measured
	a.mu.Unlock()
	if measured.tokens > 0 && measured.sessionID == session.ID() && measured.modelID == model.ID {
		messages := session.Messages()
		mark := min(max(measured.mark, 0), len(messages))
		return agent.MeasuredContextHint(measured.tokens+agent.EstimateMessages(messages[mark:]), messages, model.Window())
	}
	// The numerator is the whole request estimate, not just the stored
	// messages: the system prompt and the tool schemas are sent (and
	// billed) on every step. Only the schemas a request actually carries
	// are counted: with tool search on (always past the defer threshold)
	// that is the always-on set plus what this session discovered, and
	// counting the whole catalogue made an empty session read as 44% full.
	overhead := agent.EstimateTokens(agent.BuildSystem(a.env(), model.ID))
	if a.tools != nil {
		toolSearch := a.Config().ToolSearchEnabled || shouldDeferTools(len(a.tools.Tools()))
		if advertised := agent.AdvertisedTools(a.tools, toolSearch, session.DiscoveredTools()); advertised != nil {
			overhead += agent.EstimateToolSchemas(advertised.Definitions())
		}
	}
	// The model is named in the header already; repeating it here took the
	// status line's room.
	return agent.ContextHint(session.Messages(), overhead, model.Window(), "")
}

// NeedsSetup reports whether onboarding is required.
func (a *App) NeedsSetup() bool {
	return !a.HasModel()
}

// ReloadSkills refreshes the skill list of the active agent.
func (a *App) ReloadSkills() {
	agentName := a.ActiveAgent()
	ctx := a.agentContextFor(agentName)
	skills, err := skill.Discover(ctx.workspace)
	if err != nil {
		return
	}
	a.mu.Lock()
	if current, ok := a.agentCtx[agentName]; ok {
		current.skills = skills
	}
	if agentName == config.FinalAgentName {
		a.skills = skills
	}
	a.mu.Unlock()
}

// Tools exposes the tool registry for /tools.
func (a *App) Tools() *agent.Registry { return a.tools }

func stringSet(values []string) map[string]bool {
	set := make(map[string]bool, len(values))
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			set[trimmed] = true
		}
	}
	return set
}

// pricingFor resolves a model's price and whether it is known.
func (a *App) pricingFor(model provider.Model) (provider.Pricing, bool) {
	return provider.PricedFor(a.Config(), model)
}

func containsString(values []string, needle string) bool {
	for _, value := range values {
		if value == needle {
			return true
		}
	}
	return false
}

func orNone(value string) string {
	if strings.TrimSpace(value) == "" {
		return "none"
	}
	return value
}

// ceilingSteps is the per-turn step ceiling for one run: the configured value
// unless a caller supplied a positive override.
func ceilingSteps(configured, override int) int {
	if override > 0 {
		return override
	}
	return configured
}

// ceilingBudget is the dollar ceiling for one run: the configured value unless
// a caller supplied a positive override.
func ceilingBudget(configured, override float64) float64 {
	if override > 0 {
		return override
	}
	return configured
}
