# AGENTS.md

Compact guidance for agents working in the Akama repository.

## Codebase Exploration with graphify

**Always use graphify when there is even a 1% chance it could help.** This includes:

- Understanding how components connect or data flows through the system
- Finding which files/packages depend on each other
- Tracing a feature across multiple packages
- Onboarding to unfamiliar parts of the codebase
- Asking "how does X work?" or "what calls Y?"
- Any question about architecture, relationships, or cross-cutting concerns

**Usage:**
```bash
/graphify                    # build knowledge graph of current directory
/graphify query "<question>" # query existing graph
/graphify path "A" "B"       # find shortest path between two concepts
/graphify explain "NodeName" # plain-language explanation
```

**When to use graphify vs. grep/ripgrep:**
- Use **graphify** for understanding *relationships*, *architecture*, *data flow*, and *cross-package connections*
- Use **grep/ripgrep** for finding *specific strings*, *function definitions*, or *exact code patterns*

**Do not skip graphify** because "it's overkill" or "I can search manually." The graph catches connections you wouldn't think to search for.

## Build & Verify

- **Toolchain**: After clone, run `make setup` or `curl https://mise.run/ | sh && mise install` to install Go and Node via [mise](https://mise.run/) (defined in `.mise.toml`).
- **Single binary**: `make build` — builds the host CLI (`./akama`) from root `main.go`. OAuth credentials injected via `-ldflags` from `.env` at compile time.
- `make build-daemon` — builds the daemon entry point (`./akama-daemon`) from `cmd/akama-daemon/main.go` (same code path as `akama start --daemon`).
- `.env` must contain: `GITHUB_CLIENT_ID`, `GITHUB_CLIENT_SECRET`, `GITLAB_CLIENT_ID`, `GITLAB_CLIENT_SECRET` (case-sensitive).
- Quick compile check without OAuth: `go build ./...` (sets `Version = "dev"`; `akama update` refuses dev builds).
- Cross-compile: `make dist` builds 5 platforms (linux/amd64, linux/arm64, darwin/amd64, darwin/arm64, windows/amd64) with `CGO_ENABLED=0`.
- **No test suite exists.** Build verification is `go build ./...` only.
- Agent installers are in `internal/agent/runner.go` (`InstallClaudeCmd`, `InstallOpencodeCmd`). Called during `akama init` or via `akama update_agents` (Telegram command). No `install` CLI subcommand exists.

## Commit Convention

Commits follow [Conventional Commits](https://www.conventionalcommits.org/):

```
<type>[optional scope]: <description>
```

Types:
- `feat`: new feature
- `fix`: bug fix
- `docs`: documentation only changes
- `style`: formatting, white-space, missing semi-colons, etc (no meaning change)
- `refactor`: code change that neither fixes a bug nor adds a feature
- `perf`: code change that improves performance
- `test`: adding missing tests or correcting existing tests
- `build`: changes that affect the build system or external dependencies
- `ci`: changes to CI configuration files and scripts
- `chore`: other changes that don't modify src or test files

Scopes examples: `config`, `bot`, `job`, `agent`, `storage`, `daemon`, `git`, `provider`, `ci`.

Examples:
- `feat(job): add auto-confirm plan option`
- `fix(bot): handle callback query acknowledgement`
- `docs: update AGENTS.md commit convention`

## Architecture

- **Single binary, host-native**: `akama` (root `main.go` → `cmd.Execute()`). Runs entirely on the host — no Docker, no PostgreSQL, no containers.
    - Commands: `init`, `start`, `stop`, `status`, `logs`, `restart`, `update`
    - Built from: `.` (root `main.go`)
- **Daemon**: `akama start` forks a background process via `daemon.ForkDaemon()` which runs `akama start --daemon` in the same binary, executing `daemon.Run()` (Telegram bot, agent execution, job scheduling).
    - Built from: `cmd/akama-daemon/main.go` (entry point) / `internal/daemon/run.go` (shared logic)

- **Daemon lifecycle**: `akama start` forks via `daemon.ForkDaemon()`. The child writes its own PID to `cfg.PIDPath`; the parent polls `daemon.IsRunning(cfg.PIDPath)`. `akama stop` sends SIGTERM via `daemon.StopDaemon(cfg.PIDPath)` and polls `IsProcessAlive(pid)` every 300ms with 35s timeout. This prevents a new daemon from starting while the old one's Telegram goroutines are still draining.

- **Package boundaries** (`internal/` prefix = private):
  - `cmd/` — Cobra CLI commands
  - `bot/` — Telegram bot, router, message handling
  - `agent/` — Agent runner registry (claude, opencode), prompt building, output parsing
  - `storage/` — SQLite access, schema migrations, job/conversation/connection CRUD
  - `job/` — Job execution logic, retry wrapper, follow-up handling
  - `config/` — Config loading from `~/.akama/config.yaml`, OAuth variable exports
  - `daemon/` — PID file management, fork logic, shared daemon run
  - `git/` — Clone, commit, push, askpass helpers
  - `provider/` — GitHub/GitLab API clients (OAuth device flow, issue/PR CRUD, CI polling)
  - `logger/` — Rotating log writer (daily or 10 MB trigger, keeps 7 gzip archives)

## Key Gotchas

- **The canonical schema is inline in `internal/storage/db.go` (`migrate()` function), auto-applied on `storage.Open()`.** The database is SQLite (`modernc.org/sqlite`) at `cfg.DBPath` (default `~/.akama/akama.db`). No PostgreSQL, no Docker.
- **OAuth credentials are NOT in `config.yaml`** — they are baked in at build time via `make build` ldflags. CI uses `OAUTH_GITHUB_*` / `OAUTH_GITLAB_*` secrets (GitHub reserves `GITHUB_` prefix).
- **Config paths with `~/` are expanded at runtime** in `internal/config/config.go` (`expandHome()`). On `Save()`, expanded absolute paths are written back, so the file may store `/Users/foo/.akama/...` not `~/...`.
- **Agent output formats differ**: claude outputs single JSON `{"result":"..."}`; opencode (OpenCode 2) outputs NDJSON event stream and exits 0 on API errors (scan for `{"type":"api_error"}` events via `extractOpencodeError()`). Uses `--auto` (not `--dangerously-skip-permissions`) and stdin prompt.
- **Branch names and commit messages are generated by a second agent call** (`agent.GenerateSummary()`) after the main fix, not hardcoded. Falls back to `fix/issue-X` if unparseable.
- **Question detection**: `agent.IsQuestion()` checks if the last non-empty line of agent output ends with `?` — this is the only signal to enter `awaiting_input` state.
- **Agent profile pipeline**: Every job (single and grouped) runs seven phases in order: spec → plan → task → analyze → implement → converge → reviewer. Each phase's output is accumulated into `priorOutputs` and persisted in `jobs.profile_outputs` (JSON) after each phase (checkpointed → interrupted jobs resume from the last completed phase). The reviewer output is posted as a comment. Grouped jobs store the shared profile outputs on the first job. Phase prompts mirror SpecKit methodology (specify/clarify, plan, tasks, analyze, implement). Profiles are referred to by display names in user-facing messages (e.g. "Spec (Architect)"), never "profile".
- **Spec clarification**: The spec phase scans for ambiguities and may ask up to 5 targeted questions, ending its output with `?` (detected by `agent.IsQuestion()`). The job pauses (`awaiting_input`); the user's answer is folded into the issue body as a `## Clarification` section, `profile_outputs` is reset, and the pipeline re-runs from spec. Capped at 3 questions per job (`storage.GetQuestionCount`).
- **Plan review gate**: After the plan phase, the plan is posted as an issue comment and the job enters `awaiting_plan_approval` with Confirm/Request-changes inline buttons. Auto-continues after 5 minutes (timer goroutine uses `context.Background()`). "Request changes" stores feedback in the issue body, resets `profile_outputs`, and re-runs from spec. No internal polling; continuation is triggered by the user or the timer.
- **Plan validation**: Plan output must pass `agent.IsValidPlan()` (≥200 chars + a common marker like `##`, `Phase`, `Technical Context`, `Implementation`, `Files to change`, `Approach`); otherwise the plan phase is retried up to 2 times, then the job fails. Tasks/analyze never run without a valid plan.
- **No plan mode**: Posting an issue URL now creates a job and runs the profile pipeline directly (no interactive clarifying-questions/plan-review/confirm flow). Clarification lives in the spec phase.
- **Workspace reuse**: If the workspace already exists (`.git` present), `git.Pull` (fetch + checkout -B + reset --hard + clean -fdx) updates it instead of skipping; falls back to re-clone on failure. Prevents stale local copies.
- **Heartbeat cadence**: implement phase notifies every 5 min (process-aware); all other phases every 2 min via `runProfileWithHeartbeat`. CI polling every 2 min (20-min deadline). No notification in the first interval.
- **Knowledge flow timing**: Fetch (`FindSimilarForRepo`) runs at the start of the job before profiles; embed/push (`EmbedJob`) runs in a background goroutine after PR creation (one per repo in grouped flows). Disabled when `OLLAMA_URL` is unset. **Note**: vector similarity search requires pgvector (PostgreSQL); without it, `FindSimilarForRepo`/`EmbedJob` are no-ops.
- **Output parsing**: opencode's `parseOpencodeOutput` skips `tool_use` events entirely, so file-read/grep transcripts never leak into profile output or issue comments. claude uses `--output-format json` envelope.
- **`Version = "dev"`** (default when building without ldflags): `akama update` and Telegram `/update` refuse to run.
- **Message chunking**: Telegram has a 4096-character limit. `notifyChunked()` splits at 4000 chars, breaking at newlines.
- **Heartbeat**: implement phase notifies every 5 min (process-aware); other phases every 2 min; CI polling every 2 min (20-min deadline). No notification in the first interval.
- **SQLite time format**: `jobs` table uses `DATETIME DEFAULT CURRENT_TIMESTAMP` (text `"2006-01-02 15:04:05"`). Go code parses with `time.Parse("2006-01-02 15:04:05", ...)`.
- **`GIT_ASKPASS` temp file** lands in OS temp dir (`os.CreateTemp("", "git-askpass-*")`), never inside the repo. `GIT_TERMINAL_PROMPT=0` is set.
- **Prompt file** written to `<workspacePath>/.akama-prompt.txt` (inside cloned workspace), passed via `-p`, cleaned up after run. Appended to workspace `.gitignore`.
- **Follow-up workspace recovery**: `ensureWorkspace()` in `internal/job/followup.go` checks for `.git` before writing the prompt. If the workspace was deleted (by `/done`, `failJob`, or `CleanOldWorkspaces`), it re-clones the repo and checks out `j.BranchName` (not default branch) so the follow-up agent continues on top of prior changes. Grouped follow-ups handle re-clone inline per repo subdirectory.

## Bot Polling

- **Manual `GetUpdates` loop** (not `GetUpdatesChan`). The loop checks `ctx.Done()` at the top AND after errors — clean shutdown on SIGTERM.
- **Startup sequence**: delete webhook with `DropPendingUpdates: true` → short-poll flush (up to 5 retries, 2s delay) → 3s grace delay → register commands → start long-poll.
- **Consecutive error recovery**: After 3 consecutive `GetUpdates` errors, sends a re-flush (short-poll with `timeout=0`) to reclaim the polling slot from a competing session.
- **Custom HTTP client**: `Timeout: 90s` — Telegram's long-poll is 60s, 30s headroom for dropped connections.
- **`AllowedUpdates` must include `"callback_query"`** or inline button taps are silently dropped (`internal/bot/bot.go`).
- **Callback acknowledgement**: `api.Request(tgbotapi.NewCallback(query.ID, ""))`.

## Concurrency Model

- Each job goroutine registered in both `sync.WaitGroup` (graceful shutdown) and `cancels` map keyed by jobID (per-job cancellation, `internal/job/runner.go`).
- On SIGTERM: daemon context cancelled → `RunCtx` returns → `wg.Wait()` drains with 30s hard timeout → PID file removed → process exits.
- `job.CancelJob(id)` looks up and calls the `CancelFunc` from the `cancels` map.
- Per-job context derived from daemon context via `context.WithCancel(ctx)`.

## Update Flow

- **CLI `akama update`**: Downloads the latest release binary, replaces the running binary on disk, stops the daemon (SIGTERM), then forks a new daemon via `daemon.ForkDaemon()`.
- **Telegram `/update`**: Same download-before-stop order. After download, sends SIGTERM to self; the forked daemon restarts.
- **Agent updates** (`/update_agents`): Updates `claude` and `opencode` via their package managers (brew, npm, curl fallback). Runs in a goroutine.

## Config File

- Location: `~/.akama/config.yaml` (created by `akama init`).
- Auto-migration from old flat `anthropic_api_key`/`openai_api_key` fields to `api_keys` map on first load.
- `expandHome()` runs on both `Load()` and `Save()` — paths become absolute after first save.
- Written with `chmod 600`.
- Keys: `telegram_token`, `api_keys`, `default_agent`, `default_model`, `agent_timeout_mins`, `workspace_dir`, `db_path`, `log_path`, `pid_path`, `admin_user_id`, `max_workspace_age_days`, `max_concurrent_jobs`, `quiet_hours_start`, `quiet_hours_end`, `poll_interval_mins`, `trigger_label`.

## Provider OAuth

- Both GitHub and GitLab use device flow: `Start*DeviceFlow(clientID)` → user visits URL and enters code → `Poll*Token(clientID, clientSecret, deviceCode)` loops until token or expiry.
- Poll intervals: GitHub sends `interval` in response; GitLab uses `PollInterval = 5`.
- Error handling: `ErrAuthPending` (keep polling), `ErrAuthExpired` (code expired, restart), `slow_down` (GitHub sent longer interval).
- Each connection stores `git_token` per `(chat_id, provider, repo_url)` in the `connections` table.

## graphify

This project has a knowledge graph at graphify-out/ with god nodes, community structure, and cross-file relationships.

When the user types `/graphify`, use the installed graphify skill or instructions before doing anything else.

Rules:
- For codebase questions, first run `graphify query "<question>"` when graphify-out/graph.json exists. Use `graphify path "<A>" "<B>"` for relationships and `graphify explain "<concept>"` for focused concepts. These return a scoped subgraph, usually much smaller than GRAPH_REPORT.md or raw grep output.
- Dirty graphify-out/ files are expected after hooks or incremental updates; dirty graph files are not a reason to skip graphify. Only skip graphify if the task is about stale or incorrect graph output, or the user explicitly says not to use it.
- If graphify-out/wiki/index.md exists, use it for broad navigation instead of raw source browsing.
- Read graphify-out/GRAPH_REPORT.md only for broad architecture review or when query/path/explain do not surface enough context.
- After modifying code, run `graphify update .` to keep the graph current (AST-only, no API cost).
