package cli

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/lipgloss/table"

	"git-assist/internal/autopilot"
	"git-assist/internal/pipeline"
	"git-assist/internal/schema"
	"git-assist/internal/store"
)

var (
	styleTitle      = lipgloss.NewStyle().Bold(true)
	styleSection    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("212"))
	styleMuted      = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	styleKey        = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	styleOK         = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	styleWarn       = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	styleErr        = lipgloss.NewStyle().Foreground(lipgloss.Color("203"))
	styleAdd        = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	styleDel        = lipgloss.NewStyle().Foreground(lipgloss.Color("203"))
	styleInfo       = lipgloss.NewStyle().Foreground(lipgloss.Color("111"))
	styleAccent     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("212"))
	stylePanel      = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("240")).Padding(1, 2)
	styleBadgeOK    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("42"))
	styleBadgeWarn  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("214"))
	styleBadgeErr   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("203"))
	styleBadgeInfo  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("111"))
	styleBadgeMuted = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("245"))
)

func box(content string) string { return stylePanel.Render(content) }

func kv(label, value string) string {
	return styleKey.Width(11).Render(label) + " " + value
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func indentLines(s, prefix string) string {
	return strings.ReplaceAll(s, "\n", "\n"+prefix)
}

func statusBadge(s store.Status) string {
	switch s {
	case store.StatusPendingApproval:
		return styleBadgeWarn.Render("● PENDING_APPROVAL")
	case store.StatusCommitted:
		return styleBadgeOK.Render("✔ COMMITTED")
	case store.StatusApproved, store.StatusEdited:
		return styleBadgeInfo.Render("✔ " + string(s))
	case store.StatusRejected:
		return styleBadgeErr.Render("✖ REJECTED")
	case store.StatusFailed:
		return styleBadgeErr.Render("! FAILED")
	default:
		return styleBadgeMuted.Render("• " + string(s))
	}
}

func actionBadge(a schema.RecommendedAction) string {
	switch a {
	case schema.ActionReadyForApproval:
		return styleBadgeOK.Render(string(a))
	case schema.ActionNeedsReview:
		return styleBadgeWarn.Render(string(a))
	case schema.ActionBlock:
		return styleBadgeErr.Render(string(a))
	default:
		return styleBadgeMuted.Render(string(a))
	}
}

func checkSummaryLine(report *schema.VerificationReport) string {
	switch {
	case report.CheckSkipped():
		return styleMuted.Render("not configured")
	case report.CheckPassed:
		return styleOK.Render("✔ passed") + " " + styleMuted.Render(fmt.Sprintf("(exit 0) %s", report.CheckCommand))
	default:
		return styleErr.Render("✖ FAILED") + " " + styleMuted.Render(fmt.Sprintf("(exit %d) %s", report.CheckExitCode, report.CheckCommand))
	}
}

func secretsSummaryLine(report *schema.VerificationReport) string {
	if report.SecretsFound > 0 {
		return styleErr.Render(fmt.Sprintf("%d redacted", report.SecretsFound)) + " " + styleMuted.Render(strings.Join(report.RedactedPaths, ", "))
	}
	return styleOK.Render("none detected")
}

// renderPreparedPanel shows the result of `prepare`.
func renderPreparedPanel(res *pipeline.PrepareResult) string {
	run := res.Run
	payload, _ := run.DiffPayload()
	report, _ := run.Verification()
	draft, _ := run.Draft()

	title := "Prepared — waiting for human approval"
	if res.Existing {
		title = "Existing run for this exact diff (idempotent — nothing was re-run)"
	}
	lines := []string{styleTitle.Render(title), ""}
	lines = append(lines, kv("Run", run.ID))
	lines = append(lines, kv("Status", statusBadge(run.Status)))

	repoLine := run.RepoPath
	branch := run.Branch
	if run.Staged {
		branch += styleMuted.Render(" (staged only)")
	}
	lines = append(lines, kv("Repo", repoLine))
	lines = append(lines, kv("Branch", branch))
	if payload != nil {
		files, adds, dels := payload.Stats()
		diffLine := fmt.Sprintf("%d file(s)  %s  %s", files, styleAdd.Render(fmt.Sprintf("+%d", adds)), styleDel.Render(fmt.Sprintf("-%d", dels)))
		if payload.Truncated {
			diffLine += "  " + styleWarn.Render("(truncated)")
		}
		lines = append(lines, kv("Diff", diffLine))
		lines = append(lines, kv("Base", payload.BaseRef+" @ "+payload.HeadSHA))
	}
	if report != nil {
		lines = append(lines, kv("Checks", checkSummaryLine(report)))
		lines = append(lines, kv("Secrets", secretsSummaryLine(report)))
		if report.BlockedReason != nil {
			lines = append(lines, kv("Blocked", styleErr.Render(*report.BlockedReason)))
		}
	}
	if res.Engine != "" {
		lines = append(lines, kv("Summarizer", res.Engine))
	}
	if draft != nil {
		lines = append(lines, "", styleSection.Render("DRAFT"))
		lines = append(lines, kv("Commit", indentLines(draft.CommitMessage, "           ")))
		lines = append(lines, kv("PR title", draft.PRTitle))
		for i, b := range draft.SummaryBullets {
			label := ""
			if i == 0 {
				label = styleKey.Width(11).Render("Summary")
			} else {
				label = strings.Repeat(" ", 11)
			}
			lines = append(lines, label+" • "+b)
		}
		flags := styleMuted.Render("none")
		if len(draft.RiskFlags) > 0 {
			flagged := make([]string, len(draft.RiskFlags))
			for i, f := range draft.RiskFlags {
				flagged[i] = styleWarn.Render(f)
			}
			flags = strings.Join(flagged, " ")
		}
		lines = append(lines, kv("Risk flags", flags))
		lines = append(lines, kv("Action", actionBadge(draft.RecommendedAction)+styleMuted.Render(" (advisory)")))
	}
	lines = append(lines, "", styleMuted.Render("Next:"))
	lines = append(lines, "  "+styleAccent.Render("update-assistant status --run-id "+shortID(run.ID)+"   ")+styleMuted.Render("# full detail"))
	lines = append(lines, "  "+styleAccent.Render("update-assistant approve --run-id "+shortID(run.ID)+"  ")+styleMuted.Render("# interactive review, or add --yes"))
	lines = append(lines, "  "+styleAccent.Render("update-assistant serve                     ")+styleMuted.Render("# browser approval queue"))
	return box(strings.Join(lines, "\n")) + "\n"
}

// renderRunDetail renders `status --run-id`.
func renderRunDetail(run *store.Run, events []store.ApprovalEvent) string {
	payload, _ := run.DiffPayload()
	report, _ := run.Verification()
	draft, _ := run.Draft()

	var b strings.Builder
	header := statusBadge(run.Status)
	if run.Mode == store.ModeAuto {
		header += "  " + styleBadgeInfo.Render("AUTOPILOT")
	}
	b.WriteString(header + "  " + styleMuted.Render("run ") + run.ID + "\n")
	b.WriteString(kv("Repo", run.RepoPath) + "\n")
	branch := run.Branch
	if run.Staged {
		branch += styleMuted.Render("  (staged only)")
	}
	b.WriteString(kv("Branch", branch) + "\n")
	b.WriteString(kv("Created", run.CreatedAt) + "\n")
	b.WriteString(kv("Updated", run.UpdatedAt) + "\n\n")

	if report != nil {
		b.WriteString(styleSection.Render("VERIFICATION") + "\n")
		var vb strings.Builder
		vb.WriteString("Checks   " + checkSummaryLine(report) + "\n")
		if tail := strings.TrimSpace(report.CheckLogTail); tail != "" {
			lines := strings.Split(strings.TrimRight(report.CheckLogTail, "\n"), "\n")
			if len(lines) > 12 {
				lines = append([]string{"…"}, lines[len(lines)-12:]...)
			}
			for _, l := range lines {
				vb.WriteString("  " + styleMuted.Render(l) + "\n")
			}
		}
		vb.WriteString("Secrets  " + secretsSummaryLine(report) + "\n")
		if report.BlockedReason != nil {
			vb.WriteString("Blocked  " + styleErr.Render(*report.BlockedReason) + "\n")
		}
		b.WriteString(box(strings.TrimRight(vb.String(), "\n")) + "\n\n")
	}

	if payload != nil {
		files, adds, dels := payload.Stats()
		b.WriteString(styleSection.Render("DIFF") + "\n")
		statLine := fmt.Sprintf("%d file(s)  %s  %s", files, styleAdd.Render(fmt.Sprintf("+%d", adds)), styleDel.Render(fmt.Sprintf("-%d", dels)))
		if payload.Truncated {
			statLine += "  " + styleWarn.Render("(truncated)")
		}
		b.WriteString(statLine + "\n")
		rows := make([][]string, 0, len(payload.Files))
		for _, f := range payload.Files {
			rows = append(rows, []string{f.Status, f.Path, fmt.Sprintf("+%d", f.Additions), fmt.Sprintf("-%d", f.Deletions)})
		}
		t := table.New().
			Border(lipgloss.HiddenBorder()).
			Headers("ST", "PATH", "+", "-").
			Rows(rows...).
			StyleFunc(func(row, col int) lipgloss.Style {
				base := lipgloss.NewStyle().Padding(0, 1)
				if row == table.HeaderRow {
					return base.Bold(true).Foreground(lipgloss.Color("244"))
				}
				if row >= 0 && row < len(rows) {
					switch col {
					case 0:
						switch rows[row][0] {
						case "A":
							return base.Foreground(lipgloss.Color("42"))
						case "D":
							return base.Foreground(lipgloss.Color("203"))
						case "M":
							return base.Foreground(lipgloss.Color("111"))
						}
					case 2:
						return base.Foreground(lipgloss.Color("42")).Align(lipgloss.Right)
					case 3:
						return base.Foreground(lipgloss.Color("203")).Align(lipgloss.Right)
					}
				}
				return base
			})
		b.WriteString(t.Render() + "\n\n")
	}

	if draft != nil {
		b.WriteString(styleSection.Render("DRAFT") + "\n")
		b.WriteString(kv("Commit", indentLines(draft.CommitMessage, "           ")) + "\n")
		b.WriteString(kv("PR title", draft.PRTitle) + "\n")
		for i, s := range draft.SummaryBullets {
			label := strings.Repeat(" ", 11)
			if i == 0 {
				label = styleKey.Width(11).Render("Summary")
			}
			b.WriteString(label + " • " + s + "\n")
		}
		flags := styleMuted.Render("none")
		if len(draft.RiskFlags) > 0 {
			flagged := make([]string, len(draft.RiskFlags))
			for i, f := range draft.RiskFlags {
				flagged[i] = styleWarn.Render(f)
			}
			flags = strings.Join(flagged, " ")
		}
		b.WriteString(kv("Risk flags", flags) + "\n")
		b.WriteString(kv("Action", actionBadge(draft.RecommendedAction)+styleMuted.Render(" (advisory)")) + "\n\n")
	}

	if strings.TrimSpace(run.CommitsJSON) != "" {
		var commits []struct {
			Message string   `json:"message"`
			SHA     string   `json:"sha"`
			Files   []string `json:"files"`
		}
		if err := json.Unmarshal([]byte(run.CommitsJSON), &commits); err == nil && len(commits) > 0 {
			b.WriteString(styleSection.Render("AUTO COMMITS") + "\n")
			for _, c := range commits {
				fmt.Fprintf(&b, "  %s  %s  %s\n", styleMuted.Render(shortSHA(c.SHA)), firstLine(c.Message), styleMuted.Render(fmt.Sprintf("(%d file(s))", len(c.Files))))
			}
			b.WriteString("\n")
		}
	}

	if run.FinalCommitMessage != nil || run.CommitSHA != nil || run.PRURL != nil || run.ErrorMessage != nil {
		b.WriteString(styleSection.Render("OUTCOME") + "\n")
		if run.FinalCommitMessage != nil {
			b.WriteString(kv("Message", indentLines(*run.FinalCommitMessage, "           ")) + "\n")
		}
		if run.CommitSHA != nil {
			b.WriteString(kv("Commit", *run.CommitSHA) + "\n")
		}
		if run.PRURL != nil {
			b.WriteString(kv("Draft PR", *run.PRURL) + "\n")
		}
		if run.ErrorMessage != nil {
			b.WriteString(kv("Error", styleErr.Render(*run.ErrorMessage)) + "\n")
		}
		b.WriteString("\n")
	}

	if len(events) > 0 {
		b.WriteString(styleSection.Render("AUDIT TRAIL") + "\n")
		for _, e := range events {
			note := ""
			if e.Note != nil && *e.Note != "" {
				note = "  " + styleMuted.Render(*e.Note)
			}
			fmt.Fprintf(&b, "  %s  %-6s  %s%s\n", styleMuted.Render(e.CreatedAt), e.Actor, styleTitle.Render(strings.ReplaceAll(e.Action, "_", " ")), note)
		}
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

// renderRunList renders the recent-runs overview.
func renderRunList(runs []store.Run) string {
	rows := make([][]string, 0, len(runs))
	for i := range runs {
		r := &runs[i]
		outcome := styleMuted.Render("—")
		if r.CommitSHA != nil {
			outcome = shortSHA(*r.CommitSHA)
			if r.PRURL != nil {
				outcome += " +PR"
			}
		}
		if r.Status == store.StatusFailed && r.ErrorMessage != nil {
			outcome = styleErr.Render("failed")
		}
		if r.Status == store.StatusRejected {
			outcome = styleMuted.Render("rejected")
		}
		rows = append(rows, []string{
			string(r.Status),
			shortID(r.ID),
			filepath.Base(r.RepoPath),
			r.Branch,
			r.UpdatedAt,
			outcome,
		})
	}
	t := table.New().
		Border(lipgloss.RoundedBorder()).
		Headers("STATUS", "RUN", "REPO", "BRANCH", "UPDATED (UTC)", "OUTCOME").
		Rows(rows...).
		StyleFunc(func(row, col int) lipgloss.Style {
			base := lipgloss.NewStyle().Padding(0, 1)
			if row == table.HeaderRow {
				return base.Bold(true).Foreground(lipgloss.Color("244"))
			}
			if row >= 0 && row < len(rows) && col == 0 {
				switch store.Status(rows[row][0]) {
				case store.StatusPendingApproval:
					return base.Foreground(lipgloss.Color("214")).Bold(true)
				case store.StatusCommitted:
					return base.Foreground(lipgloss.Color("42")).Bold(true)
				case store.StatusRejected, store.StatusFailed:
					return base.Foreground(lipgloss.Color("203"))
				case store.StatusApproved, store.StatusEdited:
					return base.Foreground(lipgloss.Color("111"))
				}
			}
			return base
		})
	out := t.Render() + "\n" + styleMuted.Render("Inspect: update-assistant status --run-id <run>   ·   Approve: update-assistant approve --run-id <run>") + "\n"
	return out
}

// renderApprovedPanel shows the outcome of `approve`.
func renderApprovedPanel(res *pipeline.ApproveResult) string {
	run := res.Run
	title := "Approved & executed"
	if res.AlreadyDone {
		title = "Run was already committed (idempotent — nothing new executed)"
	}
	lines := []string{styleTitle.Render(title), ""}
	lines = append(lines, kv("Run", run.ID))
	lines = append(lines, kv("Status", statusBadge(run.Status)))
	lines = append(lines, kv("Branch", run.Branch))
	if run.CommitSHA != nil {
		lines = append(lines, kv("Commit", *run.CommitSHA))
	} else {
		lines = append(lines, kv("Commit", styleMuted.Render("—")))
	}
	if run.FinalCommitMessage != nil {
		lines = append(lines, kv("Message", firstLine(*run.FinalCommitMessage)))
	}
	if run.PRURL != nil {
		lines = append(lines, kv("Draft PR", *run.PRURL))
	} else {
		lines = append(lines, kv("Draft PR", styleMuted.Render("—")))
	}
	if run.ErrorMessage != nil {
		lines = append(lines, kv("Note", styleWarn.Render(*run.ErrorMessage)))
	}
	return box(strings.Join(lines, "\n")) + "\n"
}

// renderRejectedPanel shows the outcome of `reject`.
func renderRejectedPanel(run *store.Run, reason string) string {
	lines := []string{styleTitle.Render("Run rejected (terminal)"), ""}
	lines = append(lines, kv("Run", run.ID))
	lines = append(lines, kv("Status", statusBadge(run.Status)))
	if strings.TrimSpace(reason) != "" {
		lines = append(lines, kv("Reason", reason))
	}
	lines = append(lines, "", styleMuted.Render("Nothing was committed. Run prepare again to create a new update."))
	return box(strings.Join(lines, "\n")) + "\n"
}

// ---------------------------------------------------------------------------
// Autopilot rendering
// ---------------------------------------------------------------------------

func autopilotVerdictBadge(v string) string {
	switch v {
	case "COMMIT", "SPLIT":
		return styleBadgeOK.Render("✔ " + v)
	case "ESCALATE":
		return styleBadgeWarn.Render("⚠ ESCALATE")
	case "WAIT":
		return styleBadgeWarn.Render("… WAIT")
	case "IDLE":
		return styleBadgeMuted.Render("· IDLE")
	case "PAUSED":
		return styleBadgeMuted.Render("‖ PAUSED")
	default:
		if v == "" {
			return styleBadgeMuted.Render("· —")
		}
		return styleBadgeMuted.Render(v)
	}
}

func timeOfTimestamp(ts string) string {
	if len(ts) >= 19 {
		return ts[11:19]
	}
	return ts
}

// renderAutopilotLine renders one line per cycle for `autopilot run` / serve.
func renderAutopilotLine(res *autopilot.Result) string {
	line := styleMuted.Render(timeOfTimestamp(res.At)) + "  " + autopilotVerdictBadge(res.Verdict) + "  " + res.Reason
	if res.RunID != "" {
		line += styleMuted.Render("  run " + shortID(res.RunID))
	}
	if len(res.CommitSHAs) > 0 {
		shorts := make([]string, len(res.CommitSHAs))
		for i, s := range res.CommitSHAs {
			shorts[i] = shortSHA(s)
		}
		line += "  " + styleAccent.Render(strings.Join(shorts, " "))
	}
	if res.PushedTo != "" {
		line += "  " + styleOK.Render("pushed → "+res.PushedTo)
	}
	if res.PushError != "" {
		line += "  " + styleWarn.Render(res.PushError)
	}
	return line
}

// renderAutopilotResult renders the outcome of `autopilot tick`.
func renderAutopilotResult(res *autopilot.Result, st *autopilot.Status) string {
	lines := []string{styleTitle.Render("Autopilot cycle"), ""}
	lines = append(lines, kv("Verdict", autopilotVerdictBadge(res.Verdict)+"  "+styleMuted.Render("("+res.Action+")")))
	if res.Reason != "" {
		lines = append(lines, kv("Reason", res.Reason))
	}
	if res.RunID != "" {
		lines = append(lines, kv("Run", res.RunID))
	}
	if res.Commits > 0 {
		shorts := make([]string, len(res.CommitSHAs))
		for i, s := range res.CommitSHAs {
			shorts[i] = shortSHA(s)
		}
		lines = append(lines, kv("Commits", fmt.Sprintf("%d  %s", res.Commits, strings.Join(shorts, " "))))
	}
	if res.PushedTo != "" {
		lines = append(lines, kv("Pushed", styleOK.Render(res.PushedTo)))
	}
	if res.PushError != "" {
		lines = append(lines, kv("Push error", styleWarn.Render(res.PushError)))
	}
	if st != nil {
		state := "active"
		switch {
		case st.Paused:
			state = "paused"
		case !st.Exists:
			state = "no state yet"
		}
		lines = append(lines, kv("State", state))
		if st.LastTickAt != "" {
			lines = append(lines, kv("Last tick", st.LastTickAt))
		}
	}
	return box(strings.Join(lines, "\n")) + "\n"
}

// renderAutopilotStatus renders `autopilot status`.
func renderAutopilotStatus(st *autopilot.Status) string {
	lines := []string{styleTitle.Render("Autopilot status"), ""}
	lines = append(lines, kv("Repo", st.RepoPath))
	state := "○ no cycles yet"
	switch {
	case st.Paused:
		state = "‖ paused"
	case st.Exists:
		state = "● watching (state persisted)"
	}
	lines = append(lines, kv("State", state))
	lines = append(lines, kv("Interval", (time.Duration(st.IntervalSeconds)*time.Second).String()+"  "+
		styleMuted.Render("(quiet "+(time.Duration(st.QuietSeconds)*time.Second).String()+")")))
	checks := "optional"
	if st.RequireChecks {
		checks = "required"
	}
	lines = append(lines, kv("Checks", checks))
	push := "off"
	if st.Push {
		if st.PushProtected {
			push = "on · direct push allowed to " + strings.Join(st.ProtectedBranches, ", ") + " (fast-forward, never forced)"
		} else {
			push = "on · protected (" + strings.Join(st.ProtectedBranches, ", ") + ") → " + st.AutosavePrefix + "<branch>; other branches push to upstream"
		}
	}
	lines = append(lines, kv("Push", push))
	lines = append(lines, kv("Escalate", fmt.Sprintf("after %d stable cycle(s); min changed lines %d", st.EscalateAfterCycles, st.MinChangedLines)))

	if !st.Exists {
		lines = append(lines, "", styleMuted.Render("No autopilot state yet for this repo. Run `update-assistant autopilot tick --repo <path>` or `serve --watch-repo <path>`."))
		return box(strings.Join(lines, "\n")) + "\n"
	}
	lines = append(lines, "", styleSection.Render("LAST CYCLE"))
	lines = append(lines, kv("Tick", st.LastTickAt))
	v := "—"
	if st.LastVerdict != "" {
		v = autopilotVerdictBadge(st.LastVerdict)
	}
	lines = append(lines, kv("Verdict", v+"  "+st.LastReason))
	if st.LastCommitSHA != "" {
		lines = append(lines, kv("Commit", shortSHA(st.LastCommitSHA)+"  "+styleMuted.Render("at "+st.LastCommitAt)))
	}
	if st.LastRunID != "" {
		lines = append(lines, kv("Run", st.LastRunID))
	}
	esc := "no"
	if st.Escalated {
		esc = "yes — waiting in the approval queue"
	}
	lines = append(lines, kv("Escalated", esc))
	if st.LastError != "" {
		lines = append(lines, kv("Last error", styleErr.Render(st.LastError)))
	}
	return box(strings.Join(lines, "\n")) + "\n"
}
