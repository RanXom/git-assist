# Git Assist — Hackathon Presentation

**Title:** Git Assist — AI Autopilot for Git
**Tagline:** You code. It commits.

- **Canva (view):** https://www.canva.com/d/6Tpv1taD7Yym9H0
- **Canva (edit):** https://www.canva.com/d/3_-l9uUUZGHxMMt
- **Offline copies:** [`git-assist-deck.pdf`](./git-assist-deck.pdf) · [`git-assist-deck.pptx`](./git-assist-deck.pptx)

## Team

| Member | Role |
|---|---|
| Saiyed Shizain | Core, system design & integration |
| Kartik Sanwal | Backend |
| Khushi | Frontend |
| Priya | Presentation |

## Slides

1. **Title & team** — Git Assist: an AI autopilot for Git. You code, it commits. Local AI, no cloud keys, human escalation.
2. **How it works** — the shared pipeline (working tree → collector → scan/checks → local LLM → gate → commit/push) and the opt-in autopilot loop with `COMMIT | SPLIT | WAIT` verdicts and push policy.
3. **System design (HLD)** — three entry surfaces (CLI, HTTP API, dashboard) over one pipeline orchestrator, five shared services, SQLite state & audit, and external boundaries (git, checks, managed `llama-server`, GitHub REST).
4. **Day-to-day commands & endpoints** — `prepare`, `status`, `approve`, `reject`, `serve --watch-repo`, `autopilot`, `llm setup` plus the `serve` HTTP routes and a quick `curl` example.
5. **What's next** — flagship idea: expose Git Assist as an **AI agent skill / MCP tool** so coding agents don't burn tokens running `git add / commit / push`. Plus commit-stack planner, policy-as-code with signed approval receipts, workspace digest, and undo / branch tidy-up.

## Design notes

- 1920×1080 slides, dark poster-style theme: near-black `#0B0F14`, lime `#A3E635`, cyan `#22D3EE`, amber `#FACC15`, pink `#F472B6`.
- Built as native editable Canva elements (text, rounded shapes) via the Canva MCP, not flat images.
- The linked style-reference poster could not be opened (Canva login/Cloudflare wall and the share link was not resolvable from the connected Canva account), so the deck follows a bold poster-style layout with its own palette.
