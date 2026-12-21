# TERMIXGO.md

Project memory for Termixgo. Termixgo reads this file at startup and puts it in
the agent's system prompt, so keep it accurate and short.

## What this is

Termixgo is a coding agent that runs entirely in a terminal. No web view, no
browser, no runtime beyond the compiled binary. Go 1.26, Bubble Tea for the UI,
providers called over plain HTTPS.

Two sibling repositories are the reference for behaviour and are read-only from
here: `c:/project/termigo` and `c:/project/termigo-neo` (Tauri + React). Those
are the real directory names on disk, so they are the only remaining "termigo"
spellings in this repository; anything belonging to this project is Termixgo.
Where this project and those differ, this project's README is the source of
truth for Termixgo.

## Quality bar

- Correctness first: no "works for now". A bug in the run loop or the provider
  clients is worse than a missing feature.
- Memory discipline: the binary must stay comfortable on a 2 GB machine. The
  process should idle well under 100 MB and never approach 500 MB. Do not add a
  dependency that pulls in a large transitive tree without a clear reason.
- Security: provider keys and every channel token live in
  `~/.termixgo/secrets.json` with mode 0600 and nowhere else. Never log a
  secret, never write one into `config.json`, a session file or the transcript.
  OAuth access and refresh tokens live there too, under `oauth:<provider>`.
  A Telegram account's token is `telegram:<account>:token` (the default account
  keeps the historical `telegram:token`). The one exception to the file rule is
  a channel's device session: a linked WhatsApp account keeps its protocol keys
  in `~/.termixgo/agents/<agent>/channels/whatsapp/<account>/session.db` with
  the directory 0700 and the file 0600, because the protocol needs them there. A
  vendor's public installed-app client pair is never committed: a release build
  stamps the Antigravity pair into the binary with ldflags, from a git-ignored
  `.env.local` or the environment, and an unstamped build prompts and stores it.
- Terminal UX: every state has to read well in 80 columns, in a light and a dark
  theme, and with colour disabled.

## Conventions

- No em-dash anywhere: code, comments, commits, docs.
- No emojis anywhere.
- Comments explain why, never what. If a line needs a "what" comment, rename
  things instead.
- Errors are values that name the thing that failed and the next action.
- Prefer the standard library. The direct dependencies are `bubbletea`,
  `bubbles`, `lipgloss`, `golang.org/x/term`, `golang.org/x/sys` and
  `yaml.v3`, plus `modernc.org/sqlite` for the full-text index behind
  `search_memory`. That one is pure Go, so it keeps the build cgo-free, and it
  is the single largest transitive tree in the module: weigh it against the
  memory budget before adding anything that pulls in more. `go.mau.fi/whatsmeow`
  is the WhatsApp engine: the multi-device protocol in pure Go, pinned to a
  commit, using the same `modernc.org/sqlite` driver for its device store, so
  the build stays cgo-free. `github.com/mdp/qrterminal/v3` draws the login QR.
  The Baileys/Node alternative was rejected because it needs a runtime this
  binary does not have. `github.com/coder/websocket` carries the live browser's
  DevTools connection; it was already in the module graph as a whatsmeow
  dependency, so promoting it adds no code and no transitive tree.

## Layout

```
cmd/termixgo        entry point and subcommands (run, agent, channel, cron, doctor, ...)
internal/app        shared state: config, provider client, sessions, agent contexts,
                    channel registry and delivery, cron integration
internal/browser    the live headless browser: process launch, DevTools protocol
                    client over one WebSocket, and the page actions
internal/api        the local HTTP endpoint: bearer auth, turn, health and tool
                    routes, rate limit and the bound listener
internal/agent      the tool-calling run loop, tools, prompt, compaction, memory,
                    delegation and the subagent roster
internal/agenthome  per-agent home: persona files, workspace, sessions, memory
internal/channel    transport-neutral request, access gate, pairing store, rate
                    limit, outbound redaction and chat text helpers
internal/config     ~/.termixgo config.json: agents, channel accounts, defaults,
                    folder trust
internal/desktop    local screen capture, pointer and keyboard input, window
                    focus and application launch, one driver per host
internal/eval       benchmark suite runner, task evaluation and reporting
internal/mcp        MCP client: stdio and HTTP JSON-RPC, tool listing, dispatch,
                    restart of a crashed stdio server
internal/lsp        Language Server Protocol client (Content-Length framing,
                    UTF-16 positions) and the per-workspace server manager
internal/media      image generation and text to speech over provider HTTP APIs,
                    with the operating system voice as the speech fallback.
                    ElevenLabs speech is registered as a provider so its key
                    resolves normally, but it runs only when a caller names
                    it, never in the default order: it bills per character
internal/secrets    0600 secret store for API keys and channel tokens
internal/search     SQLite full-text index over memory, journal and workspace
internal/skill      SKILL.md discovery and parsing
internal/telegram   Bot API client and the long-polling companion bot
internal/whatsapp   linked-device WhatsApp channel on whatsmeow: store, login,
                    message flow and outbound sends
internal/ui         Bubble Tea model, renderer, setup wizard, plain fallback
```

## Agent invariants

- `agent.Runner.Run` owns the loop: stream, execute tools, repeat, bounded by
  `MaxSteps`, the whole per-turn ceiling. Every step reports through
  `Env.Emit`. The ceiling is one explicit number, not a hidden multiple: the
  operator's `maxSteps` is exactly how many steps one reply may run, and the
  turn pauses there while the loop guard and the cost cap stay the real stops
  for a run that goes nowhere. A subagent sets its own smaller `MaxSteps` and
  keeps a hard budget.
- Reasoning is progress, and on the Codex route it is also cargo. The loop
  guard counts a step as working when it produced answer text, a tool call,
  streamed reasoning, stored reasoning items, or billed reasoning tokens;
  only a step with none of those is idle. Codex requests ask for an auto
  reasoning summary (without it a thinking step can stream nothing the loop
  can see) and include the encrypted reasoning content; the decoder keeps
  each completed reasoning item on the step's session message and the
  encoder hands the items back on the next request, because the backend
  runs with `store: false` and cannot recover its own reasoning otherwise.
  A replayed item always carries its summary array, empty when the item
  arrived without summary parts: the backend requires the key and rejects
  the whole request when a replayed reasoning item omits it.
  A response the backend ends incomplete at `max_output_tokens` ends the
  step, not the run: the ceiling is the backend's own (no client here sets
  it), so the decoder reports the cut as an event, the partial step is
  stored like any other, and the loop continues from it; any other
  incomplete reason still fails the step with a named error. A cut that
  carried no text, tool call, reasoning summary, item or reasoning token is
  not progress: repeating that identical request would be cut the same way,
  so the loop retries once with `ChatRequest.PlainReasoning` (the Codex
  effort-only shape, no auto summary and no encrypted include) plus a
  message that asks for a short answer, and a second fruitless cut stops
  the run with an error naming the cause and the next action (`/effort low`
  or another model), so a script sees a non-zero exit instead of a turn
  that reports success with no answer and the idle guard never reports a
  model that was not idle. A cut with zero output tokens and no item is not
  retried at all: the backend produced nothing, which is how a virtual
  review model or a reserve model without capacity answers, so the run
  stops at once naming the model instead of spending two more requests on
  a shape change that cannot help.
- A read-tier verdict with zero tool calls behind it is prose, not a review.
  `agent.RunSubagent` counts the nested run's assistant tool calls: an empty
  pass for a read-only role is retried once with an explicit mandate, and a
  second empty pass comes back as an error so it can never read as an
  approval. Worker roles keep the plain answer, because a general task can be
  settled from the prompt alone.
- Any string bound in `internal/agent` goes through `clipBytes` or
  `clipTailBytes`. A byte slice at a fixed offset can land inside a multi-byte
  character, and the terminal then paints a replacement glyph. The same rule
  holds for a Telegram body, where the consequence is worse: the Bot API rejects
  a body that is not valid UTF-8, so the message is never delivered.
- A clipped tool result is not a lost one. When `run_command` cuts a long output to its
  head and tail, the whole retained output (the ring buffer keeps the last 256 KB) is
  written to `.termixgo/tool-output/` (0700/0600, newest 60 files, seven days) and the
  result ends with a pointer, so the model reads the omitted part with `read_file`
  instead of rerunning the command. A workspace that cannot be written to keeps the
  plain clipped result.
- Nothing the operator must read to decide is cut to one line. The question dialog, the
  approval dialog (the command or path being approved), table cells, headings, plan items,
  tool labels and command output wrap inside the width; a text is clipped only when the
  terminal has no rows left, and a clipped text ends in an ellipsis so it never reads as
  whole. A compact line that was cut names how to open it (`expandHint`): in the fullscreen
  layout a click on a tool or thinking block toggles `block.expanded` (the mouse is
  captured there; the inline layout leaves it to the terminal and keeps `ctrl+o`).
- The TUI frame must fit the terminal box. Bubble Tea drops the top lines of a
  taller frame and moves the cursor relative to the previous frame, so one row
  too many shifts the whole screen and the operator reads earlier lines in the
  wrong place. Every list overlay is windowed, the approval diff takes only the
  rows left over, and `View` clamps as a last line of defence. The status line is
  built in two groups for the same reason: the token count and the spend are
  placed last and kept, and the identity parts are dropped to make room.
- A slash command is a local control and is never handed to the model as text.
  Read-only commands and the ones that act on the live turn run while a turn is
  in flight; a command that would start work, such as `/new`, is queued and runs
  as a command when the turn ends. The command menu is opened deliberately: a
  slash typed while composing stays literal, and only a bare slash committed
  with Enter opens the palette. Typing never summons the menu, so a path such as
  `c:/project` or prose that contains a slash stays intact.
- The composer only ever holds text the operator typed. bubbletea v1.3.10
  `detectOneMsg` recognises an SGR mouse report only when the whole
  `\x1b[<...M` lands in one read; a report split across reads falls through and
  arrives as an Alt+`[` key followed by the numeric tail as runes, which the
  textarea then typed into a draft. `isTerminalNoise` drops those fragments
  before they reach the composer, so moving the mouse over a running turn never
  sprays escape bytes into the input. When the ESC byte alone lands in its own
  read, bubbletea delivers a bare Escape; that Escape is held for a short settle
  window and resolved by the next key burst (a CSI fragment with digits marks it
  as report noise) or by the settle timer, so a scroll mid-run neither clears a
  draft nor reads as the stop shortcut.
- Selection is a first-class gesture. A left drag over the transcript selects
  by content line and display column, draws the range in reverse video without
  disturbing the styling underneath (`insertHighlight` injects only the two
  reverse toggles), and copies it over OSC 52 on release. `Ctrl+A` selects the
  whole composer, `Ctrl+C` copies that or the transcript selection and never
  quits, and the first printable or destructive key replaces a composer
  select-all. `Ctrl+X` is the quit, kept separate from copy so one gesture can
  never close the program by accident. The wheel does not jump: the offset eases
  toward a target over `scrollTickMsg` frames, so the transcript glides.
- `search_memory` is backed by the FTS5 store in `internal/search`, which the app
  opens at `<workspace>/.termixgo/search.db`. The database is state, not content:
  the workspace walk skips that directory, and a checkpoint stash excludes it.
  The index has no timer; it refreshes before a search, so an idle session pays
  nothing.
- The approval decision is taken before a mutating tool runs, through
  `Env.Approve`. The desktop build has no gates; Termixgo adds real ones, so
  trust and `ApprovalMode` must be honoured. The untrusted-folder gate must
  still honour the operator's answer AT that gate: session and folder-always
  answers ride on `Env.SessionAllowed` (re-seeded every turn from the app's
  folder grants, folder-always persisted per folder in config) - an answer
  the gate never reads is a dead promise. Tool-level allowances are not that
  answer: they speak about a tool, not about this folder.
- The edit diff preview is computed at that same pre-run moment and travels
  on `EventToolStart`: once the tool has succeeded the old text is gone and
  a late preview would describe a change that cannot be found anymore. The
  transcript colors it only for a finished, successful tool - running or
  failed edits show no preview. It is drawn in a bordered box as code review:
  a removed line red, an added line blue and an unchanged line green. Compact
  view peeks a few rows; the details view shows more, and a long diff ends in
  a "... (N more lines)" marker. The current edit preview replaces the old
  bare, unboxed lines that ran together with the tool output.
- The wordmark has one source of truth: the block glyphs and per-letter hues
  in `internal/ui/banner.go`. The README banner (`termixgo-banner.svg`) and the
  screenshots in `docs/screenshots/` mirror that paint. Change the TUI banner
  first and re-derive the README assets from it, never the other way. The
  screenshots are regenerated, not edited: `scripts/screenshots/` drives the
  real binary in tmux against a scripted model and renders the captured ANSI.
  Retake them when a visible part of the UI changes.
- Tool schemas are JSON Schema objects. `edit` matches exact strings: never
  change it to line-based editing without a matching change to the prompt.
- `read_file` returns line-count metadata, not inline line numbers, so an exact
  match stays copyable.
- Compaction targets 50 to 60 percent of the budget, must never leave a tool
  result at the head of the message list, and must always hand back a history
  that fits. That last one outranks keeping the newest messages whole: older
  turns are elided first and the tail given up last, but a trimmed tool result
  only costs detail while a request over the window is refused, and a refused
  request stops the session for every step after it. The budget comes from
  `provider.Model.Window()` through `agent.HistoryBudget`, never from a global
  constant. A configured `compactionModel` adds one condensation call between
  turns, in the 60 to 85 percent band, and that call is what rewrites stored
  history (`Session.InsertSummary`); with no such model the plain local trim is
  the whole story. Naming a session is opt-in the same way, on `titleModel`.
- Reasoning effort is one shared vocabulary (`low`, `medium`, `high`, `xhigh`, `max`,
  `ultra`) in `provider.ChatRequest.Effort`, mapped per vendor in
  `internal/provider/effort.go` and per model in `effort_model.go`. A level a model
  does not offer is lowered to the highest one it does (`clampEffort`), never sent.
  The tables are what the vendors list themselves (the ChatGPT model catalogue, the
  Claude Code model table, Copilot's `/models`, the Antigravity model suffixes), and
  `ultra` is only sent where the ChatGPT catalogue lists it.
  The wire field differs by vendor and each vendor's value set is its own, so a
  provider with no such control is sent nothing rather than a guess: these fields
  are strict and a wrong value returns 400, which loses the turn. An empty effort
  means the vendor's own default and must stay absent from the body.
- The Anthropic cache anchor is the first message plus a moving marker on the
  last message (`applyPromptCacheToMessages`). On the second-to-last message the
  newest tool result was billed in full and then cache-written on the next step.
- The cache prefix is tools, then system, then messages, and it must not change
  between steps or turns. So the system prompt is static (no plan in it; the plan
  rides in the turn's opening message and the todo tools' results), the tool
  search set lives on the session and only grows at its end, and the learned
  memory block leaves out the approval bookkeeping lines. Anything new that varies
  per step belongs in the messages, never in the system prompt or the tool list.
- A transient HTTP failure is retried only before the response body is read.
  Once a caller starts consuming streamed chunks the request has produced
  output, so a retry would double-apply it.
- A provider that goes silent must fail. The stall guard in the provider
  package is what turns a hung connection into an error; a bare
  `http.Client` timeout cannot see it.
- One turn runs at a time across the whole app, admitted by `runQueue` with a
  priority rather than taken with a bare `TryLock`: the operator outranks a
  channel message, a channel message outranks a scheduled job, and a scheduled
  job outranks the heartbeat. The heartbeat never waits (a missed beat costs
  nothing), a job waits 30 seconds and is then requeued as busy, a chat waits 3
  minutes and the operator 10, so no surface queues forever and none is refused
  while it could reasonably wait. `runMu` stays behind the queue as the
  exclusion that `Close` and `ForceCompactSession` observe for the whole turn.
  A waiter that is cancelled leaves the queue: the wakeup broadcast happens
  under the queue's own lock, which is what makes a context-aware condition
  variable safe here.
- The JSONL ledgers rotate. `internal/rotate` appends with a size cap (8 MB, 3
  archives, `file.1` newest) for the audit log, the per-session usage ledger and
  the cron history, because a daemon that never restarts would otherwise fill a
  small disk and take the assistant down with it. Readers stream the archives
  oldest first and then the live file, so a rotation never hides history from
  `/audit`, `/cost` or `cron runs`.
- The HTTP API is one authenticated surface, never an open door. Its token
  lives in the secret store under `api:token`, is compared in constant time, and
  the server refuses to start without one. The bind is loopback unless the
  operator chose otherwise, and a non-loopback address is named as a warning
  because the token then crosses the network over plain HTTP. Every request runs
  on a throwaway session through `RunIsolatedTurn`, enters the queue at channel
  priority, and is bounded by a ten-minute deadline; bodies are capped at 1 MB,
  prompts at 64 KB and turns at 60 per minute. `/healthz` is the only
  unauthenticated route and carries no detail.
- The sandbox is opt-in, narrow, and honest about its edge. `sandbox.enabled`
  routes `run_command`, `run_checks` and the hypothesis check through a
  container engine, and nothing else: file tools, git, MCP servers, desktop
  control, workers and the scheduler stay on the host, and `run_background` is
  refused because a detached process would outlive the container. The
  invocation drops every capability, sets `no-new-privileges`, limits pids,
  defaults the network to `none`, mounts only the workspace (rw by default,
  because a coding agent must edit the tree), uses the operator's uid and gid on
  POSIX, and passes no inherited environment, so `~/.termixgo/secrets.json` is
  not in the container. A missing engine or image refuses the command; it never
  falls back to the host, because a silent fallback is the sandbox theatre this
  project refuses to ship.
- A saved turn is durable at every step boundary, and a crash is closed off,
  never replayed. `Session.BeginTurn` sets a persisted `inFlight` marker; the
  runner flushes after the user message, after each assistant step and after
  each tool batch, and the app clears the marker when the turn ends. A load that
  finds the marker appends one synthetic tool result for every call the last
  assistant step left unanswered, saying the effect is unknown, because a
  provider rejects a history that ends with a dangling call and re-running the
  call could repeat an edit or a command that already happened. The recovery
  notice is shown once and the closure is saved, so a second load has nothing
  left to do.
- Health alerts are a watcher, not a tool. `serve` reads `health.Collect` on a
  timer, applies a cooldown per condition, and names a delivery failure in the
  status line instead of pretending the message went out. A host with no swap or
  no memory figure is skipped when its denominator is zero, never read as 0 or
  100 percent. Thresholds are clamped to 1..100 and fall back to 90; the first
  check runs 30 seconds after start so a disk already full at boot is named.
- Telegram update handlers run on their own goroutines. A blocking poll loop
  would stop `/stop` from arriving during a run, which is the one moment it is
  needed. The offset is "the first update Telegram should return", so an update
  at the offset is new and one below it has already been handled: skipping is
  what stops a replayed command running twice, and the skip has to cover the
  dispatch, not just the offset bookkeeping.
- Cost is estimated from a price table, never from a provider-reported figure,
  because no provider reports money. A budget stops the run before the step
  that would pass it and names the amount in the message. `Pricing.Known()`
  separates "free" (a local model) from "unpriced", and a budget of zero means
  unlimited rather than "stop at once".
- Usage is recorded per call, not per session. Every provider call (a run-loop
  step, a delegated run, a compaction or title task call) becomes one
  `agent.UsageRecord` in the session's `<id>.ledger.jsonl` (0600), carrying its
  provider, model and `provider.BillingMode`, and the session aggregate is the
  sum of its records, segmented per (provider, model, billing mode). A plan
  record's `cost_usd` is null, never an invented zero: dollars exist only for
  the api_key mode, a local model, or an operator price override. Internal
  task calls are recorded under the task model's own segment, and a subagent's
  usage is charged to the subagent's model in the session ledger and in
  `QuotaTracker` alike; the tracker persists its rolling 5-hour window to
  `~/.termixgo/quota-state.json`.
- Gauges keep their denominators separate and labelled. The context figure
  (`agent.ContextHint`) is estimated tokens over the model's real window,
  and its numerator includes the system prompt and tool schemas, not just
  stored messages; the `compact:` figure beside it is a percentage of the
  compaction budget and means only "how close compaction is", never window
  usage. The cumulative session total is labelled `billed:`, because every
  step re-bills the history it sends, so it can legitimately exceed the
  window. A bar and the percent printed beside it always mean the same
  thing: `/quota` and the rate-limit gauges mean **used**, and the usage
  strip above the composer means **left** and says so (`72% left`), so the
  two can never move in opposite directions. The strip
  (`App.QuotaRows`, `ui.renderQuotaStrip`) covers every provider with a
  stored login, from the official snapshots only: a provider with none yet
  reads `...`, one with no usage endpoint reads `n/a`, and a local count is
  never shown there. `App.RefreshAllQuota` keeps the snapshots current (at
  most one fetch per provider per three minutes, and a failed fetch keeps
  the last good figures), and the strip drops detail rather than wrap. A
  ledger record's `quota_ref` names the official
  quota window when one is known for its provider and model, and stays
  null when none is: it is never invented.
- Delegated spend is a count, not a boolean collapse. `SubagentSpend.Unpriced`
  and `Event.CostUnpriced` count the delegated runs whose model had no price,
  while the parent's own priced spend stays known: one unpriced subagent must
  never erase the dollars the parent already measured. The count is the
  authoritative ledger; `CostKnown` alone is not, because an AND over it loses
  the "how many unpriced" information and flips a whole session to unknown.
- `App.SetEphemeral(true)` is what stops a one-shot `termixgo run` writing
  session files. Persistence is the default for a conversation; a command is
  not a conversation. The exception is `run --title`, `-c` or `-s`, which ask
  for a session on purpose. `run -m`, `--agent` and `--effort` go through
  `UseModelByQuery`, `UseAgent` and `UseEffort`, which never write config: a
  flag of one run must not change the next terminal's defaults.
- `Session` is written by the goroutine running a turn while the terminal keeps
  reading it, so its fields are unexported and every access goes through a
  method that takes its mutex. That is deliberate: an unlocked read does not
  compile. The race detector found this the first time it was run, so keep it
  running. `Messages()` and `Todos()` copy the slice header; the elements are
  never mutated after being added, which is what makes sharing them safe.- A scheduled job and the heartbeat run through the same runner as an operator
  turn, but on a throwaway session that is never saved: a background turn must
  not appear in the operator's conversation or rewrite the live session file.
  Only a real answer is delivered; an empty reply, `[SILENT]` or `HEARTBEAT_OK`
  is dropped. The scheduler advances a job's `NextRun` before it runs, so a
  restart replays nothing, and the jobs file is re-read each tick so the CLI can
  edit it while `serve` runs.
- Generated skill content is staged, never written live. `propose_skill` records
  a proposal under `.termixgo/skill-proposals/`; only the operator applies it
  with `/skills apply`, and an update whose target hash moved since the proposal
  is refused as stale. A path that writes the live `SKILL.md` directly would
  defeat that, so the write stays behind the operator.
- A background coding worker is an external process owned by `ProcessManager`,
  never a second in-process turn: the run loop is single-turn by design, so a
  worker has to be detached to survive the turn. It runs in its own git worktree
  so it cannot edit the main tree; the worker argv is explicit, never a shell
  string, a missing binary is named before a worktree is created, and its
  completion is an `EventProcessEnd` the app forwards to chat. A native worker
  (`termixgo`) runs this same binary and needs no external account, and it sets
  `TERMIXGO_WORKER_DEPTH` in the child so a worker cannot start another worker.
- `parallel_batch` fans independent tasks over that same machinery, one worker per
  worktree, capped so a single call cannot flood the process table or the disk.
  Every task is resolved, its worker binary found and its name checked against the
  other tasks before any checkout exists, because a batch that fails halfway would
  leave half the checkouts behind and the operator guessing which half. Worktree
  creation is serialised, since the registry is one read-modify-write JSON file,
  while the workers themselves run in parallel. Approval is the operator's only
  brake on a fan-out, so the tool label names the worker kinds and not just the
  count. The detached process keeps its own context on purpose: the caller's
  context, and a slash command's timeout with it, must not end a worker.
- `/diff` is a rendering path, not a turn: it reads `git_diff` output and draws
  numbered rows side by side, falling back to the single column when the terminal
  is too narrow for two. It is not fed back to the model.
- Web search is keyless-first but key-aware: a configured Tavily or Brave key
  is tried before the keyless DuckDuckGo/Wikipedia/GitHub chain, because an ISP
  can block one hostname by DNS without blocking a paid API on another domain.
  A DNS failure is not retried, since the name will not resolve on a second
  attempt; only a transient connect failure is. An empty result from a source
  that answered is never reported as the machine being offline. `web_fetch`
  retries through r.jina.ai automatically when a direct fetch cannot resolve or
  is bot-blocked, and `reader: true` forces the reader for a JavaScript page, so
  a host a local DNS block hides still reads without the model knowing the flag.
  A question with a fixed source (weather, exchange rate, crypto price, a
  Wikipedia summary) goes through the `lookup` tool's keyless endpoints, not a
  search: routing those through a search returns a list where the source would
  return the answer. The web transport resolves a host over DNS-over-HTTPS when
  the system resolver fails, so an ISP DNS block does not take the keyless paths
  with it; the fallback runs only on a resolution failure, never on the happy
  path.
- The live browser is one shared Chromium, started lazily by the first browser
  tool and closed after five idle minutes or on a clean exit (`cmd/termixgo`
  defers `browser.Close`). One page connection is attached at a time and
  `actionMu` serialises each high-level action: a click is three protocol
  commands, and interleaving two callers would land the events in a state
  neither expected. A navigation is awaited by polling `document.readyState`
  rather than by trusting an event stream that the next navigation interrupts.
  Every string the model supplies is a JSON literal inside the injected script,
  never script text, and typing goes through `Input.insertText` so a framework's
  own input handlers run. Navigation refuses link-local and cloud metadata
  addresses. A guest never receives any of these tools, and the browser is not
  a sandbox: it is a real browser with the operator's network.
- A turn's attachments belong to that turn and to no other. The composer holds
  one pending set; `submit` consumes it (documents as prompt text, image bytes
  on the first user message through `RunTurnWithImages`) and clears it, and a
  message queued mid-turn carries its own set beside it so a file attached
  while a turn runs reaches the turn it was queued for. An attachment can never
  steer a running turn, because that turn's first user message is already
  built. A paste above `pasteSpoolThreshold` is written under
  `.termixgo/pastes/` (0700/0600) and replaced by its head plus the path, so a
  huge log becomes a readable file instead of an oversized prompt.
- Document text is extracted locally and the failure names the next action. The
  Office containers are read with the standard library, PDF through
  `pdftotext`, and a container with no text layer (a scan) returns an error
  pointing at vision or OCR rather than an empty success that reads as "this
  document says nothing".
- Desktop control is opt-in at the registry, not at the prompt. `desktopControl`
  is off by default, `buildDefaultTools` removes `agent.DesktopToolNames` from
  the registry the model is offered, the guest deny-list names them again, and
  each tool re-checks `Env.Config` because a registry mistake must not become a
  machine controller. `internal/desktop` shells out with explicit argv and
  numbers or text passed through argv or the environment, never through a shell
  string, and each host says which driver it lacks instead of pretending the
  action worked.
- Cancellation flows through a context: `signal.NotifyContext` in the command,
  through `App.RunTurn`, into `Runner.Run`, and out to the HTTP request. The
  run loop checks the context between steps, so a stop is prompt and saves
  state instead of abandoning it. Nothing may block on a context the caller
  can cancel.
- A background process must survive the turn that started it, so the manager
  lives on the app and its emitter is installed once, not per run. Killing a
  handle must kill the tree: a job object with kill-on-close on Windows, a
  process group elsewhere. `cmd.WaitDelay` bounds the wait for the output pipe,
  which a surviving grandchild would otherwise hold open forever. Shutdown
  waits for the processes to go, because the caller exits immediately after.
- A provider's live model list outranks this build's catalogue. Meta answers the
  same `404 model_not_found` for a stale key, for its own overload and for a
  model it refuses to serve, and Muse Code availability moves with the source
  address of the request, not only with the account: one login lists the
  `muse-spark` family from a residential IP and lists only `muse-image-1.0` from
  a datacenter one. So a persistent 404 is explained by reading `GET /v1/models`
  before naming a cause, and the registry states what the wire accepts, never
  what a given account or address is entitled to.
- A provider's policy refusal is reported as policy, not as a bad key. Meta
  gates native tools on the official Muse Code client's identity: a request
  carrying the old `muse-code/1.0.2` identity answers plain chat but returns
  403 `client_attestation_denied` (or silence on tools) for a native tools
  field. The Muse client therefore sends the installed CLI's identity
  (verified against CLI 1.5.1 by capturing its request to a local endpoint):
  the `muse-build/1.5.1 (non-interactive; <os>-<arch>; build <id>)` user agent, the
  `x-client-id: tbh:exec` and `x-tbh-*` session headers, and its tools as one
  `muse` namespace tool with no `tool_choice`. With that identity a
  subscription login executes native tool calls. If a refusal still arrives,
  the Muse client answers it by switching the client
  (once, sticky) to a text tool protocol: the tools are listed in the
  instructions, the model replies with `tool_call` blocks, the parsed calls
  are emitted as ordinary tool calls so Termixgo executes them locally under
  the same approval gates, and stored calls and results are rendered back as
  `tool_call` and `tool_result` blocks. A pay-as-you-go Model API key never
  switches, because Meta does not refuse its native tool calls. Only a
  refusal of the tool-less request itself is terminal, and
  `providerStatusError` keeps the provider's `code` so `museAttestationError`
  can name the pay-as-you-go key as the next step instead of telling the
  operator to re-check a key that is valid, and the generic 403 hint is
  suppressed for that code for the same reason.
- A vendor client presents the vendor's own CLI, field for field, and the source of
  truth is a capture of the installed CLI's request to a local endpoint, not memory.
  Antigravity sends what agy 1.6.1 sends: the
  `antigravity/cli/<v> (aidev_client; os_type=; arch=; cl=; auth_method=consumer)`
  User-Agent, an account call of only `{"metadata":{"ideType":"ANTIGRAVITY"}}`,
  `requestType: agent`, the `labels` block, upper-case function schema types and
  thinking levels, and no session header, no `toolConfig` and no client-name pair.
  The version and its changelist are one pair: overriding the version drops the
  changelist. Both are read from the installed agy (`agy --version`, and the build
  path `google_src/files/<changelist>/depot` inside the binary, cached by the
  binary's size and mtime), so the identity follows the CLI when it updates itself;
  the pair built into the code is only the fallback when no agy is installed. Codex sends `Session-Id`, `Thread-Id`, `Version`,
  `X-Client-Request-Id`, `X-Codex-Window-Id` and `X-Codex-Turn-Metadata` under a
  `codex_cli_rs/<v> (<os> <ver>; <arch>) <terminal> (codex-tui; <v>)` User-Agent;
  the body is not zstd-compressed, which the backend accepts. Claude Code sends the
  `x-anthropic-billing-header` system block, whose `cc_version` carries a three-hex
  fingerprint (SHA-256 of a fixed salt, three characters of the first user message
  and the version), checked against the client's own value. Copilot reports the
  installed VS Code and Copilot Chat versions. When a vendor ships a new CLI, update
  the version constants and capture again before trusting the old shapes.
  The OAuth client is the exception to "match the CLI": Antigravity signs in with the
  IDE's client, because a token from the CLI's client reads as an account with no tier
  (verified: the same account answers 403 with it and works with the IDE's).
- Meta Muse reports subscription usage inside the stream: the last event of every
  response is `response.subscription_usage` with the 5-hour window and the weekly
  one (`used_percent`, `resets_at`). `decodeResponsesStream` records it
  (`recordMuseSubscription`) and the gauge reads it, so a turn moves the meter with
  no request of its own. There is no usage endpoint: a session with no reading newer
  than fifteen minutes probes once with a sixteen-token request.
- The agent-event observer is one slot with one owner. `App.SetObserver` returns a
  claim and refuses to install over a live one, so a second surface cannot detach
  the sink of the turn that is streaming; the holder releases it with
  `App.ClearObserver(claim)`, and a claim of 0 releases nothing. That is what stops
  a caller which lost the run race from clearing the slot on its way out. A refused
  install is not an error: the caller runs and streams nothing, which is acceptable
  because that turn is refused as busy by `runMu` anyway, the slot guarding the same
  single run that lock guards. Passing nil force-clears and exists so a test can
  switch the slot off without holding one, never as a run path. Every install site
  defers its release, since a claim that is never released leaves the slot occupied
  for the life of the app.
- Git runs through `exec.Command` with explicit argv, never a shell: arguments
  come from the model, and a file name or commit message must stay literal
  text. `git_restore` without paths is refused, since it would discard a whole
  repository's work.
- Cost has three states, not two: a known price, a known zero for a local
  model, and unknown. `Model.CostModel` returns both the price and whether it
  is known, so a zero next to a local model is never confused with "unpriced
  and therefore unbudgetable".
- An MCP server is a process this program did not write, so it is trusted no
  further than its protocol. Its tools are always prefixed `mcp_`, which is what
  makes a hijack of a built-in name impossible: the registry indexes by name, so
  an unprefixed contribution could take over a `write_file` call. Its read-only
  hint may lower the gate and never raise it, so a tool that claims nothing is
  treated as one that can change things. Connecting is best effort and the
  handshake is bounded: one broken server must not cost the operator the session
  or the other servers. A remote server is reached over the streamable HTTP
  transport instead of a process: the URL must be http or https, the session id
  the server issues rides on every request, a 404 is recovered with one new
  handshake and one retry, and an answer is taken only from the SSE event whose
  request id matches, because the transport lets progress notifications
  interleave with it. A server's `env` and HTTP `headers` are moved into the
  secret store on load, so a bearer token never sits in `config.json`.
- A turn sends at most 128 tool schemas inline. Past that the runner switches to
  tool search even when the operator did not enable it: the core set plus
  find_tools is sent and the rest is loaded on demand. The cap is OpenAI's
  documented function-calling limit, and it is also what keeps a large MCP
  installation from producing a request a model answers with nothing at all:
  408 schemas made a reserve-capacity model return an empty response while 150
  still worked, and with tool search the same model replies and calls tools.
- Hooks are operator code, not model code. They are read from
  `~/.termixgo/config.json` only, never from a workspace file, because a cloned
  repository must not be able to plant a command that runs on the operator's
  machine. The tool call reaches a hook as JSON on stdin and never in the command
  line. A `pre_tool` hook runs before the approval prompt, so a policy refusal
  does not first ask the operator to approve a call that will be refused. Exit
  status 2 is the only decision a hook can make; any other failure or a timeout
  fails open with a notice, so a broken hook cannot cost the session. Subagents
  inherit `Config`, so delegation cannot step around a hook.
- Benchmark evaluations run in isolated temporary git worktrees. Each task executes
  under an ephemeral session so it leaves no trace in operator history, and validation
  commands run directly in the task workspace with turn, step, token and cost accounting.
- File mutation tools run immediate in-memory syntax diagnostics (Go, JSON, YAML, Python, JavaScript)
  after writing to disk. Any detected syntax errors are appended directly to the tool result output
  so the agent receives immediate feedback and can self-correct within the same iteration.
- Cross-file symbol refactoring (refactor_rename) executes atomically across all references with
  word-boundary matching, per-file undo backups, and immediate post-rename syntax diagnostics.
- Autonomous test generation (generate_tests, /testgen, termixgo test-gen) analyzes AST function
  signatures, parameter types and returns to synthesize table-driven unit tests, avoids duplicate test
  creation against existing test suites, and executes automated verification runs.
- Pre-commit diff inspection and code review (review_changes, ReviewDiff, /diff-review, termixgo review)
  parses unified diff additions for merge conflict markers, hardcoded secrets, leftover debug statements
  and syntax errors, and combines static findings with read-only LLM subagent review.

- An agent owns its world. `agents.<name>` is a persona home with `SOUL.md`,
  `USER.md`, its own workspace, sessions, memory, search index and skills. The
  `default` agent works in the directory Termixgo was launched in unless the
  operator configured a workspace; every other agent works inside its home.
  Switching with `/agent` swaps workspace, persona and the live session
  together, and a channel chat never touches the operator's session.
- The access gate is one function for every transport. `channel.Decide` reads
  the account policy: `admins` always pass, a group needs its policy and a
  mention, a DM follows `dmPolicy`, and an unknown sender under `pairing` gets
  a code the operator approves from a terminal. A refused message is ignored,
  not answered, except the pairing code and the guest refusals, which are
  written like a person speaking.
- The guest class is enforced by the registry, not the prompt. A non-operator
  run is offered the read and approval-gated write tools only: shell, process,
  monitor, SSH, worker, subagent, scheduling, git mutation, checkpoint,
  outbound request, browser, GitHub, `env_get`/`env_list` and every `mcp_`
  tool are removed before the request is built (`guestDeniedTools` names real
  tools only, and a test fails when a name stops matching), a guest steer is
  wrapped as untrusted data like the guest's prompt, `Secrets` is nil, the operator's "always allow" answers do not apply,
  the approval mode is `ask`, and the rate/step/cost limits are the account's.
- A guest also never sees what is the operator's. Its session id carries a
  `-guest` suffix (`channelSessionIDFor`), so the operator's turns and a
  guest's never share a history in one chat. A group guest's session also
  includes a digest of the sender ID. The legacy shared group guest history
  is never imported. The guest prompt omits the operator
  profile, the learned memory and the project notes; and `checkWorkspacePath`
  refuses credential files and runtime state (`guestSensitive`) for a guest.
  Every file tool goes through that one function, so a new tool inherits the
  rule by using it. An account may opt into one shared operator conversation
  across channels with `sharedSession`: accounts naming the same value join
  their operator's 1:1 chats into that one history (`channelSessionKey`),
  still filed under the serving agent, so two agents never share. Guests and
  group chats never join even when the option is set, the terminal session is
  never touched, and the previous per-chat files stay on disk while the
  shared conversation starts fresh. A live browser target is checked by `checkBrowserTarget`
  before a session is started.
- A tool approval card in a group is answerable only by the operator, an admin
  or the owner; a private chat may answer its own card. `/pair` locks after
  five wrong codes (`pairFailLimit`). A secret never goes in a URL: the bot
  token is scrubbed from transport errors and the Gemini key is a header.
- Channel voice fallback uses the channel runner with the configured voice
  model, preserving the caller's tools, limits, approvals and session. A
  busy or cancelled turn, or one that already called a tool, is not replayed.
  Guest deliveries are bound to the inbound transport, account and chat.
- WhatsApp reads the account's current admin list for each message. Phone
  numbers and private IDs (`@lid`) are separate identities. If an inbound
  LID has no alternate number or stored mapping, the bot asks WhatsApp for
  the LIDs of configured admin numbers and compares the verified result.
- Chat answers are final text only. A WhatsApp operator chat sees a typing
  presence, one progress message edited in place with the turn's tool lines
  (the same lines the terminal and Telegram show), and then one answer with
  no raw error; a guest chat sees typing and the answer only, never a tool
  line. Every answer is redacted for token shapes and stored secret values
  before it is sent. No provider or channel request ever carries a Termixgo
  User-Agent: LLM providers receive their own client's identity
  (`providerUserAgent`, or a captured CLI identity where one exists), and
  Telegram receives a generic Telegram bot client identity.
  In-chat approvals let an operator answer mutating tool gates directly in the
  conversation (replying y/s/a/n over WhatsApp, or inline buttons over
  Telegram), and an "always" answer persists the tool grant across turns.
- Native Channel Hook and REST interceptor. Inbound messages on WhatsApp and
  Telegram pass through an interceptor before reaching the LLM. An external
  HTTP REST endpoint (configured via `hookUrl` or `TERMIXGO_CHANNEL_HOOK_URL`)
  or an in-process Go `MessageInterceptor` receives a structured JSON payload
  (`inbound_message`). The hook can return a direct reply (`action: reply`) to
  bypass the LLM, modify the prompt (`action: modify`), drop the message
  (`action: drop`), or continue (`action: continue`). On turn completion, a
  `turn_completed` event is posted for logging and audit sync.
- Evidence or silence. The prompt's `## EVIDENCE` block requires a `path:line`
  for a workspace claim and a URL for a web claim, and `grounding: strict`
  (always on for guests) challenges an answer that used no tool, retries once
  with an evidence reminder, then marks the answer as unverified.
- Delegation is bounded and inherited. A subagent inherits the run's agent
  home, workspace, persona, guest state, deny-list and delegation limits; the
  per-turn fan-out cap and depth cap are enforced before the model call, and a
  guest or an `autoApprove: false` agent asks the operator first.
- Background work wakes the model through one event. A background subagent's
  completion, a `run_monitor` match and a `schedule_task` prompt each emit
  `EventWake`; an idle TUI starts a turn with `agent.WakePrompt`, a running
  turn takes it as a steer, and at most `maxAutoWakes` turns start without the
  operator typing. The subagent pool, process manager and session scheduler
  live on the app and outlive turns; a channel turn gets none of the pool or
  the scheduler. A pooled subagent's session reaches `RunSubagent` through a
  context slot that is cleared for nested runs, and a background run's spend
  is folded into the turn that reads its report, once.
- The plan is addressed by id. `PromptBlock` lists `[ ] t1: title`,
  `todo_update` resolves an id, a number or a title, and `WriteNoting` settles
  two in_progress items by completing the earlier one rather than refusing the
  write. A channel run's throwaway store is seeded from the chat session's
  plan and saved back to it.
- A scheduled job names its agent and its target. `cron` jobs run in an
  isolated session of that agent's workspace and deliver to
  `channel:account:chat` or `local`; every run and delivery is recorded in
  `~/.termixgo/cron-history.jsonl`. A job runs at most once per occurrence
  (`NextRun` advances first) and a busy slot requeues rather than skips.

## Production Hardening and VPS Telemetry Roadmap

Findings from running Termixgo autonomously on production Linux VPS environments
(evidence from Contabo VPS runs documented in Desktop telemetry):

1. Built-in Observability (`termixgo health`):
   Map disk usage, system memory, swap utilization, load averages, open file
   descriptors, systemd failed units, kernel OOM kills, and uptime in one CLI
   command. Rapid single-command health triage replaces multiple manual shell
   invocations and highlights resource bottlenecks early.
2. Snapshot Retention and Pruning (`termixgo clean-snapshots`):
   Workspace snapshot accumulation (`.termixgo/snapshots/`) can grow unchecked on
   small storage volumes. Automated snapshot pruning (keeping the newest N
   snapshots, defaulting to 20 on creation) plus manual dry-run and purge CLI
   tooling prevents disk exhaustion.
3. Configuration and Secrets Hygiene:
   `~/.termixgo/config.json` and channel credentials must strictly adhere to mode
   0600 (owner-only). Load and save routines enforce this automatically, and
   `termixgo doctor --fix` repairs loose permissions on existing installations.
4. Intent-aware Natural Query Fallback:
   When structured API tool calls fail due to missing required arguments in
   conversational phrasing (such as location parameters), lightweight query intent
   heuristics extract entities and route queries before falling back to manual
   fetch.
5. Automated System Doctor and Remediation:
   Extend `termixgo doctor --fix` to automate remediation for common system
   failures: repairing file ACLs and permission bits, rotating exhausted logs, and
   restarting stopped dependent system units.
6. Proactive Disk and Swap Pressure Alerts:
   Emit alerts in status output when root disk usage exceeds 90% or swap
   utilization crosses thresholds, warning operators before an out-of-memory kill
   occurs.
7. Multi-step Sequential Reasoning Integration:
   Auto-activate structured sequential step planning for complex multi-step tasks
   exceeding three execution turns, avoiding reliance on manual tool invocations.
8. Dial-time Network and Metadata Security:
   SSRF protection applies at socket dial time (`blockMetadataAddress`) on all web
   fetch and search tools, ensuring resolved addresses cannot reach cloud metadata
   endpoints (`169.254.169.254`, `fd00:ec2::254`) or link-local targets through
   DNS rebinding.
9. Gemini Turn Alternation and Function Calling Contract:
   Google Antigravity and Gemini Cloud Code APIs enforce strict alternating turn
   order (`user` -> `model` -> `user` -> `model`) and require that every
   `functionCall` turn is immediately answered by a pure `functionResponse` turn
   and every `functionResponse` turn is followed by a `model` turn before another
   `user` turn. Encoder synthesizes acknowledging model turns and strictly alternates
   turns to prevent HTTP 400 `INVALID_ARGUMENT`. Tool argument decoding tolerates
   markdown code blocks, stringified JSON, and embedded JSON objects in surrounding
   text. Tool lookup resolves namespaced prefixes (`default_api:`, `functions.`).
10. Per-Run Channel Observer Isolation:
   Channel runs (WhatsApp, Telegram, cron, webhooks) register per-run observers in
   `runOptions` rather than competing for a single global observer slot, ensuring
   function progress is streamed in real time during concurrent channel executions.
11. Guest Office Document Creation:
   Guest environments pre-allow safe office document creation and delivery tools
   (`create_office_document`, `convert_pdf_to_excel`, `send_channel`, `send_file`)
   in `SessionAllowed`, permitting guest chats to generate and receive documents
   without tripping untrusted folder confirmation gates.

## Checks

Run these before claiming a change is done:

```
gofmt -s -l .
go vet ./...
go build ./...
go test ./...
go test -race ./...   # needs cgo; skipped with a notice where absent
```

`make check` (or `scripts/check.ps1` on Windows, `scripts/check.sh` elsewhere)
runs the same set. `staticcheck ./...` is welcomed when installed.

The agent can also run the host project's own checks against whatever is being
worked on: `biome`, `vitest`, `cargo`, `pytest` and so on are ordinary shell
commands, executed through the `run_command` tool and reported in the
transcript.
