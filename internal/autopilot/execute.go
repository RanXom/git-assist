package autopilot

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"git-assist/internal/pipeline"
	"git-assist/internal/publish"
	"git-assist/internal/schema"
	"git-assist/internal/store"
	"git-assist/internal/summarize"
)

// executeAuto turns an accepted COMMIT/SPLIT decision into real commits on the
// current branch (and an optional push). It records the run and its audit
// event and updates the autopilot state. Any failure before the commit is
// recorded as a FAILED auto run and escalated to the human approval queue.
func (c *Controller) executeAuto(ctx context.Context, st *store.AutopilotState, root, fp string, raw, redacted *schema.DiffPayload, report *schema.VerificationReport, decRes summarize.DecisionResult, now time.Time) (*Result, error) {
	dec := decRes.Decision
	dec.Normalize()
	if err := dec.Validate(redacted); err != nil {
		return c.escalate(ctx, st, root, fp, now, "invalid decision: "+err.Error(), err.Error())
	}
	draft := draftFromDecision(dec, redacted, report, decRes)
	ts := store.FormatTime(now)

	// One auto run per (repo, base, head, fingerprint, policy) snapshot; a
	// FAILED auto run for the same snapshot is reused on the next attempt.
	key := autoIdempotencyKey(root, raw, fp)
	fresh := &store.Run{
		ID:              newRunID(),
		IdempotencyKey:  key,
		RepoPath:        root,
		Branch:          raw.Branch,
		Status:          store.StatusCollected,
		Mode:            store.ModeAuto,
		DiffFingerprint: fp,
		Staged:          false,
		CreatedAt:       ts,
		UpdatedAt:       ts,
	}
	inserted, err := c.store.InsertRun(ctx, fresh)
	if err != nil {
		return c.failEscalate(ctx, st, root, fp, now, fmt.Errorf("create auto run: %w", err))
	}
	run := fresh
	if !inserted {
		existing, gerr := c.store.GetRunByIdempotencyKey(ctx, key)
		if gerr != nil {
			return c.failEscalate(ctx, st, root, fp, now, gerr)
		}
		switch existing.Status {
		case store.StatusCommitted:
			st.LastVerdict = "WAIT"
			st.LastReason = fmt.Sprintf("this snapshot was already auto-committed (run %s)", shortID(existing.ID))
			st.UpdatedAt = ts
			if serr := c.store.SaveAutopilotState(ctx, st); serr != nil {
				return nil, serr
			}
			return &Result{At: ts, Action: "wait", Verdict: "WAIT", Reason: st.LastReason, RunID: existing.ID}, nil
		case store.StatusCollected, store.StatusScanned, store.StatusSummarized, store.StatusFailed:
			run = existing
			run.Branch = raw.Branch
			run.DiffFingerprint = fp
		default:
			return c.failEscalate(ctx, st, root, fp, now, fmt.Errorf("auto run %s is in unexpected state %s", shortID(existing.ID), existing.Status))
		}
	}

	// Persist the prepare stages: SCANNED (redacted diff) -> SCANNED
	// (verification) -> SUMMARIZED (draft). Unlike the manual flow there is no
	// PENDING_APPROVAL stop: the decision to commit was made above.
	run.FinalCommitMessage = nil
	run.CommitSHA = nil
	run.PRURL = nil
	run.ErrorMessage = nil
	run.ExecLock = nil
	run.UpdatedAt = ts
	run.Status = store.StatusScanned
	run.DiffJSON = mustJSON(redacted)
	run.VerificationJSON = ""
	run.DraftJSON = ""
	saveStage := func() error {
		if err := c.store.SavePrepareState(ctx, run); err != nil {
			c.store.FailAutoRun(context.Background(), run.ID, err.Error(), c.now())
			return err
		}
		return nil
	}
	if err := saveStage(); err != nil {
		return c.failEscalate(ctx, st, root, fp, now, err)
	}
	run.VerificationJSON = mustJSON(report)
	if err := saveStage(); err != nil {
		return c.failEscalate(ctx, st, root, fp, now, err)
	}
	run.DraftJSON = mustJSON(draft)
	run.Status = store.StatusSummarized
	run.UpdatedAt = ts
	if err := saveStage(); err != nil {
		return c.failEscalate(ctx, st, root, fp, now, err)
	}

	fail := func(err error) (*Result, error) {
		bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c.store.FailAutoRun(bg, run.ID, err.Error(), c.now())
		return c.failEscalate(ctx, st, root, fp, now, err)
	}

	// Execute the planned commits on the current branch, staging exactly the
	// planned files per commit (never `git add -A`).
	g := &publish.Git{Dir: root, Remote: c.cfg.GitRemote}
	headFull, err := g.HeadSHA(ctx)
	if err != nil {
		return fail(err)
	}
	if !strings.HasPrefix(headFull, raw.HeadSHA) {
		return fail(fmt.Errorf("%w: HEAD moved from %s to %s", pipeline.ErrWorkingTreeChanged, raw.HeadSHA, shortSHA(headFull)))
	}
	autoCommits := make([]AutoCommit, 0, len(dec.Commits))
	for i, pc := range dec.Commits {
		if err := g.StagePaths(ctx, pc.Files); err != nil {
			return fail(fmt.Errorf("commit %d/%d: %w", i+1, len(dec.Commits), err))
		}
		staged, err := g.StagedPaths(ctx)
		if err != nil {
			return fail(fmt.Errorf("commit %d/%d: %w", i+1, len(dec.Commits), err))
		}
		if !samePathSet(staged, pc.Files) {
			return fail(fmt.Errorf("commit %d/%d: staged files differ from the planned files", i+1, len(dec.Commits)))
		}
		sha, err := g.Commit(ctx, pc.Message)
		if err != nil {
			return fail(fmt.Errorf("commit %d/%d: %w", i+1, len(dec.Commits), err))
		}
		autoCommits = append(autoCommits, AutoCommit{Message: pc.Message, SHA: sha, Files: pc.Files})
	}
	tip := autoCommits[len(autoCommits)-1].SHA

	// Push (never forced). A push failure leaves the run COMMITTED with an
	// explanatory error message; it is not rolled back.
	var errNote *string
	pushTarget := ""
	if c.ctl.Push {
		target, perr := c.pushCommitted(ctx, g, raw.Branch)
		if perr != nil {
			msg := "push failed: " + perr.Error()
			errNote = &msg
		} else {
			pushTarget = target
		}
	}

	noteParts := []string{"verdict=" + string(dec.Verdict)}
	if len(autoCommits) > 1 {
		noteParts = append(noteParts, fmt.Sprintf("commits=%d", len(autoCommits)))
	}
	if dec.Reason != "" {
		noteParts = append(noteParts, "reason="+dec.Reason)
	}
	if pushTarget != "" {
		noteParts = append(noteParts, "pushed="+pushTarget)
	} else if errNote != nil {
		noteParts = append(noteParts, *errNote)
	}

	bg, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	finalRun, err := c.store.CompleteAutoRun(bg, run.ID, raw.Branch, tip, mustJSON(autoCommits), dec.Commits[0].Message, strings.Join(noteParts, "; "), errNote, c.now())
	if err != nil {
		return c.failEscalate(ctx, st, root, fp, now, fmt.Errorf("record auto commit: %w", err))
	}

	// Reset cycle tracking: the working tree changed (or is clean) now.
	st.LastFingerprint = ""
	st.StableSince = ""
	st.CyclesSeen = 0
	st.WaitStreak = 0
	st.EscalatedFingerprint = ""
	st.LastVerdict = string(dec.Verdict)
	st.LastReason = fmt.Sprintf("committed %d commit(s)", len(autoCommits))
	if dec.Reason != "" {
		st.LastReason += ": " + dec.Reason
	}
	st.LastError = ""
	st.LastRunID = finalRun.ID
	st.LastCommitSHA = tip
	st.LastCommitAt = store.FormatTime(c.now())
	st.UpdatedAt = store.FormatTime(c.now())
	if serr := c.store.SaveAutopilotState(bg, st); serr != nil {
		return nil, serr
	}

	shas := make([]string, len(autoCommits))
	for i := range autoCommits {
		shas[i] = autoCommits[i].SHA
	}
	res := &Result{
		At:         ts,
		Action:     "committed",
		Verdict:    string(dec.Verdict),
		Reason:     st.LastReason,
		RunID:      finalRun.ID,
		Commits:    len(autoCommits),
		CommitSHAs: shas,
		PushedTo:   pushTarget,
	}
	if errNote != nil {
		res.PushError = *errNote
	}
	return res, nil
}

// failEscalate records the failure in the autopilot state and hands the
// snapshot to the human approval queue.
func (c *Controller) failEscalate(ctx context.Context, st *store.AutopilotState, root, fp string, now time.Time, cause error) (*Result, error) {
	return c.escalate(ctx, st, root, fp, now, "automatic commit failed: "+cause.Error(), cause.Error())
}

// pushCommitted pushes the freshly created commits. Protected branches are
// never pushed by default: the commits are mirrored to
// <autosavePrefix><branch> instead. Non-protected branches are pushed
// fast-forward to their upstream, and with PushProtected enabled protected
// branches are pushed directly like any other branch. Nothing here ever forces.
func (c *Controller) pushCommitted(ctx context.Context, g *publish.Git, branch string) (string, error) {
	remote := c.cfg.GitRemote
	if remote == "" {
		remote = "origin"
	}
	pushCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if c.isProtectedBranch(branch) && !c.ctl.PushProtected {
		remoteBranch := strings.TrimSuffix(c.ctl.AutosavePrefix, "/") + "/" + branch
		if err := g.PushHeadToBranch(pushCtx, remote, remoteBranch); err != nil {
			return "", err
		}
		return remote + "/" + remoteBranch, nil
	}
	if err := g.Push(pushCtx, branch); err != nil {
		return "", err
	}
	return remote + "/" + branch, nil
}

// recentAutoSubjects returns subjects of recent autopilot commits, newest first.
func (c *Controller) recentAutoSubjects(ctx context.Context) []string {
	runs, err := c.store.ListRuns(ctx, "", 60)
	if err != nil {
		return nil
	}
	var out []string
	for i := range runs {
		r := &runs[i]
		if r.Mode != store.ModeAuto || r.Status != store.StatusCommitted {
			continue
		}
		if strings.TrimSpace(r.CommitsJSON) != "" {
			var commits []AutoCommit
			if json.Unmarshal([]byte(r.CommitsJSON), &commits) == nil && len(commits) > 0 {
				for j := len(commits) - 1; j >= 0; j-- {
					if s := firstLineOf(commits[j].Message); s != "" {
						out = append(out, s)
					}
					if len(out) >= 4 {
						return out
					}
				}
				continue
			}
		}
		if r.FinalCommitMessage != nil {
			if s := firstLineOf(*r.FinalCommitMessage); s != "" {
				out = append(out, s)
			}
		}
		if len(out) >= 4 {
			break
		}
	}
	if len(out) > 4 {
		out = out[:4]
	}
	return out
}

// draftFromDecision builds the human-facing draft stored with an auto run from
// the planner decision (first commit message, one bullet per commit).
func draftFromDecision(dec schema.AutoDecision, redacted *schema.DiffPayload, report *schema.VerificationReport, res summarize.DecisionResult) schema.UpdateDraft {
	bullets := make([]string, 0, len(dec.Commits)+1)
	for _, pc := range dec.Commits {
		bullets = append(bullets, truncRunes(fmt.Sprintf("%s (%d file(s))", firstLineOf(pc.Message), len(pc.Files)), 240))
	}
	if dec.Reason != "" {
		bullets = append(bullets, truncRunes("Autopilot: "+dec.Reason, 240))
	}
	if len(bullets) > 10 {
		bullets = bullets[:10]
	}
	d := schema.UpdateDraft{
		CommitMessage:     dec.Commits[0].Message,
		PRTitle:           truncRunes("Daily Update: "+firstLineOf(dec.Commits[0].Message), 150),
		SummaryBullets:    bullets,
		RiskFlags:         []string{},
		RecommendedAction: schema.ActionReadyForApproval,
	}
	d.Normalize()
	summarize.ApplyPolicy(&d, redacted, report, res.Fallback)
	if err := d.Validate(); err != nil {
		// Should not happen; fall back to the deterministic draft.
		h := summarize.HeuristicDraft(redacted, report)
		summarize.ApplyPolicy(&h, redacted, report, res.Fallback)
		return h
	}
	return d
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("marshal %T: %v", v, err))
	}
	return string(b)
}

func samePathSet(a, b []string) bool {
	sa := map[string]bool{}
	for _, p := range a {
		sa[p] = true
	}
	sb := map[string]bool{}
	for _, p := range b {
		sb[p] = true
	}
	if len(sa) != len(sb) {
		return false
	}
	for k := range sa {
		if !sb[k] {
			return false
		}
	}
	return true
}

func firstLineOf(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}

func truncRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return strings.TrimSpace(string(r[:max]))
}
