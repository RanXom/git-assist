# Judge demo script — **Autopilot first** (≈4–5 minutes)

The demo sells **autopilot**: *you code, it commits.* Judges watch a repo get edited, and the tool
— on its own — waits for the work to settle, refuses to commit unfinished or unsafe code, commits
finished work (splitting independent features into separate commits) and pushes it.

Everything runs **offline**: local model on CPU + a local bare "GitHub" remote. Venue Wi-Fi cannot
break it. The manual approval gate is only mentioned / shown as the escalation queue.

---

## T-15 min pre-flight (before judges arrive)

Run from the repo root (`~/dev/Projects/git-assist`). `./bin/update-assistant` must exist (`build` in
devenv shell or `go build -o bin/update-assistant ./cmd/update-assistant`), model already installed
(`./bin/update-assistant llm setup` → “already present”). This machine has `python3` (used by the
demo check script).

```bash
cd ~/dev/Projects/git-assist
rm -rf data/ /tmp/demo-auto /tmp/demo-remote.git

# 1) autopilot demo repo: code + a tiny "test/check" script + local bare remote
mkdir -p /tmp/demo-auto/src
cd /tmp/demo-auto
git init -q -b main && git config user.email demo@example.com && git config user.name "Demo"
cat > src/calc.py <<'EOF'
def total(items):
    return sum(items)
EOF
printf '# demo-auto\n' > README.md
cat > check.py <<'EOF'
import pathlib
import sys

bad = []
for p in sorted(pathlib.Path("src").glob("*.py")):
    text = p.read_text()
    if "TODO" in text:
        bad.append(f"{p}: TODO left in code")
    try:
        compile(text, str(p), "exec")
    except SyntaxError as e:
        bad.append(f"{p}: syntax error: {e}")

if bad:
    print("\n".join(bad))
    sys.exit(1)
print("ok: sources compile, no TODOs")
sys.exit(0)
EOF
git add . && git commit -qm "initial commit"
git init -q --bare /tmp/demo-remote.git
git remote add origin /tmp/demo-remote.git
git push -q -u origin main
cd ~/dev/Projects/git-assist

# 2) dashboard + autopilot watcher (Terminal A — leave running)
./bin/update-assistant serve --port 8000 \
    --watch-repo /tmp/demo-auto \
    --interval 8s --quiet 4s --push --check "python3 check.py"
```

Open the browser at **http://127.0.0.1:8000** next to Terminal A. Keep **Terminal B** (repo root) for typing.

> The real defaults are **every 5 minutes / quiet 2 minutes**. `--interval 8s --quiet 4s` is a demo speed-up — say so out loud.
> Every beat below waits ~15–25 s for the cycle; narrate over the logs/strip. In a hurry, click **Run cycle now** (or `POST /autopilot/tick`) — first tick detects + waits for quiet, the next tick commits.

---

## The autopilot run

### 0:00 – 0:30 — Hook (slide 1 + slide 2)

**Say:** “Developers still do `git add`, `git commit`, `git push` by hand — and AI agents burn tokens on it. git-assist is a local git copilot: it watches this repo, and when your work is finished, safe and stable it commits and pushes it for you. One Go binary, a 1.5B model on CPU, zero API keys, every decision in SQLite.”

Point at the dashboard strip: **`AUTOPILOT · WATCHING`**, `/tmp/demo-auto`, every 8s, quiet 4s, push on, checks required, last verdict `IDLE`.

### 0:30 – 1:30 — Beat 1 · The core loop: edit → hands off → COMMIT + push

Terminal B:

```bash
cat > /tmp/demo-auto/src/calc.py <<'EOF'
def total(items):
    return sum(items)


def average(items):
    if not items:
        return 0
    return total(items) / len(items)
EOF
```

Put your hands down. Watch Terminal A / the strip:

1. `… WAIT  change detected; waiting for quiet period (0s / 4s)` — it saw the change and is waiting for you to stop typing.
2. Next cycle: `python3 check.py` passes → local model asked → **`✔ COMMIT  committed 1 commit(s): … pushed → origin/autosave/main`**.

Then show the proof:

```bash
git -C /tmp/demo-auto log --oneline --decorate -3
git -C /tmp/demo-auto status --short                       # clean
git --git-dir=/tmp/demo-remote.git show-ref                # autosave/main == new commit; main == initial commit
```

**Say:** “We were on `main`, so it did **not** push to `main` — it mirrored the commits to `origin/autosave/main`; remote `main` is untouched. On a feature branch it pushes straight to that branch’s upstream. `--push-protected` opts into direct pushes to `main`. And this is real git: look at the log — proper branch, clean worktree.”

### 1:30 – 2:25 — Beat 2 · Unfinished work is held: failing check → WAIT → fix → COMMIT

Terminal B (adds a half-written function with a `TODO`):

```bash
cat >> /tmp/demo-auto/src/calc.py <<'EOF'


def median(items):
    # TODO: implement median
    pass
EOF
```

Watch: `change detected → waiting for quiet` … then next cycle:
**`… WAIT  checks failing (exit 1): python3 check.py`** — the strip shows the reason, nothing is committed. (This is a deterministic gate: checks run **before** the model is asked.)

Fix it (Terminal B):

```bash
cat > /tmp/demo-auto/src/calc.py <<'EOF'
def total(items):
    return sum(items)


def average(items):
    if not items:
        return 0
    return total(items) / len(items)


def median(items):
    if not items:
        return 0
    ordered = sorted(items)
    mid = len(ordered) // 2
    if len(ordered) % 2:
        return ordered[mid]
    return (ordered[mid - 1] + ordered[mid]) / 2
EOF
```

Next eligible cycle: checks pass → model decides → **COMMIT** (`feat(calc): add median …`) → pushed again to `origin/autosave/main`.

**Say:** “While my code was half-done, autopilot refused to commit — checks failed, it held and kept the reason on the strip. If it stays failing for N cycles (default 3) it escalates to the human queue instead of retrying forever.”

### 2:25 – 3:15 — Beat 3 · Two features in one batch → SPLIT into atomic commits

Make one edit batch that touches two unrelated features (Terminal B):

```bash
cat > /tmp/demo-auto/src/calc.py <<'EOF'
def total(items):
    return sum(items)


def average(items):
    if not items:
        return 0
    return total(items) / len(items)


def median(items):
    if not items:
        return 0
    ordered = sorted(items)
    mid = len(ordered) // 2
    if len(ordered) % 2:
        return ordered[mid]
    return (ordered[mid - 1] + ordered[mid]) / 2


def clamp(value, low, high):
    return max(low, min(value, high))
EOF
cat > /tmp/demo-auto/src/strings.py <<'EOF'
def slugify(text):
    return "-".join(text.lower().split())
EOF
```

Watch: the model answers **`SPLIT`** → autopilot creates **two atomic commits**, one per feature, each staging only its own file, then pushes both:

```bash
git -C /tmp/demo-auto log --oneline -4
# e.g.  feat(strings): add slugify helper        (src/strings.py)
#       feat(calc): add clamp helper             (src/calc.py)
#       feat(calc): add median function          (previous beat)
#       feat(calc): add average …                (beat 1)
```

**Say:** “I changed two files for two different features in one go. The model’s verdict is JSON-schema-constrained — `COMMIT`, `SPLIT` or `WAIT` — and validated so every changed file lands in exactly one commit. `SPLIT` is a model judgement, not a guarantee: if the 1.5B model groups them into one `COMMIT`, that is also valid — the schema and partition validation never let it drop or duplicate a file.”

*(Also visible in dashboard History: `AUTO` badge rows with per-commit SHAs and messages.)*

### 3:15 – 4:00 — Beat 4 · A secret never gets committed — it escalates to the human queue

Terminal B:

```bash
printf 'API_TOKEN = "ghp_Ab3dE5Ab3dE5Ab3dE5Ab3dE5Ab3dE5Ab3dE5Xy"\n' > /tmp/demo-auto/src/leak.py
```

After the quiet window the deterministic scan fires **before the model**: `⚠ ESCALATE  blocked: secrets detected and redacted (1) in: src/leak.py`.

- No commit happened (`git -C /tmp/demo-auto log --oneline -1` unchanged).
- Dashboard queue now has a pending card with the **`AUTOPILOT ESCALATION`** badge: blocked box (“secrets detected and redacted (1) in: src/leak.py”), `SECRETS_REDACTED` / action **BLOCK**, and the patch shows `[REDACTED:github-token]` (the raw token is nowhere in SQLite or the prompt).
- The strip now says `WAIT awaiting human decision in the approval queue (run …)` — autopilot will not re-escalate or retry this snapshot.
- Click **Reject** on the card (note: “token leaked into working tree”) → `REJECTED`. Then `rm /tmp/demo-auto/src/leak.py` → next cycle `IDLE`.

**Say:** “Secrets, protected paths like `.env`, failing checks after N cycles, repeated `WAIT` verdicts and failed commits all go to the human queue instead of being committed. Every auto commit is an audited run in SQLite with an `AUTO_COMMIT` event; escalations are ordinary pending cards.”

### 4:00 – 4:20 — Optional Beat 5 · Feature branch = straight push (only if judges ask about branches)

```bash
git -C /tmp/demo-auto checkout -q -b feature/format
printf '\n# helpers\n' >> /tmp/demo-auto/README.md
```

Next cycle: `SPLIT`/`COMMIT` + **`pushed → origin/feature/format`** — non-protected branches push straight to their upstream (fast-forward, never forced). `git --git-dir=/tmp/demo-remote.git show-ref` shows `feature/format` alongside untouched `main` and `autosave/main`. (Switch back afterwards or leave it; the demo is done.)

### 4:20 – 5:00 — Wrap (slide 5: what’s next)

- “One Go binary: CLI, JSON API and embedded dashboard share one SQLite state machine and audit trail. Routes in the README: `POST /runs/prepare`, `POST /runs/{id}/approve`, `GET /autopilot`, `POST /autopilot/tick`, `/pause`, `/resume`.”
- “Under the hood: llama.cpp `llama-server` + Qwen2.5-Coder-1.5B on CPU, JSON-schema-constrained output, repair retry, offline heuristic fallback; deterministic gates (secrets, checks, quiet period) run before the model ever decides.”
- “Next: ship it as an **AI-agent skill / MCP tool** so coding agents stop spending tokens on `git add/commit/push` — they write files and call git-assist, with secret scan + gates built in. Then policy-as-code + signed commit receipts, manual-mode commit planning, workspace digest, one-click undo.”
- “Install is copy-paste on Linux, macOS and Windows (`scripts/install.sh` / `scripts/install.ps1`): builds, adds the binary to PATH, downloads checksum-verified engine + model.”

---

## Autopilot controls cheat sheet (dashboard / CLI / API)

| Want | Where |
|---|---|
| Run a cycle immediately | **Run cycle now** button; or `curl -s -X POST localhost:8000/autopilot/tick -H 'Content-Type: application/json' -d '{}'`; or `./bin/update-assistant autopilot tick --repo /tmp/demo-auto --quiet 0 --push --check "python3 check.py"` (uses same persisted state) |
| Pause / resume | **Pause / Resume** button; or `POST /autopilot/pause` · `/autopilot/resume` (persisted) |
| Status JSON | `curl -s localhost:8000/autopilot` (config + last verdict/reason/commit + recent auto runs) |
| State panel | `./bin/update-assistant autopilot status --repo /tmp/demo-auto` |
| Headless watcher | `./bin/update-assistant autopilot run --repo /tmp/demo-auto --push` |
| Cron / Task Scheduler | `autopilot tick --repo <path> --push` every 5 minutes (quiet timers persist across ticks) |

## If asked: “and without autopilot?” (30-second manual gate — optional)

```bash
cd ~/dev/Projects/git-assist
mkdir -p /tmp/demo-manual/src && cd /tmp/demo-manual && git init -q -b main \
  && git config user.email d@e.f && git config user.name Demo \
  && printf 'def hi():\n    return "hi"\n' > src/a.py && git add . && git commit -qm init \
  && printf 'def hi():\n    return "hello"\n' > src/a.py && cd ~/dev/Projects/git-assist
./bin/update-assistant prepare --repo /tmp/demo-manual --check "true"      # ~8–13 s, local model draft
# dashboard: pending card → edit commit message (EDIT_AND_APPROVE) → Approve & commit
# → branch chore/daily-update-<date>-<sha>, main untouched
```

## Fallback switches

| Problem | Fix |
|---|---|
| Model slow / stalls | Nothing to do: one repair retry then heuristic fallback (`FALLBACK_SUMMARY`). Or restart `serve` with `LLM_MODE=heuristic` for instant (plainer, always-`COMMIT`) cycles — deterministic gates still fire. |
| Don’t want to wait for the interval | **Run cycle now** twice (tick 1 = detect + quiet wait; tick 2 = commit). Or restart with `--interval 5s --quiet 3s`. |
| Dashboard trouble | Everything is visible/controllable from CLI + Terminal A logs: `autopilot status`, `autopilot tick`, `approve`, `reject`. |
| Port 8000 busy | `serve --port 8001` (and update the browser URL). |
| Model returns `WAIT` instead of `COMMIT` on a beat | It means the model judged the change unfinished — finish the function / remove the TODO and the next cycle commits. Or use **Run cycle now**; after 3 consecutive `WAIT`s the snapshot escalates to the queue. |
| `SPLIT` didn’t trigger | The model grouped the batch into one `COMMIT` — valid outcome; say “the model distinguishes `COMMIT` vs `SPLIT`; here it chose one commit”, show the commit and move on. |
| Venue network down | Irrelevant: model is local, remote is `/tmp/demo-remote.git`. |

## Judge Q&A cheat sheet

| Question | Answer |
|---|---|
| Why autopilot instead of just a commit-message generator? | Most tools stop at a suggestion. Autopilot closes the loop — it detects stable changes itself, decides `COMMIT`/`SPLIT`/`WAIT`, commits, pushes, and knows when to ask a human. Replaces `git add/commit/push` for the developer. |
| How do you stop it committing garbage or secrets? | Deterministic gates run before the model: secret/protected-path scan (redacted before storage/LLM), check command, quiet period, commit-failure handling. Blocked snapshots are escalated to the human queue, never auto-committed. |
| What if it pushes to `main`? | Protected branches (`main`, `master`) are mirrored to `origin/autosave/main` by default; remote `main` never moves. Direct pushes are opt-in (`--push-protected` / `AUTOPILOT_PUSH_PROTECTED=true`); nothing ever force-pushes. |
| Is it always polling every 5 minutes? | Default yes; quiet window 2 min — so a finished feature is committed once you’ve stopped editing (typically 5–10 min worst case). Demo compresses timers; `autopilot tick` fits cron/Task Scheduler. |
| What does the model actually decide? | Only grouping + wording: `COMMIT` (one commit, all files), `SPLIT` (partition of all files into 2–8 commits, validated), `WAIT` (looks mid-edit). Risk flags/actions are deterministic; the gate is never model-controlled. |
| Why a 1.5B local model? | No API keys, no per-user setup, diffs never leave the machine, works offline; ~7–13 s per run on CPU; any OpenAI-compatible server via `LLM_BASE_URL`, bigger GGUF via `LLM_MODEL_PATH`. |
| Crash / retry / duplicate commits? | Auto idempotency key includes `"auto"`; a `FAILED` auto run is reused on retry; a committed snapshot is never re-committed; serialized cycles; persisted quiet timers and escalation fingerprint. |
| Does it work on Windows/macOS? | Yes — pinned llama.cpp CPU builds for Windows x64/arm64 and macOS arm64, `cmd.exe` checks on Windows, copy-paste installers `scripts/install.ps1` / `scripts/install.sh`. |
| What’s next? | Agent skill / MCP so AI coding agents call git-assist instead of spending tokens on git commands; policy-as-code + signed commit receipts in git trailers; manual-mode commit planner; workspace digest; undo. |

## After the demo

```bash
# Ctrl+C in Terminal A stops serve + the managed llama-server
rm -rf ~/dev/Projects/git-assist/data /tmp/demo-auto /tmp/demo-remote.git   # optional cleanup
```
