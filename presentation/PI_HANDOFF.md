# Handoff for pi — create the 5-slide Canva presentation

You (pi) have the **composio** MCP connected, which exposes **Canva**. This file is the
complete brief. The user wants a **5-slide presentation** created in Canva.

## Deliverables

1. A Canva presentation (16:9) titled **"git-assist — You Code. It Commits."** with
   exactly **5 slides**, following `presentation/slides-content.md` (read it — it has
   the exact copy, diagram/layout notes and speaker notes for each slide).
2. Save the Canva share/view URL to `presentation/CANVA_LINK.txt` (single line).
3. If the Canva tools support exporting: also save PNG or PDF previews under
   `presentation/exports/` (optional, best effort).
4. Reply with the link and a one-line description of each slide.

## Slide outline (details in `presentation/slides-content.md`)

1. **Title** — presentation name, short description, team & roles:
   - Saiyed Shizain — System design, core engineering & integration
   - Kartik Sanwal — Backend
   - Khushi — Frontend
   - Priya — Presentation
2. **How everything works** — the full data-flow diagram: Trigger → Diff Collector →
   Secret Scanner → Check Runner → Local Summarizer → Approval Gate / Autopilot
   verdict → Publisher (commit / push / optional PR / escalation).
3. **System design (HLD)** — layered component + data-flow diagram: entry surfaces
   (CLI, dashboard, HTTP API) → orchestration (manual pipeline, autopilot controller) →
   domain services (gitcollect, scan, checks, summarize, publish, store, auth, config,
   schema) → data/external (SQLite, `$APP_DATA_DIR` llama.cpp + GGUF, git, shell check,
   llama-server child, GitHub REST). Include the invariants strip from the content file.
4. **Day-to-day commands** — install (Linux/macOS `./scripts/install.sh`, Windows
   `.\scripts\install.ps1`), `llm setup`, manual flow (`prepare`, `status`, `approve`,
   `reject`), dashboard (`serve` → http://127.0.0.1:8000), autopilot (`serve --watch-repo`,
   `autopilot run|tick|status`, `--push-protected`), HTTP routes footnote.
5. **Future** — headline: packaging git-assist as an **AI-agent skill / MCP tool** so
   coding agents stop spending tokens on git commands; plus policy-as-code + signed
   commit receipts, atomic commit planner, workspace digest + merge radar, hunk picker
   + undo.

## Style direction

- The user's style inspiration is a Canva poster: **https://www.canva.com/d/1G3qpt9NwKI9Ib1**
  (I could not open it — login wall / unsupported client. Try opening it via Canva tools
  if possible; if not accessible, ask the user for a screenshot or description and
  otherwise use the direction below).
- **Design direction (poster / editorial tech):** bold, oversized title typography;
  generous whitespace; high-contrast palette — deep ink/charcoal background (or cream
  paper) with one strong accent (indigo/violet) and a warm secondary highlight (amber);
  monospace for commands, labels and diagram node names; thin rules, numbered sections,
  flat shapes (no glossy gradients); diagrams built from simple rounded boxes + arrows
  with clear labels. Keep slides readable from the back of a room; no walls of text.
- Visual consistency across slides 2 and 3 (same node style and colours).
- Keep the exact slide count: 5. No extra agenda/thank-you slide.

## How to use the composio MCP (Canva)

1. Run `COMPOSIO_SEARCH_TOOLS` with queries like `"canva create presentation"`,
   `"canva design"`, `"canva add slide text"` to discover the available Canva tool
   slugs and their schemas. Read the returned schemas before calling them.
2. Check the Canva connection: `COMPOSIO_MANAGE_CONNECTIONS` (toolkit `canva`). If it is
   not connected/active, share the returned connection link with the user and wait for
   them to connect it, then continue.
3. Create the presentation design (presentation/16:9), add the 5 slides, then add text
   and shapes per slide. Execute tools via `COMPOSIO_MULTI_EXECUTE_TOOL` (or
   `COMPOSIO_REMOTE_WORKBENCH` codemode if that is easier for many calls).
4. If a Canva "generate design from prompt" style tool exists, you may generate the
   layout from a rich prompt per slide and then patch the text — prefer whichever path
   yields a real editable Canva presentation containing the required content.
5. When done: get the design's share/edit URL, write it to `presentation/CANVA_LINK.txt`,
   and tell the user. If export (PNG/PDF) is available, save into `presentation/exports/`.

## Repo context (for accurate wording)

- Repo: `/home/ranxom/dev/Projects/git-assist` (Go 1.27, single binary; see `README.md`,
  `CLAUDE.md`).
- Two modes: manual human-in-the-loop gate and autonomous **autopilot** (polls every
  5 minutes; quiet period; secret/check gates; `COMMIT / SPLIT / WAIT` verdicts from
  Qwen2.5-Coder-1.5B on CPU via llama.cpp llama-server with JSON-schema output;
  multi-commit `SPLIT`; push policy: protected branches mirror to `origin/autosave/main`
  unless `AUTOPILOT_PUSH_PROTECTED=true` / `--push-protected`; escalates unsafe or
  unfinished work to the human approval queue).
- No cloud API keys, no Docker, no daemon, offline fallback (`LLM_MODE=heuristic`).
