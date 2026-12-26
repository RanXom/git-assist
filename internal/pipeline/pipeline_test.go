package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"git-assist/internal/config"
	"git-assist/internal/gitcollect"
	"git-assist/internal/schema"
	"git-assist/internal/store"
	"git-assist/internal/summarize"
	"git-assist/internal/testutil"
)

type recordingSummarizer struct {
	mu       sync.Mutex
	payloads []*schema.DiffPayload
	reports  []*schema.VerificationReport
	draft    schema.UpdateDraft
	err      error
}

func (r *recordingSummarizer) Summarize(_ context.Context, p *schema.DiffPayload, rep *schema.VerificationReport) (summarize.DraftResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.payloads = append(r.payloads, p)
	r.reports = append(r.reports, rep)
	if r.err != nil {
		return summarize.DraftResult{}, r.err
	}
	d := r.draft
	if d.CommitMessage == "" {
		d = defaultDraft()
	}
	d.Normalize()
	if err := d.Validate(); err != nil {
		return summarize.DraftResult{}, err
	}
	summarize.ApplyPolicy(&d, p, rep, false)
	return summarize.DraftResult{Draft: d, Engine: "fake"}, nil
}

func (r *recordingSummarizer) Close() error { return nil }

func (r *recordingSummarizer) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.payloads)
}

func (r *recordingSummarizer) lastPayload() *schema.DiffPayload {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.payloads) == 0 {
		return nil
	}
	return r.payloads[len(r.payloads)-1]
}

func defaultDraft() schema.UpdateDraft {
	return schema.UpdateDraft{
		CommitMessage:     "feat: update from fake summarizer",
		PRTitle:           "Fake PR title",
		SummaryBullets:    []string{"fake bullet one", "fake bullet two"},
		RiskFlags:         []string{},
		RecommendedAction: schema.ActionReadyForApproval,
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

type testEnv struct {
	t    *testing.T
	repo *testutil.Repo
	st   *store.Store
	cfg  config.Config
	pipe *Pipeline
	sm   *recordingSummarizer
}

func newEnv(t *testing.T, tweak func(*config.Config)) *testEnv {
	t.Helper()
	repo := testutil.NewRepo(t)
	repo.Write("src/app.py", "def a():\n    return 1\n")
	repo.Write("README.md", "# demo\n")
	repo.CommitAll("initial commit")

	cfg := config.Default()
	cfg.DBPath = filepath.Join(t.TempDir(), "assistant.db")
	cfg.DataDir = t.TempDir()
	cfg.LLMMode = config.LLMModeHeuristic
	cfg.CheckTimeout = 20 * time.Second
	cfg.LLMTimeout = 10 * time.Second
	if tweak != nil {
		tweak(&cfg)
	}
	st, err := store.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sm := &recordingSummarizer{}
	pipe := New(cfg, st, sm, discardLogger())
	return &testEnv{t: t, repo: repo, st: st, cfg: cfg, pipe: pipe, sm: sm}
}

func (e *testEnv) modify() {
	e.t.Helper()
	e.repo.Write("src/app.py", "def a():\n    return 1\n\ndef b():\n    return 2\n")
	e.repo.Write("tests/test_app.py", "def test_b():\n    assert b() == 2\n")
}

func (e *testEnv) prepare(check string) *PrepareResult {
	e.t.Helper()
	res, err := e.pipe.Prepare(context.Background(), PrepareRequest{
		RepoPath:        e.repo.Dir,
		CheckCommand:    check,
		CheckCommandSet: true,
		Actor:           "tester",
	})
	if err != nil {
		e.t.Fatalf("Prepare: %v", err)
	}
	return res
}

func (e *testEnv) reload(id string) *store.Run {
	e.t.Helper()
	r, err := e.st.GetRun(context.Background(), id)
	if err != nil {
		e.t.Fatalf("reload run: %v", err)
	}
	return r
}

func hasFlag(flags []string, want string) bool {
	for _, f := range flags {
		if f == want {
			return true
		}
	}
	return false
}

func TestPrepareRedactsSecretsBeforeSummarizerAndStorage(t *testing.T) {
	env := newEnv(t, nil)
	secret := "ghp_" + strings.Repeat("Ab3dE5", 6) + "Xy"
	env.repo.Write("src/app.py", "def a():\n    return 1\n\nTOKEN = \""+secret+"\"\n")
	env.repo.Write(".env", "API_KEY=\"live_9f8e7d6c5b4a3210fedcba9876543210\"\n")

	res := env.prepare("true")
	run := res.Run
	if run.Status != store.StatusPendingApproval {
		t.Fatalf("status = %q, want PENDING_APPROVAL", run.Status)
	}
	if res.Existing || res.Engine != "fake" {
		t.Fatalf("result meta: existing=%v engine=%q", res.Existing, res.Engine)
	}

	// 1. The summarizer must only ever see the redacted payload.
	p := env.sm.lastPayload()
	if p == nil {
		t.Fatal("summarizer was not called")
	}
	var patches strings.Builder
	for _, f := range p.Files {
		patches.WriteString(f.Patch)
	}
	if strings.Contains(patches.String(), secret) {
		t.Fatal("raw secret leaked to the summarizer payload")
	}
	if strings.Contains(patches.String(), "live_9f8e") {
		t.Fatal(".env secret leaked to the summarizer payload")
	}
	if !strings.Contains(patches.String(), "[REDACTED:github-token]") || !strings.Contains(patches.String(), "[REDACTED:generic-secret]") {
		t.Fatalf("expected redaction placeholders in summarizer payload: %s", patches.String())
	}

	// 2. The database must not contain the raw secret in any form.
	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, err := os.ReadFile(env.cfg.DBPath + suffix)
		if err != nil {
			continue
		}
		if strings.Contains(string(data), secret) {
			t.Fatalf("raw secret found in %s", env.cfg.DBPath+suffix)
		}
		if strings.Contains(string(data), "live_9f8e7d6c") {
			t.Fatalf("raw .env secret found in %s", env.cfg.DBPath+suffix)
		}
	}

	// 3. Verification report records the findings.
	report, err := run.Verification()
	if err != nil || report == nil {
		t.Fatalf("verification: %v", err)
	}
	if report.SecretsFound < 2 {
		t.Errorf("SecretsFound = %d, want >= 2", report.SecretsFound)
	}
	if report.BlockedReason == nil || !strings.Contains(*report.BlockedReason, "secrets detected") || !strings.Contains(*report.BlockedReason, "protected path changed: .env") {
		t.Errorf("BlockedReason = %v", report.BlockedReason)
	}
	if !report.CheckPassed || report.CheckCommand != "true" {
		t.Errorf("check fields wrong: %+v", report)
	}
	wantPath := func(path string) bool {
		for _, rp := range report.RedactedPaths {
			if rp == path {
				return true
			}
		}
		return false
	}
	if !wantPath("src/app.py") || !wantPath(".env") {
		t.Errorf("RedactedPaths = %v", report.RedactedPaths)
	}

	// 4. Deterministic policy flags are applied on top of the model draft.
	draft, err := run.Draft()
	if err != nil || draft == nil {
		t.Fatalf("draft: %v", err)
	}
	if !hasFlag(draft.RiskFlags, schema.FlagSecretsRedacted) || !hasFlag(draft.RiskFlags, schema.FlagProtectedPath) {
		t.Errorf("draft flags missing policy markers: %v", draft.RiskFlags)
	}
	if draft.RecommendedAction != schema.ActionBlock {
		t.Errorf("recommended_action = %q, want BLOCK", draft.RecommendedAction)
	}

	// 5. Approval without override is refused and nothing is committed.
	_, err = env.pipe.Approve(context.Background(), ApproveRequest{RunID: run.ID, Actor: "alice"})
	var blocked *BlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("Approve err = %v, want BlockedError", err)
	}
	if len(blocked.Reasons) == 0 || !strings.Contains(strings.Join(blocked.Reasons, " "), "secrets") {
		t.Errorf("blocked reasons = %v", blocked.Reasons)
	}
	if got := env.reload(run.ID).Status; got != store.StatusPendingApproval {
		t.Errorf("status after blocked approve = %q", got)
	}
	if branches := env.repo.Branches(); len(branches) != 1 || branches[0] != "main" {
		t.Errorf("branches changed after blocked approve: %v", branches)
	}
}

func TestPrepareIsIdempotent(t *testing.T) {
	env := newEnv(t, nil)
	env.modify()

	r1 := env.prepare("true")
	r2 := env.prepare("true")
	if r2.Run.ID != r1.Run.ID || !r2.Existing {
		t.Fatalf("second prepare not idempotent: id %q->%q existing=%v", r1.Run.ID, r2.Run.ID, r2.Existing)
	}
	if r2.Engine != "" {
		t.Errorf("reused run should not report an engine, got %q", r2.Engine)
	}
	if env.sm.calls() != 1 {
		t.Errorf("summarizer called %d times, want 1", env.sm.calls())
	}
	runs, _ := env.pipe.ListRuns(context.Background(), "", 10)
	if len(runs) != 1 {
		t.Fatalf("runs = %d, want 1", len(runs))
	}

	// A changed working tree produces a new fingerprint/key => new run.
	env.repo.Write("src/app.py", "def a():\n    return 1\n# extra line\n")
	r3 := env.prepare("true")
	if r3.Existing || r3.Run.ID == r1.Run.ID {
		t.Fatalf("changed diff must create a new run: %+v", r3)
	}
	if env.sm.calls() != 2 {
		t.Errorf("summarizer calls = %d, want 2", env.sm.calls())
	}
}

func TestApproveCommitsOnNonMainBranch(t *testing.T) {
	env := newEnv(t, nil)
	env.modify()
	mainHead := env.repo.Git("rev-parse", "main")
	baseShort := env.repo.Git("rev-parse", "--short=7", "main")

	res := env.prepare("true")
	runID := res.Run.ID
	draft, _ := res.Run.Draft()

	ar, err := env.pipe.Approve(context.Background(), ApproveRequest{RunID: runID, Actor: "alice", Note: "lgtm"})
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if ar.AlreadyDone {
		t.Fatal("fresh commit reported as AlreadyDone")
	}
	run := ar.Run
	if run.Status != store.StatusCommitted {
		t.Fatalf("status = %q", run.Status)
	}
	branchRe := regexp.MustCompile(`^chore/daily-update-\d{8}-` + baseShort + `$`)
	if !branchRe.MatchString(run.Branch) {
		t.Errorf("branch = %q, want chore/daily-update-<date>-%s", run.Branch, baseShort)
	}
	if run.CommitSHA == nil || len(*run.CommitSHA) != 40 {
		t.Fatalf("commit sha = %v", run.CommitSHA)
	}
	if got := env.repo.Branch(); got != run.Branch {
		t.Errorf("repo is on %q, want %q", got, run.Branch)
	}
	if got := env.repo.Git("rev-parse", "HEAD"); got != *run.CommitSHA {
		t.Errorf("HEAD %s != commit_sha %s", got, *run.CommitSHA)
	}
	// main must be untouched.
	if got := env.repo.Git("rev-parse", "main"); got != mainHead {
		t.Errorf("main moved: %s -> %s", mainHead, got)
	}
	// Commit content: only the approved files, with the approved message.
	names := env.repo.Git("show", "--pretty=format:", "--name-only", "HEAD")
	if !strings.Contains(names, "src/app.py") || !strings.Contains(names, "tests/test_app.py") {
		t.Errorf("commit files = %q", names)
	}
	if got := env.repo.Git("log", "-1", "--format=%s", "HEAD"); got != draft.CommitMessage {
		t.Errorf("commit subject = %q, want %q", got, draft.CommitMessage)
	}
	if status := env.repo.Git("status", "--porcelain"); status != "" {
		t.Errorf("working tree not clean after commit: %q", status)
	}
	if run.FinalCommitMessage == nil || *run.FinalCommitMessage != draft.CommitMessage {
		t.Errorf("final_commit_message = %v", run.FinalCommitMessage)
	}
	// Audit trail.
	if len(ar.Events) != 1 || ar.Events[0].Action != store.EventApprove || ar.Events[0].Actor != "alice" {
		t.Fatalf("events = %+v", ar.Events)
	}
	if ar.Events[0].Note == nil || *ar.Events[0].Note != "lgtm" {
		t.Errorf("event note = %v", ar.Events[0].Note)
	}

	// Re-approving is an idempotent no-op: same commit, no new event.
	again, err := env.pipe.Approve(context.Background(), ApproveRequest{RunID: runID, Actor: "alice"})
	if err != nil {
		t.Fatalf("second Approve: %v", err)
	}
	if !again.AlreadyDone || again.Run.CommitSHA == nil || *again.Run.CommitSHA != *run.CommitSHA {
		t.Fatalf("replay result = %+v", again.Run)
	}
	if len(again.Events) != 1 {
		t.Errorf("replay added events: %d", len(again.Events))
	}
	if count := env.repo.Git("rev-list", "--count", "main..HEAD"); count != "1" {
		t.Errorf("branch has %s commits ahead of main, want 1", count)
	}
}

func TestApproveEditedMessage(t *testing.T) {
	env := newEnv(t, nil)
	env.modify()
	res := env.prepare("true")

	edited := "feat(auth): human edited message\n\nLonger body explaining why."
	ar, err := env.pipe.Approve(context.Background(), ApproveRequest{
		RunID: res.Run.ID, EditedMessage: edited, Actor: "bob",
	})
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	run := ar.Run
	if run.Status != store.StatusCommitted {
		t.Fatalf("status = %q", run.Status)
	}
	if run.FinalCommitMessage == nil || *run.FinalCommitMessage != edited {
		t.Errorf("final message = %v", run.FinalCommitMessage)
	}
	if got := env.repo.Git("log", "-1", "--format=%s", "HEAD"); got != "feat(auth): human edited message" {
		t.Errorf("commit subject = %q", got)
	}
	if got := env.repo.Git("log", "-1", "--format=%b", "HEAD"); !strings.Contains(got, "Longer body explaining why.") {
		t.Errorf("commit body = %q", got)
	}
	if len(ar.Events) != 1 || ar.Events[0].Action != store.EventEditAndApprove || ar.Events[0].Actor != "bob" {
		t.Fatalf("events = %+v", ar.Events)
	}
}

func TestApproveBlockedByFailedChecksAndForceOverride(t *testing.T) {
	env := newEnv(t, nil) // AllowForceOverride=false by default
	env.modify()
	res := env.prepare("echo test-failure >&2; exit 3")
	runID := res.Run.ID

	report, _ := res.Run.Verification()
	if report.CheckPassed || report.CheckExitCode != 3 || !strings.Contains(report.CheckLogTail, "test-failure") {
		t.Fatalf("verification = %+v", report)
	}
	draft, _ := res.Run.Draft()
	if !hasFlag(draft.RiskFlags, schema.FlagChecksFailed) {
		t.Errorf("missing CHECKS_FAILED: %v", draft.RiskFlags)
	}
	if draft.RecommendedAction == schema.ActionReadyForApproval {
		t.Error("failed checks must escalate recommended_action")
	}

	ctx := context.Background()
	_, err := env.pipe.Approve(ctx, ApproveRequest{RunID: runID, Actor: "alice"})
	var blocked *BlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("err = %v, want BlockedError", err)
	}
	if !strings.Contains(strings.Join(blocked.Reasons, " "), "checks failed") {
		t.Errorf("blocked reasons = %v", blocked.Reasons)
	}
	if got := env.reload(runID).Status; got != store.StatusPendingApproval {
		t.Errorf("status after blocked approve = %q", got)
	}
	if branches := env.repo.Branches(); len(branches) != 1 {
		t.Errorf("branch created despite block: %v", branches)
	}

	// Override requested but disabled by config.
	_, err = env.pipe.Approve(ctx, ApproveRequest{RunID: runID, Actor: "alice", ForceOverride: true})
	if !errors.Is(err, ErrForceOverrideDisabled) {
		t.Fatalf("err = %v, want ErrForceOverrideDisabled", err)
	}
	if got := env.reload(runID).Status; got != store.StatusPendingApproval {
		t.Errorf("status changed on disabled override: %q", got)
	}

	// Enable override and approve explicitly; the override is recorded.
	cfg2 := env.cfg
	cfg2.AllowForceOverride = true
	p2 := New(cfg2, env.st, env.sm, discardLogger())
	ar, err := p2.Approve(ctx, ApproveRequest{RunID: runID, Actor: "alice", ForceOverride: true, Note: "known flaky"})
	if err != nil {
		t.Fatalf("forced Approve: %v", err)
	}
	if ar.Run.Status != store.StatusCommitted {
		t.Fatalf("status = %q", ar.Run.Status)
	}
	if len(ar.Events) != 1 || ar.Events[0].Note == nil {
		t.Fatalf("events = %+v", ar.Events)
	}
	note := *ar.Events[0].Note
	for _, want := range []string{"force_override=true", "acknowledged", "checks failed", "known flaky"} {
		if !strings.Contains(note, want) {
			t.Errorf("event note %q missing %q", note, want)
		}
	}
	// The old pipeline (override disabled) still cannot replay the committed run as a new failure.
	again, err := env.pipe.Approve(ctx, ApproveRequest{RunID: runID, Actor: "alice"})
	if err != nil || !again.AlreadyDone {
		t.Fatalf("replay after forced commit: %+v, %v", again, err)
	}
}

func TestRejectIsTerminal(t *testing.T) {
	env := newEnv(t, nil)
	env.modify()
	res := env.prepare("true")
	id := res.Run.ID
	ctx := context.Background()

	rejected, err := env.pipe.Reject(ctx, id, "carol", "not today")
	if err != nil {
		t.Fatalf("Reject: %v", err)
	}
	if rejected.Status != store.StatusRejected {
		t.Fatalf("status = %q", rejected.Status)
	}
	var inv *store.InvalidStateError
	if _, err := env.pipe.Approve(ctx, ApproveRequest{RunID: id, Actor: "alice"}); !errors.As(err, &inv) || inv.Status != store.StatusRejected {
		t.Fatalf("approve after reject err = %v", err)
	}
	if _, err := env.pipe.Reject(ctx, id, "carol", "again"); !errors.As(err, &inv) {
		t.Fatalf("reject again err = %v", err)
	}
	_, events, err := env.pipe.GetRun(ctx, id)
	if err != nil || len(events) != 1 || events[0].Action != store.EventReject || events[0].Note == nil || *events[0].Note != "not today" {
		t.Fatalf("events = %+v, err = %v", events, err)
	}
	if branches := env.repo.Branches(); len(branches) != 1 {
		t.Errorf("reject created branches: %v", branches)
	}
	// Re-preparing the identical diff returns the terminal rejected run (idempotent).
	again := env.prepare("true")
	if !again.Existing || again.Run.ID != id || again.Run.Status != store.StatusRejected {
		t.Fatalf("re-prepare after reject = %+v", again.Run)
	}
}

func TestWorkingTreeDriftFailsAndRetryResumesFailedRun(t *testing.T) {
	env := newEnv(t, nil)
	env.modify()
	original := env.repo.Read("src/app.py")
	res := env.prepare("true")
	id := res.Run.ID
	ctx := context.Background()

	// Drift: file changes after review, before approval.
	env.repo.Write("src/app.py", original+"\n# sneaky edit after review\n")
	_, err := env.pipe.Approve(ctx, ApproveRequest{RunID: id, Actor: "alice"})
	if !errors.Is(err, ErrWorkingTreeChanged) {
		t.Fatalf("err = %v, want ErrWorkingTreeChanged", err)
	}
	failed := env.reload(id)
	if failed.Status != store.StatusFailed || failed.ErrorMessage == nil || !strings.Contains(*failed.ErrorMessage, "working tree changed") {
		t.Fatalf("failed run = %+v", failed)
	}
	if branches := env.repo.Branches(); len(branches) != 1 {
		t.Errorf("drift created branches: %v", branches)
	}
	if got := env.repo.Git("rev-parse", "HEAD"); got != env.repo.Git("rev-parse", "main") {
		t.Errorf("HEAD moved on drift")
	}

	// Reverting the working tree to the reviewed snapshot makes prepare resume
	// the same FAILED run (same idempotency key) and resets it to PENDING.
	env.repo.Write("src/app.py", original)
	re := env.prepare("true")
	if re.Existing || re.Run.ID != id {
		t.Fatalf("retry should resume failed run %q, got %q (existing=%v)", id, re.Run.ID, re.Existing)
	}
	if re.Run.Status != store.StatusPendingApproval || re.Run.ErrorMessage != nil {
		t.Fatalf("resumed run = %+v", re.Run)
	}
	ar, err := env.pipe.Approve(ctx, ApproveRequest{RunID: id, Actor: "alice"})
	if err != nil || ar.Run.Status != store.StatusCommitted {
		t.Fatalf("approve after retry: %+v, %v", ar, err)
	}
}

func TestDriftByNewUntrackedFileIsDetected(t *testing.T) {
	env := newEnv(t, nil)
	env.modify()
	res := env.prepare("true")
	env.repo.Write("extra.txt", "appeared after prepare\n")
	_, err := env.pipe.Approve(context.Background(), ApproveRequest{RunID: res.Run.ID, Actor: "alice"})
	if !errors.Is(err, ErrWorkingTreeChanged) {
		t.Fatalf("err = %v, want ErrWorkingTreeChanged", err)
	}
}

func TestStagedOnlyFlowCommitsOnlyStagedChanges(t *testing.T) {
	env := newEnv(t, nil)
	env.repo.Write("src/app.py", "def a():\n    return 1\n# staged line\n")
	env.repo.Git("add", "src/app.py")
	env.repo.Write("README.md", "# demo edited but unstaged\n")
	env.repo.Write("scratch.txt", "untracked scratch\n")

	res, err := env.pipe.Prepare(context.Background(), PrepareRequest{
		RepoPath: env.repo.Dir, Staged: true, CheckCommand: "true", CheckCommandSet: true, Actor: "tester",
	})
	if err != nil {
		t.Fatalf("staged Prepare: %v", err)
	}
	payload, _ := res.Run.DiffPayload()
	if len(payload.Files) != 1 || payload.Files[0].Path != "src/app.py" || !strings.Contains(payload.Files[0].Patch, "+# staged line") {
		t.Fatalf("staged payload = %+v", payload.Files)
	}
	if !res.Run.Staged {
		t.Error("run.Staged flag not stored")
	}

	// Unstaged changes after prepare do not affect the staged snapshot.
	env.repo.Write("README.md", "# demo edited again (still unstaged)\n")
	env.repo.Write("scratch2.txt", "more untracked\n")

	ar, err := env.pipe.Approve(context.Background(), ApproveRequest{RunID: res.Run.ID, Actor: "alice"})
	if err != nil {
		t.Fatalf("staged Approve: %v", err)
	}
	if ar.Run.Status != store.StatusCommitted {
		t.Fatalf("status = %q", ar.Run.Status)
	}
	names := env.repo.Git("show", "--pretty=format:", "--name-only", "HEAD")
	if names != "src/app.py" {
		t.Errorf("commit files = %q, want only src/app.py", names)
	}
	if got := env.repo.Git("log", "-1", "--format=%s", "HEAD"); !strings.Contains(got, "fake") {
		// heuristic message used by default draft
		t.Errorf("commit subject = %q", got)
	}
	patch := env.repo.Git("show", "--pretty=format:", "HEAD")
	if !strings.Contains(patch, "+# staged line") {
		t.Errorf("commit patch missing staged content: %q", patch)
	}
	// Unstaged work is still present, untouched.
	if unstaged := env.repo.Git("diff", "--name-only"); unstaged != "README.md" {
		t.Errorf("unstaged after commit = %q", unstaged)
	}
	status := env.repo.Git("status", "--porcelain")
	if !strings.Contains(status, "?? scratch.txt") || !strings.Contains(status, "?? scratch2.txt") {
		t.Errorf("untracked files changed: %q", status)
	}
}

func TestPushFailureLeavesCommittedWithNote(t *testing.T) {
	env := newEnv(t, nil)
	env.modify()
	res := env.prepare("true")
	env.repo.Git("remote", "add", "origin", filepath.Join(t.TempDir(), "missing", "remote.git"))

	ar, err := env.pipe.Approve(context.Background(), ApproveRequest{RunID: res.Run.ID, Push: true, Actor: "alice"})
	if err != nil {
		t.Fatalf("push failure must not fail the approval: %v", err)
	}
	run := ar.Run
	if run.Status != store.StatusCommitted || run.CommitSHA == nil {
		t.Fatalf("run = %+v", run)
	}
	if run.PRURL != nil {
		t.Errorf("pr_url should be nil: %v", *run.PRURL)
	}
	if run.ErrorMessage == nil || !strings.Contains(*run.ErrorMessage, "push failed") {
		t.Errorf("error_message = %v", run.ErrorMessage)
	}
}

func TestPushAndDraftPRSuccess(t *testing.T) {
	env := newEnv(t, nil)
	env.modify()

	bare := filepath.Join(t.TempDir(), "remote.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", bare).CombinedOutput(); err != nil {
		t.Fatalf("init bare: %v\n%s", err, out)
	}
	env.repo.Git("remote", "add", "origin", bare)
	env.repo.Git("remote", "add", "github", "https://github.com/acme/demo.git")

	var (
		gotPath, gotAuth, gotAPI string
		gotBody                  map[string]any
	)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotAPI = r.Header.Get("X-GitHub-Api-Version")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"number":7,"html_url":"https://github.com/acme/demo/pull/7"}`))
	}))
	defer gh.Close()

	cfg := env.cfg
	cfg.GitHubAPIBase = gh.URL
	cfg.GitHubToken = "test-token"
	cfg.GitHubRemote = "github"
	cfg.GitHubDefaultBase = "main"
	cfg.GitHubAPIVersion = "2026-03-10"
	p := New(cfg, env.st, env.sm, discardLogger())

	res := env.prepare("true")
	ar, err := p.Approve(context.Background(), ApproveRequest{RunID: res.Run.ID, OpenPR: true, Actor: "alice"})
	if err != nil {
		t.Fatalf("Approve with PR: %v", err)
	}
	run := ar.Run
	if run.Status != store.StatusCommitted {
		t.Fatalf("status = %q", run.Status)
	}
	if run.PRURL == nil || *run.PRURL != "https://github.com/acme/demo/pull/7" {
		t.Fatalf("pr_url = %v", run.PRURL)
	}
	if run.ErrorMessage != nil {
		t.Errorf("unexpected error_message: %q", *run.ErrorMessage)
	}

	// Branch reached the (bare) remote.
	ref := exec.Command("git", "--git-dir="+bare, "show-ref", "--verify", "refs/heads/"+run.Branch)
	if err := ref.Run(); err != nil {
		t.Errorf("branch %s not pushed to remote: %v", run.Branch, err)
	}

	// GitHub request assertions.
	if gotPath != "/repos/acme/demo/pulls" {
		t.Errorf("github path = %q", gotPath)
	}
	if gotAuth != "Bearer test-token" {
		t.Errorf("authorization = %q", gotAuth)
	}
	if gotAPI != "2026-03-10" {
		t.Errorf("api version header = %q", gotAPI)
	}
	if gotBody["draft"] != true || gotBody["head"] != run.Branch || gotBody["base"] != "main" || gotBody["title"] != "Fake PR title" {
		t.Errorf("PR payload = %v", gotBody)
	}
	body, _ := gotBody["body"].(string)
	for _, want := range []string{"## Summary", "- fake bullet one", "Checks: passed", "fake bullet two", "Recommend", run.ID} {
		if !strings.Contains(body, want) {
			t.Errorf("PR body missing %q:\n%s", want, body)
		}
	}
}

func TestDraftPRFailureAfterPushLeavesNote(t *testing.T) {
	env := newEnv(t, nil)
	env.modify()
	bare := filepath.Join(t.TempDir(), "remote.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", bare).CombinedOutput(); err != nil {
		t.Fatalf("init bare: %v\n%s", err, out)
	}
	env.repo.Git("remote", "add", "origin", bare) // local path -> not a github.com remote

	cfg := env.cfg
	cfg.GitHubToken = "tok"
	cfg.GitHubRemote = "" // falls back to origin
	p := New(cfg, env.st, env.sm, discardLogger())

	res := env.prepare("true")
	ar, err := p.Approve(context.Background(), ApproveRequest{RunID: res.Run.ID, OpenPR: true, Actor: "alice"})
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	run := ar.Run
	if run.Status != store.StatusCommitted || run.CommitSHA == nil {
		t.Fatalf("run = %+v", run)
	}
	if run.PRURL != nil {
		t.Errorf("pr_url should be nil, got %v", *run.PRURL)
	}
	if run.ErrorMessage == nil || !strings.Contains(*run.ErrorMessage, "draft PR failed") || !strings.Contains(*run.ErrorMessage, "not a github.com repository") {
		t.Errorf("error_message = %v", run.ErrorMessage)
	}
	// Push itself succeeded.
	if err := exec.Command("git", "--git-dir="+bare, "show-ref", "--verify", "refs/heads/"+run.Branch).Run(); err != nil {
		t.Errorf("branch not pushed: %v", err)
	}
}

func TestConcurrentApproveCommitsExactlyOnce(t *testing.T) {
	env := newEnv(t, nil)
	env.modify()
	res := env.prepare("true")
	ctx := context.Background()

	const n = 6
	var wg sync.WaitGroup
	errs := make([]error, n)
	results := make([]*ApproveResult, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = env.pipe.Approve(ctx, ApproveRequest{RunID: res.Run.ID, Actor: "racer"})
		}(i)
	}
	wg.Wait()

	committedShas := map[string]bool{}
	approveEvents := 0
	for i, err := range errs {
		if err == nil {
			committedShas[*results[i].Run.CommitSHA] = true
			continue
		}
		var inv *store.InvalidStateError
		if errors.Is(err, store.ErrExecutionInProgress) || errors.As(err, &inv) {
			continue
		}
		t.Errorf("unexpected concurrent approve error: %v", err)
	}
	if len(committedShas) != 1 {
		t.Fatalf("committed SHAs = %v, want exactly 1 unique commit", committedShas)
	}
	final := env.reload(res.Run.ID)
	if final.Status != store.StatusCommitted {
		t.Fatalf("final status = %q", final.Status)
	}
	_, events, _ := env.pipe.GetRun(ctx, res.Run.ID)
	for _, e := range events {
		if e.Action == store.EventApprove || e.Action == store.EventEditAndApprove {
			approveEvents++
		}
	}
	if approveEvents != 1 {
		t.Errorf("approve events = %d, want 1", approveEvents)
	}
	if count := env.repo.Git("rev-list", "--count", "main..HEAD"); count != "1" {
		t.Errorf("commits ahead of main = %s, want 1", count)
	}
}

func TestPrepareResumesCrashedStageRun(t *testing.T) {
	env := newEnv(t, nil)
	env.modify()
	ctx := context.Background()

	// Simulate a run that crashed right after being collected (COLLECTED in DB).
	raw, root, err := gitcollect.Collect(ctx, env.repo.Dir, env.pipe.collectOptions(false))
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	fp := schema.Fingerprint(raw)
	key := idempotencyKey(root, raw, fp)
	now := store.FormatTime(time.Now())
	pre := &store.Run{
		ID: "pre-existing-run", IdempotencyKey: key, RepoPath: root, Branch: raw.Branch,
		Status: store.StatusCollected, DiffFingerprint: fp,
		CreatedAt: now, UpdatedAt: now,
	}
	if ok, err := env.st.InsertRun(ctx, pre); err != nil || !ok {
		t.Fatalf("insert crashed run: ok=%v err=%v", ok, err)
	}

	res := env.prepare("true")
	if res.Run.ID != "pre-existing-run" || res.Existing {
		t.Fatalf("expected resume of crashed run, got id=%q existing=%v", res.Run.ID, res.Existing)
	}
	if res.Run.Status != store.StatusPendingApproval {
		t.Fatalf("resumed status = %q", res.Run.Status)
	}
	runs, _ := env.pipe.ListRuns(ctx, "", 10)
	if len(runs) != 1 {
		t.Fatalf("runs = %d, want 1 (no duplicate)", len(runs))
	}
}

func TestValidationAndNotFoundErrors(t *testing.T) {
	env := newEnv(t, nil)
	ctx := context.Background()

	var verr *ValidationError
	if _, err := env.pipe.Prepare(ctx, PrepareRequest{RepoPath: "  "}); !errors.As(err, &verr) {
		t.Errorf("empty repo path err = %v", err)
	}
	if _, err := env.pipe.Prepare(ctx, PrepareRequest{RepoPath: filepath.Join(t.TempDir(), "missing")}); err == nil {
		t.Error("missing repo path should error")
	}

	if _, err := env.pipe.Approve(ctx, ApproveRequest{RunID: "does-not-exist"}); !errors.Is(err, store.ErrRunNotFound) {
		t.Errorf("approve unknown err = %v", err)
	}
	if _, err := env.pipe.Reject(ctx, "does-not-exist", "a", ""); !errors.Is(err, store.ErrRunNotFound) {
		t.Errorf("reject unknown err = %v", err)
	}
	if _, _, err := env.pipe.GetRun(ctx, "does-not-exist"); !errors.Is(err, store.ErrRunNotFound) {
		t.Errorf("get unknown err = %v", err)
	}

	env.modify()
	res := env.prepare("true")
	if _, err := env.pipe.Approve(ctx, ApproveRequest{RunID: res.Run.ID, EditedMessage: "bad\x00message"}); !errors.Is(err, ErrValidation) {
		t.Errorf("invalid edited message err = %v", err)
	}
	// Run is still pending after validation failure.
	if got := env.reload(res.Run.ID).Status; got != store.StatusPendingApproval {
		t.Errorf("status = %q", got)
	}
	// Unique prefix lookup works.
	if run, _, err := env.pipe.GetRun(ctx, res.Run.ID[:8]); err != nil || run.ID != res.Run.ID {
		t.Errorf("prefix lookup = %v, %v", run, err)
	}
	if _, _, err := env.pipe.GetRun(ctx, "zzzzzzzz"); !errors.Is(err, store.ErrRunNotFound) {
		t.Errorf("unknown prefix err = %v", err)
	}

	// Prepare with an empty repo (clean tree) reports ErrNoReviewableChanges.
	env2 := newEnv(t, nil)
	if _, err := env2.pipe.Prepare(ctx, PrepareRequest{RepoPath: env2.repo.Dir}); !errors.Is(err, gitcollect.ErrNoReviewableChanges) {
		t.Errorf("clean repo prepare err = %v", err)
	}
}

func TestPrepareUnexpectedSummarizerErrorMarksFailed(t *testing.T) {
	env := newEnv(t, nil)
	env.modify()
	env.sm.err = errors.New("summarizer exploded")
	_, err := env.pipe.Prepare(context.Background(), PrepareRequest{RepoPath: env.repo.Dir, CheckCommand: "true", CheckCommandSet: true})
	if err == nil || !strings.Contains(err.Error(), "summarizer exploded") {
		t.Fatalf("err = %v", err)
	}
	runs, _ := env.pipe.ListRuns(context.Background(), "", 10)
	if len(runs) != 1 || runs[0].Status != store.StatusFailed || runs[0].ErrorMessage == nil {
		t.Fatalf("runs = %+v", runs)
	}
	// Re-preparing same diff retries the FAILED run.
	env.sm.err = nil
	res := env.prepare("true")
	if res.Run.ID != runs[0].ID || res.Run.Status != store.StatusPendingApproval {
		t.Fatalf("retry = %+v", res.Run)
	}
	// And the previously blocked state is now approvable.
	if _, err := env.pipe.Approve(context.Background(), ApproveRequest{RunID: res.Run.ID, Actor: "alice"}); err != nil {
		t.Fatalf("approve after retry: %v", err)
	}
}
