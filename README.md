# git-assist — GitHub Daily Update Assistant

A human-in-the-loop publish copilot: it reads your local working-tree changes, redacts secrets, runs your checks, drafts a commit message and PR summary with a **small local model running on CPU** (llama.cpp, no API keys), and then **stops**. Nothing is committed, pushed, or opened as a PR until a human approves it — in the terminal or in the browser dashboard.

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

## CLI reference

| Command | Flags |
|---|---|
| `prepare` | `--repo <path>` (default `.`), `--staged`, `--check "cmd"` (override `DEFAULT_CHECK_COMMAND`; `--check ""` skips) |
| `status` | `--run-id <id-or-unique-prefix>` (omit to list recent runs), `--limit N` |
| `approve` | `--run-id <id>` (required), `--message "..."` (records `EDIT_AND_APPROVE`), `--push`, `--pr` (implies push), `--force-override`, `--note "..."`, `--yes` |
| `reject` | `--run-id <id>` (required), `--reason "..."`, `--actor` |
| `serve` | `--host 127.0.0.1`, `--port 8000` |
| `llm setup` | `--force` (re-download even if present) |

On a TTY, `approve` opens an interactive Huh form (editable commit message, push/PR toggles, blocking acknowledgement, final confirm). Piped/`--yes`/`--message` invocations run non-interactively. `prepare`/`approve` show a Bubble Tea progress spinner on a TTY. Set `LOG_LEVEL=debug` for diagnostics.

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
```

- POST endpoints require `Content-Type: application/json` (415 otherwise). `check_command` is not accepted over HTTP (commands come from `DEFAULT_CHECK_COMMAND` or the CLI) — the API can't be used to run arbitrary commands beyond what's already configured.
- Errors: `{"error": "<code>", "message": "..."}` — `bad_request` 400, `not_found` 404, `invalid_state` / `blocked` / `force_override_disabled` / `execution_in_progress` / `working_tree_changed` 409, `unsupported_media_type` 415.
- Approve responses include `already_done` when the run was already committed; `run_id` arguments accept a unique prefix.
- `GET /` renders the embedded dashboard: pending cards with per-file stats and collapsible redacted patches, verification panel, risk flags, editable commit message, push / draft-PR / force-override toggles, approve & reject buttons, and a history table. It polls the queue every 5 s and reloads only when the pending set changes and the form isn't being edited.

## Local LLM

- **Engine:** llama.cpp release `b13718` CPU build for `linux/amd64`, `linux/arm64`, `darwin/arm64`, `windows/amd64`, `windows/arm64` — 16–28 MB archives with pinned SHA-256.
- **Model:** [`Qwen/Qwen2.5-Coder-1.5B-Instruct-GGUF`](https://huggingface.co/Qwen/Qwen2.5-Coder-1.5B-Instruct-GGUF) `q4_k_m` (1.12 GB, Apache-2.0), pinned SHA-256. Chosen because it is code-aware and a *non-thinking* model (no reasoning tokens to burn CPU time on).
- **Runtime:** `llama-server -m <gguf> --host 127.0.0.1 --port <free> --alias <model> -c 8192 -np 1 --no-webui --jinja`, logs in `$APP_DATA_DIR/logs/llama-server.log`, terminated on process exit. On a 16-core CPU a small diff summarizes in roughly 10–15 s including model load.
- **Structured output:** `response_format: {type: "json_schema", json_schema: {name: "update_draft", schema: ...}}`; semantic validation failure triggers one repair turn, then fallback.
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

## Data contracts

`fixtures/sample_diff.json` is a valid `DiffPayload` (exercised by tests):

- `DiffPayload`: `repo`, `branch`, `base_ref` (`HEAD`), `head_sha` (7 chars), `files[{path, status, additions, deletions, patch}]`, `truncated`.
- `VerificationReport`: `check_command`, `check_passed`, `check_exit_code`, `check_log_tail`, `secrets_found`, `redacted_paths`, `blocked_reason`.
- `UpdateDraft`: `commit_message`, `pr_title`, `summary_bullets[]`, `risk_flags[]`, `recommended_action`.

## Development

```bash
devenv shell            # Go 1.27, git, curl, jq, gopls; GOPATH/.cache inside the project, CGO disabled
build                   # go build -o bin/update-assistant ./cmd/update-assistant
gotest                  # go test ./...   (fully offline: httptest fakes + temp git repos)
vet                     # go vet ./...
```

Test coverage map: contracts/fingerprint/JSON schema (`internal/schema`), config (`internal/config`), session/token (`internal/auth`), scanner false-positive/negative cases (`internal/scan`), collector modes/noise/truncation/errors (`internal/gitcollect`), check timeouts/process-group kill (`internal/checks`), store transitions/claim/concurrency (`internal/store`), llama.cpp client + managed fake server + repair/fallback + verified downloads (`internal/summarize`), git staging/push + GitHub client (`internal/publish`), full pipeline incl. redaction-before-summarizer, drift, staged-only, push/PR, concurrency (`internal/pipeline`), HTTP endpoints + dashboard escaping (`internal/api`), CLI flow (`internal/cli`).

## Project layout

See [`CLAUDE.md`](CLAUDE.md) for the full specification, state machine rules and contracts.

## Design notes & limits

- Built for a single user on `127.0.0.1`: the HTTP API is unauthenticated (POSTs require `application/json` to block simple cross-site form posts; no CORS headers). Don't expose `serve` to untrusted networks.
- No real GitHub OAuth flow — `auth` resolves a PAT from env or `~/.config/git-assist/token`; the dashboard issues a signed session cookie.
- A 1.5B model can write bland summaries; that's why risk escalation is deterministic, `recommended_action` is advisory, and a human approves everything. Swap in a larger GGUF via `LLM_MODEL_PATH` if you want richer prose.
- Corpus limits: 60 files, 12 KB per patch, 48 KB total, 2 MB untracked file cap; the LLM prompt gets at most `LLM_PROMPT_MAX_BYTES` of patches and is told when content was omitted.
- `--pr` requires a GitHub `origin`/`GITHUB_REMOTE` and `GITHUB_TOKEN`; otherwise the commit and push still succeed and the failure is recorded on the run.
