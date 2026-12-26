package autopilot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"git-assist/internal/config"
	"git-assist/internal/pipeline"
	"git-assist/internal/schema"
	"git-assist/internal/store"
	"git-assist/internal/summarize"
	"git-assist/internal/testutil"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

type fakeDecider struct {
	mu         sync.Mutex
	decisions  []summarize.DecisionResult
	calls      int
	lastRecent []string
	lastReport *schema.VerificationReport
}

func (f *fakeDecider) DecideAuto(_ context.Context, payload *schema.DiffPayload, report *schema.VerificationReport, recent []string) (summarize.DecisionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastRecent = append([]string(nil), recent...)
	f.lastReport = report
	if len(f.decisions) == 0 {
		return summarize.DecisionResult{Decision: summarize.HeuristicDecision(payload, report), Engine: "fake"}, nil
	}
	idx := f.calls - 1
	if idx >= len(f.decisions) {
		idx = len(f.decisions) - 1
	}
	return f.decisions[idx], nil
}

func (f *fakeDecider) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type autoEnv struct {
	t    *testing.T
	repo *testutil.Repo
	st   *store.Store
	cfg  config.Config
	pipe *pipeline.Pipeline
	dec  *fakeDecider
	ctl  *Controller
	now  time.Time
}

func newAutoEnv(t *testing.T, tweakCfg func(*config.Config), tweakCtl func(*Config)) *autoEnv {
	t.Helper()
	repo := testutil.NewRepo(t)
	repo.Write("src/auth.go", "package auth\n\nfunc Guard() bool {\n\treturn false\n}\n")
	repo.Write("README.md", "# demo\n")
	repo.CommitAll("initial commit")

	cfg := config.Default()
	cfg.DBPath = filepath.Join(t.TempDir(), "autopilot.db")
	cfg.DataDir = t.TempDir()
	cfg.LLMMode = config.LLMModeHeuristic
	cfg.CheckTimeout = 20 * time.Second
	cfg.LLMTimeout = 5 * time.Second
	cfg.DefaultCheckCommand = ""
	if tweakCfg != nil {
		tweakCfg(&cfg)
	}
	st, err := store.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sm := summarize.NewService(cfg, discardLogger())
	pipe := pipeline.New(cfg, st, sm, discardLogger())
	t.Cleanup(func() { _ = pipe.Close() })
	dec := &fakeDecider{}
	ctlCfg := ConfigFrom(cfg)
	if tweakCtl != nil {
		tweakCtl(&ctlCfg)
	}
	ctl := New(cfg, st, pipe, dec, discardLogger(), repo.Dir, ctlCfg)
	e := &autoEnv{t: t, repo: repo, st: st, cfg: cfg, pipe: pipe, dec: dec, ctl: ctl, now: time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)}
	ctl.SetClock(func() time.Time { return e.now })
	return e
}

// modifySingle changes one tracked file (small, coherent change).
func (e *autoEnv) modifySingle() {
	e.t.Helper()
	e.repo.Write("src/auth.go", "package auth\n\nfunc Guard() bool {\n\treturn true\n}\n")
}

// modifyThree changes three files (two logical concerns).
func (e *autoEnv) modifyThree() {
	e.t.Helper()
	e.repo.Write("src/auth.go", "package auth\n\nfunc Guard() bool {\n\treturn true\n}\n")
	e.repo.Write("tests/auth_test.go", "package auth\n\nfunc TestGuard(t *testing.T) { _ = Guard() }\n")
	e.repo.Write("README.md", "# demo\n\nGuard now refreshes expired sessions.\n")
}

func (e *autoEnv) cycle() *Result {
	e.t.Helper()
	res, err := e.ctl.Cycle(context.Background())
	if err != nil {
		e.t.Fatalf("Cycle: %v", err)
	}
	return res
}

func (e *autoEnv) state() *store.AutopilotState {
	e.t.Helper()
	st, err := e.st.GetAutopilotState(context.Background(), e.repo.Dir)
	if err != nil || st == nil {
		e.t.Fatalf("GetAutopilotState: %+v, %v", st, err)
	}
	return st
}

func (e *autoEnv) commitCount() string {
	e.t.Helper()
	return e.repo.Git("rev-list", "--count", "HEAD")
}

func TestCycleWaitsForQuietThenCommits(t *testing.T) {
	env := newAutoEnv(t, nil, func(c *Config) {
		c.Quiet = 60 * time.Second
		c.Push = false
	})
	env.modifySingle()
	env.dec.decisions = []summarize.DecisionResult{{
		Engine: "fake",
		Decision: schema.AutoDecision{
			Verdict: schema.VerdictCommit,
			Reason:  "one coherent change",
			Commits: []schema.PlannedCommit{{Message: "feat(auth): enable session guard", Files: []string{"src/auth.go"}}},
		},
	}}

	// First sighting: new fingerprint, quiet timer starts, nothing committed.
	res := env.cycle()
	if res.Action != "wait" || res.Verdict != "WAIT" || !strings.Contains(res.Reason, "change detected") {
		t.Fatalf("first cycle = %+v", res)
	}
	st := env.state()
	if st.CyclesSeen != 1 || st.LastFingerprint == "" || st.StableSince == "" {
		t.Fatalf("state after first cycle = %+v", st)
	}
	if got := env.commitCount(); got != "1" {
		t.Fatalf("commits after first cycle = %s, want 1", got)
	}
	if env.dec.callCount() != 0 {
		t.Fatalf("decider consulted before quiet period: %d", env.dec.callCount())
	}

	// Still inside the quiet window.
	env.now = env.now.Add(30 * time.Second)
	res = env.cycle()
	if res.Action != "wait" || !strings.Contains(res.Reason, "quiet") {
		t.Fatalf("second cycle = %+v", res)
	}
	if st = env.state(); st.CyclesSeen != 2 {
		t.Errorf("CyclesSeen = %d, want 2", st.CyclesSeen)
	}

	// Quiet period elapsed: commit.
	env.now = env.now.Add(31 * time.Second)
	res = env.cycle()
	if res.Action != "committed" || res.Verdict != "COMMIT" || res.Commits != 1 || len(res.CommitSHAs) != 1 {
		t.Fatalf("third cycle = %+v", res)
	}
	if got := env.commitCount(); got != "2" {
		t.Fatalf("commit count = %s, want 2", got)
	}
	if got := env.repo.Git("log", "-1", "--format=%s", "HEAD"); got != "feat(auth): enable session guard" {
		t.Errorf("commit subject = %q", got)
	}
	if names := env.repo.Git("show", "--pretty=format:", "--name-only", "HEAD"); names != "src/auth.go" {
		t.Errorf("commit files = %q", names)
	}
	if status := env.repo.Git("status", "--porcelain"); status != "" {
		t.Errorf("working tree not clean: %q", status)
	}
	if env.repo.Branch() != "main" {
		t.Errorf("branch = %q", env.repo.Branch())
	}

	// Run + audit event recorded.
	run, err := env.st.GetRun(context.Background(), res.RunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if run.Mode != store.ModeAuto || run.Status != store.StatusCommitted {
		t.Fatalf("run mode/status = %q/%q", run.Mode, run.Status)
	}
	if run.CommitSHA == nil || *run.CommitSHA != res.CommitSHAs[0] {
		t.Errorf("commit_sha = %v", run.CommitSHA)
	}
	if run.FinalCommitMessage == nil || *run.FinalCommitMessage != "feat(auth): enable session guard" {
		t.Errorf("final message = %v", run.FinalCommitMessage)
	}
	var commits []AutoCommit
	if err := json.Unmarshal([]byte(run.CommitsJSON), &commits); err != nil || len(commits) != 1 || commits[0].SHA != res.CommitSHAs[0] {
		t.Errorf("commits_json = %q (err %v)", run.CommitsJSON, err)
	}
	events, _ := env.st.ListEvents(context.Background(), res.RunID)
	if len(events) != 1 || events[0].Action != store.EventAutoCommit || events[0].Actor != "autopilot" {
		t.Fatalf("events = %+v", events)
	}
	if events[0].Note == nil || !strings.Contains(*events[0].Note, "verdict=COMMIT") || !strings.Contains(*events[0].Note, "one coherent change") {
		t.Errorf("event note = %v", events[0].Note)
	}

	// State reset after commit; next cycle with a clean tree is idle.
	st = env.state()
	if st.LastVerdict != "COMMIT" || st.LastCommitSHA != res.CommitSHAs[0] || st.LastFingerprint != "" || st.CyclesSeen != 0 || st.EscalatedFingerprint != "" {
		t.Fatalf("state after commit = %+v", st)
	}
	env.now = env.now.Add(5 * time.Minute)
	res = env.cycle()
	if res.Action != "idle" || res.Verdict != "IDLE" {
		t.Fatalf("idle cycle = %+v", res)
	}
	if env.dec.callCount() != 1 {
		t.Errorf("decider calls = %d, want 1", env.dec.callCount())
	}
}

func TestCycleSplitsIntoClusterCommits(t *testing.T) {
	env := newAutoEnv(t, nil, func(c *Config) {
		c.Quiet = 0
		c.Push = false
	})
	env.modifyThree()
	env.dec.decisions = []summarize.DecisionResult{{
		Engine: "fake",
		Decision: schema.AutoDecision{
			Verdict: schema.VerdictSplit,
			Reason:  "an auth feature plus its documentation",
			Commits: []schema.PlannedCommit{
				{Message: "feat(auth): activate session guard", Files: []string{"src/auth.go", "tests/auth_test.go"}},
				{Message: "docs: document the session guard", Files: []string{"README.md"}},
			},
		},
	}}

	res := env.cycle()
	if res.Action != "committed" || res.Verdict != "SPLIT" || res.Commits != 2 || len(res.CommitSHAs) != 2 {
		t.Fatalf("cycle = %+v", res)
	}
	if got := env.commitCount(); got != "3" {
		t.Fatalf("commit count = %s, want 3 (initial + 2)", got)
	}
	// Newest first: docs commit on top, feature commit below.
	if got := env.repo.Git("log", "-1", "--format=%s", "HEAD"); got != "docs: document the session guard" {
		t.Errorf("HEAD subject = %q", got)
	}
	if got := env.repo.Git("log", "-1", "--format=%s", "HEAD~1"); got != "feat(auth): activate session guard" {
		t.Errorf("HEAD~1 subject = %q", got)
	}
	if names := env.repo.Git("show", "--pretty=format:", "--name-only", "HEAD"); names != "README.md" {
		t.Errorf("docs commit files = %q", names)
	}
	if names := env.repo.Git("show", "--pretty=format:", "--name-only", "HEAD~1"); !strings.Contains(names, "src/auth.go") || !strings.Contains(names, "tests/auth_test.go") {
		t.Errorf("feature commit files = %q", names)
	}
	if status := env.repo.Git("status", "--porcelain"); status != "" {
		t.Errorf("working tree not clean: %q", status)
	}
	run, err := env.st.GetRun(context.Background(), res.RunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	var commits []AutoCommit
	if err := json.Unmarshal([]byte(run.CommitsJSON), &commits); err != nil || len(commits) != 2 {
		t.Fatalf("commits_json = %q (err %v)", run.CommitsJSON, err)
	}
	if commits[0].Message != "feat(auth): activate session guard" || commits[1].Message != "docs: document the session guard" {
		t.Errorf("commits = %+v", commits)
	}
	if run.CommitSHA == nil || *run.CommitSHA != commits[1].SHA {
		t.Errorf("commit_sha should be tip %q, got %v", commits[1].SHA, run.CommitSHA)
	}
	if run.DraftJSON == "" {
		t.Error("draft_json not stored for auto run")
	}
	events, _ := env.st.ListEvents(context.Background(), res.RunID)
	if len(events) != 1 || events[0].Note == nil || !strings.Contains(*events[0].Note, "verdict=SPLIT") || !strings.Contains(*events[0].Note, "commits=2") {
		t.Errorf("events = %+v", events)
	}
}

func TestSecretEscalatesToPendingApproval(t *testing.T) {
	env := newAutoEnv(t, nil, func(c *Config) {
		c.Quiet = 0
	})
	secret := "ghp_" + strings.Repeat("Ab3dE5", 6) + "Xy"
	env.repo.Write("src/auth.go", "package auth\n\nconst token = \""+secret+"\"\n")

	res := env.cycle()
	if res.Action != "escalated" || res.Verdict != "ESCALATE" || !strings.Contains(res.Reason, "secrets detected") {
		t.Fatalf("cycle = %+v", res)
	}
	if env.dec.callCount() != 0 {
		t.Errorf("decider must not be consulted when secrets are found: %d calls", env.dec.callCount())
	}
	if got := env.commitCount(); got != "1" {
		t.Errorf("secret change was committed! commits = %s", got)
	}

	run, err := env.st.GetRun(context.Background(), res.RunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if run.Status != store.StatusPendingApproval || run.Mode != store.ModeAuto {
		t.Fatalf("escalated run status/mode = %q/%q, want PENDING_APPROVAL/auto", run.Status, run.Mode)
	}
	report, _ := run.Verification()
	if report == nil || report.SecretsFound < 1 || report.BlockedReason == nil {
		t.Errorf("verification = %+v", report)
	}
	draft, _ := run.Draft()
	if draft == nil {
		t.Fatal("escalated run has no draft")
	}
	found := false
	for _, f := range draft.RiskFlags {
		if f == schema.FlagSecretsRedacted {
			found = true
		}
	}
	if !found {
		t.Errorf("draft flags = %v, want SECRETS_REDACTED", draft.RiskFlags)
	}
	// The raw secret must not be stored anywhere in the DB.
	for _, suffix := range []string{"", "-wal"} {
		if data, err := os.ReadFile(env.cfg.DBPath + suffix); err == nil && strings.Contains(string(data), secret) {
			t.Fatalf("raw secret found in %s", env.cfg.DBPath+suffix)
		}
	}

	st := env.state()
	if st.EscalatedFingerprint == "" || st.LastVerdict != "ESCALATE" || st.LastRunID != run.ID {
		t.Fatalf("state = %+v", st)
	}

	// Same snapshot next cycle: wait for the human, do not re-escalate.
	env.now = env.now.Add(time.Minute)
	res2 := env.cycle()
	if res2.Action != "wait" || !strings.Contains(res2.Reason, "awaiting human decision") {
		t.Fatalf("second cycle = %+v", res2)
	}
	runs, _ := env.st.ListRuns(context.Background(), "", 10)
	if len(runs) != 1 {
		t.Errorf("runs = %d, want 1 (no duplicate escalation)", len(runs))
	}

	// The escalated run goes through the normal gate: blocked without override.
	_, err = env.pipe.Approve(context.Background(), pipeline.ApproveRequest{RunID: run.ID, Actor: "human"})
	var blocked *pipeline.BlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("Approve without override err = %v, want BlockedError", err)
	}
	if got := env.commitCount(); got != "1" {
		t.Errorf("blocked approval still committed: %s", got)
	}
}

func TestFailingChecksWaitThenEscalate(t *testing.T) {
	env := newAutoEnv(t, nil, func(c *Config) {
		c.Quiet = 0
		c.EscalateAfterCycles = 3
		c.CheckCommand = "echo broken-check >&2; exit 2"
	})
	env.modifySingle()

	// Cycle 1 and 2: stable changes but failing checks -> hold with reason.
	for i := 1; i <= 2; i++ {
		env.now = env.now.Add(time.Second)
		res := env.cycle()
		if res.Action != "wait" || res.Verdict != "WAIT" || !strings.Contains(res.Reason, "checks failing") {
			t.Fatalf("cycle %d = %+v", i, res)
		}
		if st := env.state(); st.CyclesSeen != i {
			t.Errorf("cycle %d CyclesSeen = %d", i, st.CyclesSeen)
		}
	}
	if env.dec.callCount() != 0 {
		t.Errorf("decider consulted despite failing checks: %d", env.dec.callCount())
	}
	if len(env.repo.Branches()) != 1 {
		t.Errorf("branches created despite failing checks: %v", env.repo.Branches())
	}

	// Cycle 3: still failing -> escalate to the human queue.
	env.now = env.now.Add(time.Second)
	res := env.cycle()
	if res.Action != "escalated" || res.Verdict != "ESCALATE" || !strings.Contains(res.Reason, "checks failing") || !strings.Contains(res.Reason, "stable cycle") {
		t.Fatalf("cycle 3 = %+v", res)
	}
	if got := env.commitCount(); got != "1" {
		t.Fatalf("commits = %s, want 1 (nothing committed)", got)
	}
	run, err := env.st.GetRun(context.Background(), res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != store.StatusPendingApproval || run.Mode != store.ModeAuto {
		t.Fatalf("run status/mode = %q/%q", run.Status, run.Mode)
	}
	report, _ := run.Verification()
	if report == nil || report.CheckPassed || report.CheckExitCode != 2 || !strings.Contains(report.CheckLogTail, "broken-check") {
		t.Fatalf("verification = %+v", report)
	}
	draft, _ := run.Draft()
	if draft == nil {
		t.Fatal("no draft on escalated run")
	}
	hasFlag := false
	for _, f := range draft.RiskFlags {
		if f == schema.FlagChecksFailed {
			hasFlag = true
		}
	}
	if !hasFlag {
		t.Errorf("draft flags = %v, want CHECKS_FAILED", draft.RiskFlags)
	}
	if env.dec.callCount() != 0 {
		t.Errorf("decider consulted despite failing checks: %d", env.dec.callCount())
	}
}

func TestModelWaitEscalatesAfterStreak(t *testing.T) {
	env := newAutoEnv(t, nil, func(c *Config) {
		c.Quiet = 0
		c.EscalateAfterCycles = 2
		c.CheckCommand = "true"
	})
	env.modifySingle()
	env.dec.decisions = []summarize.DecisionResult{{
		Engine: "fake",
		Decision: schema.AutoDecision{
			Verdict: schema.VerdictWait,
			Reason:  "tests are half written",
		},
	}}

	res := env.cycle()
	if res.Action != "wait" || res.Verdict != "WAIT" || !strings.Contains(res.Reason, "work-in-progress") || !strings.Contains(res.Reason, "tests are half written") {
		t.Fatalf("cycle 1 = %+v", res)
	}
	if st := env.state(); st.WaitStreak != 1 || st.EscalatedFingerprint != "" {
		t.Fatalf("state after cycle 1 = %+v", st)
	}
	if env.commitCount() != "1" {
		t.Fatal("WAIT verdict must not commit")
	}

	env.now = env.now.Add(time.Second)
	res = env.cycle()
	if res.Action != "escalated" || res.Verdict != "ESCALATE" || !strings.Contains(res.Reason, "work-in-progress") {
		t.Fatalf("cycle 2 = %+v", res)
	}
	if env.dec.callCount() != 2 {
		t.Errorf("decider calls = %d, want 2", env.dec.callCount())
	}
	run, err := env.st.GetRun(context.Background(), res.RunID)
	if err != nil || run.Status != store.StatusPendingApproval {
		t.Fatalf("escalated run = %+v, %v", run, err)
	}
	if env.commitCount() != "1" {
		t.Fatal("escalation must not commit")
	}
}

func TestPushProtectedBranchMirrorsToAutosaveRef(t *testing.T) {
	env := newAutoEnv(t, nil, func(c *Config) {
		c.Quiet = 0
		c.Push = true
	})
	bare := filepath.Join(t.TempDir(), "remote.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", bare).CombinedOutput(); err != nil {
		t.Fatalf("init bare: %v\n%s", err, out)
	}
	env.repo.Git("remote", "add", "origin", bare)
	env.repo.Git("push", "-q", "-u", "origin", "main")
	initialMain := env.repo.Git("rev-parse", "main")

	env.modifySingle()
	res := env.cycle()
	if res.Action != "committed" || res.Commits != 1 {
		t.Fatalf("cycle = %+v", res)
	}
	if res.PushedTo != "origin/autosave/main" {
		t.Errorf("PushedTo = %q, want origin/autosave/main", res.PushedTo)
	}
	if res.PushError != "" {
		t.Errorf("PushError = %q", res.PushError)
	}

	// Remote: autosave/main == tip, protected main untouched.
	out, err := exec.Command("git", "--git-dir="+bare, "rev-parse", "refs/heads/autosave/main").Output()
	if err != nil || strings.TrimSpace(string(out)) != res.CommitSHAs[0] {
		t.Fatalf("remote autosave/main = %q, err=%v; want %q", strings.TrimSpace(string(out)), err, res.CommitSHAs[0])
	}
	out, err = exec.Command("git", "--git-dir="+bare, "rev-parse", "refs/heads/main").Output()
	if err != nil || strings.TrimSpace(string(out)) != initialMain {
		t.Fatalf("remote main moved: %q (err %v), want %q", strings.TrimSpace(string(out)), err, initialMain)
	}
	// Local main carries the autopilot commit.
	if got := env.repo.Git("rev-parse", "HEAD"); got != res.CommitSHAs[0] {
		t.Errorf("local HEAD = %q, want %q", got, res.CommitSHAs[0])
	}
	if got := env.repo.Git("rev-list", "--count", "main"); got != "2" {
		t.Errorf("local main commits = %q, want 2", got)
	}
}

func TestPushProtectedBranchDirectlyWhenAllowed(t *testing.T) {
	env := newAutoEnv(t, nil, func(c *Config) {
		c.Quiet = 0
		c.Push = true
		c.PushProtected = true
	})
	bare := filepath.Join(t.TempDir(), "remote.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", bare).CombinedOutput(); err != nil {
		t.Fatalf("init bare: %v\n%s", err, out)
	}
	env.repo.Git("remote", "add", "origin", bare)
	env.repo.Git("push", "-q", "-u", "origin", "main")
	env.modifySingle()

	res := env.cycle()
	if res.Action != "committed" || res.Commits != 1 {
		t.Fatalf("cycle = %+v", res)
	}
	if res.PushedTo != "origin/main" {
		t.Errorf("PushedTo = %q, want origin/main", res.PushedTo)
	}
	if res.PushError != "" {
		t.Errorf("PushError = %q", res.PushError)
	}
	out, err := exec.Command("git", "--git-dir="+bare, "rev-parse", "refs/heads/main").Output()
	if err != nil || strings.TrimSpace(string(out)) != res.CommitSHAs[0] {
		t.Fatalf("remote main = %q, err=%v; want %q", strings.TrimSpace(string(out)), err, res.CommitSHAs[0])
	}
	// With direct pushes allowed, no autosave mirror ref is created.
	if err := exec.Command("git", "--git-dir="+bare, "show-ref", "--verify", "--quiet", "refs/heads/autosave/main").Run(); err == nil {
		t.Error("autosave/main should not be created when PushProtected is enabled")
	}
	// Status exposes the policy.
	st, err := env.ctl.Status(context.Background())
	if err != nil || !st.Push || !st.PushProtected {
		t.Errorf("status = %+v, %v; want push=true push_protected=true", st, err)
	}
}

func TestPushNonProtectedBranchPushesBranch(t *testing.T) {
	env := newAutoEnv(t, nil, func(c *Config) {
		c.Quiet = 0
		c.Push = true
	})
	bare := filepath.Join(t.TempDir(), "remote.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", bare).CombinedOutput(); err != nil {
		t.Fatalf("init bare: %v\n%s", err, out)
	}
	env.repo.Git("checkout", "-q", "-b", "feature/session")
	env.repo.Git("remote", "add", "origin", bare)

	env.modifySingle()
	res := env.cycle()
	if res.Action != "committed" || res.PushedTo != "origin/feature/session" {
		t.Fatalf("cycle = %+v", res)
	}
	out, err := exec.Command("git", "--git-dir="+bare, "rev-parse", "refs/heads/feature/session").Output()
	if err != nil || strings.TrimSpace(string(out)) != res.CommitSHAs[0] {
		t.Fatalf("remote feature/session = %q, err=%v; want %q", strings.TrimSpace(string(out)), err, res.CommitSHAs[0])
	}
}

func TestPushFailureLeavesCommittedWithNote(t *testing.T) {
	env := newAutoEnv(t, nil, func(c *Config) {
		c.Quiet = 0
		c.Push = true
	})
	env.repo.Git("remote", "add", "origin", filepath.Join(t.TempDir(), "missing", "remote.git"))
	env.modifySingle()

	res := env.cycle()
	if res.Action != "committed" || res.Verdict != "COMMIT" || res.Commits != 1 {
		t.Fatalf("cycle = %+v", res)
	}
	if res.PushError == "" || !strings.Contains(res.PushError, "push failed") {
		t.Errorf("PushError = %q", res.PushError)
	}
	if res.PushedTo != "" {
		t.Errorf("PushedTo = %q", res.PushedTo)
	}
	run, err := env.st.GetRun(context.Background(), res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != store.StatusCommitted || run.CommitSHA == nil {
		t.Fatalf("run = %+v", run)
	}
	if run.ErrorMessage == nil || !strings.Contains(*run.ErrorMessage, "push failed") {
		t.Errorf("error_message = %v", run.ErrorMessage)
	}
	if got := env.commitCount(); got != "2" {
		t.Errorf("commit count = %s, want 2", got)
	}
}

func TestPauseResumeAndStatus(t *testing.T) {
	env := newAutoEnv(t, nil, func(c *Config) {
		c.Quiet = 0
		c.Push = false
		c.CheckCommand = "true"
	})
	ctx := context.Background()
	env.modifySingle()

	if err := env.ctl.Pause(ctx); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	res := env.cycle()
	if res.Action != "paused" || res.Verdict != "PAUSED" {
		t.Fatalf("paused cycle = %+v", res)
	}
	if env.commitCount() != "1" || env.dec.callCount() != 0 {
		t.Fatalf("paused autopilot did work: commits=%s decider=%d", env.commitCount(), env.dec.callCount())
	}
	st, err := env.ctl.Status(ctx)
	if err != nil || !st.Paused || !st.Exists {
		t.Fatalf("status while paused = %+v, %v", st, err)
	}
	if st.IntervalSeconds != 300 || st.QuietSeconds != 0 || st.Push || !st.RequireChecks {
		t.Errorf("status config fields = %+v", st)
	}
	if strings.Join(st.ProtectedBranches, ",") != "main,master" || st.AutosavePrefix != "autosave/" {
		t.Errorf("status branch policy = %v / %q", st.ProtectedBranches, st.AutosavePrefix)
	}

	if err := env.ctl.Resume(ctx); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	res = env.cycle()
	if res.Action != "committed" {
		t.Fatalf("cycle after resume = %+v", res)
	}
	st, err = env.ctl.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Paused || st.LastVerdict != "COMMIT" || st.LastCommitSHA != res.CommitSHAs[0] || st.LastCommitAt == "" || st.Escalated {
		t.Errorf("status after commit = %+v", st)
	}
	if st.LastRunID != res.RunID || st.LastReason == "" || st.LastTickAt == "" {
		t.Errorf("status fields = %+v", st)
	}
}

func TestMinChangedLinesHoldsWithoutEscalating(t *testing.T) {
	env := newAutoEnv(t, nil, func(c *Config) {
		c.Quiet = 0
		c.MinChangedLines = 50
		c.EscalateAfterCycles = 2
		c.CheckCommand = "true"
	})
	env.modifySingle() // small diff: 2 changed lines

	for i := 0; i < 4; i++ {
		env.now = env.now.Add(time.Second)
		res := env.cycle()
		if res.Action != "wait" || !strings.Contains(res.Reason, "change is small") {
			t.Fatalf("cycle %d = %+v", i, res)
		}
	}
	if env.dec.callCount() != 0 {
		t.Errorf("decider consulted for tiny change: %d", env.dec.callCount())
	}
	if runs, _ := env.st.ListRuns(context.Background(), "", 10); len(runs) != 0 {
		t.Errorf("tiny change created runs: %d", len(runs))
	}
	if env.commitCount() != "1" {
		t.Errorf("tiny change was committed")
	}
}

func TestCleanRepoIsIdle(t *testing.T) {
	env := newAutoEnv(t, nil, func(c *Config) {
		c.Quiet = 0
	})
	res := env.cycle()
	if res.Action != "idle" || res.Verdict != "IDLE" || !strings.Contains(res.Reason, "no uncommitted changes") {
		t.Fatalf("idle cycle = %+v", res)
	}
	st := env.state()
	if st.LastVerdict != "IDLE" || st.CyclesSeen != 0 {
		t.Errorf("state = %+v", st)
	}
	if st, err := env.ctl.Status(context.Background()); err != nil || !st.Exists || st.LastVerdict != "IDLE" {
		t.Errorf("status = %+v, %v", st, err)
	}
}

func TestAutoCommitFailureEscalatesAndHumanCanRecover(t *testing.T) {
	env := newAutoEnv(t, nil, func(c *Config) {
		c.Quiet = 0
		c.Push = false
	})
	env.modifySingle()

	// Force `git commit` to fail with a rejecting pre-commit hook.
	hooks := t.TempDir()
	hookPath := filepath.Join(hooks, "pre-commit")
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\necho blocked-by-hook >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env.repo.Git("config", "core.hooksPath", hooks)

	res := env.cycle()
	if res.Action != "escalated" || res.Verdict != "ESCALATE" || !strings.Contains(res.Reason, "automatic commit failed") {
		t.Fatalf("failed auto commit cycle = %+v", res)
	}
	if env.commitCount() != "1" {
		t.Fatalf("commit happened despite hook: %s", env.commitCount())
	}
	st := env.state()
	if !strings.Contains(st.LastReason, "automatic commit failed") || !strings.Contains(st.LastError, "blocked-by-hook") || st.EscalatedFingerprint == "" {
		t.Fatalf("state = %+v", st)
	}

	// The auto run is recorded FAILED; the escalation run is pending for a human.
	runs, err := env.st.ListRuns(context.Background(), "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("runs = %d, want 2 (failed auto + pending escalation): %+v", len(runs), runs)
	}
	var failedAuto, pending *store.Run
	for i := range runs {
		r := &runs[i]
		switch {
		case r.Status == store.StatusFailed && r.Mode == store.ModeAuto:
			failedAuto = r
		case r.Status == store.StatusPendingApproval:
			pending = r
		}
	}
	if failedAuto == nil || failedAuto.ErrorMessage == nil || !strings.Contains(*failedAuto.ErrorMessage, "commit 1/1") {
		t.Fatalf("failed auto run = %+v", failedAuto)
	}
	if pending == nil || pending.ID != res.RunID || pending.Mode != store.ModeAuto {
		t.Fatalf("pending escalation = %+v", pending)
	}

	// Fix the hook; a human approves the escalated run -> manual commit path works.
	env.repo.Git("config", "--unset", "core.hooksPath")
	ar, err := env.pipe.Approve(context.Background(), pipeline.ApproveRequest{RunID: pending.ID, Actor: "human"})
	if err != nil {
		t.Fatalf("human approve after failure escalation: %v", err)
	}
	if ar.Run.Status != store.StatusCommitted || ar.Run.CommitSHA == nil {
		t.Fatalf("approved run = %+v", ar.Run)
	}
	if !strings.HasPrefix(ar.Run.Branch, "chore/daily-update-") {
		t.Errorf("human path should use chore/daily-update-* branch, got %q", ar.Run.Branch)
	}
	run, _ := env.st.GetRun(context.Background(), pending.ID)
	if run.Status != store.StatusCommitted {
		t.Errorf("pending run status = %q", run.Status)
	}
}

func TestAutoRunsUseRecentSubjectsAndHeadMoves(t *testing.T) {
	env := newAutoEnv(t, nil, func(c *Config) {
		c.Quiet = 0
		c.Push = false
	})
	env.dec.decisions = []summarize.DecisionResult{
		{
			Engine: "fake",
			Decision: schema.AutoDecision{
				Verdict: schema.VerdictCommit, Reason: "first change",
				Commits: []schema.PlannedCommit{{Message: "feat(auth): first autopilot commit", Files: []string{"src/auth.go"}}},
			},
		},
		{
			Engine: "fake",
			Decision: schema.AutoDecision{
				Verdict: schema.VerdictCommit, Reason: "second change",
				Commits: []schema.PlannedCommit{{Message: "feat(auth): second autopilot commit", Files: []string{"src/auth.go"}}},
			},
		},
	}

	// First auto commit.
	env.modifySingle()
	res1 := env.cycle()
	if res1.Action != "committed" {
		t.Fatalf("first commit cycle = %+v", res1)
	}
	if len(env.dec.lastRecent) != 0 {
		t.Errorf("first cycle recent subjects = %v, want empty", env.dec.lastRecent)
	}

	// Second change after the auto commit: HEAD moved, a new snapshot exists.
	env.now = env.now.Add(2 * time.Minute)
	env.repo.Write("src/auth.go", "package auth\n\nfunc Guard() bool {\n\treturn true\n}\n\nfunc Helper() bool { return true }\n")
	res2 := env.cycle()
	if res2.Action != "committed" || res2.RunID == res1.RunID {
		t.Fatalf("second commit cycle = %+v (first run %s)", res2, res1.RunID)
	}
	if len(env.dec.lastRecent) != 1 || env.dec.lastRecent[0] != "feat(auth): first autopilot commit" {
		t.Errorf("recent subjects for second cycle = %v", env.dec.lastRecent)
	}
	if got := env.repo.Git("log", "-1", "--format=%s", "HEAD"); got != "feat(auth): second autopilot commit" {
		t.Errorf("HEAD subject = %q", got)
	}
	if got := env.commitCount(); got != "3" {
		t.Errorf("commit count = %s, want 3", got)
	}
	if got := env.repo.Git("log", "-1", "--format=%s", "HEAD~1"); got != "feat(auth): first autopilot commit" {
		t.Errorf("HEAD~1 subject = %q", got)
	}
}

func TestSubdirectoryRepoPathResolvesToRoot(t *testing.T) {
	env := newAutoEnv(t, nil, func(c *Config) {
		c.Quiet = 0
		c.Push = false
	})
	sub := filepath.Join(env.repo.Dir, "src")
	ctlCfg := ConfigFrom(env.cfg)
	ctlCfg.Quiet = 0
	ctlCfg.Push = false
	ctl := New(env.cfg, env.st, env.pipe, env.dec, discardLogger(), sub, ctlCfg)
	ctl.SetClock(func() time.Time { return env.now })

	st, err := ctl.Status(context.Background())
	if err != nil || st.RepoPath != env.repo.Dir {
		t.Fatalf("Status RepoPath = %+v, %v; want %q", st, err, env.repo.Dir)
	}
	env.modifySingle()
	res, err := ctl.Cycle(context.Background())
	if err != nil || res.Action != "committed" {
		t.Fatalf("cycle via subdir = %+v, %v", res, err)
	}
	// State is stored under the resolved root.
	got, err := env.st.GetAutopilotState(context.Background(), env.repo.Dir)
	if err != nil || got == nil || got.LastVerdict != "COMMIT" {
		t.Fatalf("state under root = %+v, %v", got, err)
	}
}

func TestDeciderReceivesVerificationReport(t *testing.T) {
	env := newAutoEnv(t, nil, func(c *Config) {
		c.Quiet = 0
		c.Push = false
		c.CheckCommand = "echo all-green && true"
	})
	env.modifySingle()
	res := env.cycle()
	if res.Action != "committed" {
		t.Fatalf("cycle = %+v", res)
	}
	rep := env.dec.lastReport
	if rep == nil || !rep.CheckPassed || rep.CheckExitCode != 0 || rep.CheckCommand != "echo all-green && true" || !strings.Contains(rep.CheckLogTail, "all-green") {
		t.Fatalf("report passed to decider = %+v", rep)
	}
	if rep.SecretsFound != 0 || rep.BlockedReason != nil {
		t.Errorf("unexpected security fields: %+v", rep)
	}
}
