# git-assist — GitHub Daily Update Assistant

A local **git copilot** that lives in one Go binary and works in two modes:

| Mode | You get | How it runs |
|---|---|---|
| **Manual** (human-in-the-loop) | Diff collected → secrets redacted → checks run → commit message + PR summary drafted by a **small local model on CPU** → stops at `PENDING_APPROVAL`. You edit/approve/reject; only then is a branch committed and optionally pushed / opened as a draft PR. | `prepare` → `serve`/CLI → `approve` |
| **Autopilot** (you code, it commits) | A watcher inside your repo checks for changes **every 5 minutes**, waits for the work to settle, runs the same secret/check gates, asks the local model whether the changes are one finished change (`COMMIT`), two finished changes (`SPLIT`), or unfinished (`WAIT`) — then stages the exact files, commits (possibly as several atomic commits) and **pushes automatically**. Anything unsafe or unfinished is escalated to the human approval queue instead. | `serve --watch-repo <path>` or `autopilot run` / `autopilot tick` |

No cloud API keys, no Docker, no daemon, no Node toolchain: one static binary + SQLite + a pinned llama.cpp CPU build and a 1.1 GB GGUF model (optional — a deterministic offline heuristic works without any model).

**Contents**

1. [How it works](#how-it-works)
2. [Requirements & installation](#requirements--installation)
3. [Manual mode — quickstart walkthrough](#manual-mode--quickstart-walkthrough)
4. [Autopilot mode — quickstart walkthrough](#autopilot-mode--quickstart-walkthrough)
5. [Branch & push policy](#branch--push-policy)
6. [CLI command reference](#cli-command-reference)
7. [Server: dashboard & HTTP routes](#server-dashboard--http-routes)
8. [Configuration reference](#configuration-reference)
9. [Safety model](#safety-model)
10. [State machine & data contracts](#state-machine--data-contracts)
11. [Local LLM](#local-llm)
12. [Project structure](#project-structure)
13. [Development & testing](#development--testing)
14. [Troubleshooting & FAQ](#troubleshooting--faq)
15. [Limits & design notes](#limits--design-notes)

---

## How it works

```text
MANUAL MODE
 local repo ─► diff collector ─► secret scanner ─► check runner ─► local summarizer ─► PENDING_APPROVAL
 (worktree /    noise filter     redact + protected  timeout + log   llama-server           │ SQLite
  index)        caps/truncate    path flags          tail             (JSON schema)          ▼
                                                                                    human approves (CLI / web / API)
 COMMITTED ◄── commit on chore/daily-update-* ◄── drift check ◄── gate: checks + secrets + force_override
     │
     └─► optional: push branch + open draft PR (GitHub REST)

AUTOPILOT MODE (every AUTOPILOT_INTERVAL_SECONDS, default 5m)
 collect ─► unchanged for AUTOPILOT_QUIET_SECONDS? ─► deterministic gates ─► AI verdict ─► exact-path commits ─► push
            (no: WAIT)                                (secrets: escalate;     COMMIT /        (1..8 commits,
                                                       checks fail: WAIT)      SPLIT / WAIT    staged file set verified)
                                                                                                   │
                              PENDING_APPROVAL queue (human) ◄── escalate whenever unsure/unsafe ┘ (mode=auto run)
```

Everything is stored in SQLite (`APP_DB_PATH`, WAL mode). Every state change and human decision is audited in `approval_events`.

---

## Requirements & installation

- **Linux, macOS or Windows 10/11** — pinned CPU `llama-server` builds exist for `linux/amd64`, `linux/arm64`, `darwin/arm64`, `windows/amd64`, `windows/arm64`. (Other platforms: install llama.cpp yourself and set `LLAMA_SERVER_BIN`.)
- `git` on `PATH` (Git for Windows on Windows).
- Either **Go 1.27+** installed yourself, **or** [devenv](https://devenv.sh) (Nix) for the reproducible toolchain.

Pick one of the four options below. Options 1 and 2 are **copy-paste installers**: they compile the binary, install it on your `PATH`, and fetch the pinned llama.cpp engine + model into the default data directory — afterwards `update-assistant` works from anywhere with no path editing at all. The examples in the rest of this guide use `./bin/update-assistant` (the build inside the repository); if you used an installer, just type `update-assistant` instead.

### Option 1 — Windows (PowerShell, copy & paste)

```powershell
# 1) get the repository (skip these two lines if you already have the folder open)
git clone <repo-url> git-assist
cd git-assist

# 2) build, install update-assistant.exe on your PATH, and download llama.cpp + the model
powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1
```

Close the window, open a **new** PowerShell window (so the updated PATH is loaded), then run from anywhere:

```powershell
update-assistant --help
update-assistant autopilot status --repo C:\path\to\repo
update-assistant prepare --repo C:\path\to\repo --check "go test ./..."
update-assistant serve --watch-repo C:\path\to\repo --push     # http://127.0.0.1:8000
```

What `scripts/install.ps1` does — no admin shell required:

1. If `git` or `go` is missing, installs them with `winget` (`Git.Git`, `GoLang.Go`) and refreshes PATH for the session. If `winget` is unavailable it stops with the download links to install manually.
2. Compiles `update-assistant.exe` with `CGO_ENABLED=0` (Go caches inside the repo's `.cache\`).
3. Installs the binary to `%LOCALAPPDATA%\git-assist\bin\update-assistant.exe` and adds that folder to your **user PATH** (idempotent).
4. Runs `update-assistant.exe llm setup`: the pinned `llama-server.exe` + DLLs go to `%LOCALAPPDATA%\git-assist\bin\llama-b13718\` and the model to `%LOCALAPPDATA%\git-assist\models\qwen2.5-coder-1.5b-instruct-q4_k_m.gguf` — SHA-256 verified. These are the tool's **default locations** on Windows (`%LOCALAPPDATA%\git-assist`), so no environment variables are needed; the llama.cpp folder is added to your user PATH too.
5. Prints where everything landed.

Options: `.\scripts\install.ps1 -SkipLLM` (binary + PATH only; run `update-assistant llm setup` later), `-NoPath` (do not touch PATH). If PowerShell blocks scripts, the `-ExecutionPolicy Bypass` in the command above handles it for that one invocation.

Prefer doing it by hand? Same result without the script:

```powershell
winget install --id GoLang.Go -e ; winget install --id Git.Git -e   # only if missing; then open a new terminal
$dir = "$env:LOCALAPPDATA\git-assist\bin" ; New-Item -ItemType Directory -Force $dir | Out-Null
$env:CGO_ENABLED = "0"
go build -o "$dir\update-assistant.exe" ./cmd/update-assistant
$userPath = [Environment]::GetEnvironmentVariable("Path", "User")
[Environment]::SetEnvironmentVariable("Path", (($userPath.TrimEnd(';') + ";" + $dir).TrimStart(';')), "User")
$env:Path += ";$dir"
update-assistant llm setup
```

**Windows notes**

- Check commands run through `cmd.exe /C` — use `go test ./...`, `npm test`, etc. (`--check "exit 0"` is a no-op passing check; `--check ""` skips checks). Note that `--check "true"` is a Unix-ism; on Windows use `--check "exit 0"`.
- `serve` / `autopilot run` stop with `Ctrl+C` (Windows has no SIGTERM). `autopilot tick` is the Task Scheduler-friendly primitive: schedule `%LOCALAPPDATA%\git-assist\bin\update-assistant.exe autopilot tick --repo C:\path\to\repo --push` every 5 minutes.
- `llm setup` downloads the pinned `llama-b13718-bin-win-cpu-x64.zip` (or `arm64`) release and verifies its SHA-256 exactly like on Linux; `llama-server.exe` is spawned with the same flags and stopped on exit.
- All git operations go through `git.exe` from Git for Windows; Git Bash is not required (PowerShell or `cmd` are fine).
- Unit tests are written for a Unix shell; the binary itself builds and runs natively on Windows (`GOOS=windows go build ./...` is part of our checks).

### Option 2 — Linux / macOS (copy & paste)

```bash
# 1) get the repository (skip if you already have the folder open)
git clone <repo-url> git-assist
cd git-assist

# 2) build, install to ~/.local/bin, add it to PATH, download llama.cpp + the model
./scripts/install.sh
```

Open a new shell (`source ~/.bashrc` / `~/.zshrc`, or just a fresh terminal) and use `update-assistant` from anywhere:

```bash
update-assistant --help
update-assistant autopilot status --repo /path/to/repo
update-assistant prepare --repo /path/to/repo --check "go test ./..."
update-assistant serve --watch-repo /path/to/repo --push
```

`scripts/install.sh` needs `git` and Go 1.27+ on `PATH`. It builds the binary (caches inside `.cache/`), installs it to `~/.local/bin/update-assistant` (or `$XDG_BIN_HOME`), appends the `export PATH=…` line to your shell's rc file (`~/.bashrc`, `~/.zshrc` or `~/.profile`) when the directory is not already on `PATH`, and runs `update-assistant llm setup` (engine + model go to `~/.local/share/git-assist`). Options: `--skip-llm`, `--no-path`; `--help` prints usage.

### Option 3 — devenv (reproducible Nix toolchain, Linux/macOS)

```bash
git clone <this repo> && cd git-assist
devenv shell                 # Go 1.27 + git from the Nix store; caches stay inside the project
build                        # go build -o bin/update-assistant ./cmd/update-assistant
./bin/update-assistant llm setup
```

Available devenv scripts: `build`, `gotest` (`go test ./...`), `vet`, `run <args>` (`go run ./cmd/update-assistant …`).

### Option 4 — plain Go

```bash
go build -o bin/update-assistant ./cmd/update-assistant
./bin/update-assistant llm setup
```

On Windows the equivalent is the manual PowerShell block in Option 1 (or simply run the script).

### `llm setup` — the local engine and model (one-time, ~1.1 GB)

```bash
update-assistant llm setup          # add --force to re-download
```

Downloads into `$APP_DATA_DIR` (default `~/.local/share/git-assist`; on Windows `%LOCALAPPDATA%\git-assist`):

| Piece | Source | Size | Verified |
|---|---|---|---|
| `bin/llama-b13718/llama-server` (+ `.exe` on Windows) and libs | pinned [llama.cpp](https://github.com/ggml-org/llama.cpp) CPU release `b13718` | 24.8 MB archive (61 MB unpacked) | SHA-256 pinned per platform |
| `models/qwen2.5-coder-1.5b-instruct-q4_k_m.gguf` | [`Qwen/Qwen2.5-Coder-1.5B-Instruct-GGUF`](https://huggingface.co/Qwen/Qwen2.5-Coder-1.5B-Instruct-GGUF) | 1.12 GB | SHA-256 pinned |

Re-running `llm setup` verifies what exists and skips downloads. The engine is **not** a daemon: `llama-server` is spawned per command on an ephemeral localhost port, logs to `$APP_DATA_DIR/logs/llama-server.log`, and is stopped on exit. Both locations are auto-discovered from the default data dir — there is nothing to add to `PATH` or configure unless you move them yourself (then use `LLAMA_SERVER_BIN` / `LLM_MODEL_PATH` / `APP_DATA_DIR`).

**Don't want a model?** Skip `llm setup` entirely:

- `LLM_MODE=heuristic` — deterministic offline summary, no network/model needed (also what the test suite uses).
- `LLM_BASE_URL=http://127.0.0.1:8080/v1` — use any already-running OpenAI-compatible server (llama.cpp `llama-server`, llamafile, LM Studio, vLLM, …).
- `LLAMA_SERVER_BIN` / `LLM_MODEL_PATH` — bring your own `llama-server` binary or GGUF file (e.g. a larger 3B model for better prose).

In PowerShell, set environment variables for the current session with `$env:LLM_MODE = "heuristic"` (and permanently via `setx` or System Properties → Environment Variables).

### Configuration

Copy `.env.example` to `.env` in the working directory (loaded automatically; real environment variables win). Every variable is documented in the [Configuration reference](#configuration-reference). Nothing needs to be configured for a first local run — the installers already place the engine and model where the tool looks by default.

---

## Manual mode — quickstart walkthrough

This is the human-in-the-loop flow: nothing is committed, pushed or opened as a PR until you approve.

### 1. Collect, scan, check and draft — `prepare`

Make some changes in any git repository (on a scratch repo first if you like — create one with `git init -b main && echo hi > README.md && git add . && git commit -m init`, then edit a file):

```bash
./bin/update-assistant prepare --repo /path/to/repo --check "go test ./..."
```

What happens:

1. **Collect** — `git diff HEAD` for tracked files plus untracked files (or only the index with `--staged`). Lockfiles, `node_modules/`, `vendor/`, `dist/`, binaries, media, minified bundles and oversized files are stripped; caps: 60 files, 12 KB per patch, 48 KB total, 2 MB untracked file. `truncated=true` when anything was cut. Renames become delete + add. Merge/rebase in progress, detached HEAD, unborn HEAD and empty diffs fail with a clear error.
2. **Scan** — GitHub/AWS/Google/OpenAI/Slack/npm tokens, JWTs, private-key blocks, URL passwords, generic `key = "literal"` assignments and high-entropy tokens are replaced with `[REDACTED:<rule>]` **before** anything is stored or sent to the model. Protected paths (`.env*` except `.env.example`/`.sample`/`.template`, `*.pem`, `*.key`, `id_rsa*`, credential files, …) are flagged even without a pattern hit.
3. **Check** — runs the command via `/bin/sh -c` with a timeout (default 120 s, whole process group killed on timeout) and stores a redacted 4 KB log tail. A failing check does **not** fail `prepare` — it becomes a blocking condition in the queue. No `--check` flag → `DEFAULT_CHECK_COMMAND`; `--check ""` → checks skipped.
4. **Summarize** — asks the local model (JSON-schema constrained) for a commit message, PR title, 2–4 bullets, risk flags and an advisory `recommended_action`; validates; one repair retry; heuristic fallback on failure.
5. **Stop** — the run is saved as `PENDING_APPROVAL` and you get the run id, verification summary, draft and suggestions:

```text
╭──────────────────────────────────────────────────────────────────────────────────────╮
│  Prepared — waiting for human approval                                               │
│                                                                                      │
│  Run         8da316f4-5028-4404-8575-de5743e532e2                                    │
│  Status      ● PENDING_APPROVAL                                                      │
│  Repo        /tmp/demo-repo                                                          │
│  Branch      main                                                                    │
│  Diff        2 file(s)  +26  -2                                                      │
│  Base        HEAD @ 2d3bfd4                                                          │
│  Checks      ✔ passed (exit 0) go test ./...                                         │
│  Secrets     none detected                                                           │
│  Summarizer  llama-server                                                            │
│                                                                                      │
│  DRAFT                                                                               │
│  Commit      fix: refresh expired session in app.py                                  │
│  PR title    Refresh expired session in app.py                                       │
│  Summary     • Fixes an issue where expired sessions were not being refreshed.       │
│              • Ensures that sessions are refreshed before they expire.               │
│  Risk flags  none                                                                    │
│  Action      READY_FOR_APPROVAL (advisory)                                           │
│                                                                                      │
│  Next:                                                                               │
│    update-assistant status --run-id 8da316f4   # full detail                         │
│    update-assistant approve --run-id 8da316f4  # interactive review, or add --yes    │
│    update-assistant serve                     # browser approval queue               │
╰──────────────────────────────────────────────────────────────────────────────────────╯
```

`prepare` is **idempotent**: running it again on the identical diff returns the existing run (`Existing run for this exact diff`) without re-running checks or the model. After editing more, just run it again — a changed tree produces a new fingerprint and a new run, while identical diffs always resolve to the same run (including retrying a `FAILED` one).

### 2. Inspect — `status`

```bash
./bin/update-assistant status --run-id 8da316f4          # unique prefix is enough
./bin/update-assistant status                             # list recent runs
```

The detail view shows verification (check badge, log tail, secret/redaction notes), the diff table, the draft, the outcome and the audit trail.

### 3. Approve or reject — `approve` / `reject`

Interactive (on a terminal, when neither `--yes` nor `--message` is given) — a Huh form lets you edit the commit message, toggle push / draft PR, acknowledge blocking states and confirm:

```bash
./bin/update-assistant approve --run-id 8da316f4
```

Non-interactive / scripted:

```bash
# approve with the drafted message (commits locally on chore/daily-update-<date>-<sha>)
./bin/update-assistant approve --run-id 8da316f4 --yes

# edit the message (records EDIT_AND_APPROVE) and push / open a draft PR
./bin/update-assistant approve --run-id 8da316f4 --message "feat(auth): refresh expired sessions" --push --pr

# reject (terminal; nothing is committed)
./bin/update-assistant reject --run-id 8da316f4 --reason "not ready"
```

What approval does:

- **Gate** — refuses with a blocked error if the check command failed or secrets/protected paths were flagged (`blocked: …`). Override explicitly with `--force-override` only when `ALLOW_FORCE_OVERRIDE=true`; the override and what was acknowledged are written into `approval_events.note`.
- **Records the decision** — `APPROVE` or `EDIT_AND_APPROVE` (or `REJECT`) plus actor/note, atomically with the state change (`PENDING_APPROVAL → APPROVED | EDITED | REJECTED`). `REJECTED` is terminal.
- **Drift check** — re-collects the working tree and compares fingerprints (and HEAD); if anything changed since `prepare` the run becomes `FAILED` with `working tree changed since prepare` and nothing is committed. Re-run `prepare`.
- **Commit** — creates `chore/daily-update-<YYYYMMDD>-<shortsha>` from the current HEAD, stages **exactly** the approved paths (`git add -A -- <paths>`, staged-file set verified against the payload; `--staged` runs commit the reviewed index as-is), commits with the approved message. `main` is never touched.
- **Push / PR** (only with `--push` / `--pr`, `--pr` implies push) — pushes the new branch to `GIT_REMOTE`; with `--pr` opens a **draft PR** through the GitHub REST API (`GITHUB_TOKEN`, `GITHUB_DEFAULT_BASE_BRANCH`, `X-GitHub-Api-Version`). A push/PR failure leaves the run `COMMITTED` with an explanatory `error_message`.
- **Replay** — approving an already `COMMITTED` run is an idempotent no-op (same commit, no new event, no second commit). Concurrent approvals are serialized by an execution claim so exactly one commit is created.

### 4. Or use the browser dashboard — `serve`

```bash
./bin/update-assistant serve          # http://127.0.0.1:8000
```

Open `http://127.0.0.1:8000` — every pending run is a card with per-file stats, collapsible redacted patches, the verification panel (check badge + tail, secret counts), draft summary, risk flags, an editable commit message (changing it records `EDIT_AND_APPROVE`), a note field, push / draft-PR / force-override toggles, and **Approve & commit** / **Reject** buttons. History shows past runs with statuses, commits and PR links. The page polls the queue every 5 s and reloads when new pending runs arrive (unless you are editing a form).

Servers and CLI share the same SQLite database: `prepare` in a terminal and approve in the browser — or the other way round.

### Try it offline

```bash
LLM_MODE=heuristic DEFAULT_CHECK_COMMAND="" ./bin/update-assistant prepare --repo . --check ""
```

No engine needed; the draft is generated deterministically from the diff stats (`chore(src): update 2 files (+5/-0)` style) and flagged as such only if it was a fallback. Add `--check ""` to skip the default check.

---

## Autopilot mode — quickstart walkthrough

Autopilot replaces manual `git add`, `git commit` and `git push` for a watched repository. Start it, keep coding, and it turns stable, complete, safe changes into commits (and pushes them) — escalating to the approval queue whenever it is unsure or something is wrong.

### 1. Start the watcher (with the dashboard, or headless)

```bash
# one process = dashboard + API + autopilot watcher
./bin/update-assistant serve --watch-repo /path/to/repo --push

# or headless on a terminal (one styled line per cycle)
./bin/update-assistant autopilot run --repo /path/to/repo --push

# or a single cycle — what cron/systemd timers call
./bin/update-assistant autopilot tick --repo /path/to/repo --push

# inspect configuration + persisted state
./bin/update-assistant autopilot status --repo /path/to/repo
```

Defaults (from `.env`/environment, overridable by flags):

| Setting | Default | Flag | Meaning |
|---|---|---|---|
| `AUTOPILOT_INTERVAL_SECONDS` | `300` (5 min) | `--interval` | How often a cycle runs |
| `AUTOPILOT_QUIET_SECONDS` | `120` (2 min) | `--quiet` | A snapshot must stay unchanged this long across cycles before it may be committed (`0` = commit on first stable detection) |
| `AUTOPILOT_PUSH` | `true` | `--push` / `--push=false` | Push after auto-commit (see [Branch & push policy](#branch--push-policy)) |
| `AUTOPILOT_PUSH_PROTECTED` | `false` | `--push-protected` | Allow direct pushes to protected branches (`main`/`master`) instead of mirroring to `autosave/<branch>` |
| `AUTOPILOT_REQUIRE_CHECKS` | `true` | — | Hold while the check command fails |
| `DEFAULT_CHECK_COMMAND` | *(empty = skipped)* | `--check "cmd"` | Check command per cycle (`--check ""` skips) |
| `AUTOPILOT_PROTECTED_BRANCHES` | `main,master` | — | Branches never pushed directly unless `AUTOPILOT_PUSH_PROTECTED=true` |
| `AUTOPILOT_AUTOSAVE_PREFIX` | `autosave/` | — | Remote ref prefix for mirrored protected branches |
| `AUTOPILOT_ESCALATE_AFTER_CYCLES` | `3` | — | Stable cycles of failing checks / `WAIT` verdicts before escalating to a human |
| `AUTOPILOT_MIN_CHANGED_LINES` | `0` | — | Ignore changes smaller than this |

### 2. What a cycle does

```text
┌─ every AUTOPILOT_INTERVAL_SECONDS (default 5m) ──────────────────────────────────────────────────────┐
│                                                                                                      │
▼                                                                                                      │
collect worktree ─► changed? ──no──► IDLE                                                              │
      │ yes                                                                                            │
      ▼                                                                                                │
unchanged for AUTOPILOT_QUIET_SECONDS (default 2m)? ──no──► WAIT ("change detected; waiting for quiet") │
      │ yes                                                                                            │
      ├─► secrets / protected path? ──yes──► HOLD → escalate to PENDING_APPROVAL (never auto-committed)│
      ├─► changed lines < AUTOPILOT_MIN_CHANGED_LINES? ──yes──► WAIT                                   │
      ├─► checks failing (AUTOPILOT_REQUIRE_CHECKS)? ──yes──► WAIT → escalate after N stable cycles   │
      ▼                                                                                                │
local model verdict (JSON schema): COMMIT | SPLIT | WAIT                                               │
      │ WAIT ──► WAIT (escalate after N consecutive WAITs / model errors)                               │
      ▼ COMMIT / SPLIT                                                                                 │
stage exact planned paths per commit → verify staged set → git commit (1..8 commits)                   │
      ▼                                                                                                │
push (never forced) → COMMITTED (run mode=auto, AUTO_COMMIT event) + autopilot state saved ────────────┘
```

1. **Collect** — same collector as manual mode (noise filtered, caps applied). Nothing changed → `IDLE`.
2. **Quiet-period gate** — a snapshot is only eligible once its fingerprint has stayed identical for `AUTOPILOT_QUIET_SECONDS`. First sighting is always `WAIT`; with the 5-minute default this means "unchanged for a full interval". `autopilot tick` uses the same persisted timers, so separate cron ticks behave like the loop.
3. **Deterministic gates first** — never trusted to the model:
   - merge/rebase/cherry-pick in progress, detached or unborn HEAD, not a repo → `WAIT` with the reason;
   - secrets or protected paths → **escalate** to the human approval queue (never auto-committed);
   - optional minimum changed lines;
   - check command failing → `WAIT`; after `AUTOPILOT_ESCALATE_AFTER_CYCLES` stable cycles → escalate.
4. **AI verdict** — the local model receives the file list, bounded patches, check status and the subjects of recent autopilot commits, and returns schema-constrained JSON (`auto_decision`):

   ```json
   {"verdict": "SPLIT", "reason": "an auth feature and its documentation",
    "commits": [
      {"message": "feat(auth): activate session guard", "files": ["src/auth.go", "tests/auth_test.go"]},
      {"message": "docs: document the session guard", "files": ["README.md"]}]}
   ```

   | Verdict | Meaning | Action |
   |---|---|---|
   | `COMMIT` | The changes form one complete logical change | One commit covering every changed file |
   | `SPLIT` | Finished feature A plus feature B, or code + docs/tests that belong separately ("I changed five files and it feels like two features") | Partition of **all** changed files into separate commits (each file exactly once, 1–8 commits) |
   | `WAIT` | Looks mid-edit (TODOs, half a refactor, broken work) | Nothing committed; retried next cycle; escalates after N consecutive `WAIT`s |

   Validation is strict (every changed file assigned exactly once, valid conventional messages, no duplicates/unknown files); one repair retry; then the heuristic fallback (`COMMIT` with the deterministic message) keeps autopilot usable offline (`LLM_MODE=heuristic`) or when the model misbehaves.
5. **Execute** — per planned commit: `git add -A -- <that commit's files>` → verify the staged set equals the plan → `git commit -m <message>`. Nothing else in the working tree is staged. HEAD must still match the collected snapshot.
6. **Push** (see the full matrix in [Branch & push policy](#branch--push-policy)) — never forced, never rewrites pushed history. A push failure leaves the run `COMMITTED` with an `error_message`; commits are never rolled back.
7. **Audit + state** — the run is stored with `mode=auto`, redacted diff, verification report, draft, `commits_json` (`[{message, sha, files}]` oldest→newest), `commit_sha` = tip, and an `AUTO_COMMIT` event (actor `autopilot`; note carries `verdict=…`, reason, commit count, push target). Per-repository state (quiet timer, last verdict/reason, escalation fingerprint, pause flag, last commit, last error) lives in `autopilot_state`.

### 3. Watch it work

With `serve --watch-repo` or `autopilot run`, each cycle prints one line and logs the same:

```text
07:29:45  · IDLE  no uncommitted changes
07:30:00  … WAIT  change detected; waiting for quiet period (0s / 3s)
07:30:05  ✔ COMMIT  committed 1 commit(s): one coherent change  run fc17a9ef  c20c491  pushed → origin/autosave/main
07:30:17  · IDLE  no uncommitted changes
```

A `SPLIT` verdict produces a stack of commits in one cycle, e.g.:

```text
4827226 test(greet): cover empty and non-empty names        (tests/test_greet.py)
b58f9d4 feat(greet): add farewell helper                    (src/greet.py)
c20c491 feat(greet): update greet.py and add tests           (earlier COMMIT cycle)
```

The **dashboard** (with `--watch-repo`) shows an **Autopilot strip** above the queue: `AUTOPILOT · WATCHING` (or `PAUSED`), watched repo, interval/quiet/push/checks settings, last verdict + reason, last tick, last autopilot commit, and two buttons — **Run cycle now** (`POST /autopilot/tick`) and **Pause / Resume**. Auto runs appear in History with an `AUTO` badge and their commit list; escalations appear as pending cards with an `AUTOPILOT ESCALATION` badge in the normal edit/approve/reject form.

### 4. Escalation — when autopilot asks a human instead

| Situation | Result |
|---|---|
| Secret or protected path in the change | **HOLD → escalate** to `PENDING_APPROVAL` (`mode=auto`, redaction notes shown). Never auto-committed; approval stays blocked unless force-overridden. |
| Check command failing | `WAIT` with the failure reason; after `AUTOPILOT_ESCALATE_AFTER_CYCLES` stable cycles → escalate (with `CHECKS_FAILED`). |
| AI verdict `WAIT`, model error, invalid decision | `WAIT`; after N consecutive waits → escalate. |
| Auto commit fails (hook rejects, missing git identity, …) | The auto run is marked `FAILED` with the git error and the snapshot is escalated to the queue so a human can fix the cause and approve through the normal path. |
| Same snapshot already escalated | Further cycles `WAIT` ("awaiting human decision in the approval queue (run …)") until the human commits/rejects or the code changes. |
| New change after a clean state | Quiet timer restarts; the previous escalation fingerprint is forgotten. |
| Push fails | Run stays `COMMITTED` with `error_message`; no retry loop, no force. |
| Clean repository | `IDLE`. |

Escalated runs are ordinary pending runs: edit the message, approve (goes through the standard gate and creates a `chore/daily-update-*` branch) or reject.

### 5. Demo recipe (60 seconds)

```bash
# terminal 1: fast timers, short quiet window, no model needed (heuristic) or real model (default)
LLM_MODE=heuristic ./bin/update-assistant serve --watch-repo /tmp/demo-auto \
    --port 8000 --interval 5s --quiet 3s --push=false --check "true"

# terminal 2: edit two files of one feature, then wait ~10 s and refresh the dashboard
```

You will see `IDLE → WAIT (quiet) → COMMIT → IDLE` in the terminal and the History table in the browser. Or click **Run cycle now** twice (first tick detects + waits for quiet, second tick commits). Put a fake `ghp_…` token in a file and tick again: the change is **escalated** to a pending card, never committed.

### 6. Running without the dashboard (cron / systemd)

`autopilot tick` is a single cycle and persists its quiet timers in SQLite, so it is safe to schedule:

```cron
*/5 * * * * cd /path/to/repo && /path/to/update-assistant autopilot tick --repo /path/to/repo --push >> /var/log/git-assist.log 2>&1
```

`autopilot run` is the foreground watcher for systemd user services or a tmux pane. On Windows, create a Task Scheduler task that runs `%LOCALAPPDATA%\git-assist\bin\update-assistant.exe` with arguments `autopilot tick --repo C:\path\to\repo --push` every 5 minutes (the quiet timers are persisted, so separate ticks behave like the loop). Pause state is persisted: `POST /autopilot/pause` (or the `--watch-repo` dashboard button) stops cycles across restarts until resumed.

---

## Branch & push policy

### Manual mode

- Commits always land on a **new branch** `chore/daily-update-<YYYYMMDD>-<shortsha>` created from the current HEAD. `main`/`master` are never committed to or pushed by the tool.
- `--push` pushes that new branch to `GIT_REMOTE` (default `origin`); `--pr` also opens a **draft PR** into `GITHUB_DEFAULT_BASE_BRANCH` using the GitHub REST API. `--pr` implies push.
- Pushing/PR opens the branch only when you explicitly pass the flags at approval time; nothing is pushed by default in manual mode.

### Autopilot mode

Autopilot commits on the **current branch** (so your normal `git log` stays meaningful) and pushes according to this matrix:

| Branch you are on | `AUTOPILOT_PUSH=true`, `AUTOPILOT_PUSH_PROTECTED=false` *(default)* | `AUTOPILOT_PUSH=true`, `AUTOPILOT_PUSH_PROTECTED=true` | `AUTOPILOT_PUSH=false` |
|---|---|---|---|
| **Non-protected** branch — any branch other than the protected list (e.g. `feature/session`, `fix-ci`, `dev`) | commits land on the branch → **auto-pushed** fast-forward: `git push -u <GIT_REMOTE> <branch>` | same — auto-pushed fast-forward to upstream | commit only (no push) |
| **Protected** branch — `main`, `master`, or anything in `AUTOPILOT_PROTECTED_BRANCHES` | commits land on the local branch; remote push is **mirrored** to `refs/heads/<AUTOPILOT_AUTOSAVE_PREFIX><branch>` (`origin/autosave/main`). The remote `main` is **never touched**. Open a PR from `autosave/main` when the batch is ready. | commits land on the branch → **pushed directly** to `<GIT_REMOTE>/<branch>` (`origin/main`), fast-forward only | commit only (no push) |

Notes:

- **Auto-push is on by default for every non-protected branch.** Just check out a feature branch and autopilot pushes to its upstream after every auto-commit.
- **Want pushes to `main`?** You have two ways:
  1. `AUTOPILOT_PUSH_PROTECTED=true` in `.env` (or environment), or pass `--push-protected` to `serve --watch-repo` / `autopilot run` / `autopilot tick`. Push target becomes `origin/main` directly. This is an explicit opt-in because shared `main` branches usually have branch protection — if GitHub rejects the push, the run is `COMMITTED` with `push failed: …` recorded and nothing is retried or forced.
  2. Or simply run autopilot on a non-protected branch — pushes go straight to that branch's upstream by default.
- **Custom protected list:** `AUTOPILOT_PROTECTED_BRANCHES=main,master,release` (comma separated). With the default `AUTOPILOT_PUSH_PROTECTED=false`, all of them mirror to `autosave/<branch>`; with the option enabled they are all pushed directly.
- **Never forced:** there is no `--force` / force-push code path in autopilot. A non-fast-forward push is rejected and recorded as a push failure. Nothing is amended or rewritten; continuing work on an auto-committed feature simply produces a new commit (recent subjects are passed to the model as context).
- **No remote / no upstream?** Non-protected branches get `git push -u <remote> <branch>` which creates the remote branch and sets upstream. Protected branches mirror to `autosave/<branch>` (or push directly with the opt-in). Missing remote → `push failed: …` recorded on the `COMMITTED` run.
- Local commits happen before push and are never rolled back if the push fails. The autopilot strip shows the push target (`origin/feature/x` or `origin/autosave/main`) on each cycle line.
- Pause or disable pushing entirely (commits stay local) with `AUTOPILOT_PUSH=false` / `--push=false`.

---

## CLI command reference

Run `update-assistant --help` or `update-assistant <command> --help` for the always-current flag list. Commands: `prepare`, `status`, `approve`, `reject`, `serve`, `autopilot run|tick|status`, `llm setup` (+ Cobra's `completion`, `help`). Default `--repo` is `.`.

### `prepare`

Collect → scan → check → summarize → `PENDING_APPROVAL`.

| Flag | Default | Description |
|---|---|---|
| `--repo <path>` | `.` | Repository (or a directory inside it) |
| `--staged` | off | Collect only the index (staged changes) vs HEAD; the commit will use the reviewed index as-is |
| `--check "cmd"` | `DEFAULT_CHECK_COMMAND` | Check command override; `--check ""` skips checks |

### `status`

| Flag | Default | Description |
|---|---|---|
| `--run-id <id-or-prefix>` | — | Run detail; omit to list recent runs |
| `--limit N` | `20` | Runs listed when `--run-id` is omitted |

### `approve`

| Flag | Default | Description |
|---|---|---|
| `--run-id <id>` | required | Run to approve (unique prefix accepted) |
| `--message "..."` | — | Edit the commit message before approving (records `EDIT_AND_APPROVE`) |
| `--push` | off | Push the new branch after committing |
| `--pr` | off | Open a draft PR on GitHub (implies push; needs `GITHUB_TOKEN` + GitHub remote) |
| `--force-override` | off | Approve despite failed checks / redacted secrets (requires `ALLOW_FORCE_OVERRIDE=true`; recorded in the audit trail) |
| `--note "..."` | — | Note stored on the approval event |
| `--yes` | off | Non-interactive: skip the Huh review form |

On a TTY without `--yes`/`--message`, an interactive review form opens (edit message, push/PR toggles, blocking acknowledgement, confirm). Piped stdin or `--yes` runs non-interactively. A failed check or secret block returns a non-zero exit with an actionable hint (`--force-override` or `reject`).

### `reject`

| Flag | Default | Description |
|---|---|---|
| `--run-id <id>` | required | Run to reject (only `PENDING_APPROVAL`; terminal) |
| `--reason "..."` | — | Optional reason stored on the event |
| `--actor` | `$USER` | Actor label |

### `serve`

| Flag | Default | Description |
|---|---|---|
| `--host` | `127.0.0.1` | Bind address (keep localhost) |
| `--port` | `8000` | Port |
| `--watch-repo <path>` | — | Enable autopilot for this repository inside the server process |
| `--interval <dur>` | `AUTOPILOT_INTERVAL_SECONDS` (5m) | Autopilot cycle interval |
| `--quiet <dur>` | `AUTOPILOT_QUIET_SECONDS` (2m) | Quiet period before committing; `0` = first stable detection |
| `--push` / `--push=false` | `AUTOPILOT_PUSH` (true) | Push after auto-commit |
| `--push-protected` | `AUTOPILOT_PUSH_PROTECTED` (false) | Push protected branches directly instead of mirroring to `autosave/<branch>` |
| `--check "cmd"` | `DEFAULT_CHECK_COMMAND` | Check command for autopilot cycles (`--check ""` skips) |

`serve` prints a banner (URL, DB, LLM mode, pending count, autopilot settings when watching) and shuts down gracefully on Ctrl+C / SIGTERM (stops the watcher and the managed `llama-server`).

### `autopilot run | tick | status`

| Command | Description |
|---|---|
| `autopilot run --repo <path> [--interval] [--quiet] [--push\|--push=false] [--push-protected] [--check]` | Foreground watch loop: one cycle immediately, then every interval, printing a styled line per cycle (`IDLE` / `WAIT` / `COMMIT` / `SPLIT` / `ESCALATE` / `PAUSED`). |
| `autopilot tick --repo <path> [same flags]` | Single cycle (cron/systemd friendly; uses persisted quiet timers). Prints a result panel with verdict, reason, run id, commit SHAs, push target or push error. Exit 0 even for `WAIT`/`IDLE`/`ESCALATE`; non-zero only on runtime errors. |
| `autopilot status --repo <path>` | Configuration + persisted state panel: interval/quiet/push policy/checks, last tick, last verdict + reason, last autopilot commit, last run, escalation flag, last error. |

### `llm setup`

| Flag | Description |
|---|---|
| `--force` | Re-download the pinned `llama-server` archive and GGUF even if present |

Prints download progress (percent in non-TTY, a live bar on a TTY) and verifies SHA-256 checksums before installing into `$APP_DATA_DIR/{bin,models}`.

### Environment knobs for any command

- `LOG_LEVEL=debug|info|warn|error` — server/autopilot logs on stderr (`serve` defaults to `info`; other commands suppress logs unless set).
- Colors are dropped automatically when stdout is not a TTY (piped output, tests), so command output stays script-friendly.

---

## Server: dashboard & HTTP routes

`./bin/update-assistant serve [--port 8000] [--watch-repo <path> …]` listens on `127.0.0.1:8000` by default. Everything below is served by the same binary; the dashboard and static assets are embedded (`embed.FS`).

### Route table

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/health` | Liveness + SQLite ping |
| `GET` | `/` | Approval dashboard (HTML) |
| `GET` | `/static/app.js`, `/static/style.css` | Embedded frontend assets |
| `POST` | `/runs/prepare` | Prepare a repository → `PENDING_APPROVAL` (idempotent) |
| `GET` | `/runs` | List runs newest first (`?status=`, `?limit=`) |
| `GET` | `/runs/{run_id}` | Full run detail (diff, verification, draft, commits, events) |
| `POST` | `/runs/{run_id}/approve` | Record `APPROVE` / `EDIT_AND_APPROVE` and execute commit (+ push/PR) |
| `POST` | `/runs/{run_id}/reject` | Record `REJECT` (`PENDING_APPROVAL → REJECTED`, terminal) |
| `GET` | `/autopilot` | Autopilot status + recent auto runs (needs `--watch-repo`) |
| `POST` | `/autopilot/tick` | Run one autopilot cycle now |
| `POST` | `/autopilot/pause` | Pause autopilot (persisted) |
| `POST` | `/autopilot/resume` | Resume autopilot (persisted) |

Conventions:

- Every `POST` requires `Content-Type: application/json` (empty JSON body `{}` is fine) → `415 unsupported_media_type` otherwise. No CORS headers. Wrong method → `405`.
- Errors: `{"error": "<code>", "message": "..."}` — `bad_request` 400, `not_found` 404, `invalid_state` / `blocked` / `force_override_disabled` / `execution_in_progress` / `working_tree_changed` 409, `autopilot_not_enabled` 404, `unsupported_media_type` 415, `internal_error` 500.
- `run_id` path values accept any **unique prefix** (e.g. the 8-char short id printed by the CLI).
- `GET /` issues a signed `ga_session` cookie (HMAC-SHA256 with `SESSION_SECRET`, `HttpOnly`, `SameSite=Lax`, 24 h) used only by the browser session.

### Run DTO (used by several routes)

```json
{
  "id": "8da316f4-5028-4404-8575-de5743e532e2",
  "status": "PENDING_APPROVAL",
  "mode": "manual",
  "repo_path": "/tmp/demo-repo",
  "branch": "main",
  "staged": false,
  "idempotency_key": "98aaa2d3…",
  "created_at": "2026-12-26T05:59:36.137Z",
  "updated_at": "2026-12-26T05:59:48.636Z",
  "diff": { "repo": "local/demo-repo", "branch": "main", "base_ref": "HEAD", "head_sha": "2d3bfd4",
            "files": [ {"path": "src/app.py", "status": "M", "additions": 18, "deletions": 4, "patch": "@@ …"} ],
            "truncated": false },
  "verification": { "check_command": "go test ./...", "check_passed": true, "check_exit_code": 0,
                    "check_log_tail": "ok …", "secrets_found": 0, "redacted_paths": [], "blocked_reason": null },
  "draft": { "commit_message": "fix: refresh expired session", "pr_title": "…",
             "summary_bullets": ["…"], "risk_flags": [], "recommended_action": "READY_FOR_APPROVAL" },
  "commits": [ {"message": "feat: …", "sha": "…", "files": ["a.go"]} ],
  "final_commit_message": null,
  "commit_sha": null,
  "pr_url": null,
  "error_message": null,
  "events": [ {"id": 1, "run_id": "…", "action": "APPROVE", "actor": "alice", "note": "lgtm",
               "created_at": "2026-12-26T06:00:00.835Z"} ],
  "already_done": false
}
```

- **List DTO** (`GET /runs`, `recent_runs`) contains the scalar fields + `mode` only — no `diff`, `verification`, `draft`, `commits`, `events`.
- **Detail DTO** (`GET /runs/{id}`, prepare/approve/reject responses) includes `diff`, `verification`, `draft`, `events`, and `commits` for auto runs. `branch` is the source branch while pending and the commit branch after a manual commit.
- `mode` is `manual` or `auto`.

### `GET /health`

```bash
curl -s localhost:8000/health
# {"llm":"auto","status":"ok","time":"2026-12-26T06:23:35Z"}
```
`503 {"status":"degraded",…}` when SQLite is unreachable.

### `POST /runs/prepare`

```bash
curl -s -X POST localhost:8000/runs/prepare -H 'Content-Type: application/json' \
  -d '{"repo_path":"/path/to/repo","staged":false}'
```

- Body: `repo_path` (alias `repo`), optional `staged`, optional `actor` (default `api`). `check_command` is **rejected** (400) — check commands come from `DEFAULT_CHECK_COMMAND` or the CLI; the API cannot be used to run arbitrary commands.
- `201` + detail DTO with `already_done: false` for a new run; `200` + `already_done: true` when the identical diff already has a run (idempotent — no re-run, no duplicate).
- `400` missing/empty repo path or invalid JSON; `500` if the path is not a git repo / merge in progress etc. (the message explains).

### `GET /runs`

```bash
curl -s 'localhost:8000/runs?status=PENDING_APPROVAL&limit=20'
# {"runs":[{…slim DTO…}]}
```
`status` (optional, validated) filters by state; `limit` 1–500 (default 100). Order: newest first.

### `GET /runs/{run_id}`

```bash
curl -s localhost:8000/runs/8da316f4
```
Returns the detail DTO or `404 not_found`.

### `POST /runs/{run_id}/approve`

```bash
curl -s -X POST localhost:8000/runs/8da316f4/approve -H 'Content-Type: application/json' -d '{
  "edited_commit_message": "feat(session): refresh expired cookies",
  "push": false,
  "open_draft_pr": false,
  "force_override": false,
  "note": "reviewed in dashboard",
  "actor": "web"
}'
```

- `edited_commit_message` (optional; non-empty after trimming, validated; presence records `EDIT_AND_APPROVE` instead of `APPROVE`).
- `push` → push the new `chore/daily-update-*` branch; `open_draft_pr` → also open a draft PR (implies push; needs `GITHUB_TOKEN` + GitHub remote). Push/PR failures do not fail the response — they appear as `error_message` on the `COMMITTED` run.
- `force_override` → required to approve a blocking run (failed checks / secrets); accepted only when `ALLOW_FORCE_OVERRIDE=true` and recorded in the event note (`force_override=true; acknowledged: …`).
- `200` → detail DTO with `already_done: false` (or `true` when the run was already `COMMITTED` — idempotent replay, same `commit_sha`, no new event).
- Errors: `400` bad input; `404` unknown run; `409` `blocked` (reasons in `message`), `force_override_disabled`, `invalid_state` (e.g. rejected/failed run), `execution_in_progress`, `working_tree_changed` (drift → run marked `FAILED`).

### `POST /runs/{run_id}/reject`

```bash
curl -s -X POST localhost:8000/runs/8da316f4/reject -H 'Content-Type: application/json' \
  -d '{"reason":"not ready","actor":"web"}'
```
`reason` (alias `note`) optional. `200` → detail DTO with `status: REJECTED` and the `REJECT` event. Only `PENDING_APPROVAL` runs can be rejected; anything else → `409 invalid_state`. Rejecting is terminal.

### `GET /autopilot` *(requires `serve --watch-repo`)*

```bash
curl -s localhost:8000/autopilot
```

```json
{
  "autopilot": {
    "exists": true, "repo_path": "/tmp/demo-auto", "paused": false,
    "interval_seconds": 300, "quiet_seconds": 120,
    "push": true, "push_protected": false, "require_checks": true,
    "protected_branches": ["main", "master"], "autosave_prefix": "autosave/",
    "escalate_after_cycles": 3, "min_changed_lines": 0,
    "last_tick_at": "2026-12-26T07:30:17.750Z", "last_verdict": "IDLE",
    "last_reason": "no uncommitted changes", "last_error": "",
    "last_run_id": "fc17a9ef-…", "last_commit_sha": "c20c4911…",
    "last_commit_at": "2026-12-26T07:30:17.732Z", "cycles_seen": 0, "escalated": false
  },
  "recent_runs": [ { "id": "fc17a9ef-…", "status": "COMMITTED", "mode": "auto", "commit_sha": "c20c4911…", "…": "…" } ]
}
```
Without `--watch-repo` all four `/autopilot*` routes answer `404 {"error":"autopilot_not_enabled","message":"…"}`.

### `POST /autopilot/tick`

```bash
curl -s -X POST localhost:8000/autopilot/tick -H 'Content-Type: application/json' -d '{}'
```

Runs one cycle **synchronously** (may take a few seconds when the local model runs) and returns both the status and the cycle result:

```json
{
  "autopilot": { "…": "…" },
  "result": {
    "at": "2026-12-26T07:30:05.000Z",
    "action": "committed",          // idle | wait | committed | escalated | paused
    "verdict": "SPLIT",             // IDLE | WAIT | COMMIT | SPLIT | ESCALATE | PAUSED
    "reason": "committed 2 commit(s): two features",
    "run_id": "b258a880-…",
    "commits": 2,
    "commit_shas": ["b58f9d4…", "4827226…"],
    "pushed_to": "origin/autosave/main"
  }
}
```
`push_error` is present when the push failed. A secret-bearing change returns `{"action":"escalated","verdict":"ESCALATE","reason":"blocked: secrets detected and redacted …","run_id":"…"}` and creates a pending run (no commit). `error_message` is never returned for `WAIT` — reasons live in `reason` / `autopilot.last_error`.

### `POST /autopilot/pause` · `POST /autopilot/resume`

```bash
curl -s -X POST localhost:8000/autopilot/pause  -H 'Content-Type: application/json' -d '{}'
curl -s -X POST localhost:8000/autopilot/resume -H 'Content-Type: application/json' -d '{}'
```
Persists `paused` in `autopilot_state` (survives restarts) and returns `{"autopilot": {…}}`. While paused, cycles return `action: "paused"` and the dashboard strip shows `AUTOPILOT · PAUSED`.

### The dashboard at `GET /`

- **Autopilot strip** (only with `--watch-repo`): `AUTOPILOT · WATCHING` / `PAUSED`, repo path, `every 5m0s · quiet 2m0s · push on · … · checks required`, last verdict badge + reason, last tick, last autopilot commit, **Run cycle now**, **Pause/Resume**.
- **Pending approval cards**: repo/branch, status + recommended-action badges (`AUTOPILOT ESCALATION` for auto escalations), file stats, blocking box with reasons, diff table, collapsible redacted patches, verification panel (check badge, log tail, secret counts / flagged paths), draft summary + risk flags, editable commit message (shows when edited; approval becomes `EDIT_AND_APPROVE`), note, push / draft-PR / force-override toggles (override only visible when blocking and `ALLOW_FORCE_OVERRIDE=true`), **Approve & commit** and **Reject**.
- **History** table: status (+ `AUTO` badge for auto runs), repo/branch, short commit, PR link, updated time, and notes (error message, auto commit list or final commit message).
- Session cookie `ga_session`; forms post JSON to the API routes above; the page auto-refreshes when new pending runs appear (never while a form is dirty).

---

## Configuration reference

`.env` (in the working directory) is loaded automatically; real environment variables win; CLI flags win over everything. Copy `.env.example` as a starting point.

| Variable | Default | Description |
|---|---|---|
| `APP_DB_PATH` | `./data/assistant.db` | SQLite database (WAL, created on demand; schema migrations automatic) |
| `APP_DATA_DIR` | `~/.local/share/git-assist` (`$XDG_DATA_HOME/git-assist`); Windows: `%LOCALAPPDATA%\git-assist` | Engine, model, logs (default locations are auto-discovered) |
| `SESSION_SECRET` | `change-me-in-dev` | Signs the dashboard session cookie |
| `DEFAULT_CHECK_COMMAND` | *(empty = skipped)* | Check command used when `--check` is not passed (also autopilot's default) |
| `CHECK_TIMEOUT_SECONDS` | `120` | Check timeout (process group killed) |
| `LLM_MODE` | `auto` | `auto` (external → managed `llama-server` → heuristic) \| `server` (require `LLM_BASE_URL`) \| `heuristic` (offline) |
| `LLM_BASE_URL` | *(empty)* | External OpenAI-compatible server (`http://…/v1`); skips managed `llama-server` |
| `LLM_MODEL` | `qwen2.5-coder-1.5b-instruct` | Model alias sent to the server / passed as `--alias` |
| `LLM_MODEL_PATH` | `$APP_DATA_DIR/models/qwen2.5-coder-1.5b-instruct-q4_k_m.gguf` | GGUF for managed mode |
| `LLAMA_SERVER_BIN` | auto-detected in `$APP_DATA_DIR/bin/*/llama-server` or `PATH` | `llama-server` binary |
| `LLM_TIMEOUT_SECONDS` | `120` | Summarization/decision timeout |
| `LLM_CTX` | `8192` | `llama-server` context size |
| `LLM_MAX_TOKENS` | `400` | Generation cap |
| `LLM_PROMPT_MAX_BYTES` | `14000` | Patch budget included in prompts |
| `GITHUB_TOKEN` | *(empty)* | PAT for draft PRs (fallback file `~/.config/git-assist/token`); never logged/stored/prompted |
| `GITHUB_DEFAULT_BASE_BRANCH` | `main` | PR base branch |
| `GITHUB_API_VERSION` | `2026-03-10` | `X-GitHub-Api-Version` header |
| `GITHUB_API_BASE` | `https://api.github.com` | REST base (tests / enterprise) |
| `GIT_REMOTE` | `origin` | Remote used for pushes |
| `GITHUB_REMOTE` | = `GIT_REMOTE` | Remote whose URL identifies `owner/repo` for PRs (fork workflows) |
| `ALLOW_FORCE_OVERRIDE` | `false` | Allow `force_override` to pass the manual gate (always audited) |
| `AUTOPILOT_INTERVAL_SECONDS` | `300` | Watch cycle interval |
| `AUTOPILOT_QUIET_SECONDS` | `120` | Snapshot must stay unchanged this long before committing; `0` = first stable detection |
| `AUTOPILOT_PUSH` | `true` | Push after auto-commit (non-protected branches always push to upstream; protected per next row) |
| `AUTOPILOT_PUSH_PROTECTED` | `false` | `true` = push protected branches directly (`git push -u origin main`); `false` = mirror them to `autosave/<branch>` |
| `AUTOPILOT_REQUIRE_CHECKS` | `true` | Hold while the check command fails; escalate after N stable cycles |
| `AUTOPILOT_AUTOSAVE_PREFIX` | `autosave/` | Remote ref prefix for mirrored protected branches |
| `AUTOPILOT_PROTECTED_BRANCHES` | `main,master` | Comma-separated protected branch names |
| `AUTOPILOT_ESCALATE_AFTER_CYCLES` | `3` | Stable cycles of failing checks / `WAIT` verdicts / model errors before escalating to the queue |
| `AUTOPILOT_MIN_CHANGED_LINES` | `0` | Ignore changes smaller than this |
| `LOG_LEVEL` | *(unset)* | `debug` \| `info` \| `warn` \| `error` for stderr logs (`serve` defaults to `info`) |

`llm setup` pins its artifacts; the checksums live in `internal/summarize/setup.go`.

---

## Safety model

| Concern | Mitigation |
|---|---|
| Secret reaches the model, DB or UI | Redacted in memory before persistence or prompting (`[REDACTED:<rule>]`); check log tails are redacted too; tests scan the raw DB bytes for the secret |
| Secret would be committed | Scan sets `blocked_reason`; manual approval refuses unless `--force-override` with `ALLOW_FORCE_OVERRIDE=true` (audited); autopilot never auto-commits blocked snapshots — it escalates |
| Unrelated files swept into a commit | Only exact payload paths are staged (`git add -A -- <paths>`) and the staged set is verified against the plan/approval |
| Working tree changed after review | Manual execution re-collects and compares fingerprints + HEAD; mismatch → `FAILED`, nothing committed |
| Double approve / concurrent approvers | Transactional conditional state transition + atomic execution claim (`exec_lock`); `COMMITTED` replay is a no-op |
| Manual commit on `main` | Always a new `chore/daily-update-<date>-<sha>` branch |
| Autopilot pushing to main | Protected branches are mirrored to `autosave/<branch>` by default; direct push requires explicit `AUTOPILOT_PUSH_PROTECTED=true`/`--push-protected`; never forced |
| Autopilot committing mid-edit work | Quiet period + checks + `WAIT` verdict; persistent failures/WAITs escalate to a human instead of looping |
| Autopilot duplicate commits | Auto idempotency key includes `"auto"`; `FAILED` auto run is reused on retry; `COMMITTED` snapshot is never re-committed; escalation fingerprint blocks re-escalation |
| Prompt injection via diff | Diff wrapped in `<diff>` data markers + system instruction; output grammar-constrained by JSON schema and validated; deterministic gates and human queue as backstop |
| Token leakage | PAT read only at push/PR time, sent only in the `Authorization` header; never logged, stored, or included in prompts/errors; remote URLs with credentials are redacted in errors |
| Stale/broken engine | Think-timeout, one repair retry, heuristic fallback (`FALLBACK_SUMMARY`) |

---

## State machine & data contracts

### Statuses and transitions

```text
Manual:    COLLECTED ─► SCANNED ─► SUMMARIZED ─► PENDING_APPROVAL ─┬─► APPROVED ─┐
           (prepare stages, intermediate)                          ├─► EDITED ───┼─► COMMITTED
                                                                    └─► REJECTED   └─► FAILED (pre-commit)
Autopilot: COLLECTED ─► SCANNED ─► SUMMARIZED ─► COMMITTED            (AUTO_COMMIT event, actor "autopilot")
           anything held by the gates → normal PENDING_APPROVAL run marked AUTOPILOT ESCALATION (mode=auto)
```

- `COMMITTED` and `REJECTED` are terminal. `FAILED` is retryable by preparing the identical diff again (the same run row is reset, including auto runs).
- Failure **after** a commit (push / PR) keeps the run `COMMITTED` with an explanatory `error_message`.
- SQLite schema v2, idempotent migrations (`PRAGMA user_version`): `update_runs` (+ `mode`, `commits_json`), `approval_events` (+ `AUTO_COMMIT`), `autopilot_state`. Existing v1 databases upgrade automatically.
- Event actions: `APPROVE`, `EDIT_AND_APPROVE`, `REJECT`, `AUTO_COMMIT`.

### JSON contracts

- **`DiffPayload`** (stored redacted as `diff_json`) — `repo`, `branch`, `base_ref` (`HEAD`), `head_sha` (7 chars), `files[{path, status (A/M/D/T), additions, deletions, patch}]`, `truncated`. `fixtures/sample_diff.json` is a valid instance.
- **`VerificationReport`** (`verification_json`) — `check_command`, `check_passed`, `check_exit_code`, `check_log_tail`, `secrets_found`, `redacted_paths`, `blocked_reason`. Blocking when a check ran and failed, or `blocked_reason` is non-null.
- **`UpdateDraft`** (`draft_json`) — `commit_message`, `pr_title`, `summary_bullets[]`, `risk_flags[]`, `recommended_action` (`READY_FOR_APPROVAL | NEEDS_REVIEW | BLOCK`). Deterministic flags added by policy: `FALLBACK_SUMMARY`, `SECRETS_REDACTED`, `CHECKS_FAILED`, `PROTECTED_PATH_CHANGED`, `DIFF_TRUNCATED`, `NO_CHECK_CONFIGURED`.
- **`AutoDecision`** (autopilot planner, `auto_decision` schema) — `verdict` (`COMMIT | SPLIT | WAIT`), `reason`, `commits[{message, files[]}]`: empty for `WAIT`, one commit covering every file for `COMMIT`, a full partition (1–8 commits, each file exactly once) for `SPLIT`.
- **`commits_json`** (auto runs) — `[{message, sha, files[]}]` oldest→newest; `commit_sha` = tip.
- **`autopilot_state`** — per repo: `paused`, last tick/fingerprint/stable-since/cycles-seen/wait-streak, last verdict/reason/error/run/commit, `escalated_fingerprint`.

Idempotency keys: manual = `sha256(repo_root, base_ref, head_sha, diff_fingerprint, policy_version)`; auto = the same with `"auto"` appended. Auto runs and manual runs for the same snapshot never collide.

---

## Local LLM

- **Engine:** llama.cpp release `b13718` CPU build (`llama-server`) — one folder of ~61 MB, no daemon, no GPU needed. Launched as `llama-server -m <gguf> --host 127.0.0.1 --port <free> --alias <model> -c 8192 -np 1 --no-webui --jinja` for the lifetime of the command/server, logs in `$APP_DATA_DIR/logs/llama-server.log`. On a 16-core CPU a small diff summarizes in roughly 5–15 s including model load.
- **Model:** `Qwen2.5-Coder-1.5B-Instruct` Q4_K_M (1.12 GB, Apache-2.0) — code-aware and *non-thinking* (no reasoning tokens to burn CPU). Swap by pointing `LLM_MODEL_PATH` at another GGUF and setting `LLM_MODEL` to its alias; a 3B Q4 model improves prose at ~2× the time.
- **Structured output:** both prompts use `response_format: {type: "json_schema", json_schema: {name, schema}}` (`update_draft` for manual summaries, `auto_decision` for autopilot verdicts); output is validated semantically, repaired once, then falls back.
- **Modes:** `LLM_MODE=auto` (default), `server` (require `LLM_BASE_URL`; surface errors instead of falling back), `heuristic` (offline deterministic drafts/commits). Any OpenAI-compatible local server works via `LLM_BASE_URL` (llamafile, LM Studio, vLLM, another llama.cpp build, …).
- **Privacy:** the diff is redacted before it ever reaches the prompt, and nothing leaves the machine unless you point `LLM_BASE_URL` somewhere remote.

---

## Project structure

```text
git-assist/
├── CLAUDE.md                    # full specification (source of truth)
├── README.md                    # this guide
├── .env.example
├── scripts/
│   ├── install.ps1              # Windows: winget Go/Git if needed, build, install to %LOCALAPPDATA%\git-assist\bin, add to user PATH, llm setup
│   └── install.sh               # Linux/macOS: build, install to ~/.local/bin, add to PATH, llm setup
├── devenv.nix / devenv.yaml / devenv.lock / .envrc
├── go.mod / go.sum
├── cmd/update-assistant/        # main package
├── internal/
│   ├── config/                  # env settings + defaults (incl. autopilot)
│   ├── schema/                  # DiffPayload, VerificationReport, UpdateDraft, AutoDecision, JSON schemas
│   ├── store/                   # SQLite v2 state machine, exec claim, autopilot_state, audit log
│   ├── auth/                    # GitHub token resolution, signed session cookie
│   ├── gitutil/ · gitcollect/   # git subprocess wrapper, diff collection + noise filter + caps
│   ├── scan/ · checks/          # secret redaction/protected paths; check runner w/ timeout
│   ├── summarize/               # OpenAI-compatible client, prompts, heuristic, managed llama-server, setup, DecideAuto
│   ├── publish/                 # git branch/stage/commit/push (+ autosave refspec), GitHub REST draft PR
│   ├── pipeline/                # prepare → approve → execute (manual gate)
│   ├── autopilot/               # watch loop, quiet gate, verdicts, escalation, push policy
│   ├── api/                     # HTTP routes, DTOs, embedded dashboard (templates/, static/)
│   └── cli/                     # cobra commands, Charm UI, Huh form, renderers
├── fixtures/sample_diff.json
└── internal/testutil/           # temp git repo helpers for tests
```

---

## Development & testing

```bash
devenv shell        # Go 1.27, git, curl, jq, gopls; GOPATH/.cache inside the project; CGO_ENABLED=0
build               # go build -o bin/update-assistant ./cmd/update-assistant
gotest              # go test ./...   (offline: httptest fakes, compiled fake llama-server, temp git repos)
vet                 # go vet ./...
```

- Cross-platform build check (no Windows/macOS machine needed): `GOOS=windows GOARCH=amd64 go build ./...` and `GOOS=darwin GOARCH=arm64 go build ./...`.
- The test suite makes **no network calls** and needs **no real model**: Ollama-free; `httptest` servers fake OpenAI-compatible endpoints and the GitHub API, `testdata/fakeserver` compiles into a fake `llama-server` for the managed-mode tests, and `internal/testutil` builds throwaway git repos (with a local bare remote for push tests).
- Run with the race detector where relevant: `CGO_ENABLED=1 go test -race ./internal/autopilot ./internal/api ./internal/summarize ./internal/store`.
- Coverage map: contracts, fingerprint, `AutoDecision` partition validation (`schema`); env/config (`config`); token/cookie (`auth`); scanner rules + false positives (`scan`); collector modes/noise/truncation/errors (`gitcollect`); check timeouts/process-group kill (`checks`); store state machine, claim/concurrency, v1→v2 migration, auto runs, autopilot state (`store`); llama.cpp client, repair/fallback, verified downloads, `DecideAuto` (`summarize`); exact-path staging/push/autosave refs + GitHub client (`publish`); manual pipeline incl. redaction-before-summarizer, drift, staged-only, push/PR, concurrency (`pipeline`); autopilot loop — quiet period, `COMMIT`/`SPLIT` stacks, secret/check/WAIT escalation, pause/resume, autosave mirror, direct protected push, push failure notes, commit-failure → escalation → human recovery, recent-subject context, subdirectory repo paths (`autopilot`); HTTP endpoints, dashboard escaping, autopilot API/strip (`api`); CLI flows incl. `autopilot tick/status` (`cli`).

---

## Troubleshooting & FAQ

**`prepare` says `no reviewable changes`** — there are no changes vs HEAD, or everything changed was filtered as noise (lockfiles, binaries, build dirs, oversized untracked files). Check `git status`; the error counts what was filtered.

**`approve` says the run is blocked** — checks failed or secrets/protected paths were flagged. Fix and re-prepare, reject the run, or pass `--force-override` with `ALLOW_FORCE_OVERRIDE=true` (the override is audited).

**`working tree changed since prepare`** — the diff (or HEAD) changed between `prepare` and `approve`. The run is marked `FAILED`; run `prepare` again and approve the new run. (Reverting to the exact reviewed snapshot lets `prepare` reuse the failed run.)

**`llama-server binary not found` / `model file not found` / heuristic fallback** — run `./bin/update-assistant llm setup`, or set `LLAMA_SERVER_BIN`/`LLM_MODEL_PATH`, or point `LLM_BASE_URL` at a running server, or use `LLM_MODE=heuristic`. The draft gets `FALLBACK_SUMMARY` when a fallback happened.

**Autopilot keeps saying `WAIT`** — either the snapshot is changing or has not yet been unchanged for `AUTOPILOT_QUIET_SECONDS`, checks are failing (reason shown), the change is below `AUTOPILOT_MIN_CHANGED_LINES`, or the model judged it work-in-progress. After `AUTOPILOT_ESCALATE_AFTER_CYCLES` consecutive waits it appears in the approval queue. Use `--quiet 0` for demos.

**Autopilot pushed to `autosave/main` instead of `main`** — that is the default protection for `main`/`master`. Set `AUTOPILOT_PUSH_PROTECTED=true` (or `--push-protected`) to push `main` directly, or work on a non-protected branch (auto-pushed to its upstream by default). If the remote rejects a protected-branch push, the run is `COMMITTED` with `push failed: …`; fetch/merge manually and continue.

**`push failed`** — the commits are already created locally (`COMMITTED`); the error message on the run says why (no remote, auth, non-fast-forward, branch protection). Fix the remote, push manually, or let the next change commit on top.

**`autopilot_not_enabled` (404)** — you called `/autopilot*` on a server started without `--watch-repo`.

**Port already in use** — `serve --port 8001` (or stop the process on 8000).

**Where is my data?** — SQLite at `APP_DB_PATH` (default `./data/assistant.db`); engine/model/logs under `APP_DATA_DIR` (default `~/.local/share/git-assist`; Windows `%LOCALAPPDATA%\git-assist`). Delete the DB to reset all runs and autopilot state.

**Can I run two watchers on the same repo?** — Don't; one `--watch-repo`/`autopilot run`/cron `tick` per repository. Cycles within a process are serialized; multiple processes would race on the quiet timers (data in SQLite is still consistent).

**Does it work with Windows/macOS?** — Yes for the CLI, server and autopilot (pinned `llama-server` builds exist for Windows x64/arm64 and macOS arm64; `checks` uses `cmd.exe /C` on Windows, and `llm setup` handles the Windows `.zip` release and `llama-server.exe`). Use `scripts\install.ps1` on Windows and `scripts/install.sh` on macOS. The Go unit tests assume a Unix shell, so `go test ./...` is intended to run on Linux/macOS; the Windows binary is verified by the cross-compile build check.

---

## Limits & design notes

- Built for a single user on `127.0.0.1`: the HTTP API is unauthenticated (POSTs require `application/json` to block simple cross-site form posts; no CORS headers). Don't expose `serve` to untrusted networks.
- No real GitHub OAuth flow — `auth` resolves a PAT from env or `~/.config/git-assist/token`; the dashboard uses a signed session cookie. PR creation is the only GitHub feature (no review-comment fetching, no auto-merge).
- `AUTOPILOT_PUSH_PROTECTED` is an explicit opt-in; autopilot never force-pushes and never rewrites history. Branch protection rules on the remote still apply and a rejected push is recorded, not retried.
- "Looks finished" is a probabilistic judgement from a 1.5B model: the hard guarantees are the deterministic gates (quiet period, secrets, checks, commit failures) and escalation to the human queue. Small models sometimes write plain or oddly scoped messages — a larger GGUF improves prose; `WAIT` verdicts only delay.
- Poll-based watcher (default 5 minutes) rather than filesystem events; worst-case latency for an idle tree is about two intervals plus model time (~10 s on 16 CPU cores). Use `--interval`/`--quiet` for faster demos and `autopilot tick` for cron.
- Manual push steps are opt-in (`--push`/`--pr`); autopilot pushing defaults to on (`AUTOPILOT_PUSH=true`) because pushing safely is its job (protected branches mirror to `autosave/<branch>` unless `AUTOPILOT_PUSH_PROTECTED=true`).
- Corpus caps: 60 files, 12 KB per patch, 48 KB total, 2 MB untracked file. The LLM prompt receives at most `LLM_PROMPT_MAX_BYTES` of patches and is told when content was omitted.
- `--pr` needs a GitHub remote (`GITHUB_REMOTE` or `GIT_REMOTE`) and `GITHUB_TOKEN`; otherwise commit + push still happen and the PR failure is recorded on the run.

---

## License

This project is licensed under the **MIT License** — see [`LICENSE`](LICENSE).

Third-party components downloaded by `llm setup` keep their own licenses: the pinned [llama.cpp](https://github.com/ggml-org/llama.cpp) `llama-server` release is MIT, and the `Qwen2.5-Coder-1.5B-Instruct` GGUF model is Apache-2.0.
