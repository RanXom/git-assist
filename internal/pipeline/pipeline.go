// Package pipeline orchestrates the full flow:
// collect -> scan/redact -> checks -> summarize -> PENDING_APPROVAL
// and, only after explicit human approval:
// verify gate -> drift check -> branch -> exact-path commit -> optional push/PR.
package pipeline

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"git-assist/internal/auth"
	"git-assist/internal/checks"
	"git-assist/internal/config"
	"git-assist/internal/gitcollect"
	"git-assist/internal/publish"
	"git-assist/internal/scan"
	"git-assist/internal/schema"
	"git-assist/internal/store"
	"git-assist/internal/summarize"
)

// Sentinel errors (use errors.Is / errors.As).
var (
	ErrRunNotFound           = store.ErrRunNotFound
	ErrExecutionInProgress   = store.ErrExecutionInProgress
	ErrForceOverrideDisabled = errors.New("force override is disabled (set ALLOW_FORCE_OVERRIDE=true)")
	ErrWorkingTreeChanged    = errors.New("working tree changed since prepare")
	ErrBlocked               = errors.New("run is blocked")
	ErrValidation            = errors.New("validation error")
)

// BlockedError means the run needs an explicit force override (or rejection).
type BlockedError struct {
	RunID   string
	Reasons []string
}

func (e *BlockedError) Error() string {
	return fmt.Sprintf("run %s is blocked: %s", e.RunID, strings.Join(e.Reasons, "; "))
}

func (e *BlockedError) Is(target error) bool { return target == ErrBlocked }

// ValidationError marks bad request input.
type ValidationError struct{ Msg string }

func (e *ValidationError) Error() string        { return e.Msg }
func (e *ValidationError) Is(target error) bool { return target == ErrValidation }

// Pipeline is the end-to-end orchestrator shared by CLI, API and tests.
type Pipeline struct {
	cfg        config.Config
	store      *store.Store
	summarizer summarize.Summarizer
	logger     *slog.Logger
	now        func() time.Time
}

// New builds a pipeline.
func New(cfg config.Config, st *store.Store, sm summarize.Summarizer, logger *slog.Logger) *Pipeline {
	if logger == nil {
		logger = slog.Default()
	}
	if sm == nil {
		sm = summarize.NewService(cfg, logger)
	}
	return &Pipeline{cfg: cfg, store: st, summarizer: sm, logger: logger, now: time.Now}
}

// SetClock overrides the clock (tests).
func (p *Pipeline) SetClock(fn func() time.Time) { p.now = fn }

// Close releases owned resources (managed llama-server).
func (p *Pipeline) Close() error {
	if p.summarizer != nil {
		return p.summarizer.Close()
	}
	return nil
}

// Store exposes the underlying store for read-only API queries.
func (p *Pipeline) Store() *store.Store { return p.store }

// Config returns the resolved config.
func (p *Pipeline) Config() config.Config { return p.cfg }

func (p *Pipeline) collectOptions(staged bool) gitcollect.Options {
	return gitcollect.Options{
		Staged:            staged,
		MaxFiles:          p.cfg.MaxDiffFiles,
		MaxPatchBytes:     p.cfg.MaxPatchBytes,
		MaxTotalBytes:     p.cfg.MaxTotalDiffBytes,
		MaxUntrackedBytes: p.cfg.MaxUntrackedBytes,
	}
}

// ---------------------------------------------------------------------------
// Prepare
// ---------------------------------------------------------------------------

// PrepareRequest is the input for Prepare.
type PrepareRequest struct {
	RepoPath        string
	Staged          bool
	CheckCommand    string
	CheckCommandSet bool // when false, cfg.DefaultCheckCommand is used
	Actor           string
	Mode            string // "" | "manual" (default) | "auto" (autopilot escalation)
	OnProgress      func(step string)
}

// PrepareResult is the outcome of Prepare.
type PrepareResult struct {
	Run      *store.Run
	Existing bool   // an identical run already existed (idempotent)
	Engine   string // summarizer engine used, when freshly prepared
}

// Prepare collects, scans, checks and summarizes the working tree, leaving the
// run in PENDING_APPROVAL. It is idempotent per (repo, base_ref, head_sha,
// diff fingerprint, policy version).
func (p *Pipeline) Prepare(ctx context.Context, req PrepareRequest) (*PrepareResult, error) {
	if strings.TrimSpace(req.RepoPath) == "" {
		return nil, &ValidationError{Msg: "repo path is required"}
	}
	progress := progressFn(req.OnProgress)

	progress("Collecting changes")
	raw, root, err := gitcollect.Collect(ctx, req.RepoPath, p.collectOptions(req.Staged))
	if err != nil {
		return nil, err
	}
	fingerprint := schema.Fingerprint(raw)
	key := idempotencyKey(root, raw, fingerprint)

	existing, err := p.store.GetRunByIdempotencyKey(ctx, key)
	switch {
	case err == nil:
		if resumable(existing.Status) {
			p.logger.Info("resuming existing run for identical diff", "run_id", existing.ID, "status", existing.Status)
			return p.runPrepareStages(ctx, existing, raw, fingerprint, req, progress)
		}
		return &PrepareResult{Run: existing, Existing: true}, nil
	case !errors.Is(err, store.ErrRunNotFound):
		return nil, err
	}

	now := p.now()
	mode := req.Mode
	if mode == "" {
		mode = store.ModeManual
	}
	run := &store.Run{
		ID:              newRunID(),
		IdempotencyKey:  key,
		RepoPath:        root,
		Branch:          raw.Branch,
		Status:          store.StatusCollected,
		Mode:            mode,
		DiffFingerprint: fingerprint,
		Staged:          req.Staged,
		// Raw (unredacted) diff is intentionally NOT persisted; it is added
		// after scanning below.
		CreatedAt: store.FormatTime(now),
		UpdatedAt: store.FormatTime(now),
	}
	inserted, err := p.store.InsertRun(ctx, run)
	if err != nil {
		return nil, err
	}
	if !inserted {
		// Lost an insert race; use the winner's run.
		winner, gerr := p.store.GetRunByIdempotencyKey(ctx, key)
		if gerr != nil {
			return nil, gerr
		}
		if resumable(winner.Status) {
			return p.runPrepareStages(ctx, winner, raw, fingerprint, req, progress)
		}
		return &PrepareResult{Run: winner, Existing: true}, nil
	}
	return p.runPrepareStages(ctx, run, raw, fingerprint, req, progress)
}

func resumable(s store.Status) bool {
	switch s {
	case store.StatusCollected, store.StatusScanned, store.StatusSummarized, store.StatusFailed:
		return true
	}
	return false
}

func (p *Pipeline) runPrepareStages(ctx context.Context, run *store.Run, raw *schema.DiffPayload, fingerprint string, req PrepareRequest, progress func(string)) (*PrepareResult, error) {
	fail := func(err error) (*PrepareResult, error) {
		bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		p.store.FailPrepare(bg, run.ID, err.Error(), p.now())
		return nil, err
	}

	// 1. Scan + redact. Raw payload never touches the database. Re-preparing a
	// FAILED run resets all outcome fields (mirrors SavePrepareState SQL).
	progress("Scanning for secrets")
	scanRes := scan.Scan(raw)
	redacted := scanRes.Payload
	run.FinalCommitMessage = nil
	run.CommitSHA = nil
	run.PRURL = nil
	run.ErrorMessage = nil
	run.ExecLock = nil
	run.DiffFingerprint = fingerprint
	run.Status = store.StatusScanned
	run.DiffJSON = mustJSON(redacted)
	run.VerificationJSON = ""
	run.DraftJSON = ""
	run.UpdatedAt = store.FormatTime(p.now())
	if err := p.store.SavePrepareState(ctx, run); err != nil {
		return fail(err)
	}

	// 2. Checks.
	checkCmd := p.cfg.DefaultCheckCommand
	if req.CheckCommandSet {
		checkCmd = strings.TrimSpace(req.CheckCommand)
	}
	if strings.TrimSpace(checkCmd) != "" {
		progress("Running checks: " + checkCmd)
	} else {
		progress("Checks skipped (no command configured)")
	}
	checkRes := checks.Run(ctx, run.RepoPath, checkCmd, p.cfg.CheckTimeout, checks.DefaultTailBytes)
	if ctx.Err() != nil {
		return fail(ctx.Err())
	}
	redactedTail, _ := scan.RedactText(checkRes.LogTail)
	report := schema.VerificationReport{
		CheckCommand:  checkRes.Command,
		CheckPassed:   checkRes.Passed,
		CheckExitCode: checkRes.ExitCode,
		CheckLogTail:  redactedTail,
		SecretsFound:  scanRes.SecretsFound,
		RedactedPaths: scanRes.RedactedPaths,
		BlockedReason: scanRes.BlockedReason(),
	}
	if report.RedactedPaths == nil {
		report.RedactedPaths = []string{}
	}
	run.VerificationJSON = mustJSON(report)
	run.UpdatedAt = store.FormatTime(p.now())
	if err := p.store.SavePrepareState(ctx, run); err != nil {
		return fail(err)
	}

	// 3. Summarize (local llama-server or heuristic fallback).
	progress("Summarizing changes with local model")
	smRes, err := p.summarizer.Summarize(ctx, redacted, &report)
	if err != nil {
		return fail(fmt.Errorf("summarize: %w", err))
	}
	draft := smRes.Draft
	draft.Normalize()
	if err := draft.Validate(); err != nil {
		return fail(fmt.Errorf("summarizer produced invalid draft: %w", err))
	}
	run.DraftJSON = mustJSON(draft)
	run.Status = store.StatusPendingApproval
	run.UpdatedAt = store.FormatTime(p.now())
	progress("Saving draft for approval")
	if err := p.store.SavePrepareState(ctx, run); err != nil {
		return fail(err)
	}
	out := *run
	return &PrepareResult{Run: &out, Existing: false, Engine: smRes.Engine}, nil
}

// ---------------------------------------------------------------------------
// Approve + execute
// ---------------------------------------------------------------------------

// ApproveRequest is the input for Approve.
type ApproveRequest struct {
	RunID         string
	EditedMessage string // non-empty => EDIT_AND_APPROVE
	Push          bool
	OpenPR        bool // implies Push
	ForceOverride bool
	Actor         string
	Note          string
	OnProgress    func(step string)
}

// ApproveResult is the outcome of Approve.
type ApproveResult struct {
	Run         *store.Run
	AlreadyDone bool // run was already COMMITTED before this call
	Events      []store.ApprovalEvent
}

// Approve records the human decision for a PENDING_APPROVAL run and, when
// allowed by the gate, executes branch creation + commit (+ optional push and
// draft PR). Re-approving a COMMITTED run is an idempotent no-op.
func (p *Pipeline) Approve(ctx context.Context, req ApproveRequest) (*ApproveResult, error) {
	if strings.TrimSpace(req.RunID) == "" {
		return nil, &ValidationError{Msg: "run_id is required"}
	}
	progress := progressFn(req.OnProgress)

	resolvedID, err := p.resolveRunID(ctx, req.RunID)
	if err != nil {
		return nil, err
	}
	req.RunID = resolvedID
	run, err := p.store.GetRun(ctx, resolvedID)
	if err != nil {
		return nil, err
	}
	if req.OpenPR {
		req.Push = true
	}

	switch run.Status {
	case store.StatusCommitted:
		return p.doneResult(ctx, run, true)

	case store.StatusPendingApproval:
		draft, err := run.Draft()
		if err != nil {
			return nil, err
		}
		report, err := run.Verification()
		if err != nil {
			return nil, err
		}
		if draft == nil || report == nil {
			return nil, &ValidationError{Msg: "run has no draft or verification report to approve"}
		}

		finalMessage := strings.TrimSpace(draft.CommitMessage)
		action := store.EventApprove
		if strings.TrimSpace(req.EditedMessage) != "" {
			msg := strings.TrimSpace(strings.ReplaceAll(req.EditedMessage, "\r\n", "\n"))
			if err := schema.ValidateCommitMessage(msg); err != nil {
				return nil, &ValidationError{Msg: err.Error()}
			}
			finalMessage = msg
			action = store.EventEditAndApprove
		} else if err := schema.ValidateCommitMessage(finalMessage); err != nil {
			return nil, &ValidationError{Msg: "draft commit message is invalid: " + err.Error()}
		}

		blocking := report.Blocking()
		if blocking && !req.ForceOverride {
			return nil, &BlockedError{RunID: run.ID, Reasons: report.BlockingReasons()}
		}
		if blocking && req.ForceOverride && !p.cfg.AllowForceOverride {
			return nil, ErrForceOverrideDisabled
		}

		note := strings.TrimSpace(req.Note)
		if req.ForceOverride {
			tag := "force_override=true"
			if blocking {
				tag += "; acknowledged: " + strings.Join(report.BlockingReasons(), "; ")
			}
			if note != "" {
				note = tag + "; " + note
			} else {
				note = tag
			}
		}
		actor := strings.TrimSpace(req.Actor)
		if actor == "" {
			actor = "cli"
		}
		progress("Recording approval")
		run, err = p.store.RecordApproval(ctx, run.ID, action, finalMessage, actor, note, p.now())
		if err != nil {
			return nil, err
		}

	case store.StatusApproved, store.StatusEdited:
		// Already approved earlier (e.g. crash before claim, or retry); continue
		// to execution with the stored message and the flags from this request.

	case store.StatusRejected:
		return nil, &store.InvalidStateError{RunID: run.ID, Status: run.Status, Action: "approve"}

	default:
		return nil, &store.InvalidStateError{RunID: run.ID, Status: run.Status, Action: "approve"}
	}

	return p.execute(ctx, run.ID, req, progress)
}

// Reject marks a PENDING_APPROVAL run as REJECTED (terminal).
func (p *Pipeline) Reject(ctx context.Context, runID, actor, reason string) (*store.Run, error) {
	if strings.TrimSpace(runID) == "" {
		return nil, &ValidationError{Msg: "run_id is required"}
	}
	resolvedID, err := p.resolveRunID(ctx, runID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(actor) == "" {
		actor = "cli"
	}
	return p.store.RecordRejection(ctx, resolvedID, actor, strings.TrimSpace(reason), p.now())
}

func (p *Pipeline) doneResult(ctx context.Context, run *store.Run, already bool) (*ApproveResult, error) {
	events, err := p.store.ListEvents(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	return &ApproveResult{Run: run, AlreadyDone: already, Events: events}, nil
}

func (p *Pipeline) execute(ctx context.Context, runID string, req ApproveRequest, progress func(string)) (*ApproveResult, error) {
	run, claimed, err := p.store.AcquireExecution(ctx, runID, p.now())
	if err != nil {
		return nil, err
	}
	if !claimed {
		if run.Status == store.StatusCommitted {
			return p.doneResult(ctx, run, true)
		}
		return nil, store.ErrExecutionInProgress
	}

	// From here we hold the execution claim. Any failure before the commit is
	// recorded as FAILED (nothing was committed); a push/PR failure after the
	// commit leaves the run COMMITTED with an explanatory error_message.
	fail := func(err error) (*ApproveResult, error) {
		bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, ferr := p.store.FailExecution(bg, runID, err.Error(), p.now()); ferr != nil {
			p.logger.Error("mark execution failed", "run_id", runID, "err", ferr)
		}
		return nil, err
	}

	payload, err := run.DiffPayload()
	if err != nil {
		return fail(err)
	}
	report, err := run.Verification()
	if err != nil {
		return fail(err)
	}
	if payload == nil || report == nil {
		return fail(fmt.Errorf("run has no diff or verification report"))
	}

	// Defense in depth: a blocking report may only be executed if a recorded
	// approval event carries force_override=true.
	events, err := p.store.ListEvents(ctx, runID)
	if err != nil {
		return fail(err)
	}
	if report.Blocking() && !hasForceOverride(events) {
		return fail(&BlockedError{RunID: runID, Reasons: report.BlockingReasons()})
	}

	// 1. Drift check: the working tree must still match the reviewed snapshot.
	progress("Verifying working tree is unchanged")
	fresh, root, cerr := gitcollect.Collect(ctx, run.RepoPath, p.collectOptions(run.Staged))
	if cerr != nil {
		return fail(fmt.Errorf("%w: cannot re-collect diff: %v", ErrWorkingTreeChanged, cerr))
	}
	if root != run.RepoPath {
		return fail(fmt.Errorf("%w: repository root changed from %s to %s", ErrWorkingTreeChanged, run.RepoPath, root))
	}
	if got := schema.Fingerprint(fresh); got != run.DiffFingerprint {
		return fail(fmt.Errorf("%w: diff fingerprint changed; run prepare again and approve the new changes", ErrWorkingTreeChanged))
	}

	g := &publish.Git{Dir: run.RepoPath, Remote: p.cfg.GitRemote}

	headFull, err := g.HeadSHA(ctx)
	if err != nil {
		return fail(err)
	}
	if !strings.HasPrefix(headFull, payload.HeadSHA) {
		return fail(fmt.Errorf("%w: HEAD moved from %s to %s", ErrWorkingTreeChanged, payload.HeadSHA, shortSHA(headFull)))
	}

	branch := branchName(p.now(), payload.HeadSHA)
	exists, err := g.BranchExists(ctx, branch)
	if err != nil {
		return fail(err)
	}
	if exists {
		return fail(fmt.Errorf("branch %s already exists locally; delete it or prepare a new update", branch))
	}

	// 2. Branch + stage exact approved paths + commit. Never touches main/master.
	progress("Creating branch " + branch)
	if err := g.CheckoutNewBranch(ctx, branch); err != nil {
		return fail(err)
	}

	approvedPaths := payloadPaths(payload)
	if run.Staged {
		// The index already holds exactly what was reviewed; verify paths match.
		staged, err := g.StagedPaths(ctx)
		if err != nil {
			return fail(err)
		}
		if !samePathSet(staged, approvedPaths) {
			return fail(fmt.Errorf("%w: staged file set differs from the approved diff", ErrWorkingTreeChanged))
		}
	} else {
		if err := g.StagePaths(ctx, approvedPaths); err != nil {
			return fail(err)
		}
		staged, err := g.StagedPaths(ctx)
		if err != nil {
			return fail(err)
		}
		if !samePathSet(staged, approvedPaths) {
			return fail(fmt.Errorf("staged file set does not match the approved diff; run prepare again"))
		}
	}

	message := ""
	if run.FinalCommitMessage != nil {
		message = strings.TrimSpace(*run.FinalCommitMessage)
	}
	if message == "" {
		return fail(fmt.Errorf("run has no approved commit message"))
	}

	progress("Committing on " + branch)
	commitSHA, err := g.Commit(ctx, message)
	if err != nil {
		return fail(err)
	}

	// 3. Optional push + draft PR. Failures here do NOT undo the commit.
	var prURL *string
	var note *string
	if req.Push || req.OpenPR {
		progress("Pushing " + branch + " to " + p.remoteName())
		pushCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		perr := g.Push(pushCtx, branch)
		cancel()
		if perr != nil {
			msg := "push failed: " + perr.Error()
			note = &msg
		} else if req.OpenPR {
			progress("Opening draft PR on GitHub")
			prCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
			url, pErr := p.openDraftPR(prCtx, run, payload, report, branch)
			cancel()
			if pErr != nil {
				msg := "draft PR failed: " + pErr.Error()
				note = &msg
			} else {
				prURL = &url
			}
		}
	}

	bg, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	finalRun, err := p.store.CompleteExecution(bg, runID, branch, commitSHA, prURL, message, note, p.now())
	if err != nil {
		return nil, err
	}
	return p.doneResult(bg, finalRun, false)
}

func (p *Pipeline) remoteName() string {
	if p.cfg.GitRemote == "" {
		return "origin"
	}
	return p.cfg.GitRemote
}

// GitHubRemote returns the remote used to identify the GitHub repository for
// draft PRs (defaults to the push remote).
func (p *Pipeline) GitHubRemote() string {
	if p.cfg.GitHubRemote != "" {
		return p.cfg.GitHubRemote
	}
	return p.remoteName()
}

func (p *Pipeline) openDraftPR(ctx context.Context, run *store.Run, payload *schema.DiffPayload, report *schema.VerificationReport, branch string) (string, error) {
	token := p.cfg.GitHubToken
	if token == "" {
		token = auth.ResolveGitHubToken()
	}
	if token == "" {
		return "", fmt.Errorf("GITHUB_TOKEN is not set")
	}
	remoteName := p.GitHubRemote()
	remoteURL, err := (&publish.Git{Dir: run.RepoPath, Remote: remoteName}).RemoteURL(ctx, remoteName)
	if err != nil {
		return "", err
	}
	owner, repo, ok := publish.ParseGitHubRemote(remoteURL)
	if !ok {
		return "", fmt.Errorf("remote %q is not a github.com repository (%s)", remoteName, publish.RedactRemote(remoteURL))
	}
	draft, err := run.Draft()
	if err != nil {
		return "", err
	}
	title := "Daily Update: " + payload.Branch
	if draft != nil && strings.TrimSpace(draft.PRTitle) != "" {
		title = strings.TrimSpace(draft.PRTitle)
	}
	client := &publish.GitHubClient{
		BaseURL:    p.cfg.GitHubAPIBase,
		Token:      token,
		APIVersion: p.cfg.GitHubAPIVersion,
		HTTP:       &http.Client{Timeout: 30 * time.Second},
	}
	pr, err := client.CreateDraftPR(ctx, publish.PRRequest{
		Owner: owner,
		Repo:  repo,
		Title: title,
		Head:  branch,
		Base:  p.cfg.GitHubDefaultBase,
		Body:  buildPRBody(payload, report, draft, run.ID),
		Draft: true,
	})
	if err != nil {
		return "", err
	}
	return pr.URL, nil
}

// GetRun returns a run and its approval events. The id may be a unique prefix.
func (p *Pipeline) GetRun(ctx context.Context, runID string) (*store.Run, []store.ApprovalEvent, error) {
	resolvedID, err := p.resolveRunID(ctx, runID)
	if err != nil {
		return nil, nil, err
	}
	run, err := p.store.GetRun(ctx, resolvedID)
	if err != nil {
		return nil, nil, err
	}
	events, err := p.store.ListEvents(ctx, resolvedID)
	if err != nil {
		return nil, nil, err
	}
	return run, events, nil
}

// resolveRunID accepts a full run id or a unique prefix (e.g. the short id
// printed by the CLI).
func (p *Pipeline) resolveRunID(ctx context.Context, id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", &ValidationError{Msg: "run_id is required"}
	}
	if _, err := p.store.GetRun(ctx, id); err == nil {
		return id, nil
	} else if !errors.Is(err, store.ErrRunNotFound) {
		return "", err
	}
	runs, err := p.store.ListRuns(ctx, "", 500)
	if err != nil {
		return "", err
	}
	var matches []string
	for _, r := range runs {
		if strings.HasPrefix(r.ID, id) {
			matches = append(matches, r.ID)
		}
	}
	switch len(matches) {
	case 0:
		return "", store.ErrRunNotFound
	case 1:
		return matches[0], nil
	default:
		return "", &ValidationError{Msg: fmt.Sprintf("run id prefix %q is ambiguous (%d matches); use more characters", id, len(matches))}
	}
}

// ListRuns lists runs newest first, optionally filtered by status.
func (p *Pipeline) ListRuns(ctx context.Context, status store.Status, limit int) ([]store.Run, error) {
	return p.store.ListRuns(ctx, status, limit)
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func progressFn(fn func(string)) func(string) {
	if fn == nil {
		return func(string) {}
	}
	return fn
}

func idempotencyKey(repoRoot string, raw *schema.DiffPayload, fingerprint string) string {
	h := sha256.New()
	h.Write([]byte(repoRoot))
	h.Write([]byte{'\n'})
	h.Write([]byte(raw.BaseRef))
	h.Write([]byte{'\n'})
	h.Write([]byte(raw.HeadSHA))
	h.Write([]byte{'\n'})
	h.Write([]byte(fingerprint))
	h.Write([]byte{'\n'})
	h.Write([]byte(config.PolicyVersion))
	return hex.EncodeToString(h.Sum(nil))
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

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("marshal %T: %v", v, err))
	}
	return string(b)
}

func payloadPaths(p *schema.DiffPayload) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(p.Files))
	for _, f := range p.Files {
		if !seen[f.Path] {
			seen[f.Path] = true
			out = append(out, f.Path)
		}
	}
	return out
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

func hasForceOverride(events []store.ApprovalEvent) bool {
	for _, e := range events {
		if e.Note != nil && strings.Contains(*e.Note, "force_override=true") {
			return true
		}
	}
	return false
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

func branchName(now time.Time, shortHead string) string {
	sha := shortHead
	if len(sha) > 7 {
		sha = sha[:7]
	}
	return fmt.Sprintf("chore/daily-update-%s-%s", now.UTC().Format("20060102"), sha)
}

func buildPRBody(p *schema.DiffPayload, report *schema.VerificationReport, draft *schema.UpdateDraft, runID string) string {
	var b strings.Builder
	b.WriteString("## Summary\n\n")
	if draft != nil && len(draft.SummaryBullets) > 0 {
		for _, s := range draft.SummaryBullets {
			fmt.Fprintf(&b, "- %s\n", s)
		}
	} else {
		files, adds, dels := p.Stats()
		fmt.Fprintf(&b, "- Updates %d file(s) (+%d/-%d)\n", files, adds, dels)
	}
	b.WriteString("\n## Verification\n\n")
	if report != nil {
		switch {
		case report.CheckSkipped():
			b.WriteString("- Checks: not configured\n")
		case report.CheckPassed:
			fmt.Fprintf(&b, "- Checks: passed (`%s`)\n", report.CheckCommand)
		default:
			fmt.Fprintf(&b, "- Checks: FAILED (exit %d, `%s`)\n", report.CheckExitCode, report.CheckCommand)
		}
		paths := "none"
		if len(report.RedactedPaths) > 0 {
			paths = strings.Join(report.RedactedPaths, ", ")
		}
		fmt.Fprintf(&b, "- Secrets: %d redacted span(s); flagged paths: %s\n", report.SecretsFound, paths)
	}
	flags := "none"
	if draft != nil && len(draft.RiskFlags) > 0 {
		flags = strings.Join(draft.RiskFlags, ", ")
	}
	fmt.Fprintf(&b, "- Risk flags: %s\n", flags)
	if draft != nil {
		fmt.Fprintf(&b, "- Recommended action (advisory): %s\n", draft.RecommendedAction)
	}
	b.WriteString("\n---\n")
	fmt.Fprintf(&b, "_Generated by git-assist run `%s` and approved by a human before commit._\n", runID)
	return b.String()
}
