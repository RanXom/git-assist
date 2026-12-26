// Package autopilot implements the autonomous mode: a controller watches a git
// working tree and, once changes are stable, safe and look complete, commits
// them itself (possibly as several atomic commits) and pushes. Whenever the
// safety gates are not satisfied — secrets, failing checks, a model that says
// "work in progress", or a failed automatic commit — it stops and escalates the
// snapshot to the normal human approval queue instead.
package autopilot

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"git-assist/internal/checks"
	"git-assist/internal/config"
	"git-assist/internal/gitcollect"
	"git-assist/internal/gitutil"
	"git-assist/internal/pipeline"
	"git-assist/internal/scan"
	"git-assist/internal/schema"
	"git-assist/internal/store"
	"git-assist/internal/summarize"
)

// Decider classifies a redacted diff: commit now, split into several commits,
// or wait. *summarize.Service implements it.
type Decider interface {
	DecideAuto(ctx context.Context, payload *schema.DiffPayload, report *schema.VerificationReport, recentSubjects []string) (summarize.DecisionResult, error)
}

// Config is the resolved autopilot configuration. ConfigFrom derives it from
// the application config; CLI flags may override individual fields.
type Config struct {
	Interval            time.Duration
	Quiet               time.Duration
	Push                bool
	PushProtected       bool // push protected branches directly instead of mirroring to autosave/<branch>
	RequireChecks       bool
	CheckCommand        string
	EscalateAfterCycles int
	MinChangedLines     int
	ProtectedBranches   []string
	AutosavePrefix      string
}

// ConfigFrom resolves autopilot settings from the application configuration.
func ConfigFrom(cfg config.Config) Config {
	return Config{
		Interval:            cfg.AutopilotInterval,
		Quiet:               cfg.AutopilotQuiet,
		Push:                cfg.AutopilotPush,
		PushProtected:       cfg.AutopilotPushProtected,
		RequireChecks:       cfg.AutopilotRequireChecks,
		CheckCommand:        cfg.DefaultCheckCommand,
		EscalateAfterCycles: cfg.AutopilotEscalateAfterCycles,
		MinChangedLines:     cfg.AutopilotMinChangedLines,
		ProtectedBranches:   append([]string(nil), cfg.AutopilotProtectedBranches...),
		AutosavePrefix:      cfg.AutopilotAutosavePrefix,
	}
}

// AutoCommit is one commit created by the autopilot (stored in commits_json).
type AutoCommit struct {
	Message string   `json:"message"`
	SHA     string   `json:"sha"`
	Files   []string `json:"files"`
}

// Result describes one autopilot cycle.
type Result struct {
	At         string   `json:"at,omitempty"`
	Action     string   `json:"action"`            // idle | wait | committed | escalated | paused
	Verdict    string   `json:"verdict,omitempty"` // IDLE | WAIT | COMMIT | SPLIT | ESCALATE | PAUSED
	Reason     string   `json:"reason,omitempty"`
	RunID      string   `json:"run_id,omitempty"`
	Commits    int      `json:"commits,omitempty"`
	CommitSHAs []string `json:"commit_shas,omitempty"`
	PushedTo   string   `json:"pushed_to,omitempty"`
	PushError  string   `json:"push_error,omitempty"`
}

// Status is the dashboard/API view of the persisted autopilot state.
type Status struct {
	Exists              bool     `json:"exists"`
	RepoPath            string   `json:"repo_path"`
	Paused              bool     `json:"paused"`
	IntervalSeconds     int      `json:"interval_seconds"`
	QuietSeconds        int      `json:"quiet_seconds"`
	Push                bool     `json:"push"`
	PushProtected       bool     `json:"push_protected"`
	RequireChecks       bool     `json:"require_checks"`
	ProtectedBranches   []string `json:"protected_branches"`
	AutosavePrefix      string   `json:"autosave_prefix"`
	EscalateAfterCycles int      `json:"escalate_after_cycles"`
	MinChangedLines     int      `json:"min_changed_lines"`
	LastTickAt          string   `json:"last_tick_at,omitempty"`
	LastVerdict         string   `json:"last_verdict,omitempty"`
	LastReason          string   `json:"last_reason,omitempty"`
	LastError           string   `json:"last_error,omitempty"`
	LastRunID           string   `json:"last_run_id,omitempty"`
	LastCommitSHA       string   `json:"last_commit_sha,omitempty"`
	LastCommitAt        string   `json:"last_commit_at,omitempty"`
	CyclesSeen          int      `json:"cycles_seen"`
	Escalated           bool     `json:"escalated"`
}

// Controller runs autopilot cycles for one repository. It is safe for
// concurrent use; cycles are serialized.
type Controller struct {
	repoPath string
	ctl      Config
	cfg      config.Config
	store    *store.Store
	pipe     *pipeline.Pipeline
	decider  Decider
	logger   *slog.Logger
	now      func() time.Time
	mu       sync.Mutex
}

// New builds a controller for repoPath (may be a directory inside the repo).
func New(cfg config.Config, st *store.Store, pipe *pipeline.Pipeline, decider Decider, logger *slog.Logger, repoPath string, ctl Config) *Controller {
	if logger == nil {
		logger = slog.Default()
	}
	if ctl.Interval <= 0 {
		ctl.Interval = cfg.AutopilotInterval
	}
	if ctl.Interval <= 0 {
		ctl.Interval = 5 * time.Minute
	}
	if ctl.Quiet < 0 {
		ctl.Quiet = 0
	}
	if ctl.EscalateAfterCycles <= 0 {
		ctl.EscalateAfterCycles = cfg.AutopilotEscalateAfterCycles
	}
	if ctl.EscalateAfterCycles <= 0 {
		ctl.EscalateAfterCycles = 3
	}
	if len(ctl.ProtectedBranches) == 0 {
		ctl.ProtectedBranches = append([]string(nil), cfg.AutopilotProtectedBranches...)
	}
	if len(ctl.ProtectedBranches) == 0 {
		ctl.ProtectedBranches = []string{"main", "master"}
	}
	if ctl.AutosavePrefix == "" {
		ctl.AutosavePrefix = cfg.AutopilotAutosavePrefix
	}
	if ctl.AutosavePrefix == "" {
		ctl.AutosavePrefix = "autosave/"
	}
	if !strings.HasSuffix(ctl.AutosavePrefix, "/") {
		ctl.AutosavePrefix += "/"
	}
	if ctl.MinChangedLines < 0 {
		ctl.MinChangedLines = 0
	}
	return &Controller{
		repoPath: repoPath,
		ctl:      ctl,
		cfg:      cfg,
		store:    st,
		pipe:     pipe,
		decider:  decider,
		logger:   logger,
		now:      time.Now,
	}
}

// SetClock overrides the clock (tests).
func (c *Controller) SetClock(fn func() time.Time) { c.now = fn }

// Options returns the resolved controller configuration.
func (c *Controller) Options() Config { return c.ctl }

func (c *Controller) collectOptions() gitcollect.Options {
	return gitcollect.Options{
		Staged:            false,
		MaxFiles:          c.cfg.MaxDiffFiles,
		MaxPatchBytes:     c.cfg.MaxPatchBytes,
		MaxTotalBytes:     c.cfg.MaxTotalDiffBytes,
		MaxUntrackedBytes: c.cfg.MaxUntrackedBytes,
	}
}

// Run executes cycles immediately and then every Interval until ctx is done.
// onResult (optional) is called after each cycle with its outcome.
func (c *Controller) Run(ctx context.Context, onResult func(*Result)) error {
	emit := func() {
		res, err := c.Cycle(ctx)
		if err != nil {
			if ctx.Err() == nil {
				c.logger.Warn("autopilot cycle failed", "repo", c.repoPath, "err", err)
			}
			return
		}
		c.logger.Info("autopilot cycle", "repo", c.repoPath, "action", res.Action, "verdict", res.Verdict, "reason", res.Reason, "run_id", res.RunID, "commits", res.Commits)
		if onResult != nil {
			onResult(res)
		}
	}
	emit()
	t := time.NewTicker(c.ctl.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			emit()
		}
	}
}

// Cycle runs one autopilot decision cycle.
func (c *Controller) Cycle(ctx context.Context) (*Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	raw, root, collectErr := gitcollect.Collect(ctx, c.repoPath, c.collectOptions())
	if root == "" {
		if abs, err := filepath.Abs(c.repoPath); err == nil {
			root = abs
		} else {
			root = c.repoPath
		}
	}

	st, err := c.store.GetAutopilotState(ctx, root)
	if err != nil {
		return nil, err
	}
	if st == nil {
		st = &store.AutopilotState{RepoPath: root}
	}
	if st.Paused {
		return &Result{At: store.FormatTime(now), Action: "paused", Verdict: "PAUSED", Reason: "autopilot is paused"}, nil
	}
	st.LastTickAt = store.FormatTime(now)

	wait := func(action, verdict, reason string) (*Result, error) {
		st.LastVerdict = verdict
		st.LastReason = reason
		st.UpdatedAt = store.FormatTime(now)
		if err := c.store.SaveAutopilotState(ctx, st); err != nil {
			return nil, err
		}
		return &Result{At: store.FormatTime(now), Action: action, Verdict: verdict, Reason: reason}, nil
	}

	// Collection problems: no changes -> idle; anything else (not a repo,
	// merge in progress, detached HEAD, ...) -> wait with the explanation.
	if collectErr != nil {
		if errors.Is(collectErr, gitcollect.ErrNoReviewableChanges) {
			st.LastFingerprint = ""
			st.StableSince = ""
			st.CyclesSeen = 0
			st.WaitStreak = 0
			st.EscalatedFingerprint = ""
			st.LastError = ""
			return wait("idle", "IDLE", "no uncommitted changes")
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return wait("wait", "WAIT", "cannot collect changes: "+collectErr.Error())
	}

	fp := schema.Fingerprint(raw)

	// Already escalated this exact snapshot: wait for the human decision.
	if st.EscalatedFingerprint != "" && fp == st.EscalatedFingerprint {
		reason := "awaiting human decision in the approval queue"
		if st.LastRunID != "" {
			if r, gerr := c.store.GetRun(ctx, st.LastRunID); gerr == nil {
				switch r.Status {
				case store.StatusPendingApproval:
					reason = fmt.Sprintf("awaiting human decision in the approval queue (run %s)", shortID(r.ID))
				case store.StatusRejected:
					reason = fmt.Sprintf("escalated run %s was rejected; change the code to trigger autopilot again", shortID(r.ID))
				case store.StatusFailed:
					reason = fmt.Sprintf("escalated run %s ended as FAILED; change the code to trigger autopilot again", shortID(r.ID))
				case store.StatusCommitted:
					reason = fmt.Sprintf("escalated run %s was committed", shortID(r.ID))
				}
			}
		}
		return wait("wait", "WAIT", reason)
	}

	// Quiet-period tracking keyed by fingerprint. A snapshot becomes eligible
	// only after it has stayed unchanged for Quiet across cycles.
	if fp != st.LastFingerprint {
		st.LastFingerprint = fp
		st.StableSince = store.FormatTime(now)
		st.CyclesSeen = 1
		st.WaitStreak = 0
		st.EscalatedFingerprint = ""
	} else {
		st.CyclesSeen++
	}
	if st.StableSince == "" {
		st.StableSince = store.FormatTime(now)
	}
	stableSince, perr := time.Parse(store.TimeLayout, st.StableSince)
	if perr != nil {
		stableSince = now
		st.StableSince = store.FormatTime(now)
	}
	stableFor := now.Sub(stableSince)
	if stableFor < 0 {
		stableFor = 0
	}
	if c.ctl.Quiet > 0 && stableFor < c.ctl.Quiet {
		reason := fmt.Sprintf("waiting for quiet period (%s / %s)", stableFor.Truncate(time.Second), c.ctl.Quiet)
		if st.CyclesSeen <= 1 {
			reason = "change detected; " + reason
		}
		return wait("wait", "WAIT", reason)
	}

	// Deterministic gate 1: secrets / protected paths always go to a human.
	scanRes := scan.Scan(raw)
	if len(scanRes.BlockedReasons) > 0 {
		reason := "blocked: " + strings.Join(scanRes.BlockedReasons, "; ")
		return c.escalate(ctx, st, root, fp, now, reason, "")
	}

	// Deterministic gate 2: ignore trivial changes when configured.
	files, adds, dels := raw.Stats()
	if c.ctl.MinChangedLines > 0 && adds+dels < c.ctl.MinChangedLines {
		return wait("wait", "WAIT", fmt.Sprintf("change is small (%d changed lines < minimum %d); holding", adds+dels, c.ctl.MinChangedLines))
	}
	_ = files

	// Deterministic gate 3: checks.
	checkCmd := strings.TrimSpace(c.ctl.CheckCommand)
	checkRes := checks.Run(ctx, root, checkCmd, c.cfg.CheckTimeout, checks.DefaultTailBytes)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	tail, _ := scan.RedactText(checkRes.LogTail)
	report := schema.VerificationReport{
		CheckCommand:  checkRes.Command,
		CheckPassed:   checkRes.Passed,
		CheckExitCode: checkRes.ExitCode,
		CheckLogTail:  tail,
		SecretsFound:  0,
		RedactedPaths: []string{},
		BlockedReason: nil,
	}
	if checkCmd != "" && c.ctl.RequireChecks && !checkRes.Passed {
		reason := fmt.Sprintf("checks failing (exit %d): %s", checkRes.ExitCode, checkCmd)
		if st.CyclesSeen >= c.ctl.EscalateAfterCycles {
			return c.escalate(ctx, st, root, fp, now, fmt.Sprintf("%s after %d stable cycle(s)", reason, st.CyclesSeen), "")
		}
		return wait("wait", "WAIT", reason)
	}

	// AI decision (or heuristic fallback).
	recent := c.recentAutoSubjects(ctx)
	decRes, derr := c.decider.DecideAuto(ctx, scanRes.Payload, &report, recent)
	if derr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		st.LastError = derr.Error()
		st.WaitStreak++
		reason := "summarizer unavailable: " + derr.Error()
		if st.WaitStreak >= c.ctl.EscalateAfterCycles {
			return c.escalate(ctx, st, root, fp, now, reason, derr.Error())
		}
		return wait("wait", "WAIT", reason)
	}
	dec := decRes.Decision
	dec.Normalize()
	if verr := dec.Validate(scanRes.Payload); verr != nil {
		st.LastError = "invalid decision: " + verr.Error()
		st.WaitStreak++
		reason := "summarizer returned an unusable decision: " + verr.Error()
		if st.WaitStreak >= c.ctl.EscalateAfterCycles {
			return c.escalate(ctx, st, root, fp, now, reason, verr.Error())
		}
		return wait("wait", "WAIT", reason)
	}

	switch dec.Verdict {
	case schema.VerdictWait:
		st.WaitStreak++
		reason := "model judged the changes as work-in-progress"
		if dec.Reason != "" {
			reason += ": " + dec.Reason
		}
		if st.WaitStreak >= c.ctl.EscalateAfterCycles {
			return c.escalate(ctx, st, root, fp, now, fmt.Sprintf("%s (after %d stable cycle(s))", reason, st.WaitStreak), "")
		}
		return wait("wait", "WAIT", reason)
	case schema.VerdictCommit, schema.VerdictSplit:
		return c.executeAuto(ctx, st, root, fp, raw, scanRes.Payload, &report, decRes, now)
	default:
		return wait("wait", "WAIT", "unexpected verdict")
	}
}

// escalate hands the snapshot to the normal human approval queue via
// pipeline.Prepare (Mode=auto so the pending card is marked as an escalation)
// and remembers the fingerprint so the same snapshot is not escalated twice.
func (c *Controller) escalate(ctx context.Context, st *store.AutopilotState, root, fp string, now time.Time, reason, lastError string) (*Result, error) {
	res, err := c.pipe.Prepare(ctx, pipeline.PrepareRequest{
		RepoPath:        root,
		Staged:          false,
		CheckCommand:    strings.TrimSpace(c.ctl.CheckCommand),
		CheckCommandSet: true,
		Actor:           "autopilot",
		Mode:            store.ModeAuto,
	})
	if err != nil {
		st.LastVerdict = "WAIT"
		st.LastReason = reason
		if lastError != "" {
			st.LastError = lastError + "; escalation failed: " + err.Error()
		} else {
			st.LastError = "escalation failed: " + err.Error()
		}
		st.UpdatedAt = store.FormatTime(now)
		if serr := c.store.SaveAutopilotState(ctx, st); serr != nil {
			return nil, serr
		}
		return &Result{At: store.FormatTime(now), Action: "wait", Verdict: "WAIT", Reason: st.LastReason}, nil
	}
	st.EscalatedFingerprint = fp
	st.LastVerdict = "ESCALATE"
	st.LastReason = reason
	st.LastRunID = res.Run.ID
	st.LastError = lastError
	st.WaitStreak = 0
	st.UpdatedAt = store.FormatTime(now)
	if serr := c.store.SaveAutopilotState(ctx, st); serr != nil {
		return nil, serr
	}
	return &Result{At: store.FormatTime(now), Action: "escalated", Verdict: "ESCALATE", Reason: reason, RunID: res.Run.ID}, nil
}

// Pause stops autopilot cycles for this repository (persisted).
func (c *Controller) Pause(ctx context.Context) error { return c.setPaused(ctx, true) }

// Resume re-enables autopilot cycles (persisted).
func (c *Controller) Resume(ctx context.Context) error { return c.setPaused(ctx, false) }

func (c *Controller) setPaused(ctx context.Context, paused bool) error {
	root := c.resolveRoot(ctx)
	st, err := c.store.GetAutopilotState(ctx, root)
	if err != nil {
		return err
	}
	if st == nil {
		st = &store.AutopilotState{RepoPath: root}
	}
	st.Paused = paused
	st.UpdatedAt = store.FormatTime(c.now())
	return c.store.SaveAutopilotState(ctx, st)
}

// Status returns the autopilot configuration plus persisted state.
func (c *Controller) Status(ctx context.Context) (*Status, error) {
	root := c.resolveRoot(ctx)
	st, err := c.store.GetAutopilotState(ctx, root)
	if err != nil {
		return nil, err
	}
	out := &Status{
		RepoPath:            root,
		IntervalSeconds:     int(c.ctl.Interval.Seconds()),
		QuietSeconds:        int(c.ctl.Quiet.Seconds()),
		Push:                c.ctl.Push,
		PushProtected:       c.ctl.PushProtected,
		RequireChecks:       c.ctl.RequireChecks,
		ProtectedBranches:   append([]string(nil), c.ctl.ProtectedBranches...),
		AutosavePrefix:      c.ctl.AutosavePrefix,
		EscalateAfterCycles: c.ctl.EscalateAfterCycles,
		MinChangedLines:     c.ctl.MinChangedLines,
	}
	if st != nil {
		out.Exists = true
		out.Paused = st.Paused
		out.LastTickAt = st.LastTickAt
		out.LastVerdict = st.LastVerdict
		out.LastReason = st.LastReason
		out.LastError = st.LastError
		out.LastRunID = st.LastRunID
		out.LastCommitSHA = st.LastCommitSHA
		out.LastCommitAt = st.LastCommitAt
		out.CyclesSeen = st.CyclesSeen
		out.Escalated = st.EscalatedFingerprint != ""
	}
	return out, nil
}

func (c *Controller) resolveRoot(ctx context.Context) string {
	abs, err := filepath.Abs(c.repoPath)
	if err != nil {
		abs = c.repoPath
	}
	res, gerr := gitutil.Run(ctx, abs, "rev-parse", "--show-toplevel")
	if gerr == nil && res.ExitCode == 0 {
		if root := strings.TrimSpace(res.Stdout); root != "" {
			return root
		}
	}
	return abs
}

func (c *Controller) isProtectedBranch(branch string) bool {
	for _, b := range c.ctl.ProtectedBranches {
		if strings.EqualFold(strings.TrimSpace(b), branch) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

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

func newRunID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func autoIdempotencyKey(root string, raw *schema.DiffPayload, fp string) string {
	h := sha256.New()
	for _, part := range []string{root, raw.BaseRef, raw.HeadSHA, fp, config.PolicyVersion, "auto"} {
		h.Write([]byte(part))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}
