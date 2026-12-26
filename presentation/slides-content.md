# git-assist — 5-slide presentation content

> Deck: **5 slides, 16:9**, style direction in `PI_HANDOFF.md`.
> Each slide lists: on-slide copy, visual/layout notes, and speaker notes (for Priya).

---

## Slide 1 — Title

**Kicker:** HACKATHON PROJECT · TEAM 02

**Title:** git-assist

**Tagline:** *You code. It commits.*

**Short description:**
> A local AI git copilot with a human-in-the-loop approval gate **and** an autonomous autopilot.
> One Go binary · a 1.5B model on CPU · zero API keys · every decision audited.

**Team & roles**

| Name | Role |
|---|---|
| **Saiyed Shizain** | System design · core engineering · integration (pipeline, autopilot, API, CLI) |
| **Kartik Sanwal** | Backend |
| **Khushi** | Frontend (approval dashboard) |
| **Priya** | Presentation |

**Visual:** big editorial title, accent underline or bracket motif, team row at the bottom with role labels. Calm, poster-like, lots of whitespace.

**Speaker notes:** "git-assist replaces your manual git add / commit / push with an AI copilot that runs entirely on your machine. It has two modes: a human-in-the-loop approval gate and an autopilot that commits stable, safe work by itself."

---

## Slide 2 — How everything works

**Title:** From working tree to committed — with proof

**Seven steps (pipeline):**

1. **Trigger** — manual `prepare` or the Autopilot watcher (every 5 minutes).
2. **Diff Collector** — `git diff HEAD` + untracked files; strips lockfiles, binaries and build noise; caps & truncates; computes a fingerprint.
3. **Secret Scanner** — regex + entropy redaction (`[REDACTED:rule]`) happens **before** anything is stored or sent to the model; protected paths flagged.
4. **Check Runner** — runs your test / lint command with a timeout; log tail is redacted; a failing check blocks the gate.
5. **Local Summarizer** — llama.cpp `llama-server` + Qwen2.5-Coder-1.5B on CPU (child process, no daemon); JSON-schema-constrained output; repair retry; offline heuristic fallback.
6. **Approval Gate** — SQLite state machine `PENDING_APPROVAL → APPROVED / EDITED / REJECTED`; force-override audited; Autopilot asks the model for `COMMIT / SPLIT / WAIT`.
7. **Publisher** — exact-path staging on a branch, commit, optional push / draft PR; **escalates to the human queue whenever it is unsure or unsafe**.

**Bottom strip (3 facts):** `≈ 6–13 s on CPU` · `0 API keys` · `full audit trail in SQLite`

**Visual:** horizontal 7-node flow with icons; the Autopilot loop branching from "Trigger" back into the pipeline; escalation arrow from Gate to human queue. Clean numbered steps.

**Speaker notes:** "Every change goes through the same safety pipeline. Redaction happens in memory before storage or the LLM; the model only ever sees a sanitized, bounded diff. In manual mode we stop at the approval gate. In autopilot mode the model returns COMMIT, SPLIT or WAIT — and anything doubtful is escalated to a human instead of committed."

---

## Slide 3 — System design (HLD)

**Title:** System design — one binary, three surfaces, one state machine

**Layered diagram (top → bottom):**

| Layer | Components |
|---|---|
| **Entry surfaces** | CLI (`cobra` + Charm TUI/Huh form) · Dashboard (embedded HTML/CSS/JS) · HTTP JSON API (`net/http`) |
| **Orchestration** | Manual pipeline (`prepare → gate → execute`) · Autopilot controller (watch → quiet gate → verdict → commit → push) |
| **Domain services** | `gitcollect` (+`gitutil`) · `scan` · `checks` · `summarize` (client · managed llama-server · heuristic · setup) · `publish` (git + GitHub REST) · `store` (SQLite) · `auth` · `config` · `schema` |
| **Data & external** | SQLite (`update_runs`, `approval_events`, `autopilot_state`) · `$APP_DATA_DIR` (llama.cpp + GGUF) · `git` · shell check · `llama-server` child (ephemeral port) · GitHub REST (optional) |

**Data flow:**
- CLI / API → Pipeline or Autopilot → Store (SQLite) → Dashboard reads via API.
- Pipeline / Autopilot → `scan` → `checks` → `summarize` → `llama-server` (localhost).
- Approved / decided → `publish` → `git commit` → optional `git push` / GitHub draft PR.
- Autopilot escalations create normal `PENDING_APPROVAL` runs shown as **AUTOPILOT ESCALATION** cards.

**Bottom strip — invariants:** single static Go binary · idempotency key `(repo, base_ref, head_sha, diff_fingerprint, policy_version)` · drift-check on approval (`exec_lock` claim) · never force-push · `main`/`master` mirrored to `origin/autosave/main`.

**Visual:** the main diagram of the deck — 4 stacked bands with arrows between them; side callouts for invariants; consistent with slide 2's node shapes.

**Speaker notes:** "One Go binary contains CLI, API and dashboard — no Node, no daemon, no Docker. Orchestration is split between the manual pipeline and the autopilot controller, which share the same services and the same SQLite state. Idempotency keys, drift checks and an execution claim make retries and double approvals safe."

---

## Slide 4 — Day-to-day commands

**Title:** Day-to-day commands

**Terminal blocks:**

```
# Install once (builds + installs binary on PATH + fetches llama.cpp & model)
./scripts/install.sh            # Linux / macOS
.\scripts\install.ps1           # Windows (PowerShell)
update-assistant llm setup      # pinned engine + GGUF, SHA-256 verified

# Manual approval flow
update-assistant prepare --repo . --check "go test ./..."
update-assistant status --run-id <id>
update-assistant approve --run-id <id>                     # interactive form
update-assistant approve --run-id <id> --message "feat: …" --push --pr
update-assistant reject --run-id <id> --reason "not ready"

# Dashboard  →  http://127.0.0.1:8000
update-assistant serve

# Autopilot — you code, it commits
update-assistant serve --watch-repo . --push
update-assistant autopilot run  --repo . --push
update-assistant autopilot tick --repo . --push            # cron / Task Scheduler
update-assistant autopilot status --repo .
```

**Sidebar / footnote:**
- Feature branches → auto-push to upstream.
- `main` / `master` → mirrored to `origin/autosave/main`; `--push-protected` opts into direct pushes.
- HTTP routes: `POST /runs/prepare` · `POST /runs/{id}/approve` · `GET /runs` · `GET /autopilot` · `POST /autopilot/tick` · `POST /autopilot/pause|resume`

**Visual:** monospace command cards on a dark panel; short annotations highlighted in the accent colour. 2×2 grid: Install · Manual · Dashboard · Autopilot.

**Speaker notes:** "Installation is copy-paste on Linux, macOS and Windows. Day to day: `prepare` to draft, approve in the terminal or browser, or let autopilot watch the repo and handle everything — feature branches auto-push, protected branches are mirrored to an autosave branch unless you explicitly allow direct pushes."

---

## Slide 5 — What's next

**Title:** What's next

1. **Agent skill / MCP for AI coding agents** — package git-assist as a skill + MCP tool. Coding agents write files, then call `prepare` / `approve` / `autopilot` instead of burning tokens on `git add / commit / push` — with secret scanning, checks and approval gates built in.
2. **Policy-as-code + signed receipts** — `.git-assist/policy.yaml` (protected paths, required checks, commit rules); approval proof embedded as git trailers (`Update-Run`, `Diff-Fingerprint`, `Approved-By`, `Approval-Sig`) verified by `update-assistant verify`.
3. **Atomic commit planner** — bring `COMMIT / SPLIT` stack planning to manual mode too.
4. **Workspace digest + merge radar** — morning briefing across every repo; detect base drift and merge conflicts before approving.
5. **Interactive hunk picker + one-click undo**, larger GGUF models, GitHub App / OAuth and a PR review loop.

**Visual:** roadmap list with numbered circles; item 1 visually highlighted as the headline (bigger card / accent fill). Small "today → next" arrow motif.

**Speaker notes:** "The natural next step is turning git-assist into an AI-agent skill: agents spend a huge share of their tokens on git commands while writing files — our tool gives them one safe call instead. After that: policy files, signed commit receipts verifiable with git, commit planning, multi-repo digests and an undo button."
