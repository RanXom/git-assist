# CLAUDE.md — 02 GitHub Daily Update Assistant

Build a clean, demo-ready mini-hackathon project with a **human-in-the-loop approval gate** and an opt-in **autopilot mode**, implemented in **Go** with a **local llama.cpp** summarizer (no cloud API keys).

Pipeline (manual mode):

`Auth/Session -> Diff Collector (JSON) -> Checks & Secret Scan -> Local Structured Summary (llama.cpp JSON schema) -> SQLite Approval Gate -> Commit / Push / PR`

Autopilot mode wraps the same pipeline in a watch loop: poll every 5 minutes -> quiet-period gate -> same secret/check gates -> AI verdict `COMMIT | SPLIT | WAIT` -> exact-path commits (possibly a stack) -> push (protected branches mirrored to `autosave/<branch>`) -> **escalate to the human approval queue whenever it is unsure or unsafe**.

---

## 1. Core Principles & Non-Negotiables

- **No over-engineering:** one Go codebase (Cobra CLI + Charm terminal UI + embedded `net/http` approval dashboard + SQLite). No Kafka, Temporal, Kubernetes, Docker, daemons, or background services.
- **No API keys, no cloud LLM:** summarization runs on a small local model via `llama-server` (llama.cpp), spawned as a short-lived child process on an ephemeral localhost port. Deterministic heuristic fallback when no engine/model is available (`LLM_MODE=heuristic` works fully offline).
- **Structured output only:** `response_format: json_schema` constrains generation to `UpdateDraft` (manual draft) or `AutoDecision` (autopilot verdict: `COMMIT | SPLIT | WAIT` + planned commits); output is still validated and repaired once before falling back. `recommended_action` / `risk_flags` are advisory; gate-relevant risk is derived deterministically from `VerificationReport`.
- **Fail-safe security:**
  - Never expose GitHub tokens or session secrets in browser prompts, logs, errors, DB rows or LLM payloads.
  - Redact/quarantine secrets (API keys, tokens, private keys, `.env` values, high-entropy strings) **before** anything is persisted or sent to the model; strip lockfiles, binaries, build artifacts and media from the diff.
  - Commit only to a new branch `chore/daily-update-<YYYYMMDD>-<shortsha>`; never push to `main`/`master`; stage exactly the approved paths; open draft PRs only after explicit approval.
  - Enforce `PENDING_APPROVAL -> APPROVED | EDITED | REJECTED` in SQLite; `REJECTED` and `COMMITTED` are terminal.
  - Committing requires `check_passed == true` and no `blocked_reason` (secrets/protected paths), unless `force_override=true` was explicitly passed while `ALLOW_FORCE_OVERRIDE=true` and is recorded in `approval_events`.
- **Autopilot (opt-in, with escalation):** `serve --watch-repo`, `autopilot run` and `autopilot tick` replace manual `git add/commit/push` for a watched repository. Deterministic gates run before the model: secrets/protected paths escalate to the human queue (never auto-commit), failing checks hold, commit failures mark the run `FAILED` and escalate. Auto runs (`mode=auto`) skip `PENDING_APPROVAL` and record an `AUTO_COMMIT` event (actor `autopilot`). Pushes are never forced: protected branches (`AUTOPILOT_PROTECTED_BRANCHES`) are mirrored to `<AUTOPILOT_AUTOSAVE_PREFIX><branch>` on the remote (e.g. `origin/autosave/main`) unless `AUTOPILOT_PUSH_PROTECTED=true` (then they are pushed directly, fast-forward only), other branches are fast-forward pushed to their upstream. Push/PR failures after commit leave the run `COMMITTED` with `error_message`.
- **Idempotency:** runs are keyed by `(repo_path, base_ref, head_sha, diff_fingerprint, policy_version)`; retries never create duplicate runs, commits or PRs. Re-approving a `COMMITTED` run is a no-op.

---

## 2. Tech Stack

- **Runtime:** Go 1.27 (toolchain pinned through `devenv.nix`; `CGO_ENABLED=0` static binary)
- **CLI:** `spf13/cobra` + Charm (`lipgloss`, `bubbletea`, `bubbles`, `huh`)
- **Web / API:** stdlib `net/http` (Go 1.22+ routing) + `html/template` with embedded templates/assets (`embed.FS`)
- **Validation & Schemas:** Go structs + explicit `Validate()` methods; hand-written JSON schema for constrained decoding
- **Database:** SQLite via pure-Go `modernc.org/sqlite` (WAL, `busy_timeout`, `PRAGMA user_version` migrations)
- **LLM engine:** llama.cpp `llama-server` (pinned release `b13718`, per-platform SHA-256) + `Qwen2.5-Coder-1.5B-Instruct` Q4_K_M GGUF (1.12 GB, pinned SHA-256) on CPU; OpenAI-compatible `/v1/chat/completions`
- **Git & GitHub:** local `git` subprocess wrapper + GitHub REST draft-PR client (`net/http`, `X-GitHub-Api-Version: 2026-03-10`)
- **Testing:** `go test ./...` with `httptest` fakes, a compiled fake `llama-server`, temp `git init` repos; zero network required
- **Platforms:** Linux, macOS and Windows — pinned llama.cpp CPU builds for `linux/amd64`, `linux/arm64`, `darwin/arm64`, `windows/amd64`, `windows/arm64`; `checks` runs via `/bin/sh -c` on Unix and `cmd.exe /C` on Windows; `llm setup` extracts `.tar.gz` on Unix and `.zip` on Windows; copy-paste installers live in `scripts/` (`install.ps1` installs under `%LOCALAPPDATA%\git-assist\bin` + user PATH; `install.sh` under `~/.local/bin`); Windows default data dir is `%LOCALAPPDATA%\git-assist` (`os.UserCacheDir`), Unix keeps `~/.local/share/git-assist`. Unit tests target a Unix shell; Windows is verified by the `GOOS=windows go build ./...` cross-compile check.

---

## 3. Repository Structure

```text
git-assist/
├── CLAUDE.md
├── README.md
├── .env.example
├── scripts/install.ps1 · scripts/install.sh  # copy-paste installers: build, install binary, add PATH, llm setup
├── devenv.nix / devenv.yaml / devenv.lock / .envrc
├── go.mod / go.sum
├── cmd/update-assistant/main.go
├── internal/
│   ├── config/config.go          # env settings, defaults, policy version, autopilot settings
│   ├── schema/schema.go          # DiffPayload, VerificationReport, UpdateDraft, validation, fingerprint, JSON schema
│   ├── schema/auto.go            # AutoDecision (COMMIT|SPLIT|WAIT), partition validation, JSON schema
│   ├── store/store.go            # SQLite v2: runs (mode, commits_json), state machine, exec claim, autopilot_state, audit log
│   ├── auth/auth.go              # GitHub token resolution (env / token file), signed UI session cookie
│   ├── gitutil/gitutil.go        # git subprocess runner (no prompts, exit codes, stderr capture)
│   ├── gitcollect/collector.go   # working-tree / staged diff collection, noise filter, caps/truncation
│   ├── scan/scanner.go           # regex/entropy secret redaction, protected-path flags, log redaction
│   ├── checks/runner.go          # /bin/sh check runner with timeout, process-group kill, bounded log tail
│   ├── summarize/
│   │   ├── summarize.go          # Service: external server | managed llama-server | heuristic fallback, policy
│   │   ├── autopilot.go          # DecideAuto: auto_decision prompt, repair retry, heuristic commit fallback
│   │   ├── prompt.go             # bounded prompt builder (diff treated as untrusted data)
│   │   ├── openai.go             # OpenAI-compatible /chat/completions client with json_schema response_format
│   │   ├── heuristic.go          # deterministic offline draft generator
│   │   ├── managed.go            # llama-server child process lifecycle + binary/model discovery
│   │   ├── setup.go              # pinned llama.cpp release + GGUF downloader, SHA-256 verify, extraction
│   │   └── testdata/fakeserver/  # fake llama-server used by tests
│   ├── publish/git.go            # branch, exact-path staging, commit, push, autosave refspec push, remote URL
│   ├── publish/github.go         # GitHub REST draft PR client, remote URL parsing, redaction
│   ├── pipeline/pipeline.go      # prepare -> approve -> execute, drift check, gate, idempotent replay
│   ├── autopilot/                # watch-loop controller: quiescence, deterministic gates, escalation, SPLIT commits, push policy
│   ├── api/                      # JSON endpoints (+ /autopilot) + embedded dashboard (server.go, views.go, templates/, static/)
│   └── cli/                      # cobra commands (incl. autopilot run/tick/status), Charm styling, Huh form, spinner
├── fixtures/sample_diff.json     # offline demo fixture (validated by tests)
└── internal/testutil/            # temp git repo helpers (tests only)
```

Tests live beside their packages (`*_test.go`).

---

## 4. Data Contracts (JSON)

### 4.1 DiffPayload (stored redacted as `diff_json`)
```json
{
  "repo": "local/my-repo",
  "branch": "feature/auth",
  "base_ref": "HEAD",
  "head_sha": "abc1234",
  "files": [
    {"path": "src/app.py", "status": "M", "additions": 18, "deletions": 4, "patch": "@@ -10,4 +10,18 @@ ..."}
  ],
  "truncated": false
}
```
Renames are normalized to `D` (old) + `A` (new). `truncated=true` when file/patch/total caps (or oversized untracked files) cut the payload.

### 4.2 VerificationReport (stored as `verification_json`)
```json
{
  "check_command": "go test ./...",
  "check_passed": true,
  "check_exit_code": 0,
  "check_log_tail": "ok  \tgit-assist/internal/scan\t0.005s",
  "secrets_found": 0,
  "redacted_paths": [],
  "blocked_reason": null
}
```
`blocked_reason` is set for redacted secrets and protected-path changes (`.env`, `*.pem`, `*.key`, `id_rsa`, credential files; `.env.example` etc. are allowed). A run is **blocking** when `check_passed` is false (and a command ran) or `blocked_reason` is non-null.

### 4.3 UpdateDraft (stored as `draft_json`)
```json
{
  "commit_message": "feat(auth): add session cookie refresh and guard",
  "pr_title": "Daily Update: Auth session guard & tests",
  "summary_bullets": ["Added refresh check before token expiry", "Updated unit tests for expired sessions"],
  "risk_flags": [],
  "recommended_action": "READY_FOR_APPROVAL"
}
```
`recommended_action` ∈ `READY_FOR_APPROVAL | NEEDS_REVIEW | BLOCK`. Pipeline-added deterministic flags: `FALLBACK_SUMMARY`, `SECRETS_REDACTED`, `CHECKS_FAILED`, `PROTECTED_PATH_CHANGED`, `DIFF_TRUNCATED`, `NO_CHECK_CONFIGURED`.

### 4.4 AutoDecision (autopilot planner, llama.cpp `auto_decision` JSON schema)
```json
{
  "verdict": "SPLIT",
  "reason": "an auth feature and its documentation",
  "commits": [
    {"message": "feat(auth): activate session guard", "files": ["src/auth.go", "tests/auth_test.go"]},
    {"message": "docs: document the session guard", "files": ["README.md"]}
  ]
}
```
`verdict` ∈ `COMMIT | SPLIT | WAIT`. `WAIT` must have empty `commits`. `COMMIT` is exactly one commit covering every changed file. `SPLIT` is a partition of every changed file into 2–8 commits (no duplicates, no unknown files). Auto runs store the executed commits as `commits_json`: `[{message, sha, files[]}]` oldest→newest (tip in `commit_sha`).

---

## 5. SQLite State Machine & Persistence

Schema version 2 (`PRAGMA user_version`, migrations v1→v2 applied idempotently; existing v1 databases are upgraded in place).

Table `update_runs`:
`id` (UUID PK), `idempotency_key` (UNIQUE), `repo_path`, `branch` (source branch while preparing; commit branch after success), `status`, `mode` (`manual` \| `auto`, default `manual`), `diff_fingerprint`, `staged` (0/1), `diff_json`, `verification_json`, `draft_json`, `commits_json` (auto runs: executed commits), `final_commit_message`, `commit_sha`, `pr_url`, `error_message`, `exec_lock` (execution claim timestamp), `created_at`, `updated_at` (ISO-8601 UTC ms).

Table `approval_events`:
`id` (INTEGER PK AUTOINCREMENT), `run_id` (FK), `action` (`APPROVE | EDIT_AND_APPROVE | REJECT | AUTO_COMMIT`), `actor` (`autopilot` for auto commits), `note` (nullable; auto notes carry `verdict=…`, reason, commit count, push target), `created_at`.

Table `autopilot_state` (per repository, PK `repo_path`):
`paused`, `last_tick_at`, `last_fingerprint`, `stable_since`, `cycles_seen`, `wait_streak`, `last_verdict`, `last_reason`, `last_error`, `last_run_id`, `last_commit_sha`, `last_commit_at`, `escalated_fingerprint`, `updated_at`.

Rules:
- `prepare` walks `COLLECTED -> SCANNED -> SUMMARIZED -> PENDING_APPROVAL`; the raw (unredacted) diff is never written to the DB.
- `REJECTED` and `COMMITTED` are terminal.
- `APPROVED`/`EDITED` are only reachable from `PENDING_APPROVAL`; the transition and its event are one transaction.
- Execution is claimed atomically (`exec_lock`, 5-minute stale takeover) so concurrent approvals commit exactly once; a `COMMITTED` replay returns the stored result.
- Before commit: drift check (re-collect + fingerprint compare), HEAD check, target-branch existence check, exact-path staging (+ staged-set equality check), commit. Failures before commit → `FAILED` (retryable by re-running `prepare` on the identical diff).
- Failures after commit (push/PR) → `COMMITTED` with an explanatory `error_message`.
- Blocking reports require a recorded `force_override=true` event and `ALLOW_FORCE_OVERRIDE=true`.
- Auto path: auto runs (`mode=auto`, idempotency key includes `"auto"`) walk `COLLECTED -> SCANNED -> SUMMARIZED -> COMMITTED` via `CompleteAutoRun` (single transaction: status, branch, tip `commit_sha`, `commits_json`, final message, optional push-failure note + `AUTO_COMMIT` event). `FailAutoRun` marks pre-commit failures `FAILED`; the next eligible cycle reuses the same FAILED row. Escalation and commit failures create/route to a normal `PENDING_APPROVAL` run with `mode=auto` (idempotency key = the manual key), which then goes through the standard gate.
- Autopilot state: a snapshot becomes eligible only when its fingerprint is unchanged for `quiet_seconds` (`stable_since`, `cycles_seen`). `escalated_fingerprint` prevents re-escalating the same snapshot until the human decides or the code changes. `paused` is persisted and survives restarts.

---

## 6. Interfaces

### CLI (`update-assistant`)
- `prepare --repo <path> [--staged] [--check "cmd"]` — collect, scan, check, summarize → `PENDING_APPROVAL`; prints `run_id` and draft. `--check ""` skips checks; without `--check` uses `DEFAULT_CHECK_COMMAND`.
- `status [--run-id <id-or-unique-prefix>] [--limit N]` — run detail (verification, diff table, draft, outcome, audit trail) or the recent queue.
- `approve --run-id <id> [--message "..."] [--push] [--pr] [--force-override] [--note "..."] [--yes]` — interactive Huh review form on a TTY; non-interactive with `--yes` / `--message` / piped stdio. `--pr` implies `--push`.
- `reject --run-id <id> [--reason "..."] [--actor ...]`
- `serve [--host 127.0.0.1] [--port 8000] [--watch-repo <path> --interval <dur> --quiet <dur> --push|--push=false --push-protected --check "cmd"]` — JSON API + approval dashboard; with `--watch-repo` the same process runs the autopilot watcher.
- `autopilot run --repo <path> [--interval <dur>] [--quiet <dur>] [--push|--push=false] [--push-protected] [--check "cmd"]` — headless watch loop (foreground, one styled line per cycle).
- `autopilot tick --repo <path> [same flags]` — run exactly one cycle (cron/systemd friendly; quiet timing is persisted across invocations).
- `autopilot status --repo <path>` — configuration + persisted state panel.
- `llm setup [--force]` — download pinned `llama-server` + GGUF (SHA-256 verified) into `$APP_DATA_DIR/{bin,models}`.

### HTTP endpoints
- `GET /health`
- `POST /runs/prepare` — `{"repo_path": "...", "staged": false}` (rejects `check_command`; uses `DEFAULT_CHECK_COMMAND`)
- `GET /runs[?status=...&limit=N]` — slim list DTOs (`mode` included)
- `GET /runs/{run_id}` — full run DTO + events (+ `commits` for auto runs; accepts unique id prefixes)
- `POST /runs/{run_id}/approve` — `{"edited_commit_message"?, "push"?, "open_draft_pr"?, "force_override"?, "note"?, "actor"?}`
- `POST /runs/{run_id}/reject` — `{"reason"?, "actor"?}`
- `GET /autopilot` — `{"autopilot": {…status…}, "recent_runs": [slim auto run DTOs]}` (`404 autopilot_not_enabled` without `--watch-repo`)
- `POST /autopilot/tick` — `{}` → run one cycle now; returns `{"autopilot": …, "result": {action, verdict, reason, run_id, commits, commit_shas, pushed_to, push_error}}`
- `POST /autopilot/pause` / `POST /autopilot/resume` — persist the pause flag; return `{"autopilot": …}`
- `GET /` — HTML approval queue (autopilot strip when watching; pending cards with diff stats/patches, verification, editable commit message, push/PR/override toggles, approve/reject; history table with `AUTO` badges and per-commit lines; auto-refresh poll)
- `GET /static/*` — embedded CSS/JS
- POST endpoints require `Content-Type: application/json`; errors are `{"error": code, "message": "..."}` with 400/404/409/415 mapping.

---

## 7. Environment Variables (`.env.example`)

```ini
APP_DB_PATH=./data/assistant.db
#APP_DATA_DIR=                        # default ~/.local/share/git-assist on Linux/macOS, %LOCALAPPDATA%\git-assist on Windows (engine, model, logs)
SESSION_SECRET=change-me-in-dev
DEFAULT_CHECK_COMMAND=
CHECK_TIMEOUT_SECONDS=120
LLM_MODE=auto                         # auto | server | heuristic
#LLM_BASE_URL=                        # any OpenAI-compatible server; skips managed llama-server
LLM_MODEL=qwen2.5-coder-1.5b-instruct
#LLM_MODEL_PATH=                      # default $APP_DATA_DIR/models/qwen2.5-coder-1.5b-instruct-q4_k_m.gguf
#LLAMA_SERVER_BIN=                    # default auto-detected in $APP_DATA_DIR/bin/*/llama-server or PATH
LLM_TIMEOUT_SECONDS=120
LLM_CTX=8192
LLM_MAX_TOKENS=400
LLM_PROMPT_MAX_BYTES=14000
GITHUB_TOKEN=                         # only for --pr; never logged/stored/prompted
GITHUB_DEFAULT_BASE_BRANCH=main
GITHUB_API_VERSION=2026-03-10
#GITHUB_API_BASE=https://api.github.com
#GIT_REMOTE=origin                    # push target
#GITHUB_REMOTE=                       # remote whose URL identifies the GitHub repo (default: GIT_REMOTE)
ALLOW_FORCE_OVERRIDE=false
AUTOPILOT_INTERVAL_SECONDS=300
AUTOPILOT_QUIET_SECONDS=120
AUTOPILOT_PUSH=true
AUTOPILOT_PUSH_PROTECTED=false
AUTOPILOT_REQUIRE_CHECKS=true
AUTOPILOT_AUTOSAVE_PREFIX=autosave/
AUTOPILOT_PROTECTED_BRANCHES=main,master
AUTOPILOT_ESCALATE_AFTER_CYCLES=3
AUTOPILOT_MIN_CHANGED_LINES=0
```

Autopilot semantics: cycle = collect → quiet-period gate (fingerprint unchanged for `AUTOPILOT_QUIET_SECONDS`) → secrets/protected paths escalate → min-changed-lines hold → checks hold (escalate after `AUTOPILOT_ESCALATE_AFTER_CYCLES` stable cycles) → AI `COMMIT|SPLIT|WAIT` decision (repair once, heuristic fallback) → exact-path commits per cluster → push (non-protected branches fast-forward to upstream; protected branches mirrored to `<AUTOPILOT_AUTOSAVE_PREFIX><branch>`, or pushed directly when `AUTOPILOT_PUSH_PROTECTED=true`; never forced) → `COMMITTED` + `AUTO_COMMIT` event + state reset. WAIT verdicts/model errors escalate after N consecutive waits; auto commit failures mark the run `FAILED` and escalate the snapshot to `PENDING_APPROVAL`.

---

## 8. Build Passes (completed)

1. **Skeleton & contracts:** devenv toolchain, module, config, schema, SQLite store, auth, fixture.
2. **Ingestion & safety:** git collector, scanner, check runner + tests.
3. **Local summarizer:** OpenAI-compatible client, managed llama-server, heuristic fallback, pinned setup + tests.
4. **Gate & publisher:** git publisher, GitHub PR client, pipeline, API + dashboard, CLI (Cobra/Charm/Huh/Bubble Tea).
5. **Verification & docs:** unit + integration tests, real-model smoke test, README, this spec.
6. **Autopilot (characteristic mode):** schema v2 (`mode`, `commits_json`, `autopilot_state`), `AutoDecision` planner (`DecideAuto`), watch-loop controller (`internal/autopilot`: quiet period, deterministic gates, `COMMIT`/`SPLIT` stacks, escalation, autosave mirror push, pause/resume, commit-failure recovery), `/autopilot*` endpoints, dashboard strip + AUTO/escalation badges, `autopilot run|tick|status` CLI, `serve --watch-repo`, tests (including a live real-model run: auto commit + push to `autosave/main`, SPLIT of two features into two commits, secret escalation).

## 9. Definition of Done

- `go test ./...` passes offline (no network, no real model, no real GitHub calls).
- `prepare` on a repo containing a fake secret redacts it before the summarizer is invoked and before it reaches SQLite; approval is blocked unless explicitly overridden.
- `approve` commits on `chore/daily-update-*` (never on `main`), stages only approved paths, and records failures (`checks failed`, drift, etc.) without committing.
- The dashboard at `/` lists pending runs, lets a human edit the commit message, approve/commit or reject, and reflects SQLite state (`PENDING_APPROVAL → COMMITTED | EDITED | REJECTED`) with an audit trail.
- Autopilot (`serve --watch-repo` / `autopilot run|tick`): stable changes are auto-committed (single `COMMIT` or stacked `SPLIT` commits) and pushed — protected branches mirrored to `autosave/<branch>`, never to the protected ref itself; secrets, failing checks (after N cycles), WAIT verdicts and commit failures escalate to the `PENDING_APPROVAL` queue instead of committing; state/pause persist in SQLite; the dashboard strip and `/autopilot*` endpoints expose and control the loop; every auto commit is an audited `mode=auto` run with an `AUTO_COMMIT` event and `commits_json`.
