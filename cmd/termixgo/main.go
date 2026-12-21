// Command termixgo is the Termixgo terminal agent: a single binary that runs
// the agent loop entirely in the terminal, with no web view and no runtime
// beyond the binary itself.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/term"

	"github.com/99apps-id/termixgo/internal/agent"
	"github.com/99apps-id/termixgo/internal/agenthome"
	"github.com/99apps-id/termixgo/internal/api"
	"github.com/99apps-id/termixgo/internal/app"
	"github.com/99apps-id/termixgo/internal/audit"
	"github.com/99apps-id/termixgo/internal/browser"
	"github.com/99apps-id/termixgo/internal/config"
	"github.com/99apps-id/termixgo/internal/cron"
	"github.com/99apps-id/termixgo/internal/eval"
	"github.com/99apps-id/termixgo/internal/health"
	"github.com/99apps-id/termixgo/internal/mcp"
	"github.com/99apps-id/termixgo/internal/oauth"
	"github.com/99apps-id/termixgo/internal/provider"
	"github.com/99apps-id/termixgo/internal/sandbox"
	"github.com/99apps-id/termixgo/internal/secrets"
	"github.com/99apps-id/termixgo/internal/ui"
	"github.com/99apps-id/termixgo/internal/version"
	"github.com/99apps-id/termixgo/internal/whatsapp"
)

func main() {
	// On Windows, force pure-Go DNS so the agent's web tools are not
	// derailed by a misbehaving system resolver or a VPN tunnel that
	// breaks the CGO lookup path.
	if runtime.GOOS == "windows" {
		_ = os.Setenv("GODEBUG", "netdns=go")
	}
	os.Exit(terminate(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr), os.Stderr))
}

// terminate reports a failure and gives the process its exit code. A non-zero
// code on failure is a contract scripts depend on: `termixgo -p` in a pipeline
// must not read as success when the turn failed.
func terminate(err error, stderr io.Writer) int {
	if err == nil {
		return 0
	}
	fmt.Fprintln(stderr, "termixgo:", err)
	return 1
}

// signalContext returns a context cancelled by Ctrl+C or a termination
// request. Cancelling lets the run loop stop between steps and save state,
// which a hard exit mid-turn would skip.
func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	// A live browser is a child process this program started. Leaving it
	// behind would keep a headless Chromium resident after the terminal
	// closed; the idle timer covers a crash, this covers a clean exit.
	defer func() { _ = browser.Close() }()
	if len(args) == 0 {
		return runInteractive(stdin, stdout, ui.Options{})
	}
	switch args[0] {
	case "help", "--help", "-h":
		writeUsage(stdout)
		return nil
	case "version", "--version", "-v":
		_, err := fmt.Fprintf(stdout, "%s (%s/%s)\n", version.Full(), runtime.GOOS, runtime.GOARCH)
		return err
	case "setup":
		return runInteractive(stdin, stdout, ui.Options{StartSetup: true})
	case "resume", "-r", "--resume", "-c", "--continue":
		sessionID := "last"
		if len(args) > 1 && !strings.HasPrefix(args[1], "-") {
			sessionID = args[1]
		}
		return runInteractive(stdin, stdout, ui.Options{ResumeSessionID: sessionID})
	case "run", "-p", "--print":
		opts, err := parseRunArgs(args[1:])
		if err != nil {
			return err
		}
		return runOnce(opts, stdout, stderr)
	case "eval":
		return runEval(args[1:], stdout)
	case "map", "repomap":
		return runRepoMap(args[1:], stdout)
	case "test-gen", "testgen":
		return runTestGen(args[1:], stdout)
	case "review", "review-diff":
		return runReview(args[1:], stdout)
	case "models":
		return runModels(args[1:], stdout)
	case "model":
		return runModel(args[1:], stdout)
	case "endpoint":
		return runEndpoint(args[1:], stdout)
	case "trust":
		return runTrust(args[1:], stdout)
	case "approval":
		return runApproval(args[1:], stdout)
	case "harness":
		return runHarness(args[1:], stdout)
	case "agent":
		return runAgent(args[1:], stdout)
	case "mcp":
		return runMCP(args[1:], stdout)
	case "secret":
		return runSecret(args[1:], stdin, stdout)
	case "login":
		return runLogin(args[1:], stdout)
	case "logout":
		return runLogout(args[1:], stdout)
	case "telegram":
		return runTelegram(args[1:], stdout)
	case "channel":
		return runChannel(args[1:], stdout)
	case "serve":
		return runServe(stdout)
	case "api":
		return runAPI(args[1:], stdout)
	case "cron":
		return runCron(args[1:], stdout)
	case "heartbeat":
		return runHeartbeat(args[1:], stdout)
	case "sessions":
		return runSessions(args[1:], stdout)
	case "stats":
		return runStats(args[1:], stdout)
	case "audit":
		return runAudit(args[1:], stdout)
	case "audit-code":
		return runAuditCode(args[1:], stdout)
	case "worker":
		return runWorker(args[1:], stdout)
	case "service":
		return runService(args[1:], stdout)
	case "completion":
		return runCompletion(args[1:], stdout)
	case "health":
		return runHealth(stdout)
	case "changelog":
		return runChangelog(stdout)
	case "clean-snapshots":
		return runCleanSnapshots(args[1:], stdout)
	case "doctor":
		return runDoctor(args[1:], stdout)
	default:
		// When multiple words or a prompt string containing spaces are passed,
		// treat it as an initial prompt (matching Claude Code / OpenCode behavior:
		// `termixgo "my prompt"` or `termixgo check this file`). Single words
		// are treated as subcommands so a typo like `termixgo staus` fails with
		// a helpful message.
		if !strings.HasPrefix(args[0], "-") && (len(args) > 1 || strings.Contains(args[0], " ")) {
			prompt := strings.Join(args, " ")
			if !ui.IsInteractive(stdin, stdout) {
				return runOnce(runOptions{prompt: prompt}, stdout, stderr)
			}
			return runInteractive(stdin, stdout, ui.Options{InitialPrompt: prompt})
		}
		return fmt.Errorf("unknown command %q; run 'termixgo help'", args[0])
	}
}

// runInteractive starts the full-screen UI when the streams are terminals and
// the plain REPL otherwise.
func runInteractive(stdin io.Reader, stdout io.Writer, options ui.Options) error {
	application, err := app.New("")
	if err != nil {
		return err
	}
	defer application.Shutdown()
	enableChannels(application)
	if !ui.IsInteractive(stdin, stdout) {
		ctx, stop := signalContext()
		defer stop()
		return ui.RunPlainWithContext(ctx, application, stdin, stdout)
	}
	return ui.RunWithOptions(application, options)
}

// enableChannels starts every enabled channel account in the interactive
// session. A setup problem is reported by the status view, not by refusing to
// open the terminal.
func enableChannels(application *app.App) {
	_ = application.StartChannels()
}

// runOptions are the parsed flags and prompt of a one-shot run.
type runOptions struct {
	prompt      string
	autoApprove bool
	json        bool
	// model, agent and effort apply to this process only; nothing is saved.
	model  string
	agent  string
	effort string
	files  []string
	// allowTools and denyTools narrow the registry for this run only.
	allowTools []string
	denyTools  []string
	// title, continueLast and session make the run keep a session file. Without
	// any of them a run leaves nothing behind.
	title        string
	continueLast bool
	session      string
}

// keepsSession reports whether the run should be saved as a conversation.
func (o runOptions) keepsSession() bool {
	return o.title != "" || o.continueLast || o.session != ""
}

// parseRunArgs splits the run subcommand's tail into the prompt and options.
// Flags may appear before or after the prompt, so scripts can pass them
// anywhere. Everything that is not a known flag is joined into the prompt.
func parseRunArgs(args []string) (runOptions, error) {
	var opts runOptions
	var words []string
	for index := 0; index < len(args); index++ {
		arg := args[index]
		value := func() (string, error) {
			if index+1 >= len(args) {
				return "", fmt.Errorf("%s needs a value", arg)
			}
			index++
			return args[index], nil
		}
		var err error
		switch arg {
		case "--yes", "-y":
			opts.autoApprove = true
		case "--json":
			opts.json = true
		case "--continue", "-c":
			opts.continueLast = true
		case "--model", "-m":
			opts.model, err = value()
		case "--agent":
			opts.agent, err = value()
		case "--effort":
			opts.effort, err = value()
		case "--title":
			opts.title, err = value()
		case "--session", "-s":
			opts.session, err = value()
		case "--file", "-f":
			var path string
			if path, err = value(); err == nil {
				opts.files = append(opts.files, path)
			}
		case "--allow-tools":
			var list string
			if list, err = value(); err == nil {
				opts.allowTools = splitToolList(list)
			}
		case "--deny-tools":
			var list string
			if list, err = value(); err == nil {
				opts.denyTools = splitToolList(list)
			}
		default:
			words = append(words, arg)
		}
		if err != nil {
			return runOptions{}, err
		}
	}
	if opts.continueLast && opts.session != "" {
		return runOptions{}, fmt.Errorf("--continue and --session cannot be combined")
	}
	opts.prompt = strings.Join(words, " ")
	if strings.TrimSpace(opts.prompt) == "" {
		return runOptions{}, fmt.Errorf("run needs a prompt")
	}
	return opts, nil
}

func runOnce(opts runOptions, stdout, stderr io.Writer) error {
	application, err := app.New("")
	if err != nil {
		return err
	}
	// The index and the MCP pool hold open handles, so they are released on the
	// way out. A one-shot run is short-lived, and leaving a handle behind would
	// keep a temp directory busy for as long as the process lives.
	defer application.Shutdown()
	if !application.HasModel() {
		return fmt.Errorf("no model is configured; run 'termixgo setup'")
	}
	// Agent, model and effort are chosen for this run alone: a script that
	// asks for another model must not change the one the terminal opens with.
	if opts.agent != "" {
		if err := application.UseAgent(opts.agent); err != nil {
			return err
		}
	}
	if opts.model != "" {
		if _, err := application.UseModelByQuery(opts.model); err != nil {
			return err
		}
	}
	if opts.effort != "" {
		if err := application.UseEffort(opts.effort); err != nil {
			return err
		}
	}
	switch {
	case opts.continueLast || opts.session != "":
		if err := application.ResumeSession(opts.session); err != nil {
			return err
		}
	case opts.keepsSession():
		// A named run starts its own conversation, not the newest saved one
		// the app opened with.
		application.NewSession()
	default:
		// A one-shot run is a command, not a conversation: it must not leave a
		// session file behind on every invocation.
		application.SetEphemeral(true)
	}
	if opts.title != "" {
		application.Session().SetTitle(opts.title)
	}
	ctx, stop := signalContext()
	defer stop()
	return ui.RunSpecWithContext(ctx, application, ui.RunSpec{
		Prompt:      opts.prompt,
		Files:       opts.files,
		AutoApprove: opts.autoApprove,
		JSON:        opts.json,
		ToolsAllow:  opts.allowTools,
		ToolsDeny:   opts.denyTools,
	}, stdout)
}

func runModels(args []string, stdout io.Writer) error {
	providerFilter := ""
	for index := 0; index < len(args); index++ {
		switch args[index] {
		case "--provider", "-p":
			if index+1 >= len(args) {
				return fmt.Errorf("--provider needs an id")
			}
			providerFilter = args[index+1]
			index++
		default:
			return fmt.Errorf("unknown models option %q", args[index])
		}
	}
	cfg, _ := config.Load()
	for _, info := range provider.Providers() {
		if providerFilter != "" && info.ID != providerFilter {
			continue
		}
		fmt.Fprintf(stdout, "%s (%s)\n", info.Label, info.ID)
		seen := map[string]bool{}
		for _, model := range provider.ModelsFor(info.ID) {
			seen[model.ID] = true
			fmt.Fprintf(stdout, "  %-32s %s\n", model.ID, model.Description)
		}
		detail := "Custom model"
		if u := strings.TrimSpace(cfg.BaseURLs[info.ID]); u != "" {
			detail = u
		}
		for _, id := range cfg.CustomModels[info.ID] {
			id = strings.TrimSpace(id)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			fmt.Fprintf(stdout, "  %-32s %s\n", id, detail)
		}
	}
	return nil
}

func runModel(args []string, stdout io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if len(args) > 0 {
		switch strings.ToLower(args[0]) {
		case "voice":
			if len(args) == 1 {
				current := cfg.VoiceModel
				if current == "" {
					current = "none (using default Whisper)"
				}
				fmt.Fprintln(stdout, current)
				return nil
			}
			val := strings.Join(args[1:], " ")
			if strings.EqualFold(val, "off") || strings.EqualFold(val, "none") || strings.EqualFold(val, "clear") {
				cfg.VoiceModel = ""
				fmt.Fprintln(stdout, "cleared voice model (using default Whisper)")
			} else {
				cfg.VoiceModel = val
				fmt.Fprintf(stdout, "voice model is now %s\n", cfg.VoiceModel)
			}
			return config.Save(cfg)
		case "image":
			if len(args) == 1 {
				current := cfg.ImageModel
				if current == "" {
					current = "none (using active model)"
				}
				fmt.Fprintln(stdout, current)
				return nil
			}
			val := strings.Join(args[1:], " ")
			if strings.EqualFold(val, "off") || strings.EqualFold(val, "none") || strings.EqualFold(val, "clear") {
				cfg.ImageModel = ""
				if cfg.SubagentModels != nil {
					delete(cfg.SubagentModels, "image")
				}
				fmt.Fprintln(stdout, "cleared image model")
			} else {
				cfg.ImageModel = val
				if cfg.SubagentModels == nil {
					cfg.SubagentModels = map[string]string{}
				}
				cfg.SubagentModels["image"] = val
				fmt.Fprintf(stdout, "image model is now %s\n", cfg.ImageModel)
			}
			return config.Save(cfg)
		case "rm", "remove", "delete":
			if len(args) < 2 {
				return fmt.Errorf("usage: termixgo model rm <model-id>")
			}
			target := strings.TrimSpace(args[1])
			removed := false
			for provID, models := range cfg.CustomModels {
				var kept []string
				for _, m := range models {
					if strings.EqualFold(m, target) || strings.EqualFold(provID+":"+m, target) {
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
			if strings.EqualFold(cfg.DefaultModel, target) {
				cfg.DefaultModel = ""
				removed = true
			}
			if !removed {
				return fmt.Errorf("model %q was not found in custom configured models", target)
			}
			if err := config.Save(cfg); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "removed custom model %q\n", target)
			return nil
		}
	}
	if len(args) == 0 {
		if cfg.DefaultModel == "" {
			fmt.Fprintln(stdout, "no default model is set; run 'termixgo setup'")
			return nil
		}
		fmt.Fprintln(stdout, cfg.DefaultModel)
		return nil
	}
	query := strings.Join(args, " ")
	if model, ok := provider.ModelFromQuery(query); ok {
		cfg.DefaultModel = model.ID
	} else {
		// A model the catalogue does not list is accepted verbatim, which is
		// how a custom endpoint is selected before anything knows about it.
		cfg.DefaultModel = query
	}
	if err := config.Save(cfg); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "default model is now %s\n", cfg.DefaultModel)
	return nil
}

// runEndpoint reads or sets a provider's base URL. A custom OpenAI-compatible
// server has no default host, so the CLI needs its address explicitly: the
// address set in the desktop app is not shared with this binary.
func runEndpoint(args []string, stdout io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if len(args) == 0 {
		if len(cfg.BaseURLs) == 0 {
			fmt.Fprintln(stdout, "no custom endpoints are set")
			return nil
		}
		ids := make([]string, 0, len(cfg.BaseURLs))
		for id := range cfg.BaseURLs {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			fmt.Fprintf(stdout, "%s %s\n", id, cfg.BaseURLs[id])
		}
		return nil
	}
	action := strings.ToLower(strings.TrimSpace(args[0]))
	switch action {
	case "add":
		if len(args) < 3 {
			return fmt.Errorf("usage: termixgo endpoint add <name> <url>")
		}
		slug := slugifyEndpointName(args[1])
		if slug == "" {
			return fmt.Errorf("endpoint name must contain at least one letter or number")
		}
		id := provider.CompatibleProviderID(slug)
		endpoint, err := provider.NormalizeBaseURL(strings.Join(args[2:], " "))
		if err != nil {
			return err
		}
		if cfg.BaseURLs == nil {
			cfg.BaseURLs = map[string]string{}
		}
		cfg.BaseURLs[id] = endpoint
		if err := config.Save(cfg); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s %s\n", id, endpoint)
		return nil
	case "models":
		if len(args) < 2 {
			return fmt.Errorf("usage: termixgo endpoint models <name>")
		}
		id := provider.CompatibleID
		if name := strings.TrimSpace(args[1]); !strings.EqualFold(name, "default") && name != provider.CompatibleID {
			slug := slugifyEndpointName(strings.TrimPrefix(name, provider.CompatibleID+"/"))
			if slug == "" {
				return fmt.Errorf("endpoint name must contain at least one letter or number")
			}
			id = provider.CompatibleProviderID(slug)
		}
		base := strings.TrimSpace(cfg.BaseURLs[id])
		if base == "" {
			return fmt.Errorf("endpoint %q is not set", id)
		}
		store, err := secrets.Load()
		if err != nil {
			return err
		}
		models, err := provider.ListCompatibleModels(context.Background(), base, provider.ResolveKey(store, id))
		if err != nil {
			return err
		}
		if cfg.CustomModels == nil {
			cfg.CustomModels = map[string][]string{}
		}
		cfg.CustomModels[id] = models
		if err := config.Save(cfg); err != nil {
			return err
		}
		for _, model := range models {
			fmt.Fprintf(stdout, "%s:%s\n", id, model)
		}
		return nil
	case "rm", "remove", "delete":
		if len(args) < 2 {
			return fmt.Errorf("usage: termixgo endpoint rm <name>")
		}
		slug := slugifyEndpointName(args[1])
		if slug == "" {
			return fmt.Errorf("endpoint name must contain at least one letter or number")
		}
		id := provider.CompatibleProviderID(slug)
		if _, ok := cfg.BaseURLs[id]; !ok {
			return fmt.Errorf("endpoint %q is not set", id)
		}
		delete(cfg.BaseURLs, id)
		if cfg.CustomModels != nil {
			delete(cfg.CustomModels, id)
		}
		store, err := secrets.Load()
		if err != nil {
			return err
		}
		_ = store.Delete(secrets.ProviderKey(id))
		if strings.HasPrefix(cfg.DefaultModel, id+":") {
			cfg.DefaultModel = ""
		}
		if err := config.Save(cfg); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "removed endpoint %q\n", id)
		return nil
	}
	if len(args) < 2 {
		return fmt.Errorf("usage: termixgo endpoint <provider> <url>")
	}
	providerID := strings.ToLower(strings.TrimSpace(args[0]))
	if _, ok := provider.ByID(providerID); !ok {
		return fmt.Errorf("unknown provider %q", providerID)
	}
	endpoint, err := provider.NormalizeBaseURL(strings.Join(args[1:], " "))
	if err != nil {
		return err
	}
	if cfg.BaseURLs == nil {
		cfg.BaseURLs = map[string]string{}
	}
	cfg.BaseURLs[providerID] = endpoint
	if err := config.Save(cfg); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s endpoint is now %s\n", providerID, endpoint)
	return nil
}

// slugifyEndpointName lowers, trims, replaces whitespace runs with '-', and
// drops characters outside [a-z0-9._-].
func slugifyEndpointName(name string) string { return provider.SlugifyEndpointName(name) }

// runChangelog prints the release notes. The file travels beside the binary
// in a release archive and lives at the repository root in a source checkout,
// so both the executable's directory and the working directory are searched
// upward.
func runChangelog(stdout io.Writer) error {
	candidates := []string{}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Dir(exe))
	}
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates, cwd)
	}
	for _, start := range candidates {
		dir := start
		for {
			data, err := os.ReadFile(filepath.Join(dir, "CHANGELOG.md"))
			if err == nil {
				fmt.Fprint(stdout, string(data))
				return nil
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return fmt.Errorf("CHANGELOG.md was not found near the binary or the working directory")
}

// splitToolList parses a comma- or space-separated tool list, the way Claude
// Code's --allowedTools reads one. Empty items are dropped so a trailing
// comma cannot become an empty tool name.
func splitToolList(list string) []string {
	var out []string
	for _, item := range strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func runTrust(args []string, stdout io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	workspace, err := os.Getwd()
	if err != nil {
		return err
	}
	state := "untrusted"
	if cfg.IsTrusted(workspace) {
		state = "trusted"
	}
	if len(args) == 0 {
		fmt.Fprintf(stdout, "%s is %s\n", config.CleanFolder(workspace), state)
		return nil
	}
	switch strings.ToLower(args[0]) {
	case "on", "yes", "true":
		cfg = cfg.Trust(workspace)
		state = "trusted"
	case "off", "no", "false":
		cfg = cfg.Untrust(workspace)
		state = "untrusted"
	default:
		return fmt.Errorf("usage: termixgo trust [on|off]")
	}
	if err := config.Save(cfg); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s is now %s\n", config.CleanFolder(workspace), state)
	return nil
}

func runApproval(args []string, stdout io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if len(args) == 0 {
		fmt.Fprintln(stdout, cfg.ApprovalMode)
		return nil
	}
	mode, err := config.ParseApprovalMode(args[0])
	if err != nil {
		return err
	}
	cfg.ApprovalMode = mode
	if err := config.Save(cfg); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "approval mode is now %s\n", mode)
	return nil
}

// runMCP reports the configured MCP servers and the tools each one contributes.
//
// It connects for real rather than reading the config alone, because the
// interesting failure is a server whose command is wrong or whose package is
// missing, and only starting it shows that.
func runMCP(args []string, stdout io.Writer) error {
	if len(args) > 0 {
		switch strings.TrimSpace(args[0]) {
		case "list", "":
		default:
			return fmt.Errorf("usage: termixgo mcp [list]")
		}
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if len(cfg.MCPServers) == 0 {
		fmt.Fprintln(stdout, "No MCP servers are configured.")
		fmt.Fprintln(stdout, "Add them to mcpServers in", config.FileName+", for example:")
		fmt.Fprintln(stdout, `  {"name": "files", "command": "npx", "args": ["-y", "@modelcontextprotocol/server-filesystem", "."]}`)
		return nil
	}

	workspace, err := os.Getwd()
	if err != nil {
		return err
	}
	enabled := make([]mcp.Options, 0, len(cfg.MCPServers))
	disabled := make([]mcp.Options, 0, len(cfg.MCPServers))
	for _, server := range cfg.MCPServers {
		options := mcp.Options{
			Name:    server.Name,
			Command: server.Command,
			Args:    server.Args,
			Env:     server.Env,
			Dir:     workspace,
		}
		if server.Disabled {
			disabled = append(disabled, options)
			continue
		}
		enabled = append(enabled, options)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := mcp.NewPool()
	defer pool.Close()
	pool.Connect(ctx, disabled, enabled)

	for _, entry := range pool.Status() {
		switch {
		case entry.Disabled:
			fmt.Fprintf(stdout, "%s (off)\n", entry.Name)
		case entry.Err != nil:
			fmt.Fprintf(stdout, "%s (failed)\n", entry.Name)
			fmt.Fprintf(stdout, "  command: %s\n", entry.Command)
			fmt.Fprintf(stdout, "  error: %v\n", entry.Err)
			if entry.Stderr != "" {
				fmt.Fprintf(stdout, "  stderr: %s\n", strings.Join(strings.Fields(entry.Stderr), " "))
			}
		default:
			fmt.Fprintf(stdout, "%s (ready, %d tool(s))\n", entry.Name, entry.ToolCount)
		}
	}
	for _, bound := range pool.Tools() {
		fmt.Fprintf(stdout, "  %-28s %s\n", bound.Name, firstSentence(bound.Tool.Description))
	}

	// A failure here is the whole point of the command, so it is reported as a
	// non-zero exit rather than printed and swallowed.
	if failures := pool.Failures(); len(failures) > 0 {
		return fmt.Errorf("%d MCP server(s) failed to start", len(failures))
	}
	return nil
}

// firstSentence clips a tool description to one line for the listing.
//
// The cap counts bytes and the cut moves back to a rune boundary. A description
// can come from an MCP server, which writes it in whatever language it likes, so
// a slice at a fixed offset splits a multi-byte character and the terminal paints
// a replacement glyph where the text should be.
func firstSentence(text string) string {
	collapsed := strings.Join(strings.Fields(text), " ")
	if len(collapsed) <= 70 {
		return collapsed
	}
	cut := 70
	for cut > 0 && !utf8.RuneStart(collapsed[cut]) {
		cut--
	}
	return collapsed[:cut] + "..."
}

// runHarness shows or selects the agent harness profile.
func runHarness(args []string, stdout io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if len(args) == 0 {
		active := agent.GetHarnessProfile(cfg.HarnessProfile)
		fmt.Fprintf(stdout, "%s (%s)\n", active.ID, active.Label)
		for _, profile := range agent.HarnessProfiles() {
			if profile.ID == active.ID {
				continue
			}
			fmt.Fprintf(stdout, "  %-22s %s\n", profile.ID, profile.Description)
		}
		return nil
	}
	id := strings.TrimSpace(args[0])
	profile, ok := agent.BuiltinHarnessProfiles[id]
	if !ok {
		return fmt.Errorf("unknown harness %q; try one of %s", id, strings.Join(agent.HarnessProfileIDs(), ", "))
	}
	cfg.HarnessProfile = profile.ID
	if err := config.Save(cfg); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "harness is now %s\n", profile.ID)
	return nil
}

func runSecret(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: termixgo secret <provider> [key] or termixgo secret rm <provider>")
	}
	if args[0] == "rm" || args[0] == "remove" || args[0] == "delete" {
		if len(args) < 2 {
			return fmt.Errorf("usage: termixgo secret rm <provider>")
		}
		providerID := strings.ToLower(strings.TrimSpace(args[1]))
		store, err := secrets.Load()
		if err != nil {
			return err
		}
		_ = store.Delete(secrets.ProviderKey(providerID))
		_ = oauth.NewStore(store).Delete(providerID)
		_ = store.Delete(secrets.TelegramAccountTokenKey(providerID))
		fmt.Fprintf(stdout, "removed secret for %s\n", providerID)
		return nil
	}
	providerID := strings.ToLower(strings.TrimSpace(args[0]))
	if len(args) > 1 && (args[1] == "rm" || args[1] == "remove" || args[1] == "delete") {
		store, err := secrets.Load()
		if err != nil {
			return err
		}
		_ = store.Delete(secrets.ProviderKey(providerID))
		_ = oauth.NewStore(store).Delete(providerID)
		_ = store.Delete(secrets.TelegramAccountTokenKey(providerID))
		fmt.Fprintf(stdout, "removed secret for %s\n", providerID)
		return nil
	}
	if _, ok := provider.ByID(providerID); !ok {
		return fmt.Errorf("unknown provider %q", providerID)
	}
	if provider.UsesOAuth(providerID) && providerID != "muse" {
		return fmt.Errorf("%s logs in with a device code, not an API key; run 'termixgo login %s'", providerID, providerID)
	}
	if providerID == "muse" {
		fmt.Fprintln(stdout, "Muse accepts either the OAuth subscription login or a Model API key (LLM_...).")
		fmt.Fprintln(stdout, "A subscription login runs tools over a text protocol from this client; a Model API key from https://dev.meta.ai uses native tool calls.")
	}
	value := ""
	if len(args) > 1 {
		value = args[1]
	} else {
		fmt.Fprintf(stdout, "API key for %s (input hidden): ", providerID)
		if file, ok := stdin.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
			raw, err := term.ReadPassword(int(file.Fd()))
			fmt.Fprintln(stdout)
			if err != nil {
				return err
			}
			value = string(raw)
		} else {
			reader := bufio.NewReader(stdin)
			line, err := reader.ReadString('\n')
			if err != nil && line == "" {
				return err
			}
			value = strings.TrimSpace(line)
		}
	}
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("the key is empty")
	}
	store, err := secrets.Load()
	if err != nil {
		return err
	}
	if err := store.Set(secrets.ProviderKey(providerID), value); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "stored a key for %s\n", providerID)
	return nil
}

// runLogin performs a device login for an OAuth provider and stores the token.
func runLogin(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: termixgo login <%s>", strings.Join(oauth.Supported(), "|"))
	}
	providerID := strings.TrimSpace(args[0])
	if _, ok := oauth.SpecFor(providerID); !ok {
		return fmt.Errorf("%q does not support a login; supported: %s", providerID, strings.Join(oauth.Supported(), ", "))
	}
	store, err := secrets.Load()
	if err != nil {
		return err
	}
	ctx, stop := signalContext()
	defer stop()
	return oauth.Login(ctx, oauth.NewStore(store), providerID, os.Stdin, stdout)
}

// runLogout removes a stored OAuth token.
func runLogout(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: termixgo logout <provider>")
	}
	store, err := secrets.Load()
	if err != nil {
		return err
	}
	if err := oauth.NewStore(store).Delete(strings.TrimSpace(args[0])); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Logged out of %s.\n", strings.TrimSpace(args[0]))
	return nil
}

func runTelegram(args []string, stdout io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if len(args) == 0 || args[0] == "status" {
		store, loadErr := secrets.Load()
		if loadErr != nil {
			return loadErr
		}
		hasToken := store.Has(secrets.TelegramTokenKey())
		fmt.Fprintf(stdout, "token: %v\nenabled: %v\nchat: %d\n", hasToken, cfg.Telegram.Enabled, cfg.Telegram.ChatID)
		return nil
	}
	switch args[0] {
	case "on":
		cfg.SyncLegacyTelegram(true, cfg.Telegram.ChatID, cfg.Telegram.OwnerUserID, cfg.Telegram.PairingCode)
	case "off":
		cfg.SyncLegacyTelegram(false, cfg.Telegram.ChatID, cfg.Telegram.OwnerUserID, cfg.Telegram.PairingCode)
	default:
		return fmt.Errorf("usage: termixgo telegram [status|on|off]")
	}
	if err := config.Save(cfg); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "telegram enabled is now %v\n", cfg.Telegram.Enabled)
	return nil
}

func runServe(stdout io.Writer) error {
	lock, existingPID, err := config.TryAcquireInstanceLock("serve.lock")
	if err != nil {
		if errors.Is(err, config.ErrAlreadyLocked) {
			return fmt.Errorf("termixgo serve is already running (PID %d); only one serve instance can run at a time", existingPID)
		}
		return fmt.Errorf("failed to acquire serve lock: %w", err)
	}
	defer lock.Close()

	fmt.Fprintf(stdout, "Starting Termixgo assistant (PID %d, Ctrl+C to stop)...\n", os.Getpid())

	application, err := app.New("")
	if err != nil {
		return err
	}
	defer application.Shutdown()

	// Fail before pairing rather than on every message with a bare "no model
	// is configured". The label can name a configured model while its key or
	// endpoint is missing, which is the confusing case this names.
	if !application.HasModel() {
		problem := application.ModelError()
		if problem == nil {
			problem = app.ErrNoModel
		}
		return fmt.Errorf("the assistant has no usable model: %v\nSet it up for this CLI, which keeps its own settings:\n  termixgo endpoint <provider> <url>\n  termixgo secret <provider>\n  termixgo model <provider>:<model-id>\nA custom endpoint set in the Termigo app is not shared with this binary", problem)
	}

	if err := application.StartChannels(); err != nil {
		if errors.Is(err, app.ErrNoChannelsEnabled) {
			fmt.Fprintln(stdout, "Channels: none active (enable with 'termixgo channel on <channel> <account>')")
		} else {
			return err
		}
	}
	for _, status := range application.ChannelStatuses() {
		state := "off"
		if status.Enabled {
			state = "on"
		}
		fmt.Fprintf(stdout, "%s/%s [%s] agent=%s: %s\n", status.Channel, status.Account, state, status.Agent, status.State)
	}
	if err := application.StartScheduler(); err != nil {
		fmt.Fprintf(stdout, "Scheduler: off (%v)\n", err)
	} else {
		fmt.Fprintf(stdout, "Scheduler: on\n")
		fmt.Fprintf(stdout, "Heartbeat: %s\n", application.HeartbeatStatus())
	}

	if cfg := application.Config(); cfg.API.Enabled {
		server, err := startAPIServer(application, cfg, stdout)
		if err != nil {
			return err
		}
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = server.Shutdown(shutdownCtx)
		}()
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-sigChan
		cancel()
	}()

	if cfg := application.Config(); cfg.HealthAlerts.Enabled {
		if err := application.StartHealthWatch(ctx); err != nil {
			fmt.Fprintf(stdout, "Health alerts: off (%v)\n", err)
		} else {
			fmt.Fprintf(stdout, "Health alerts: %s\n", application.HealthStatus())
		}
	}

	<-ctx.Done()
	fmt.Fprintf(stdout, "\nAssistant stopped.\n")
	return nil
}

// startAPIServer creates the bearer token on first use and serves the local
// HTTP endpoint. The token is written to the secret store, never to config.
func startAPIServer(application *app.App, cfg config.Config, stdout io.Writer) (*api.Server, error) {
	token := application.Secrets().Get(api.TokenKey)
	if token == "" {
		generated, err := api.GenerateToken()
		if err != nil {
			return nil, err
		}
		if err := application.Secrets().Set(api.TokenKey, generated); err != nil {
			return nil, err
		}
		token = generated
		fmt.Fprintf(stdout, "API token created and stored in the secret store:\n  %s\n", token)
	}
	server := api.New(application, cfg.API.Listen, token)
	if err := server.Start(); err != nil {
		return nil, err
	}
	fmt.Fprintf(stdout, "API: http://%s\n", server.Addr())
	if !api.IsLoopback(server.Addr()) {
		fmt.Fprintln(stdout, "API warning: this address is reachable from the network. Keep the token private and put TLS in front of it.")
	}
	return server, nil
}

// runAPI manages the local HTTP endpoint: whether it starts with serve, the
// bearer token, and a status summary.
func runAPI(args []string, stdout io.Writer) error {
	action := "status"
	if len(args) > 0 {
		action = strings.ToLower(strings.TrimSpace(args[0]))
	}
	store, err := secrets.Load()
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	switch action {
	case "", "status":
		listen := cfg.API.Listen
		if strings.TrimSpace(listen) == "" {
			listen = api.DefaultListen
		}
		state := "off"
		if cfg.API.Enabled {
			state = "on"
		}
		token := "no token"
		if store.Has(api.TokenKey) {
			token = "token stored"
		}
		fmt.Fprintf(stdout, "API: %s, listen %s, %s\n", state, listen, token)
		if !api.IsLoopback(listen) {
			fmt.Fprintln(stdout, "Warning: this address binds beyond loopback, so the token crosses the network.")
		}
		fmt.Fprintln(stdout, "Turn it on with 'termixgo api on', then restart 'termixgo serve'.")
	case "on", "off":
		cfg.API.Enabled = action == "on"
		if err := config.Save(cfg); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "API %s. Restart 'termixgo serve' for the change to take effect.\n", action)
	case "token":
		token := store.Get(api.TokenKey)
		if token == "" {
			generated, err := api.GenerateToken()
			if err != nil {
				return err
			}
			if err := store.Set(api.TokenKey, generated); err != nil {
				return err
			}
			token = generated
			fmt.Fprintln(stdout, "Generated a token and stored it in the secret store.")
		}
		fmt.Fprintln(stdout, token)
	case "rotate":
		generated, err := api.GenerateToken()
		if err != nil {
			return err
		}
		if err := store.Set(api.TokenKey, generated); err != nil {
			return err
		}
		fmt.Fprintln(stdout, generated)
		fmt.Fprintln(stdout, "Every caller must use the new token after 'termixgo serve' restarts.")
	default:
		return fmt.Errorf("usage: termixgo api [status|on|off|token|rotate]")
	}
	return nil
}

// runCron manages the scheduled jobs. It edits the same file the serve
// scheduler reads, so a change takes effect on the next tick.
func runCron(args []string, stdout io.Writer) error {
	store, err := openCronStore()
	if err != nil {
		return err
	}
	if len(args) == 0 || args[0] == "list" {
		jobs := store.List()
		if len(jobs) == 0 {
			fmt.Fprintln(stdout, "No scheduled jobs.")
			fmt.Fprintln(stdout, `Add one with: termixgo cron add "every 30m" <name> <prompt>`)
			return nil
		}
		for _, job := range jobs {
			state := "off"
			if job.Enabled {
				state = "on"
			}
			name := job.Name
			if name == "" {
				name = "(unnamed)"
			}
			fmt.Fprintf(stdout, "%s  %-3s  %-18s  %s\n", job.ID, state, job.Schedule.String(), name)
			if job.Enabled && !job.NextRun.IsZero() {
				fmt.Fprintf(stdout, "     next: %s\n", job.NextRun.Format("2006-01-02 15:04"))
			}
			if job.LastError != "" {
				fmt.Fprintf(stdout, "     last error: %s\n", job.LastError)
			}
		}
		return nil
	}
	switch args[0] {
	case "add":
		parsed, err := parseCronAdd(args[1:])
		if err != nil {
			return err
		}
		schedule, err := cron.Parse(parsed.schedule)
		if err != nil {
			return err
		}
		job, err := store.Add(parsed.name, parsed.prompt, schedule, time.Now())
		if err != nil {
			return err
		}
		if parsed.agent != "" || parsed.target != "" || parsed.announceSet {
			job, _, err = store.Update(job.ID, func(stored *cron.Job) {
				stored.Agent = parsed.agent
				stored.DeliverTo = parsed.target
				stored.Announce = parsed.announce
			})
			if err != nil {
				return err
			}
		}
		fmt.Fprintf(stdout, "Added job %s (%s), first run %s\n", job.ID, job.Schedule.String(), job.NextRun.Format("2006-01-02 15:04"))
		if job.Agent != "" || job.DeliverTo != "" {
			fmt.Fprintf(stdout, "  agent: %s\n  target: %s\n  announce: %v\n", orDash(job.Agent), orDash(job.DeliverTo), job.Announce)
		}
		return nil
	case "runs":
		jobID := ""
		if len(args) > 1 {
			jobID = strings.TrimSpace(args[1])
		}
		entries, err := cron.ReadHistory(20, jobID)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			fmt.Fprintln(stdout, "No scheduled runs recorded.")
			return nil
		}
		for _, entry := range entries {
			state := "ok"
			if !entry.OK {
				state = "error"
			}
			fmt.Fprintf(stdout, "%s  %-7s %-5s job=%s agent=%s target=%s %dms\n",
				entry.Time.Format("2006-01-02 15:04"), entry.Kind, state,
				orDash(entry.Job), orDash(entry.Agent), orDash(entry.Target), entry.Millis)
			if entry.Error != "" {
				fmt.Fprintf(stdout, "    %s\n", entry.Error)
			}
		}
		return nil
	case "status":
		jobs := store.List()
		enabled := 0
		var next time.Time
		for _, job := range jobs {
			if !job.Enabled {
				continue
			}
			enabled++
			if !job.NextRun.IsZero() && (next.IsZero() || job.NextRun.Before(next)) {
				next = job.NextRun
			}
		}
		fmt.Fprintf(stdout, "jobs: %d (%d enabled)\n", len(jobs), enabled)
		if !next.IsZero() {
			fmt.Fprintf(stdout, "next run: %s\n", next.Format("2006-01-02 15:04"))
		}
		return nil
	case "remove":
		if len(args) < 2 {
			return fmt.Errorf("usage: termixgo cron remove <id>")
		}
		removed, err := store.Remove(args[1])
		if err != nil {
			return err
		}
		if !removed {
			return fmt.Errorf("no job with id %q", args[1])
		}
		fmt.Fprintf(stdout, "Removed job %s\n", args[1])
		return nil
	case "on", "off":
		if len(args) < 2 {
			return fmt.Errorf("usage: termixgo cron %s <id>", args[0])
		}
		job, ok, err := store.SetEnabled(args[1], args[0] == "on", time.Now())
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("no job with id %q", args[1])
		}
		state := "off"
		if job.Enabled {
			state = "on"
		}
		fmt.Fprintf(stdout, "Job %s is now %s\n", job.ID, state)
		return nil
	case "run":
		if len(args) < 2 {
			return fmt.Errorf("usage: termixgo cron run <id>")
		}
		application, err := app.New("")
		if err != nil {
			return err
		}
		defer application.Shutdown()
		if !application.HasModel() {
			return fmt.Errorf("no model is configured; run 'termixgo setup'")
		}
		ctx, stop := signalContext()
		defer stop()
		output, err := application.CronRun(ctx, args[1])
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, output)
		return nil
	default:
		return fmt.Errorf("usage: termixgo cron [list|add|remove|on|off|run|runs|status]")
	}
}

func openCronStore() (*cron.Store, error) {
	path, err := cron.DefaultPath()
	if err != nil {
		return nil, err
	}
	return cron.Open(path)
}

// runHeartbeat shows or changes the periodic self-check.
func runHeartbeat(args []string, stdout io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if len(args) == 0 || args[0] == "status" {
		state := "off"
		if cfg.Heartbeat.Enabled {
			state = "on"
		}
		fmt.Fprintf(stdout, "heartbeat: %s\ninterval: %s\n", state, cfg.Heartbeat.Interval)
		return nil
	}
	switch args[0] {
	case "on":
		cfg.Heartbeat.Enabled = true
	case "off":
		cfg.Heartbeat.Enabled = false
	case "interval":
		if len(args) < 2 {
			return fmt.Errorf("usage: termixgo heartbeat interval <duration>")
		}
		interval, err := time.ParseDuration(strings.TrimSpace(args[1]))
		if err != nil || interval < time.Minute {
			return fmt.Errorf("the interval must be at least one minute, such as 30m or 2h")
		}
		cfg.Heartbeat.Interval = strings.TrimSpace(args[1])
	default:
		return fmt.Errorf("usage: termixgo heartbeat [status|on|off|interval <duration>]")
	}
	if err := config.Save(cfg); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "heartbeat enabled: %v, interval: %s\n", cfg.Heartbeat.Enabled, cfg.Heartbeat.Interval)
	fmt.Fprintln(stdout, "Restart 'termixgo serve' for the change to take effect.")
	return nil
}

// runAudit prints the newest metadata-only ledger entries or delegates to runAuditCode.
func runAudit(args []string, stdout io.Writer) error {
	if len(args) > 0 && (args[0] == "code" || args[0] == "--code") {
		return runAuditCode(args[1:], stdout)
	}

	limit := 50
	if len(args) > 0 {
		value, err := strconv.Atoi(strings.TrimSpace(args[0]))
		if err != nil || value <= 0 {
			return fmt.Errorf("usage: termixgo audit [count]")
		}
		limit = value
	}
	path, err := audit.DefaultPath()
	if err != nil {
		return err
	}
	ledger, err := audit.Open(path)
	if err != nil {
		return err
	}
	entries, err := ledger.Tail(limit)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		fmt.Fprintln(stdout, "No audit entries yet.")
		return nil
	}
	for _, entry := range entries {
		status := "ok"
		if !entry.OK {
			status = "fail"
		}
		detail := entry.StopReason
		if entry.Kind == "tool" && entry.Millis > 0 {
			detail = fmt.Sprintf("%dms", entry.Millis)
		}
		fmt.Fprintf(stdout, "%s  %-5s %-16s %-5s %s\n",
			entry.Time.Format("2006-01-02 15:04:05"), entry.Kind, entry.Name, status, detail)
	}
	return nil
}

// runAuditCode performs a static code and security audit across the workspace.
func runAuditCode(args []string, stdout io.Writer) error {
	path := "."
	category := "all"
	minSeverity := "low"
	maxResults := 100
	jsonOutput := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--json":
			jsonOutput = true
		case (arg == "--path" || arg == "-p") && i+1 < len(args):
			i++
			path = args[i]
		case (arg == "--category" || arg == "-c") && i+1 < len(args):
			i++
			category = args[i]
		case (arg == "--severity" || arg == "-s") && i+1 < len(args):
			i++
			minSeverity = args[i]
		case (arg == "--max" || arg == "-m") && i+1 < len(args):
			i++
			if v, err := strconv.Atoi(args[i]); err == nil && v > 0 {
				maxResults = v
			}
		case !strings.HasPrefix(arg, "-"):
			path = arg
		}
	}

	workspace, err := os.Getwd()
	if err != nil {
		workspace = "."
	}

	report, err := agent.AuditWorkspace(workspace, path, agent.AuditOptions{
		Category:    category,
		MinSeverity: minSeverity,
		MaxResults:  maxResults,
	})
	if err != nil {
		return err
	}

	if jsonOutput {
		out, err := agent.FormatAuditJSON(report)
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, out)
	} else {
		fmt.Fprint(stdout, agent.FormatAuditTable(report)+"\n")
	}

	for _, f := range report.Findings {
		if f.Severity == agent.SeverityCritical {
			return fmt.Errorf("audit failed: critical security findings detected")
		}
	}
	return nil
}

// runRepoMap outputs the compact repository architecture and symbol map.
func runRepoMap(args []string, stdout io.Writer) error {
	path := "."
	maxTokens := agent.DefaultMaxMapTokens
	allSymbols := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case (arg == "--path" || arg == "-p") && i+1 < len(args):
			i++
			path = args[i]
		case (arg == "--max-tokens" || arg == "-m") && i+1 < len(args):
			i++
			if v, err := strconv.Atoi(args[i]); err == nil && v > 0 {
				maxTokens = v
			}
		case arg == "--all" || arg == "-a":
			allSymbols = true
		case !strings.HasPrefix(arg, "-"):
			path = arg
		}
	}

	workspace, err := os.Getwd()
	if err != nil {
		workspace = "."
	}

	repomap, err := agent.GenerateRepoMap(workspace, agent.RepoMapOptions{
		TargetDir:    path,
		MaxTokens:    maxTokens,
		ExportedOnly: !allSymbols,
	})
	if err != nil {
		return err
	}

	fmt.Fprintln(stdout, repomap)
	return nil
}

// runTestGen synthesizes unit tests for a source file and executes verification.
func runTestGen(args []string, stdout io.Writer) error {
	filePath := ""
	symbol := ""
	dryRun := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case (arg == "--file" || arg == "-f" || arg == "--path" || arg == "-p") && i+1 < len(args):
			i++
			filePath = args[i]
		case (arg == "--symbol" || arg == "-s") && i+1 < len(args):
			i++
			symbol = args[i]
		case arg == "--dry-run" || arg == "-n":
			dryRun = true
		case !strings.HasPrefix(arg, "-"):
			if filePath == "" {
				filePath = arg
			} else if symbol == "" {
				symbol = arg
			}
		}
	}

	if filePath == "" {
		return fmt.Errorf("usage: termixgo test-gen <file> [--symbol <name>] [--dry-run]")
	}

	workspace, err := os.Getwd()
	if err != nil {
		workspace = "."
	}

	env := &agent.Env{Workspace: workspace}
	reg := agent.DefaultRegistry()
	tool, ok := reg.Lookup("generate_tests")
	if !ok {
		return fmt.Errorf("generate_tests tool not registered")
	}

	res, err := tool.Run(context.Background(), env, map[string]any{
		"path":    filePath,
		"symbol":  symbol,
		"dry_run": dryRun,
	})
	if err != nil {
		return err
	}
	if res.IsError {
		return fmt.Errorf("%s", res.Output)
	}

	fmt.Fprintln(stdout, res.Output)
	return nil
}

// runReview executes static and agentic diff inspection and pre-commit review.
func runReview(args []string, stdout io.Writer) error {
	staged := false
	base := ""
	scope := ""
	staticOnly := false
	jsonOutput := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--staged" || arg == "-s":
			staged = true
		case (arg == "--base" || arg == "-b") && i+1 < len(args):
			i++
			base = args[i]
		case (arg == "--scope" || arg == "-p" || arg == "--path") && i+1 < len(args):
			i++
			scope = args[i]
		case arg == "--static":
			staticOnly = true
		case arg == "--json":
			jsonOutput = true
		case !strings.HasPrefix(arg, "-"):
			if base == "" {
				base = arg
			} else if scope == "" {
				scope = arg
			}
		}
	}

	workspace, err := os.Getwd()
	if err != nil {
		workspace = "."
	}

	env := &agent.Env{Workspace: workspace}

	report, err := agent.ReviewDiff(context.Background(), env, agent.DiffReviewOptions{
		Staged:     staged,
		Base:       base,
		Scope:      scope,
		StaticOnly: staticOnly,
	})
	if err != nil {
		return err
	}

	if jsonOutput {
		out, err := report.FormatJSON()
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, out)
		return nil
	}

	fmt.Fprintln(stdout, report.FormatText())
	return nil
}

// runEval executes the agent evaluation and benchmark harness.
func runEval(args []string, stdout io.Writer) error {
	action := "run"
	suitePath := ""
	taskFilter := ""
	jsonOutput := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "run" || arg == "list":
			action = arg
		case arg == "--suite" && i+1 < len(args):
			suitePath = args[i+1]
			i++
		case arg == "--task" && i+1 < len(args):
			taskFilter = args[i+1]
			i++
		case arg == "--json":
			jsonOutput = true
		case strings.HasPrefix(arg, "-"):
			return fmt.Errorf("unknown eval flag %s; use --suite <file>, --task <id>, or --json", arg)
		default:
			if action == "run" && suitePath == "" && strings.HasSuffix(arg, ".json") {
				suitePath = arg
			} else {
				action = arg
			}
		}
	}

	var suite eval.Suite
	var err error
	if suitePath != "" {
		suite, err = eval.LoadSuite(suitePath)
		if err != nil {
			return err
		}
	} else {
		suite = eval.BuiltinSuite()
	}

	if taskFilter != "" {
		var filtered []eval.Task
		for _, t := range suite.Tasks {
			if t.ID == taskFilter {
				filtered = append(filtered, t)
			}
		}
		if len(filtered) == 0 {
			return fmt.Errorf("no task with id %q found in suite %s", taskFilter, suite.Name)
		}
		suite.Tasks = filtered
	}

	if action == "list" {
		fmt.Fprintf(stdout, "Evaluation Suite: %s (%d tasks)\n", suite.Name, len(suite.Tasks))
		if suite.Description != "" {
			fmt.Fprintf(stdout, "%s\n\n", suite.Description)
		}
		for _, t := range suite.Tasks {
			fmt.Fprintf(stdout, "  %-22s [%-8s] %s\n", t.ID, t.Category, t.Name)
		}
		return nil
	}

	ctx, cancel := signalContext()
	defer cancel()

	runner := &eval.Runner{
		Suite: suite,
		AppFactory: func(workspace string) (*app.App, error) {
			return app.New(workspace)
		},
	}

	if !jsonOutput {
		runner.OnProgress = func(task eval.Task, result *eval.TaskResult) {
			if result == nil {
				fmt.Fprintf(stdout, "Running %s (%s)...\n", task.ID, task.Name)
			} else {
				status := "PASS"
				if !result.Passed {
					status = "FAIL"
				}
				fmt.Fprintf(stdout, "-> %s in %.2fs (%d steps, %d tokens)\n\n",
					status, float64(result.DurationMS)/1000.0, result.Steps, result.Tokens)
			}
		}
	}

	res, err := runner.Run(ctx)
	if err != nil {
		return err
	}

	if jsonOutput {
		out, err := eval.FormatJSON(res)
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, out)
	} else {
		fmt.Fprint(stdout, eval.FormatTable(res))
	}

	if res.PassedTasks < res.TotalTasks {
		return fmt.Errorf("%d of %d evaluation tasks failed", res.TotalTasks-res.PassedTasks, res.TotalTasks)
	}
	return nil
}

// runSessions manages saved sessions from the command line.
func runSessions(args []string, stdout io.Writer) error {
	action := "list"
	if len(args) > 0 {
		action = strings.ToLower(strings.TrimSpace(args[0]))
	}
	switch action {
	case "list":
		return listSessions(args[min(1, len(args)):], stdout)
	case "search":
		if len(args) < 2 {
			return fmt.Errorf("usage: termixgo sessions search <query>")
		}
		query := strings.Join(args[1:], " ")
		sessions, err := agent.SearchSessions(query)
		if err != nil {
			return err
		}
		if len(sessions) == 0 {
			fmt.Fprintf(stdout, "No sessions match %q.\n", query)
			return nil
		}
		fmt.Fprintf(stdout, "Matching sessions (%d):\n", len(sessions))
		for _, s := range sessions {
			fmt.Fprintln(stdout, sessionLine(s))
		}
		return nil
	case "export":
		if len(args) < 2 {
			return fmt.Errorf("usage: termixgo sessions export <id> [--format markdown|jsonl]")
		}
		id := args[1]
		format := agent.SessionExportMarkdown
		for i := 2; i < len(args); i++ {
			if args[i] == "--format" && i+1 < len(args) {
				format = agent.SessionExportFormat(args[i+1])
				i++
			}
		}
		exported, err := agent.ExportSession(id, format)
		if err != nil {
			return err
		}
		fmt.Fprint(stdout, exported)
		return nil
	case "delete":
		if len(args) < 2 {
			return fmt.Errorf("usage: termixgo sessions delete <id>")
		}
		if err := agent.DeleteSession(args[1]); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Deleted session %s\n", args[1])
		return nil
	case "rename":
		if len(args) < 3 {
			return fmt.Errorf("usage: termixgo sessions rename <id> <title>")
		}
		title := strings.Join(args[2:], " ")
		summary, err := agent.RenameSession(args[1], title)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Renamed session %s to %q\n", summary.ID, summary.Title)
		return nil
	case "fork":
		if len(args) < 2 {
			return fmt.Errorf("usage: termixgo sessions fork <id> [--title <title>]")
		}
		title := ""
		for i := 2; i < len(args); i++ {
			if args[i] == "--title" && i+1 < len(args) {
				title = args[i+1]
				i++
			}
		}
		summary, err := agent.ForkSession(args[1], title)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Forked session %s to %s\n", args[1], summary.ID)
		return nil
	case "clean":
		olderThan := 30 * 24 * time.Hour
		dryRun := false
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--older-than":
				if i+1 >= len(args) {
					return fmt.Errorf("usage: termixgo sessions clean [--older-than <age>] [--dry-run]")
				}
				parsed, err := parseOlderThan(args[i+1])
				if err != nil {
					return err
				}
				olderThan = parsed
				i++
			case "--dry-run":
				dryRun = true
			}
		}
		if dryRun {
			count, err := agent.CleanSessionsInDryRun(olderThan)
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "%d session(s) older than %s would be deleted\n", count, olderThan)
			return nil
		}
		deleted, err := agent.CleanSessions(olderThan)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Deleted %d session(s) older than %s\n", deleted, olderThan)
		return nil
	default:
		return fmt.Errorf("unknown sessions action %q; use list, search, export, delete, rename, fork, or clean", action)
	}
}

// parseOlderThan parses an age like 30d, 12h or 45m. time.ParseDuration
// covers everything below a day; days and weeks are converted here because
// a session cleanup window is naturally expressed in days.
func parseOlderThan(raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if rest, ok := strings.CutSuffix(trimmed, "d"); ok {
		days, err := strconv.Atoi(strings.TrimSpace(rest))
		if err != nil || days <= 0 {
			return 0, fmt.Errorf("cannot parse age %q: use a count with d, h, m or s, for example 30d", raw)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	if rest, ok := strings.CutSuffix(trimmed, "w"); ok {
		weeks, err := strconv.Atoi(strings.TrimSpace(rest))
		if err != nil || weeks <= 0 {
			return 0, fmt.Errorf("cannot parse age %q: use a count with d, h, m or s, for example 30d", raw)
		}
		return time.Duration(weeks) * 7 * 24 * time.Hour, nil
	}
	parsed, err := time.ParseDuration(trimmed)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("cannot parse age %q: use a count with d, h, m or s, for example 30d", raw)
	}
	return parsed, nil
}

// runWorker lists the background coding workers and whether each is ready.
//
// Starting a worker is deliberately not a CLI action: a worker is a detached
// process, and a short-lived CLI process would kill it on exit. Start one from
// the terminal UI with /worker start, or from a running `serve` by asking the
// agent to use code_worker.
func runWorker(args []string, stdout io.Writer) error {
	if len(args) > 0 && args[0] != "list" {
		return fmt.Errorf("usage: termixgo worker [list]")
	}
	application, err := app.New("")
	if err != nil {
		return err
	}
	defer application.Shutdown()
	for _, info := range application.WorkerCatalog() {
		state := "missing"
		if info.Available {
			state = "ready"
		}
		fmt.Fprintf(stdout, "%-10s %-7s %s\n", info.Kind, state, info.Detail)
	}
	fmt.Fprintln(stdout, "\nStart one from the terminal UI with /worker start <kind> <task>.")
	return nil
}

const (
	serviceTaskName = "TermixgoAssistant"
	launchdLabel    = "com.termixgo.assistant"
	systemdService  = "termixgo.service"
)

func runService(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: termixgo service [install|uninstall|status]")
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	switch sub {
	case "install":
		return serviceInstall(stdout)
	case "uninstall":
		return serviceUninstall(stdout)
	case "status":
		return serviceStatus(stdout)
	default:
		return fmt.Errorf("unknown service command %q; use install, uninstall, or status", sub)
	}
}

func serviceInstall(stdout io.Writer) error {
	binary, err := os.Executable()
	if err != nil {
		return fmt.Errorf("cannot resolve binary path: %v", err)
	}
	switch runtime.GOOS {
	case "windows":
		return serviceInstallWindows(stdout, binary)
	case "darwin":
		return serviceInstallDarwin(stdout, binary)
	case "linux":
		return serviceInstallLinux(stdout, binary)
	default:
		return fmt.Errorf("auto-start is not supported on %s", runtime.GOOS)
	}
}

func serviceUninstall(stdout io.Writer) error {
	switch runtime.GOOS {
	case "windows":
		return serviceUninstallWindows(stdout)
	case "darwin":
		return serviceUninstallDarwin(stdout)
	case "linux":
		return serviceUninstallLinux(stdout)
	default:
		return fmt.Errorf("auto-start is not supported on %s", runtime.GOOS)
	}
}

func serviceStatus(stdout io.Writer) error {
	switch runtime.GOOS {
	case "windows":
		return serviceStatusWindows(stdout)
	case "darwin":
		return serviceStatusDarwin(stdout)
	case "linux":
		return serviceStatusLinux(stdout)
	default:
		return fmt.Errorf("auto-start is not supported on %s", runtime.GOOS)
	}
}

// windows -------------------------------------------------------------

func serviceInstallWindows(stdout io.Writer, binary string) error {
	_ = exec.Command("schtasks.exe", "/End", "/TN", serviceTaskName).Run()
	command := fmt.Sprintf(`"%s" serve`, binary)
	cmd := exec.Command("schtasks.exe", []string{
		"/Create",
		"/TN", serviceTaskName,
		"/TR", command,
		"/SC", "ONLOGON",
		"/F",
	}...)
	cmd.Stdout = stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("install failed: %v", err)
	}
	fmt.Fprintf(stdout, "Service installed. Starting assistant now in background...\n")
	_ = exec.Command("schtasks.exe", "/Run", "/TN", serviceTaskName).Run()
	fmt.Fprintf(stdout, "Termixgo will run as a 24/7 background companion and start automatically on login.\n")
	return nil
}

func serviceUninstallWindows(stdout io.Writer) error {
	_ = exec.Command("schtasks.exe", "/End", "/TN", serviceTaskName).Run()
	cmd := exec.Command("schtasks.exe", []string{
		"/Delete",
		"/TN", serviceTaskName,
		"/F",
	}...)
	cmd.Stdout = stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("uninstall failed: %v", err)
	}
	fmt.Fprintf(stdout, "Service uninstalled.\n")
	return nil
}

func serviceStatusWindows(stdout io.Writer) error {
	cmd := exec.Command("schtasks.exe", []string{
		"/Query",
		"/TN", serviceTaskName,
		"/FO", "LIST",
		"/V",
	}...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		text := string(output)
		if strings.Contains(text, "does not exist") || strings.Contains(text, "not found") {
			fmt.Fprintf(stdout, "Service is not installed.\n")
			return nil
		}
		return fmt.Errorf("status check failed: %v\n%s", err, strings.TrimSpace(text))
	}
	fmt.Fprintf(stdout, "%s", output)
	return nil
}

// darwin -------------------------------------------------------------

func serviceInstallDarwin(stdout io.Writer, binary string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("cannot resolve home: %v", err)
	}
	agentDir := filepath.Join(home, "Library", "LaunchAgents")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		return fmt.Errorf("cannot create LaunchAgents dir: %v", err)
	}
	plistPath := filepath.Join(agentDir, launchdLabel+".plist")
	plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>serve</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>StandardOutPath</key>
	<string>/tmp/termixgo-stdout.log</string>
	<key>StandardErrorPath</key>
	<string>/tmp/termixgo-stderr.log</string>
</dict>
</plist>`, launchdLabel, binary)
	if err := os.WriteFile(plistPath, []byte(plist), 0o644); err != nil {
		return fmt.Errorf("cannot write plist: %v", err)
	}
	_ = exec.Command("launchctl", "unload", plistPath).Run()
	cmd := exec.Command("launchctl", "load", "-w", plistPath)
	cmd.Stdout = stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("launchctl load failed: %v", err)
	}
	fmt.Fprintf(stdout, "Service installed. Termixgo will start automatically after reboot/login.\n")
	return nil
}

func serviceUninstallDarwin(stdout io.Writer) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	plistPath := filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist")
	_ = exec.Command("launchctl", "unload", plistPath).Run()
	_ = os.Remove(plistPath)
	fmt.Fprintf(stdout, "Service uninstalled.\n")
	return nil
}

func serviceStatusDarwin(stdout io.Writer) error {
	cmd := exec.Command("launchctl", "list")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("launchctl list failed: %v\n%s", err, strings.TrimSpace(string(output)))
	}
	if strings.Contains(string(output), launchdLabel) {
		fmt.Fprintf(stdout, "Service is installed and loaded.\n")
	} else {
		fmt.Fprintf(stdout, "Service is not loaded.\n")
	}
	return nil
}

// linux -------------------------------------------------------------

// systemdUnit is the user unit for the 24/7 assistant. It restarts on any exit
// and has no start-rate limit: with the default limit, a few quick failures
// (a network that is not up yet at boot) left the unit stopped for good.
func systemdUnit(binary string) string {
	return fmt.Sprintf(`[Unit]
Description=Termixgo Assistant
After=network.target
StartLimitIntervalSec=0

[Service]
Type=simple
Environment="PATH=%%h/.local/bin:%%h/.npm-global/bin:/usr/local/bin:/usr/bin:/bin"
ExecStart=%s serve
Restart=always
RestartSec=5

[Install]
WantedBy=default.target
`, binary)
}
func serviceInstallLinux(stdout io.Writer, binary string) error {
	systemDir, err := systemdUserDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(systemDir, 0o755); err != nil {
		return fmt.Errorf("cannot create systemd user dir: %v", err)
	}
	servicePath := filepath.Join(systemDir, systemdService)
	unit := systemdUnit(binary)
	if err := os.WriteFile(servicePath, []byte(unit), 0o644); err != nil {
		return fmt.Errorf("cannot write service file: %v", err)
	}
	cmds := [][]string{
		{"systemctl", "--user", "daemon-reload"},
		{"systemctl", "--user", "enable", "--now", systemdService},
	}
	for _, args := range cmds {
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Stdout = stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s failed: %v", strings.Join(args, " "), err)
		}
	}
	// Enable user lingering so the service keeps running 24/7 on headless VPS servers
	// even after closing SSH sessions.
	_ = exec.Command("loginctl", "enable-linger").Run()
	fmt.Fprintf(stdout, "Service installed. Termixgo will run 24/7 as a background service.\n")
	return nil
}

func serviceUninstallLinux(stdout io.Writer) error {
	systemDir, err := systemdUserDir()
	if err != nil {
		return err
	}
	servicePath := filepath.Join(systemDir, systemdService)
	_ = exec.Command("systemctl", "--user", "disable", "--now", systemdService).Run()
	_ = os.Remove(servicePath)
	_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
	fmt.Fprintf(stdout, "Service uninstalled.\n")
	return nil
}

func serviceStatusLinux(stdout io.Writer) error {
	cmd := exec.Command("systemctl", "--user", "status", systemdService, "--no-pager")
	output, err := cmd.CombinedOutput()
	if err != nil {
		if strings.Contains(string(output), "could not be found") {
			fmt.Fprintf(stdout, "Service is not installed.\n")
			return nil
		}
		return fmt.Errorf("status check failed: %v\n%s", err, strings.TrimSpace(string(output)))
	}
	fmt.Fprintf(stdout, "%s", output)
	return nil
}

func systemdUserDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "systemd", "user"), nil
}

func runDoctor(args []string, stdout io.Writer) error {
	autoFix := false
	for _, arg := range args {
		if arg == "--fix" || arg == "-fix" {
			autoFix = true
		}
	}
	fmt.Fprintf(stdout, "%s (%s/%s)\n\n", version.Full(), runtime.GOOS, runtime.GOARCH)
	home, err := config.Home()
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "state directory: %s\n", home)
	configPath, _ := config.Path()
	if autoFix {
		if configPath != "" {
			_ = secrets.RestrictFile(configPath)
		}
		_ = secrets.RestrictDirectory(home)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "default model:  %s\n", orNone(cfg.DefaultModel))
	fmt.Fprintf(stdout, "approval mode:  %s\n", cfg.ApprovalMode)
	if line := sandbox.Describe(cfg.Sandbox); line != "" {
		if err := sandbox.EngineAvailable(cfg.Sandbox); err != nil {
			fmt.Fprintf(stdout, "sandbox:        on (%s), engine NOT reachable: %v\n", line, err)
		} else {
			fmt.Fprintf(stdout, "sandbox:        on (%s)\n", line)
		}
	} else {
		fmt.Fprintln(stdout, "sandbox:        off")
	}
	fmt.Fprintf(stdout, "trusted folders: %d\n", len(cfg.TrustedFolders))
	store, err := secrets.Load()
	if err != nil {
		return err
	}
	if autoFix && store != nil {
		_ = secrets.RestrictFile(store.Path())
	}
	fmt.Fprintf(stdout, "telegram token: %v\n", store.Has(secrets.TelegramTokenKey()))
	agentNames := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		agentNames = append(agentNames, name)
	}
	sort.Strings(agentNames)
	fmt.Fprintf(stdout, "agents:         %d (active: %s)\n", len(cfg.Agents), cfg.ActiveAgent)
	for _, name := range agentNames {
		entry := cfg.Agent(name)
		workspace := entry.Workspace
		if paths, resolveErr := agenthome.Resolve(name, entry.Workspace); resolveErr == nil {
			workspace = paths.Workspace
		}
		if name == config.FinalAgentName && entry.Workspace == "" {
			workspace = "(launch directory)"
		}
		marker := " "
		if name == cfg.ActiveAgent {
			marker = "*"
		}
		fmt.Fprintf(stdout, "  %s %-14s %s\n", marker, name, workspace)
	}
	fmt.Fprintln(stdout, "channels:")
	if len(cfg.Channels.Telegram.Accounts)+len(cfg.Channels.WhatsApp.Accounts) == 0 {
		fmt.Fprintln(stdout, "  none configured (add one with: termixgo channel add telegram|whatsapp)")
	}
	telegramNames := make([]string, 0, len(cfg.Channels.Telegram.Accounts))
	for name := range cfg.Channels.Telegram.Accounts {
		telegramNames = append(telegramNames, name)
	}
	sort.Strings(telegramNames)
	for _, name := range telegramNames {
		entry, _ := cfg.TelegramAccount(name)
		state := "no token"
		if store.Has(secrets.TelegramAccountTokenKey(name)) {
			state = "token stored"
		}
		if entry.ChatID != 0 {
			state = fmt.Sprintf("paired chat %d", entry.ChatID)
		}
		fmt.Fprintf(stdout, "  telegram/%-12s enabled=%-5v agent=%-12s %s\n", name, entry.Enabled, entry.AgentName(name), state)
		warnGuestBinding(stdout, cfg, name, entry.ChannelAccount, "telegram")
	}
	whatsAppNames := make([]string, 0, len(cfg.Channels.WhatsApp.Accounts))
	for name := range cfg.Channels.WhatsApp.Accounts {
		whatsAppNames = append(whatsAppNames, name)
	}
	sort.Strings(whatsAppNames)
	for _, name := range whatsAppNames {
		entry, _ := cfg.WhatsAppAccount(name)
		state := "not linked"
		agentName := entry.AgentName(name)
		linked := false
		if paths, resolveErr := agenthome.Resolve(agentName, cfg.Agent(agentName).Workspace); resolveErr == nil {
			if whatsapp.HasLinkedDevice(whatsapp.SessionPath(paths.Home, name)) {
				linked = true
			}
		}
		if !linked {
			for _, fallback := range whatsapp.FallbackSessionPaths(name) {
				if whatsapp.HasLinkedDevice(fallback) {
					linked = true
					break
				}
			}
		}
		if linked {
			state = "session stored"
		}
		fmt.Fprintf(stdout, "  whatsapp/%-12s enabled=%-5v agent=%-12s %s\n", name, entry.Enabled, agentName, state)
		warnGuestBinding(stdout, cfg, name, entry, "whatsapp")
	}
	if cfg.CostBudgetUSD > 0 {
		fmt.Fprintf(stdout, "cost budget:    $%.2f per session\n", cfg.CostBudgetUSD)
		// A cap with no price behind it can never fire. Reporting the budget
		// without saying so would let the operator believe they are protected
		// while an unpriced model runs unbounded.
		if !budgetCanFire(cfg) {
			fmt.Fprintln(stdout, "                WARNING: no price is known for this model, so the cap cannot fire.")
			fmt.Fprintln(stdout, "                Add one with modelPricing, for example {\"my-model\":{\"inputPerMillion\":3,\"outputPerMillion\":9}}.")
		}
	} else {
		fmt.Fprintln(stdout, "cost budget:    none (set costBudgetUsd to cap a session)")
	}
	if len(cfg.ModelPricing) > 0 {
		fmt.Fprintf(stdout, "model prices:   %d override(s) in config\n", len(cfg.ModelPricing))
	}
	reportConfigProtection(configPath, stdout)
	reportSecretProtection(store, stdout)
	if autoFix {
		fmt.Fprintln(stdout, "\npermissions:    repaired (config, secrets and state directory restricted to owner)")
	}

	fmt.Fprintln(stdout, "providers:")
	for _, info := range provider.Providers() {
		source := provider.KeySource(store, info.ID)
		state := "no key"
		if !info.NeedsKey {
			state = "no key needed"
		}
		if source != "" {
			state = "key from " + source
		}
		fmt.Fprintf(stdout, "  %-18s %s\n", info.ID, state)
	}
	fmt.Fprintf(stdout, "\nnetwork: providers are called over HTTPS; check connectivity if requests fail\n")
	return nil
}

func orNone(value string) string {
	if strings.TrimSpace(value) == "" {
		return "(none)"
	}
	return value
}

// budgetCanFire reports whether the cost cap can actually stop a run, which it
// cannot without a price for the configured model.
func budgetCanFire(cfg config.Config) bool {
	_, known := provider.PricedByID(cfg, cfg.DefaultModel)
	return known
}

func writeUsage(stdout io.Writer) {
	fmt.Fprintf(stdout, `Termixgo %s - the terminal coding agent.

Usage:
  termixgo                        Start the terminal UI (setup runs on first use)
  termixgo "<prompt>"             Start with an initial prompt
  termixgo resume [id]            Resume the last (or specified) session
  termixgo -r, --resume [id]      Resume the last (or specified) session
  termixgo -c, --continue         Continue the most recent session
  termixgo setup                  Start the UI in the onboarding wizard
  termixgo run [--yes] [--json] [-m <model>] [--agent <name>] [--effort <level>]
               [-f <file>]... [--title <t>] [-c | -s <id>]
               [--allow-tools <list>] [--deny-tools <list>] "<prompt>"
                                  Run one prompt and stream the answer (plain text or NDJSON).
                                  -m, --agent and --effort apply to this run only. -f attaches
                                  an image or document. --title, -c (continue the last session
                                  of this folder) and -s keep the run as a saved session.
                                  --allow-tools/--deny-tools narrow the tools to a comma-
                                  or space-separated list for this run only.
  termixgo -p, --print "<prompt>" Print answer directly to stdout (non-interactive)
  termixgo eval [run|list] [--suite <file>] [--task <id>] [--json]
                                  Run evaluation benchmark suites and compute pass rate
  termixgo map [--path <dir>] [--all]
                                  Print structural repository architecture and symbol map
  termixgo test-gen <file> [--symbol <name>] [--dry-run]
                                  Synthesize table-driven unit tests and verify
  termixgo review [--staged] [--base <ref>] [--static] [--json]
                                  Run pre-commit static diff inspection and code review
  termixgo models [--provider id] List the model catalogue
  termixgo model [id]             Show or set the default model
  termixgo endpoint [provider url]  Show or set a provider's custom base URL
  termixgo endpoint add <name> <url>
                                  Add a named OpenAI-compatible endpoint
  termixgo endpoint rm <name>       Remove a named OpenAI-compatible endpoint
  termixgo endpoint models <name>   Fetch and save the models an endpoint serves
  termixgo trust [on|off]         Show or set folder trust for this directory
  termixgo approval [mode]        Show or set ask|edits|all|plan
  termixgo harness [id]           Show or set the agent harness profile
  termixgo agent [list|add|rm|use|show|soul|set]
                                  Manage named agents: persona, workspace, sessions
  termixgo mcp                    List the MCP servers and the tools they add
  termixgo completion [shell]     Print shell completion (bash|zsh|fish|powershell)
  termixgo secret <provider> [k]  Store a provider API key
  termixgo login <provider>       Log in with a device code (xai-oauth, openai-codex)
  termixgo logout <provider>       Remove a stored OAuth token
  termixgo telegram [status|on|off]
  termixgo channel [list|add|login|on|off|status|rm|allow|admin|groups|guest|pairing|inbox]
                                  Manage WhatsApp and Telegram accounts, policy and pairing
  termixgo cron [list|add|remove|on|off|run|runs|status]
                                  Manage scheduled assistant jobs
  termixgo heartbeat [status|on|off|interval <duration>]
                                  Periodic self-check for the 24/7 assistant
  termixgo sessions [list|search|export|delete|rename]
  termixgo stats [--days N] [--tools N] [--models [N]] [--project <path>|.] [--json]
                                  Usage across the saved sessions: cost, tokens, tools, models
                                  Manage saved agent sessions
  termixgo audit [count]          Show recent audited actions (metadata only)
  termixgo audit code [--category <cat>] [--json]
                                  Run static code and security audit over workspace
  termixgo worker [list]          List the background coding workers
  termixgo serve                  Run the Telegram assistant 24/7
  termixgo api [status|on|off|token|rotate]
                                  Local HTTP endpoint for other programs
  termixgo service [install|uninstall|status]
                                  Manage auto-start (systemd, launchd, schtasks)
  termixgo health                 Report system health (disk, memory, swap, load, services)
  termixgo clean-snapshots [--keep N] [--dry-run]
                                  Prune old file snapshots to free disk space
  termixgo doctor [--fix]         Inspect and repair configuration and state permissions
  termixgo changelog              Print the release notes shipped in this binary
  termixgo version                Print the version
  termixgo help                   Show this help

Inside the UI, type /help for the full command list. First-run onboarding asks
for a provider key, a default model and optionally a Telegram bot token.

Secrets are stored in ~/.termixgo/secrets.json with mode 0600. Nothing is
written to the workspace except .termixgo/ skills and memory.
`, version.Version)
}

// warnGuestBinding flags the dangerous pairing: an account that reaches
// non-operators while its agent works in the launch directory, where the
// operator's own project files live.
func warnGuestBinding(stdout io.Writer, cfg config.Config, account string, entry config.ChannelAccount, kind string) {
	if !entry.Enabled {
		return
	}
	agents := config.NormalizeDMPolicy(entry.DMPolicy) == config.DMPolicyOpen || len(entry.AllowFrom) > 0
	groups := config.NormalizeGroupPolicy(entry.GroupPolicy) != config.GroupPolicyDisabled
	if !agents && !groups {
		return
	}
	agentName := entry.AgentName(account)
	if agentName != config.FinalAgentName || cfg.Agent(agentName).Workspace != "" {
		return
	}
	fmt.Fprintf(stdout, "    WARNING: %s/%s reaches non-operators while agent %q works in the launch directory;\n", kind, account, agentName)
	fmt.Fprintf(stdout, "             bind it to an agent with its own workspace (termixgo agent set %s --workspace <path>).\n", agentName)
}

// reportSecretProtection prints who can read the secret file.
//
// The check is the point of the line: on Windows the file used to inherit the
// parent directory's grants, so other local accounts could read provider keys.
// A silent "ok" is what made that invisible.
func reportSecretProtection(store *secrets.Store, stdout io.Writer) {
	if err := store.ProtectionError(); err != nil {
		fmt.Fprintf(stdout, "secrets access: FAILED: %v\n", err)
		return
	}
	access, err := secrets.Inspect(store.Path())
	if err != nil {
		// An absent file is the normal fresh-install state, not a problem.
		if _, statErr := os.Stat(store.Path()); statErr != nil {
			fmt.Fprintln(stdout, "secrets access: (no secret file yet)")
			return
		}
		fmt.Fprintf(stdout, "secrets access: unknown: %v\n", err)
		return
	}
	if access.OwnerOnly {
		fmt.Fprintf(stdout, "secrets access: owner only (%s)\n", access.Detail)
		return
	}
	fmt.Fprintf(stdout, "secrets access: WARNING, readable beyond the owner: %s\n", strings.Join(access.Entries, ", "))
}

func reportConfigProtection(path string, stdout io.Writer) {
	if path == "" {
		return
	}
	access, err := secrets.Inspect(path)
	if err != nil {
		if _, statErr := os.Stat(path); statErr != nil {
			fmt.Fprintln(stdout, "config access:  (no config file yet)")
			return
		}
		fmt.Fprintf(stdout, "config access:  unknown: %v\n", err)
		return
	}
	if access.OwnerOnly {
		fmt.Fprintf(stdout, "config access:  owner only (%s)\n", access.Detail)
		return
	}
	fmt.Fprintf(stdout, "config access:  WARNING, readable beyond the owner: %s\n", strings.Join(access.Entries, ", "))
}

func runHealth(stdout io.Writer) error {
	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	rep := health.Collect(cwd)
	fmt.Fprint(stdout, rep.Format())
	return nil
}

func runCleanSnapshots(args []string, stdout io.Writer) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	dryRun := false
	keep := 10
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--dry-run":
			dryRun = true
		case arg == "--keep" && i+1 < len(args):
			i++
			if k, parseErr := strconv.Atoi(args[i]); parseErr == nil && k >= 0 {
				keep = k
			}
		case strings.HasPrefix(arg, "--keep="):
			if k, parseErr := strconv.Atoi(strings.TrimPrefix(arg, "--keep=")); parseErr == nil && k >= 0 {
				keep = k
			}
		}
	}
	res, err := agent.CleanSnapshots(cwd, keep, dryRun)
	if err != nil {
		return err
	}
	modeStr := "Pruned"
	if dryRun {
		modeStr = "Would prune (dry-run)"
	}
	fmt.Fprintf(stdout, "%s %d snapshot(s), freed ~%.1f MB (keeping newest %d)\n",
		modeStr, res.PrunedCount, float64(res.FreedBytes)/(1024*1024), keep)
	for _, id := range res.PrunedIDs {
		fmt.Fprintf(stdout, "  - %s\n", id)
	}
	return nil
}

// orDash labels an empty value instead of printing nothing.
func orDash(value string) string {
	if strings.TrimSpace(value) == "" {
		return "-"
	}
	return value
}

// cronAddArgs is one parsed `cron add` invocation.
type cronAddArgs struct {
	schedule    string
	name        string
	prompt      string
	agent       string
	target      string
	announce    bool
	announceSet bool
}

// parseCronAdd reads the flags and the positional schedule/name/prompt. A
// schedule may come as the first positional (the original form) or as
// --every/--at/--cron.
func parseCronAdd(args []string) (cronAddArgs, error) {
	out := cronAddArgs{announce: false}
	var positionals []string
	scheduleFlag := ""
	for index := 0; index < len(args); index++ {
		arg := args[index]
		value := func(flag string) (string, error) {
			if index+1 >= len(args) {
				return "", fmt.Errorf("%s needs a value", flag)
			}
			index++
			return args[index], nil
		}
		var err error
		switch arg {
		case "--agent":
			var v string
			v, err = value(arg)
			out.agent = strings.TrimSpace(v)
		case "--to":
			var v string
			v, err = value(arg)
			out.target = strings.TrimSpace(v)
		case "--every":
			var v string
			v, err = value(arg)
			scheduleFlag = "every " + strings.TrimSpace(v)
		case "--at":
			var v string
			v, err = value(arg)
			scheduleFlag = "at " + strings.TrimSpace(v)
		case "--cron":
			var v string
			v, err = value(arg)
			scheduleFlag = "cron " + strings.TrimSpace(v)
		case "--announce":
			out.announce = true
			out.announceSet = true
		case "--no-announce":
			out.announce = false
			out.announceSet = true
		default:
			if strings.HasPrefix(arg, "-") {
				return out, fmt.Errorf("unknown cron add option %q", arg)
			}
			positionals = append(positionals, arg)
		}
		if err != nil {
			return out, err
		}
	}
	if scheduleFlag != "" {
		out.schedule = scheduleFlag
	} else if len(positionals) > 0 {
		out.schedule = positionals[0]
		positionals = positionals[1:]
	}
	if strings.TrimSpace(out.schedule) == "" {
		return out, fmt.Errorf("usage: termixgo cron add [\"<schedule>\"|--every 30m|--at <when>|--cron \"<expr>\"] [--agent <name>] [--to <target>] [--no-announce] <name> <prompt>")
	}
	if len(positionals) < 1 {
		return out, fmt.Errorf("cron add needs a name")
	}
	out.name = positionals[0]
	out.prompt = strings.Join(positionals[1:], " ")
	if strings.TrimSpace(out.prompt) == "" {
		return out, fmt.Errorf("cron add needs a prompt")
	}
	if !out.announceSet {
		out.announce = out.target != ""
	}
	return out, nil
}
