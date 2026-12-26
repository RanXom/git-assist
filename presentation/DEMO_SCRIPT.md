# Judge demo script — git-assist (5 minutes)

Goal: prove one thing in five minutes — **git-assist turns a messy working tree into safe, reviewed, audited commits, and can do it autonomously without ever committing something unsafe.**

Two beats carry the demo:

1. **Manual gate** — a local 1.5B model drafts; a human approves; a secret is caught and blocked.
2. **Autopilot** — you edit files, do nothing, and the tool commits, splits, pushes and escalates on its own.

Everything runs **offline** (local model + local bare "GitHub" remote), so venue Wi-Fi cannot break it.

---

## T-15 min pre-flight (do before judges arrive)

Run from the repo root (`~/dev/Projects/git-assist`). `./bin/update-assistant` must exist (`build` in devenv shell, or `go build -o bin/update-assistant ./cmd/update-assistant`). The model/engine must already be installed (`./bin/update-assistant llm setup` → “already present”).

```bash
cd ~/dev/Projects/git-assist

# 0) clean slate for the demo database + scratch repos
rm -rf data/ /tmp/demo-manual /tmp/demo-auto /tmp/demo-remote.git

# 1) manual-demo repo: initial commit + one uncommitted feature
mkdir -p /tmp/demo-manual/src
cd /tmp/demo-manual
git init -q -b main && git config user.email demo@example.com && git config user.name "Demo"
printf 'def greet(name):\n    return "hi " + name\n' > src/greet.py
git add . && git commit -qm "initial commit"
printf 'def greet(name):\n    """Return a greeting for name."""\n    if not name:\n        return "hi stranger"\n    return "hi " + name + "!"\n' > src/greet.py
cd ~/dev/Projects/git-assist

# 2) autopilot-demo repo with a local bare "GitHub" remote
mkdir -p /tmp/demo-auto/src
cd /tmp/demo-auto
git init -q -b main && git config user.email demo@example.com && git config user.name "Demo"
printf 'def total(items):\n    return sum(items)\n' > src/calc.py
printf '# demo-auto\n' > README.md
git add . && git commit -qm "initial commit"
git init -q --bare /tmp/demo-remote.git
git remote add origin /tmp/demo-remote.git
git push -q -u origin main
cd ~/dev/Projects/git-assist

# 3) PRE-PREPARE the first manual run (so the queue is not empty when judges look)
./bin/update-assistant prepare --repo /tmp/demo-manual --check "true"
#   → prints the run id + draft; takes ~8-13 s (model load + inference). The pending card is now on the dashboard.
```

Open three things on the demo screen (or two monitors):

- **Browser:** `http://127.0.0.1:8000` (dashboard).
- **Terminal A (server + autopilot):**

  ```bash
  cd ~/dev/Projects/git-assist
  ./bin/update-assistant serve --port 8000 \
      --watch-repo /tmp/demo-auto \
      --interval 10s --quiet 5s --push --check "true"
  ```

  (Real defaults are **5 min interval / 2 min quiet**; the short timers are only so judges see cycles live. Say this out loud — it is a demo speed-up, not the product default.)
- **Terminal B (your typing terminal):** the repo root, ready.

> Optional warm-up: after the server starts, let one autopilot cycle run (`IDLE`). Keep the slides (`presentation/`) open in another tab for intro/outro.

---

## The 5-minute run

### 0:00 – 0:35 — Hook (slide 1)

**Say:** “Developers burn time and tokens on `git add`, `git commit`, `git push`. git-assist is a local AI copilot that does it for you — with two modes: a human-in-the-loop approval gate, and an autopilot that commits and pushes finished work by itself. One Go binary, a 1.5-billion-parameter model running on CPU, zero API keys, every decision recorded in SQLite. This is the dashboard.”

Point at the **Autopilot strip** (`AUTOPILOT · WATCHING`, every 10s, quiet 5s, push on, checks required) and the **pending card** already waiting.

### 0:35 – 1:45 — Manual flow: model drafts → human edits → commit

1. On the pending card, read the pieces out loud: **redacted diff + stats**, **Verification** (✔ checks passed, exit 0), **Draft** (commit message, PR title, bullets, risk flags, advisory action).
2. **Edit the commit message** in the textarea → the hint *“recorded as EDIT_AND_APPROVE”* appears and the button becomes **Approve edited message & commit**.
3. Click **Approve & commit**. Expected: card disappears from the queue; History gains a `COMMITTED` row with a `chore/daily-update-…` branch and the edited message.
4. Show the git side (Terminal B):

   ```bash
   cd /tmp/demo-manual
   git log --oneline --all --decorate
   git rev-list --count main          # still 1 commit — main was never touched
   cd ~/dev/Projects/git-assist
   ```

**Say:** “The branch is always a new `chore/daily-update-*` branch — `main` is never committed to. The approval and the edit are written to the audit log in the same transaction as the state change.”

*(CLI equivalent: `./bin/update-assistant approve --run-id <id> --message "…"` — mention, don’t type.)*

### 1:45 – 2:55 — Secret gate: the safety proof

1. In Terminal B, drop a fake GitHub token into the repo and prepare it live:

   ```bash
   printf 'API_TOKEN = "ghp_Ab3dE5Ab3dE5Ab3dE5Ab3dE5Ab3dE5Ab3dE5Xy"\n' > /tmp/demo-manual/src/config.py
   ./bin/update-assistant prepare --repo /tmp/demo-manual --check "true"
   ```

   (~8–13 s; narrate while the spinner runs: **“The scanner runs before the model is ever called. The token is replaced in memory — `[REDACTED:github-token]` — before anything is stored or sent to the LLM. The database never contains the raw token.”**)

2. Point at the new pending card: **Blocked** box with reasons (“secrets detected and redacted (1) in: src/config.py”), `SECRETS_REDACTED` flag, action **BLOCK**, patch shows `[REDACTED:github-token]` instead of the token.
3. Try to approve it anyway — click **Approve & commit** (force-override is hidden because `ALLOW_FORCE_OVERRIDE=false`) → red error: *“run is blocked: secrets detected and redacted…”*. Nothing is committed.
4. Click **Reject** (optionally type “token leaked into working tree” in Note first) → `REJECTED` in History.

**Say:** “Even if the model wanted to approve, it can’t — the gate is deterministic: failed checks or secrets block commit unless a human passes `force_override` with `ALLOW_FORCE_OVERRIDE=true`, and that override is recorded in the audit trail. Autopilot never auto-commits a blocked snapshot at all — it escalates it to this same queue.”

### 2:55 – 4:20 — Autopilot: you code, it commits (slide 2 flow in real life)

1. In Terminal B, make a finished feature in the watched repo (two files, one feature):

   ```bash
   cat > /tmp/demo-auto/src/calc.py <<'EOF'
   def total(items):
       return sum(items)


   def average(items):
       if not items:
           return 0
       return total(items) / len(items)
   EOF
   mkdir -p /tmp/demo-auto/tests
   cat > /tmp/demo-auto/tests/test_calc.py <<'EOF'
   from src.calc import average, total


   def test_total():
       assert total([1, 2, 3]) == 6


   def test_average():
       assert average([2, 4]) == 3
       assert average([]) == 0
   EOF
   ```

2. Do nothing. Watch Terminal A / the Autopilot strip:
   - `… WAIT change detected; waiting for quiet period (0s / 5s)` — it saw the change, is waiting for you to stop typing.
   - Next cycle (≤ 10 s later): checks run → local model returns **COMMIT** (or **SPLIT** if it thinks the files are independent changes) → `✔ COMMIT committed N commit(s) … pushed → origin/autosave/main`.

   Expected total: **~20–30 s**.
3. Show the result:

   ```bash
   git -C /tmp/demo-auto log --oneline --decorate -4
   git -C /tmp/demo-auto status --short          # clean
   git --git-dir=/tmp/demo-remote.git show-ref   # autosave/main == new commit; main == initial commit (untouched)
   ```

4. Refresh the dashboard: History shows an `AUTO` badge run with its commit line(s); the strip shows the last verdict/commit.

**Say the policy + guardrails while it runs:**

- “It polled every 10 seconds here; the default is **5 minutes**, and a snapshot must stay unchanged for the quiet window (**2 minutes** by default) before it is eligible.”
- “Deterministic gates run first: secrets/protected paths escalate, failing checks hold, merge/rebase in progress waits. Only then does the model answer `COMMIT` / `SPLIT` / `WAIT`.”
- “`SPLIT` turns one batch into several atomic commits, one per logical change — that’s the model’s JSON-schema-constrained decision, validated so every file lands in exactly one commit.”
- “We are on `main`, so the remote push was mirrored to **`origin/autosave/main`** — remote `main` is untouched. On any feature branch it pushes straight to that branch’s upstream. `--push-protected` / `AUTOPILOT_PUSH_PROTECTED=true` opts into direct pushes to `main`.”
- “Unsure or unsafe → it stops and escalates to this approval queue instead of committing. Every auto commit is an audited run with an `AUTO_COMMIT` event.”

*(Optional 20 s extra, only if time allows — show escalation live: `printf 'X = "ghp_Ab3dE5Ab3dE5Ab3dE5Ab3dE5Ab3dE5Ab3dE5Xy"\n' > /tmp/demo-auto/src/leak.py`, wait one or two cycles → a pending card with the `AUTOPILOT ESCALATION` badge and “secrets detected and redacted”, nothing committed.)*

### 4:20 – 5:00 — Wrap (slide 5: what’s next)

**Say:**

- “Everything you saw is in one Go binary — CLI, JSON API and this dashboard; SQLite holds the state machine and audit trail. The HTTP routes are in the README (`POST /runs/prepare`, `POST /runs/{id}/approve`, `GET /autopilot`, `POST /autopilot/tick|pause|resume`).”
- “Next: package git-assist as an **AI-agent skill / MCP tool** so coding agents write files and call us instead of burning tokens on git commands — with secret scanning, checks and gates built in. Then policy-as-code with signed receipts in git trailers, commit planning for manual mode, and a workspace digest.”
- “Install is copy-paste on Linux, macOS and Windows: `scripts/install.sh` / `scripts/install.ps1` — builds, adds the binary to your PATH, and downloads the pinned llama.cpp engine + model, checksum-verified.”

---

## Fallback switches (if something misbehaves)

| Problem | Fix |
|---|---|
| Model is slow / stalls | Do nothing: after one repair retry the summarizer falls back to the deterministic heuristic and flags `FALLBACK_SUMMARY`. Or restart `serve` with `LLM_MODE=heuristic` for instant (plainer) drafts. |
| No time to wait for autopilot cycles | Click **Run cycle now** on the dashboard strip (or `curl -s -X POST localhost:8000/autopilot/tick -H 'Content-Type: application/json' -d '{}'`). First tick detects + waits for quiet, second tick commits. |
| Browser/dashboard issue | Everything works from the CLI: `status`, `approve --yes`, `reject`, `autopilot tick`, `autopilot status`. Type these instead — same SQLite state. |
| Port 8000 busy | `serve --port 8001` (update browser URL). |
| Venue network down | Doesn’t matter: the model is local and the "remote" is the bare repo at `/tmp/demo-remote.git`. Only `llm setup` needs network, and that was done beforehand. |
| Working tree changed between prepare and approve | That’s the drift guard: run becomes `FAILED` (“working tree changed since prepare”) and nothing is committed — re-run `prepare`. Good thing to mention if a judge asks. |

## Judge Q&A cheat sheet

| Question | 30-second answer |
|---|---|
| Why a local 1.5B model instead of Gemini/OpenAI? | Zero API keys, zero per-user setup, diffs never leave the machine, works offline. Any OpenAI-compatible server also works via `LLM_BASE_URL`; a bigger GGUF via `LLM_MODEL_PATH`. |
| Is the AI deciding whether it’s safe? | No. Deterministic gates run **before** the model: secret/protected-path scan, check command, quiet period, commit failures. The model only drafts/plans (`COMMIT`/`SPLIT`/`WAIT`) with JSON-schema-constrained output; risk flags/actions are layered deterministically; a human gate is always the backstop. |
| What if it commits secrets? | The raw secret is redacted before storage/LLM; the run is blocked; autopilot escalates it to the queue and never commits it; manual approval requires an audited `force_override` with env opt-in. Tests assert the raw token never appears in the SQLite bytes. |
| What if it pushes to `main`? | Default: protected branches (`main`, `master`) are mirrored to `origin/autosave/main` — remote `main` never moves. Direct pushes require `AUTOPILOT_PUSH_PROTECTED=true` / `--push-protected`; nothing ever force-pushes. |
| What if AI writes a bad message / splits wrong? | Schema validation + one repair retry, heuristic fallback. Manual mode is fully editable (`EDIT_AND_APPROVE`). Autopilot’s `SPLIT` partition is validated (every file exactly once, 1–8 commits) and anything that fails or looks unfinished is escalated. |
| Retries / double-approve / crash safety? | Idempotency key `(repo, base_ref, head_sha, diff_fingerprint, policy_version)`; atomic execution claim (`exec_lock`); re-approving a `COMMITTED` run is a no-op; drift check compares the working-tree fingerprint at execution. |
| How long does it take? | ~6–13 s per run on 16 CPU cores including model load; autopilot default poll 5 min + 2 min quiet window → commits typically 5–10 min after you stop editing. |
| How do I use it? | `scripts/install.sh` (Linux/macOS) / `scripts/install.ps1` (Windows) → `prepare` + `approve` or `serve --watch-repo . --push`; `autopilot tick` for cron/Task Scheduler. Full guide in README. |

## After the demo

```bash
# stop the server (Ctrl+C in Terminal A, or kill the serve process); scratch data can stay
rm -rf ~/dev/Projects/git-assist/data /tmp/demo-manual /tmp/demo-auto /tmp/demo-remote.git   # optional cleanup
```
