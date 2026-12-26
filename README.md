# git-assist — GitHub Daily Update Assistant

A local git copilot with **two modes** sharing one pipeline:

- **Manual (human-in-the-loop):** reads your working-tree changes, redacts secrets, runs your checks, drafts a commit message and PR summary with a **small local model running on CPU** (llama.cpp, no API keys), and then **stops**. Nothing is committed, pushed, or opened as a PR until a human approves it — in the terminal or in the browser dashboard.
- **Autopilot (you code, it commits):** runs as a server or watcher inside a repository, checks for changes on an interval (default **every 5 minutes**), waits for the work to settle, runs the same secret/check gates and asks the model whether the changes look like one finished change (`COMMIT`), a finished feature next to another one (`SPLIT`), or still work-in-progress (`WAIT`) — then stages the exact files, commits (possibly as several atomic commits) and pushes. Anything unsafe or unfinished is **escalated to the human approval queue** instead of being committed.

```text
 local repo ──► diff collector ──► secret scanner ──► check runner ──► local summarizer ──► PENDING_APPROVAL
 (worktree /     noise filter      redact + protected  timeout + log    llama-server           │ SQLite
  index)         caps/truncate     path flags          tail              (JSON schema)          ▼
                                                                                      human approves (CLI / web / API)
 COMMITTED ◄── commit on chore/daily-update-* ◄── drift check ◄── gate: checks + secrets + force_override
     │
     └─► optional: push branch + open draft PR (GitHub REST)
```

## Highlights

- **Single static Go binary** — CLI (Cobra + Charm), HTTP API, and embedded browser dashboard share one SQLite file. No Node, no build step, no daemon.
- **Local AI without the weight** — pinned llama.cpp `llama-server` release (24 MB CPU build) + `Qwen2.5-Coder-1.5B-Instruct` Q4_K_M GGUF (1.12 GB), both SHA-256 verified. The server is spawned per command on an ephemeral localhost port and stopped when done. Any OpenAI-compatible local server (llamafile, LM Studio, vLLM, remote `LLM_BASE_URL`) also works.
- **Works offline** — `LLM_MODE=heuristic` produces a deterministic draft with no model at all; the whole test suite runs without network.
- **Fail-safe gate** — secrets are redacted before anything is stored or sent to the model; `.env`/keys/protected paths and failed checks block commit unless `ALLOW_FORCE_OVERRIDE=true` and an explicit override is recorded in the audit log.
- **Idempotent + drift-safe** — prepare is keyed by `(repo, base_ref, head_sha, diff_fingerprint, policy_version)`; approve re-collects the diff and refuses if the working tree changed since review; double-approve commits exactly once.
- **Never touches main** — commits land on `chore/daily-update-<YYYYMMDD>-<shortsha>`, stage exactly the approved paths, and only after a recorded `APPROVE` / `EDIT_AND_APPROVE` event.
- **Autopilot mode (opt-in)** — `serve --watch-repo <path>` or `autopilot run/tick` replaces manual `git add / commit / push`: quiet-period detection, deterministic secret/check gates, AI `COMMIT` / `SPLIT` / `WAIT` verdicts with multi-commit stacking, protected branches mirrored to `autosave/<branch>` on the remote, and automatic escalation to the human queue whenever it is unsure or unsafe. Every autonomous commit is an audited run with an `AUTO_COMMIT` event.

## Quickstart

Requires [devenv](https://devenv.sh) (Nix) — everything else (Go, git, curl, jq, gopls) comes from `devenv.nix`.

```bash
# 1) build the binary and download the pinned engine + model (one-time, ~1.1 GB, verifies SHA-256)
devenv shell -- bash -c 'build && ./bin/update-assistant llm setup'

# 2) collect, scan, check and draft an update for your repo -> PENDING_APPROVAL
./bin/update-assistant prepare --repo <path-to-your-repo> --check "go test ./..."

# 3) open the approval gate and approve / edit / reject in the browser
./bin/update-assistant serve          # http://127.0.0.1:8000
```

Prefer the terminal? Everything the dashboard does is also on the CLI:

```bash
./bin/update-assistant status --run-id <run-id-or-prefix>
./bin/update-assistant approve --run-id <run-id>          # interactive Huh review form
./bin/update-assistant approve --run-id <run-id> --yes --push --pr
./bin/update-assistant reject --run-id <run-id> --reason "not today"
```

No model yet or offline demo? `LLM_MODE=heuristic ./bin/update-assistant prepare ...` (or export `LLM_MODE=heuristic`). Set `--check ""` to skip checks.

Without devenv you only need Go 1.22+ (`go build -o bin/update-assistant ./cmd/update-assistant`) and git.

### Autopilot quickstart

```bash
# watch a repo from the dashboard server: cycle every 5m, commit after 2m of quiet, push after commit
./bin/update-assistant serve --watch-repo <path> --interval 5m --quiet 2m --push

# …or run the watcher headless; `tick` runs exactly one cycle (cron/systemd friendly)
./bin/update-assistant autopilot run  --repo <path> --push
./bin/update-assistant autopilot tick --repo <path> --quiet 0 --push
./bin/update-assistant autopilot status --repo <path>
```

Edit files and leave them alone: the watcher logs `IDLE → WAIT (quiet) → COMMIT / SPLIT → pushed` and the dashboard's Autopilot strip updates live. Use **Run cycle now** in the browser (or `POST /autopilot/tick`) to force a cycle during a demo without waiting for the interval. For a fast demo run, shorten the timers: `--interval 10s --quiet 5s`.

## How it works

1. **Collect** — `git diff HEAD` (working tree, tracked files) + untracked files, or index-only with `--staged`. Lockfiles, `node_modules/`, `vendor/`, `dist/`, binaries, media, minified bundles and oversized files are stripped; patches are capped; `truncated=true` when anything is cut. Renames are normalized to delete+add. Merge/rebase in progress, detached HEAD, unborn HEAD and empty diffs are rejected with clear errors.
2. **Scan** — GitHub/AWS/Google/OpenAI/Slack/npm tokens, JWTs, private-key blocks, URL passwords, generic `key = "literal"` assignments, and high-entropy tokens (24+ chars, entropy ≥ 4.5, excluding hex digests/identifiers/paths). Every hit becomes `[REDACTED:<rule>]` in memory *before* storage or summarization; check log tails are redacted too. Protected paths (`.env*` except examples, `*.pem`, `*.key`, `id_rsa*`, credential files, …) are flagged even without a pattern match.
3. **Check** — runs the check command via `/bin/sh -c` with a timeout and process-group kill, keeping a redacted 4 KB tail. A failed check does not fail `prepare`: it goes to `PENDING_APPROVAL` as a blocking condition.
4. **Summarize** — `UpdateDraft` JSON is produced with `response_format: json_schema` through an OpenAI-compatible `/chat/completions` call:
   - `LLM_BASE_URL` set → that server;
   - otherwise → managed `llama-server` child process (CPU, `-c 8192`, `-np 1`, `--no-webui`), alias `LLM_MODEL`;
   - otherwise / on any failure after one repair retry → deterministic `heuristic` draft flagged `FALLBACK_SUMMARY`.
   Deterministic policy then layers on `CHECKS_FAILED`, `SECRETS_REDACTED`, `PROTECTED_PATH_CHANGED`, `DIFF_TRUNCATED`, `NO_CHECK_CONFIGURED` and escalates `recommended_action` (secrets force `BLOCK`; the model never decides the gate).
5. **Approve** — `PENDING_APPROVAL → APPROVED` (or `EDITED` when the message was changed). `REJECTED` is terminal. The gate rejects approval when checks failed or secrets/protected paths were flagged, unless `force_override=true` is passed with `ALLOW_FORCE_OVERRIDE=true`; the override is recorded in the event note.
6. **Execute** — atomically claims the run (`exec_lock`), re-collects the diff and compares fingerprints (also HEAD and branch), creates `chore/daily-update-<YYYYMMDD>-<shortsha>`, stages **exactly** the approved paths (staged-only runs commit the reviewed index as-is), verifies the staged file set matches, commits with the approved message. A failure before commit → `FAILED` (re-run `prepare` on the same diff to retry). Push/PR failures after commit leave the run `COMMITTED` with an explanatory `error_message`.

### State machine

```text
COLLECTED ─► SCANNED ─► SUMMARIZED ─► PENDING_APPROVAL ─┬─► APPROVED ─┐
   (prepare stages, intermediate)                        ├─► EDITED ───┼─► COMMITTED
                                                         └─► REJECTED   └─► FAILED (pre-commit)
COMMITTED / REJECTED are terminal. FAILED is retryable by re-preparing the identical diff.

Autopilot runs (mode=auto) skip PENDING_APPROVAL:
   COLLECTED ─► SCANNED ─► SUMMARIZED ─► COMMITTED   (AUTO_COMMIT event, actor "autopilot")
Anything held by the gates is escalated as a normal PENDING_APPROVAL run marked "AUTOPILOT ESCALATION"
(mode=auto) and continues through the state machine above.
```

### Safety properties

| Concern | Mitigation |
|---|---|
| Secret reaches model / DB / UI | Redacted in memory before any persistence or prompt; DB bytes verified in tests to not contain the raw secret |
| Secret would be committed | Scan blocks approval; force override only when env-enabled and logged in `approval_events` |
| Unrelated files swept into commit | Only payload paths are staged (`git add -A -- <paths>`); staged file set verified against the approved set |
| Working tree changed after review | Re-collect + fingerprint compare at execution; mismatch → FAILED, nothing committed |
| Double approve / concurrent approvers | Single conditional state transition + atomic execution claim; replay of a COMMITTED run is a no-op |
| Pushing to main | Always a new `chore/daily-update-*` branch; existing branch name → FAILED |
| Prompt injection via diff | Diff wrapped in `<diff>` data markers + system instruction; JSON-schema-constrained output; human gate; deterministic risk flags |
| Token leakage | PAT only read at push/PR time, sent only in `Authorization`; never logged, stored, or included in prompts/errors |
| Stale/broken engine | One repair retry, then heuristic fallback flagged `FALLBACK_SUMMARY` |
| Autopilot committing something unsafe | Deterministic gates run **before** the model is asked: secrets/protected paths escalate to the human queue, failing checks hold, commit failures mark the run `FAILED` and escalate |
| Autopilot pushing to main | Protected branches are never pushed: commits stay on the local branch and are mirrored to `autosave/<branch>` on the remote (`origin/main` untouched); non-protected branches are fast-forward pushed; never `--force` |
| Autopilot committing mid-edit code | Quiet period (fingerprint unchanged across cycles) + checks + AI `WAIT` verdict; persistent `WAIT` / failing checks escalate after N cycles instead of looping forever |
| Duplicate auto commits | Auto runs use their own idempotency key (`…policy_version + "auto"`); a FAILED auto run for the same snapshot is reused on retry, a COMMITTED snapshot is never re-committed |
| Auto-commit details | Each auto run stores `commits_json` (`[{message, sha, files}]`), an `AUTO_COMMIT` event, and reuses the redacted diff, verification report and draft |

## Autopilot — you code, it commits

```text
              ┌──────────────────────── every AUTOPILOT_INTERVAL_SECONDS (default 5m) ─────────────────────────┐
              ▼                                                                                                    │
 collect worktree ─► changed? ──no──► IDLE                                                                         │
        │ yes                                                                                                      │
        ▼                                                                                                          │
 fingerprint unchanged for AUTOPILOT_QUIET_SECONDS (default 2m)? ──no──► WAIT ("waiting for quiet period")         │
        │ yes                                                                                                      │
        ├─► secrets / protected path? ──yes──► HOLD → escalate to PENDING_APPROVAL (never auto-committed)         │
        ├─► changed lines < AUTOPILOT_MIN_CHANGED_LINES? ──yes──► WAIT                                            │
        ├─► checks failing (AUTOPILOT_REQUIRE_CHECKS)? ──yes──► WAIT → escalate after AUTOPILOT_ESCALATE_AFTER_CYCLES
        ▼                                                                                                          │
 local model verdict (JSON schema): COMMIT | SPLIT | WAIT                                                          │
        │ WAIT ──► WAIT (escalate after N consecutive WAITs)                                                        │
        ▼ COMMIT / SPLIT                                                                                           │
 stage exact planned paths per commit → verify staged set → git commit (1..8 commits, possibly a stack)            │
        ▼                                                                                                          │
 push: protected branch → origin/autosave/<branch> · other branch → fast-forward upstream · failure recorded       │
        ▼                                                                                                          │
 COMMITTED (run mode=auto, AUTO_COMMIT event) + autopilot state saved ─────────────────────────────────────────────┘
```

Each cycle (`internal/autopilot`):

1. **Collect** the working tree with the normal collector (noise filtered, caps applied; secrets are not yet redacted at this step).
2. **Quiet-period gate** — a snapshot becomes eligible only when its fingerprint has stayed identical for `AUTOPILOT_QUIET_SECONDS` across cycles. First sighting is always `WAIT`; with the 5-minute default poll that means "unchanged for one full interval".
3. **Deterministic gates first** (never trusted to the model): merge/rebase in progress, detached or unborn HEAD → `WAIT` with the reason; secrets or protected paths → escalation; optional minimum changed lines; failing check command → `WAIT` (escalation after `AUTOPILOT_ESCALATE_AFTER_CYCLES` stable cycles).
4. **AI verdict** — `AutoDecision` JSON via `response_format: json_schema` (same local model; the subjects of recent autopilot commits are included as context so continuations are recognizable):

   ```json
   {"verdict": "SPLIT", "reason": "an auth feature and its documentation",
    "commits": [
      {"message": "feat(auth): activate session guard", "files": ["src/auth.go", "tests/auth_test.go"]},
      {"message": "docs: document the session guard", "files": ["README.md"]}]}
   ```
   - `COMMIT` — one complete logical change → exactly one commit covering every changed file.
   - `SPLIT` — finished feature A plus another feature, or docs/tests that belong separately → a partition of **all** changed files into separate commits: *"I changed five files and it feels like two features"* becomes two clean commits.
   - `WAIT` — looks mid-edit (TODOs, half a refactor, broken tests) → nothing is committed; repeated `WAIT`s escalate to the human queue.
   - Validation is strict (every changed file exactly once, valid messages, 1–8 commits, no unknown files); one repair retry, then the heuristic fallback (`COMMIT` with the deterministic message), so autopilot still works offline with `LLM_MODE=heuristic`.
5. **Execute** — per planned commit: `git add -A -- <its files>` → verify the staged set equals that commit's plan → `git commit -m <message>`. Nothing else in the working tree is ever staged. HEAD must still match the collected snapshot.
6. **Push** (when enabled) — never forced, never rewrites pushed history:
   - branch **not** protected → `git push -u <remote> <branch>` (fast-forward to the branch's upstream);
   - branch **protected** (`AUTOPILOT_PROTECTED_BRANCHES`, default `main,master`) → the local branch still gets the commits, but the push is mirrored to `refs/heads/<AUTOPILOT_AUTOSAVE_PREFIX><branch>` (default `origin/autosave/main`), leaving `origin/main` untouched;
   - a push failure leaves the run `COMMITTED` with an explanatory `error_message`; commits are never rolled back.
7. **Audit + state** — the run is stored like any other (`mode=auto`, redacted diff, verification report, draft, `commits_json`, `commit_sha` = tip) with an `AUTO_COMMIT` event (actor `autopilot`; note carries `verdict=…`, reason, commit count, push target). Per-repo state (last verdict/reason, quiet timer, escalation fingerprint, pause flag, last commit, last error) lives in the `autopilot_state` table.

### Escalation: when autopilot asks a human instead

| Situation | Result |
|---|---|
| Secrets or a protected path in the change | **HOLD → escalate** to `PENDING_APPROVAL` (run `mode=auto`, shown as `AUTOPILOT ESCALATION` with the redaction notes). Never auto-committed; approval stays blocked unless force-overridden. |
| Check command failing | `WAIT` with the failure reason visible in the dashboard; after `AUTOPILOT_ESCALATE_AFTER_CYCLES` stable cycles → escalate to the queue (`CHECKS_FAILED`). |
| AI verdict `WAIT`, model error or invalid decision | `WAIT`; after N consecutive waits → escalate to the queue. |
| Auto commit fails (hook rejects, missing git identity, …) | Auto run marked `FAILED` with the git error; the same snapshot is escalated to the queue so a human can fix the cause and approve through the normal path. |
| Same snapshot already escalated | Further cycles `WAIT` ("awaiting human decision in the approval queue (run …)") until the human commits/rejects or the code changes. |
| New change after a clean state | Quiet timer restarts; the previous escalation fingerprint is forgotten. |
| Push fails | Run stays `COMMITTED` with an explanatory `error_message`; no retry loop, no force. |
| Clean repository | `IDLE` (state keeps the last commit and verdict). |

### Controlling autopilot

- **CLI:** `serve --watch-repo <path>` (dashboard + watcher in one process), or `autopilot run` (headless foreground), `autopilot tick` (one cycle — what cron/systemd timers call; quiet timing is persisted so separate ticks behave like the loop), `autopilot status`.
- **API:** `GET /autopilot` → configuration + persisted state + recent auto runs; `POST /autopilot/tick` → run one cycle now and return its result; `POST /autopilot/pause` / `POST /autopilot/resume` (persisted; pause survives restarts).
- **Dashboard:** an Autopilot strip above the queue — WATCHING/PAUSED badge, watched repo, interval/quiet/push/checks settings, last verdict + reason, last tick, last autopilot commit, **Run cycle now** and **Pause/Resume** buttons. Auto runs appear in History with an `AUTO` badge and their commit list; escalations appear as pending cards with an `AUTOPILOT ESCALATION` badge and go through the normal edit/approve/reject form.

### Push policy at a glance

| Current branch | Local behaviour | Remote behaviour |
|---|---|---|
| `main` / `master` (or any `AUTOPILOT_PROTECTED_BRANCHES`) | commits land on the local branch as usual | mirrored to `<GIT_REMOTE>/<AUTOPILOT_AUTOSAVE_PREFIX><branch>` (`origin/autosave/main`); remote `main` is never touched |
| any other branch | commits land on the branch | fast-forward `git push -u <GIT_REMOTE> <branch>` |
| `--push=false` / `AUTOPILOT_PUSH=false` | commits only | nothing |

The autosave branch is an ordinary branch on the remote: open a draft PR from `autosave/main` into `main` whenever the batch is ready. There is no force-push path anywhere in autopilot.

## CLI reference

| Command | Flags |
|---|---|
| `prepare` | `--repo <path>` (default `.`), `--staged`, `--check "cmd"` (override `DEFAULT_CHECK_COMMAND`; `--check ""` skips) |
| `status` | `--run-id <id-or-unique-prefix>` (omit to list recent runs), `--limit N` |
| `approve` | `--run-id <id>` (required), `--message "..."` (records `EDIT_AND_APPROVE`), `--push`, `--pr` (implies push), `--force-override`, `--note "..."`, `--yes` |
| `reject` | `--run-id <id>` (required), `--reason "..."`, `--actor` |
| `serve` | `--host 127.0.0.1`, `--port 8000`; with `--watch-repo <path>`: `--interval <dur>`, `--quiet <dur>`, `--push` (`--push=false` disables), `--check "cmd"` |
| `autopilot run` | `--repo <path>`, `--interval <dur>`, `--quiet <dur>`, `--push` / `--push=false`, `--check "cmd"` |
| `autopilot tick` | same flags as `run`; executes a single cycle and prints its outcome (`IDLE` / `WAIT` / `COMMIT` / `SPLIT` / `ESCALATE` / `PAUSED`) |
| `autopilot status` | `--repo <path>` — configuration + persisted state |
| `llm setup` | `--force` (re-download even if present) |

On a TTY, `approve` opens an interactive Huh form (editable commit message, push/PR toggles, blocking acknowledgement, final confirm). Piped/`--yes`/`--message` invocations run non-interactively. `prepare`/`approve` show a Bubble Tea progress spinner on a TTY; `autopilot run` and `serve --watch-repo` print one styled line per cycle (plus `LOG_LEVEL=debug` diagnostics). `autopilot tick` prints a result panel; `autopilot status` a state panel.

## HTTP API

```bash
curl -s localhost:8000/health
curl -s -X POST localhost:8000/runs/prepare -H 'Content-Type: application/json' \
  -d '{"repo_path":"/path/to/repo"}'
curl -s localhost:8000/runs
curl -s localhost:8000/runs/<run_id>
curl -s -X POST localhost:8000/runs/<run_id>/approve -H 'Content-Type: application/json' \
  -d '{"push":true,"open_draft_pr":true,"edited_commit_message":"feat: ...","note":"lgtm"}'
curl -s -X POST localhost:8000/runs/<run_id>/reject -H 'Content-Type: application/json' \
  -d '{"reason":"not ready"}'

# autopilot (available when serve was started with --watch-repo)
curl -s localhost:8000/autopilot
curl -s -X POST localhost:8000/autopilot/tick   -H 'Content-Type: application/json' -d '{}'
curl -s -X POST localhost:8000/autopilot/pause  -H 'Content-Type: application/json' -d '{}'
curl -s -X POST localhost:8000/autopilot/resume -H 'Content-Type: application/json' -d '{}'
```

- POST endpoints require `Content-Type: application/json` (415 otherwise). `check_command` is not accepted over HTTP (commands come from `DEFAULT_CHECK_COMMAND` or the CLI) — the API can't be used to run arbitrary commands beyond what's already configured.
- Errors: `{"error": "<code>", "message": "..."}` — `bad_request` 400, `not_found` 404, `invalid_state` / `blocked` / `force_override_disabled` / `execution_in_progress` / `working_tree_changed` 409, `unsupported_media_type` 415. Autopilot endpoints without `--watch-repo` answer `404 autopilot_not_enabled`.
- Approve responses include `already_done` when the run was already committed; `run_id` arguments accept a unique prefix.
- `GET /autopilot` → `{"autopilot": {…}, "recent_runs": [slim run DTOs with mode=auto]}` (`paused`, `interval_seconds`, `quiet_seconds`, `push`, `require_checks`, `protected_branches`, `autosave_prefix`, `escalate_after_cycles`, `min_changed_lines`, `last_tick_at`, `last_verdict`, `last_reason`, `last_error`, `last_run_id`, `last_commit_sha`, `last_commit_at`, `cycles_seen`, `escalated`).
- `POST /autopilot/tick` → `{"autopilot": …status…, "result": {"action": "idle|wait|committed|escalated|paused", "verdict": "IDLE|WAIT|COMMIT|SPLIT|ESCALATE|PAUSED", "reason": "…", "run_id": "…", "commits": 2, "commit_shas": ["…"], "pushed_to": "origin/autosave/main", "push_error": "…"}}`. `pause`/`resume` → `{"autopilot": …status…}`.
- Run DTOs include `mode` (`manual` \| `auto`); auto runs add `commits` (`[{message, sha, files}]`) in the detail DTO and list their commits in the dashboard history.
- `GET /` renders the embedded dashboard: autopilot strip (when watching), pending cards with per-file stats and collapsible redacted patches, verification panel, risk flags, editable commit message, push / draft-PR / force-override toggles, approve & reject buttons, and a history table. It polls the pending queue every 5 s and reloads only when the pending set changes and the form isn't being edited.

## Local LLM

- **Engine:** llama.cpp release `b13718` CPU build for `linux/amd64`, `linux/arm64`, `darwin/arm64`, `windows/amd64`, `windows/arm64` — 16–28 MB archives with pinned SHA-256.
- **Model:** [`Qwen/Qwen2.5-Coder-1.5B-Instruct-GGUF`](https://huggingface.co/Qwen/Qwen2.5-Coder-1.5B-Instruct-GGUF) `q4_k_m` (1.12 GB, Apache-2.0), pinned SHA-256. Chosen because it is code-aware and a *non-thinking* model (no reasoning tokens to burn CPU time on).
- **Runtime:** `llama-server -m <gguf> --host 127.0.0.1 --port <free> --alias <model> -c 8192 -np 1 --no-webui --jinja`, logs in `$APP_DATA_DIR/logs/llama-server.log`, terminated on process exit. On a 16-core CPU a small diff summarizes in roughly 10–15 s including model load.
- **Structured output:** `response_format: {type: "json_schema", json_schema: {name: "update_draft" | "auto_decision", schema: ...}}`; semantic validation failure triggers one repair turn, then fallback. Autopilot verdicts use the `auto_decision` schema (`internal/summarize/autopilot.go`).
- **Modes:** `LLM_MODE=auto` (default: external URL → managed server → heuristic), `server` (require `LLM_BASE_URL`, surface errors), `heuristic` (offline, deterministic).
- **Swap models:** point `LLM_MODEL_PATH` at any GGUF and set `LLM_MODEL` to its alias; or bring your own server with `LLM_BASE_URL` (e.g. `http://127.0.0.1:8080/v1`).

## Configuration

Copy `.env.example` to `.env` (loaded automatically; real env vars win).

| Variable | Default | Purpose |
|---|---|---|
| `APP_DB_PATH` | `./data/assistant.db` | SQLite database (WAL mode, created on demand) |
| `APP_DATA_DIR` | `~/.local/share/git-assist` | Engine, model, logs |
| `SESSION_SECRET` | `change-me-in-dev` | Signs the dashboard `ga_session` cookie |
| `DEFAULT_CHECK_COMMAND` | *(empty = skipped)* | Check command used when `--check` isn't passed |
| `CHECK_TIMEOUT_SECONDS` | `120` | Check timeout (process group killed) |
| `LLM_MODE` | `auto` | `auto` \| `server` \| `heuristic` |
| `LLM_BASE_URL` | *(empty)* | External OpenAI-compatible server base URL (`…/v1`) |
| `LLM_MODEL` | `qwen2.5-coder-1.5b-instruct` | Model alias sent to the server / passed to llama-server |
| `LLM_MODEL_PATH` | `$APP_DATA_DIR/models/qwen2.5-coder-1.5b-instruct-q4_k_m.gguf` | GGUF for managed mode |
| `LLAMA_SERVER_BIN` | auto-detected | `llama-server` binary for managed mode |
| `LLM_TIMEOUT_SECONDS` | `120` | Summarization timeout |
| `LLM_CTX` / `LLM_MAX_TOKENS` / `LLM_PROMPT_MAX_BYTES` | `8192` / `400` / `14000` | Context, output cap, prompt patch budget |
| `GITHUB_TOKEN` | *(empty)* | PAT for `--pr`; fallback file `~/.config/git-assist/token` |
| `GITHUB_DEFAULT_BASE_BRANCH` | `main` | PR base branch |
| `GITHUB_API_VERSION` | `2026-03-10` | `X-GitHub-Api-Version` header |
| `GITHUB_API_BASE` | `https://api.github.com` | GitHub REST base (tests / enterprise) |
| `GIT_REMOTE` | `origin` | Remote to push to |
| `GITHUB_REMOTE` | = `GIT_REMOTE` | Remote whose URL identifies `owner/repo` for PRs |
| `ALLOW_FORCE_OVERRIDE` | `false` | Allow `force_override` to pass the gate (always audited) |
| `AUTOPILOT_INTERVAL_SECONDS` | `300` | Autopilot watch cycle interval (5 minutes) |
| `AUTOPILOT_QUIET_SECONDS` | `120` | A snapshot must stay unchanged this long before committing; `0` = commit on first stable detection |
| `AUTOPILOT_PUSH` | `true` | Push after auto-commit (protected branches mirror to the autosave ref) |
| `AUTOPILOT_REQUIRE_CHECKS` | `true` | Hold while the check command fails; escalate after N stable cycles |
| `AUTOPILOT_AUTOSAVE_PREFIX` | `autosave/` | Remote ref prefix for protected branches (`autosave/main`) |
| `AUTOPILOT_PROTECTED_BRANCHES` | `main,master` | Branches never pushed directly (comma separated) |
| `AUTOPILOT_ESCALATE_AFTER_CYCLES` | `3` | Stable cycles of failing checks / WAIT verdicts before escalating to the human queue |
| `AUTOPILOT_MIN_CHANGED_LINES` | `0` | Ignore changes smaller than this (0 = commit any size) |

## Data contracts

`fixtures/sample_diff.json` is a valid `DiffPayload` (exercised by tests):

- `DiffPayload`: `repo`, `branch`, `base_ref` (`HEAD`), `head_sha` (7 chars), `files[{path, status, additions, deletions, patch}]`, `truncated`.
- `VerificationReport`: `check_command`, `check_passed`, `check_exit_code`, `check_log_tail`, `secrets_found`, `redacted_paths`, `blocked_reason`.
- `UpdateDraft`: `commit_message`, `pr_title`, `summary_bullets[]`, `risk_flags[]`, `recommended_action`.
- `AutoDecision` (autopilot planner): `verdict` (`COMMIT` \| `SPLIT` \| `WAIT`), `reason`, `commits[{message, files[]}]` — empty for `WAIT`, one commit covering every file for `COMMIT`, a full partition of the changed files into 1–8 commits for `SPLIT`.
- Auto runs additionally store `commits_json`: `[{message, sha, files[]}]` oldest→newest, with `commit_sha` pointing at the tip commit.

## Development

```bash
devenv shell            # Go 1.27, git, curl, jq, gopls; GOPATH/.cache inside the project, CGO disabled
build                   # go build -o bin/update-assistant ./cmd/update-assistant
gotest                  # go test ./...   (fully offline: httptest fakes + temp git repos)
vet                     # go vet ./...
```

Test coverage map: contracts/fingerprint/JSON schema incl. `AutoDecision` partition validation (`internal/schema`), config (`internal/config`), session/token (`internal/auth`), scanner false-positive/negative cases (`internal/scan`), collector modes/noise/truncation/errors (`internal/gitcollect`), check timeouts/process-group kill (`internal/checks`), store transitions/claim/concurrency + v1→v2 migration + auto runs + autopilot state (`internal/store`), llama.cpp client + managed fake server + repair/fallback + verified downloads + `DecideAuto` (`internal/summarize`), git staging/push/autosave-ref + GitHub client (`internal/publish`), full manual pipeline incl. redaction-before-summarizer, drift, staged-only, push/PR, concurrency (`internal/pipeline`), autopilot watch loop — quiet period, `COMMIT`/`SPLIT` stacks, secret/check/WAIT escalation, pause/resume, autosave mirror push, commit-failure escalation + human recovery, recent-subject context (`internal/autopilot`), HTTP endpoints + dashboard escaping + autopilot API/strip (`internal/api`), CLI flow incl. `autopilot tick/status` (`internal/cli`).

## Project layout

See [`CLAUDE.md`](CLAUDE.md) for the full specification, state machine rules and contracts.

## Design notes & limits

- Built for a single user on `127.0.0.1`: the HTTP API is unauthenticated (POSTs require `application/json` to block simple cross-site form posts; no CORS headers). Don't expose `serve` to untrusted networks.
- No real GitHub OAuth flow — `auth` resolves a PAT from env or `~/.config/git-assist/token`; the dashboard issues a signed session cookie.
- A 1.5B model can write bland summaries; that's why risk escalation is deterministic, `recommended_action` is advisory, and a human approves everything. Swap in a larger GGUF via `LLM_MODEL_PATH` if you want richer prose.
- Corpus limits: 60 files, 12 KB per patch, 48 KB total, 2 MB untracked file cap; the LLM prompt gets at most `LLM_PROMPT_MAX_BYTES` of patches and is told when content was omitted.
- `--pr` requires a GitHub `origin`/`GITHUB_REMOTE` and `GITHUB_TOKEN`; otherwise the commit and push still succeed and the failure is recorded on the run.

### Autopilot notes

- **Opt-in and explicit:** nothing watches or pushes unless you start `serve --watch-repo`, `autopilot run`, or `autopilot tick`. The manual approval flow is unchanged and share the same database, runs table and dashboard.
- **Cadence:** polling every 5 minutes with a 2-minute quiet window means a finished feature is typically committed within one to two intervals, plus ~10 s of local model time. Shorten with `--interval` / `--quiet` for demos; `tick` is the cron/systemd-friendly primitive and shares the same persisted quiet timers.
- **The model decides grouping and wording; the gates decide whether.** "Looks finished" is a probabilistic judgement from a 1.5B model, so the hard guarantees come from the deterministic gates (quiet period, secrets, checks, commit failures) and from escalating to the human queue. Small models occasionally write plain or oddly-scoped commit messages — a larger GGUF via `LLM_MODEL_PATH` improves prose; `WAIT` verdicts are cheap and safe because they only delay.
- **History is append-only:** autopilot never amends or force-pushes. Continuing a previously auto-committed feature produces a new commit (recent subjects are given to the model as context).
- **Autosave mirror for protected branches:** on `main`/`master` the commits stay local and are pushed to `autosave/<branch>` on the remote, so branch protection on `main` is never bypassed and `origin/main` never moves. Open a PR from `autosave/main` when a batch is ready; on a feature branch the normal fast-forward push to its upstream is used.
- **Escalated runs are ordinary pending runs** (mode `auto`): edit/approve/reject in the same form; approving them goes through the standard gate (drift check, `chore/daily-update-*` branch, exact-path staging, optional push/PR).
