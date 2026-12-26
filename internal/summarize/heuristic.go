package summarize

import (
	"fmt"
	"strings"

	"git-assist/internal/schema"
)

// HeuristicDraft builds a deterministic, offline summary from diff stats and
// the verification report. It is used when no local model is available and in
// LLM_MODE=heuristic.
func HeuristicDraft(p *schema.DiffPayload, report *schema.VerificationReport) schema.UpdateDraft {
	files, adds, dels := p.Stats()
	draft := schema.UpdateDraft{
		SummaryBullets:    []string{},
		RiskFlags:         []string{},
		RecommendedAction: schema.ActionReadyForApproval,
	}

	scope := commonScope(p.Files)
	typ := "chore"
	if files > 0 && allStatus(p.Files, "A") {
		typ = "feat"
	}
	plural := "s"
	if files == 1 {
		plural = ""
	}
	draft.CommitMessage = fmt.Sprintf("%s(%s): update %d file%s (+%d/-%d)", typ, scope, files, plural, adds, dels)

	repoName := strings.TrimPrefix(p.Repo, "local/")
	draft.PRTitle = fmt.Sprintf("Daily Update: %d file%s changed in %s", files, plural, repoName)

	const maxFileBullets = 5
	for i, f := range p.Files {
		if i >= maxFileBullets {
			break
		}
		draft.SummaryBullets = append(draft.SummaryBullets,
			fmt.Sprintf("%s %s (+%d/-%d)", statusWord(f.Status), f.Path, f.Additions, f.Deletions))
	}
	if files > maxFileBullets {
		draft.SummaryBullets = append(draft.SummaryBullets,
			fmt.Sprintf("...and %d more file%s", files-maxFileBullets, plural))
	}

	if report != nil {
		switch {
		case report.CheckSkipped():
			draft.SummaryBullets = append(draft.SummaryBullets, "Checks: not configured")
		case report.CheckPassed:
			draft.SummaryBullets = append(draft.SummaryBullets, fmt.Sprintf("Checks: passed (%s)", report.CheckCommand))
		default:
			draft.SummaryBullets = append(draft.SummaryBullets,
				fmt.Sprintf("Checks: FAILED (exit %d, %s)", report.CheckExitCode, report.CheckCommand))
		}
		if report.SecretsFound > 0 {
			draft.SummaryBullets = append(draft.SummaryBullets,
				fmt.Sprintf("Secrets: %d span(s) redacted in %s", report.SecretsFound, strings.Join(report.RedactedPaths, ", ")))
		}
		if len(draft.SummaryBullets) > 10 {
			draft.SummaryBullets = draft.SummaryBullets[:10]
		}
	}

	draft.Normalize()
	return draft
}

func allStatus(files []schema.DiffFile, status string) bool {
	if len(files) == 0 {
		return false
	}
	for _, f := range files {
		if f.Status != status {
			return false
		}
	}
	return true
}

func statusWord(status string) string {
	switch status {
	case "A":
		return "Added"
	case "D":
		return "Deleted"
	case "M":
		return "Modified"
	default:
		return "Changed"
	}
}

func commonScope(files []schema.DiffFile) string {
	scope := ""
	for _, f := range files {
		parts := strings.Split(f.Path, "/")
		if len(parts) < 2 {
			return "repo"
		}
		if scope == "" {
			scope = parts[0]
		} else if scope != parts[0] {
			return "repo"
		}
	}
	scope = sanitizeScope(scope)
	if scope == "" {
		return "repo"
	}
	return scope
}

func sanitizeScope(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) > 20 {
		out = out[:20]
	}
	return out
}
