package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"git-assist/internal/store"
	"git-assist/internal/testutil"
)

type cliEnv struct {
	t    *testing.T
	repo *testutil.Repo
	db   string
}

func newCLIEnv(t *testing.T, env map[string]string) *cliEnv {
	t.Helper()
	repo := testutil.NewRepo(t)
	repo.Write("src/app.py", "def a():\n    return 1\n")
	repo.Write("README.md", "# demo\n")
	repo.CommitAll("initial commit")

	db := filepath.Join(t.TempDir(), "cli.db")
	t.Setenv("APP_DB_PATH", db)
	t.Setenv("APP_DATA_DIR", t.TempDir())
	t.Setenv("LLM_MODE", "heuristic")
	t.Setenv("ALLOW_FORCE_OVERRIDE", "false")
	t.Setenv("DEFAULT_CHECK_COMMAND", "")
	t.Setenv("SESSION_SECRET", "cli-test-secret")
	t.Setenv("LOG_LEVEL", "")
	for k, v := range env {
		t.Setenv(k, v)
	}
	return &cliEnv{t: t, repo: repo, db: db}
}

func (e *cliEnv) modify() {
	e.t.Helper()
	e.repo.Write("src/app.py", "def a():\n    return 1\n\ndef b():\n    return 2\n")
	e.repo.Write("tests/test_app.py", "def test_b():\n    assert b() == 2\n")
}

func runCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := NewRootCmd()
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(args)
	err := root.Execute()
	return out.String() + errOut.String(), err
}

func (e *cliEnv) runs() []store.Run {
	e.t.Helper()
	st, err := store.Open(context.Background(), e.db)
	if err != nil {
		e.t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	runs, err := st.ListRuns(context.Background(), "", 50)
	if err != nil {
		e.t.Fatalf("list runs: %v", err)
	}
	return runs
}

func TestCLIPrepareStatusApproveRejectFlow(t *testing.T) {
	env := newCLIEnv(t, nil)
	env.modify()

	// prepare
	out, err := runCLI(t, "prepare", "--repo", env.repo.Dir, "--check", "true")
	if err != nil {
		t.Fatalf("prepare: %v\n%s", err, out)
	}
	for _, want := range []string{"Prepared — waiting for human approval", "PENDING_APPROVAL", "heuristic", "DRAFT", "Approve", "--run-id"} {
		if !strings.Contains(out, want) {
			t.Errorf("prepare output missing %q:\n%s", want, out)
		}
	}
	runs := env.runs()
	if len(runs) != 1 || runs[0].Status != store.StatusPendingApproval {
		t.Fatalf("runs = %+v", runs)
	}
	run := runs[0]
	prefix := run.ID[:8]

	// prepare is idempotent from the CLI too (no error, existing run shown).
	out2, err := runCLI(t, "prepare", "--repo", env.repo.Dir, "--check", "true")
	if err != nil {
		t.Fatalf("second prepare: %v\n%s", err, out2)
	}
	if !strings.Contains(out2, "Existing run for this exact diff") {
		t.Errorf("second prepare output unexpected:\n%s", out2)
	}
	if got := env.runs(); len(got) != 1 {
		t.Fatalf("runs after second prepare = %d, want 1", len(got))
	}

	// status list
	out, err = runCLI(t, "status")
	if err != nil {
		t.Fatalf("status list: %v\n%s", err, out)
	}
	if !strings.Contains(out, "PENDING_APPROVAL") || !strings.Contains(out, prefix) {
		t.Errorf("status list output missing run:\n%s", out)
	}

	// status detail via short prefix
	out, err = runCLI(t, "status", "--run-id", prefix)
	if err != nil {
		t.Fatalf("status detail: %v\n%s", err, out)
	}
	for _, want := range []string{"PENDING_APPROVAL", "VERIFICATION", "DIFF", "DRAFT", "Risk flags", run.ID} {
		if !strings.Contains(out, want) {
			t.Errorf("status detail missing %q:\n%s", want, out)
		}
	}

	// approve with edited message (non-interactive path)
	out, err = runCLI(t, "approve", "--run-id", prefix, "--yes", "--message", "feat: edited via cli", "--note", "ship it")
	if err != nil {
		t.Fatalf("approve: %v\n%s", err, out)
	}
	for _, want := range []string{"Approved & executed", "COMMITTED", "feat: edited via cli"} {
		if !strings.Contains(out, want) {
			t.Errorf("approve output missing %q:\n%s", want, out)
		}
	}
	branch := env.repo.Branch()
	if !strings.HasPrefix(branch, "chore/daily-update-") {
		t.Errorf("branch = %q", branch)
	}
	if got := env.repo.Git("log", "-1", "--format=%s", "HEAD"); got != "feat: edited via cli" {
		t.Errorf("commit subject = %q", got)
	}
	runs = env.runs()
	if runs[0].Status != store.StatusCommitted || runs[0].CommitSHA == nil {
		t.Fatalf("run after approve = %+v", runs[0])
	}
	events, err := store.Open(context.Background(), env.db)
	if err != nil {
		t.Fatal(err)
	}
	evs, _ := events.ListEvents(context.Background(), run.ID)
	events.Close()
	if len(evs) != 1 || evs[0].Action != store.EventEditAndApprove || evs[0].Note == nil || *evs[0].Note != "ship it" {
		t.Fatalf("events = %+v", evs)
	}

	// approve replay is idempotent
	out, err = runCLI(t, "approve", "--run-id", prefix, "--yes")
	if err != nil {
		t.Fatalf("approve replay: %v\n%s", err, out)
	}
	if !strings.Contains(out, "already committed") {
		t.Errorf("replay output:\n%s", out)
	}

	// second change -> second run -> reject
	env.modify()
	env.repo.Git("checkout", "-q", "main") // back to main with the same uncommitted changes
	env.repo.Write("src/app.py", "def a():\n    return 1\n\ndef c():\n    return 3\n")
	out, err = runCLI(t, "prepare", "--repo", env.repo.Dir, "--check", "true")
	if err != nil {
		t.Fatalf("second prepare: %v\n%s", err, out)
	}
	runs = env.runs()
	if len(runs) != 2 || runs[0].Status != store.StatusPendingApproval {
		t.Fatalf("runs = %+v", runs)
	}
	second := runs[0]
	out, err = runCLI(t, "reject", "--run-id", second.ID[:8], "--reason", "not needed")
	if err != nil {
		t.Fatalf("reject: %v\n%s", err, out)
	}
	for _, want := range []string{"Run rejected (terminal)", "REJECTED", "not needed"} {
		if !strings.Contains(out, want) {
			t.Errorf("reject output missing %q:\n%s", want, out)
		}
	}
	runs = env.runs()
	if runs[0].Status != store.StatusRejected {
		t.Fatalf("second run status = %q", runs[0].Status)
	}
	// Approving a rejected run fails with a hint.
	_, err = runCLI(t, "approve", "--run-id", second.ID[:8], "--yes")
	if err == nil || !strings.Contains(err.Error(), "rejected runs are terminal") {
		t.Errorf("approve rejected err = %v", err)
	}
	// Re-preparing the identical rejected diff returns the existing rejected
	// run (idempotent, nothing re-run).
	out, err = runCLI(t, "prepare", "--repo", env.repo.Dir, "--check", "true")
	if err != nil || !strings.Contains(out, "Existing run for this exact diff") {
		t.Errorf("re-prepare rejected diff: err=%v out=%s", err, out)
	}
	// Reset the working tree: prepare now reports there is nothing to review.
	env.repo.Git("checkout", "--", ".")
	if _, err := runCLI(t, "prepare", "--repo", env.repo.Dir, "--check", "true"); err == nil || !strings.Contains(err.Error(), "no reviewable changes") {
		t.Errorf("clean prepare err = %v", err)
	}
}

func TestCLIApproveBlockedAndForceOverride(t *testing.T) {
	env := newCLIEnv(t, nil)
	env.modify()
	out, err := runCLI(t, "prepare", "--repo", env.repo.Dir, "--check", "echo cli-check-failed >&2; exit 2")
	if err != nil {
		t.Fatalf("prepare: %v\n%s", err, out)
	}
	run := env.runs()[0]
	if run.Status != store.StatusPendingApproval {
		t.Fatalf("status = %q", run.Status)
	}
	// Blocked approve is refused with a hint.
	out, err = runCLI(t, "approve", "--run-id", run.ID, "--yes")
	if err == nil {
		t.Fatalf("expected blocked error, got output:\n%s", out)
	}
	msg := err.Error()
	for _, want := range []string{"blocked", "checks failed", "--force-override", "update-assistant reject"} {
		if !strings.Contains(msg, want) {
			t.Errorf("blocked error missing %q: %s", want, msg)
		}
	}
	if runs := env.runs(); runs[0].Status != store.StatusPendingApproval {
		t.Errorf("status changed after blocked approve: %q", runs[0].Status)
	}
	if branches := env.repo.Branches(); len(branches) != 1 {
		t.Errorf("branches = %v", branches)
	}

	// Override requested while ALLOW_FORCE_OVERRIDE=false -> explicit error.
	_, err = runCLI(t, "approve", "--run-id", run.ID, "--yes", "--force-override")
	if err == nil || !strings.Contains(err.Error(), "ALLOW_FORCE_OVERRIDE") {
		t.Errorf("force override disabled err = %v", err)
	}

	// Enable override via env and approve.
	env2 := newCLIEnv(t, map[string]string{"ALLOW_FORCE_OVERRIDE": "true"})
	env2.modify()
	out, err = runCLI(t, "prepare", "--repo", env2.repo.Dir, "--check", "exit 2")
	if err != nil {
		t.Fatalf("prepare: %v\n%s", err, out)
	}
	run2 := env2.runs()[0]
	out, err = runCLI(t, "approve", "--run-id", run2.ID, "--yes", "--force-override", "--note", "ok manually")
	if err != nil {
		t.Fatalf("forced approve: %v\n%s", err, out)
	}
	if !strings.Contains(out, "COMMITTED") {
		t.Errorf("forced approve output:\n%s", out)
	}
	// The audit note records the override.
	if got := env2.repo.Git("log", "-1", "--format=%s", "HEAD"); got == "" {
		t.Error("no commit created")
	}
	events, _ := store.Open(context.Background(), env2.db)
	evs, _ := events.ListEvents(context.Background(), run2.ID)
	events.Close()
	if len(evs) != 1 || evs[0].Note == nil || !strings.Contains(*evs[0].Note, "force_override=true") {
		t.Fatalf("events = %+v", evs)
	}
}

func TestCLIEmptyStateAndErrors(t *testing.T) {
	env := newCLIEnv(t, nil)
	out, err := runCLI(t, "status")
	if err != nil || !strings.Contains(out, "No runs yet") {
		t.Fatalf("empty status: out=%q err=%v", out, err)
	}
	if _, err := runCLI(t, "status", "--run-id", "missing"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("status unknown err = %v", err)
	}
	if _, err := runCLI(t, "approve", "--run-id", "missing", "--yes"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("approve unknown err = %v", err)
	}
	if _, err := runCLI(t, "prepare", "--repo", filepath.Join(t.TempDir(), "does-not-exist")); err == nil {
		t.Error("prepare on missing path should fail")
	}
	// Root help lists all commands.
	out, err = runCLI(t, "--help")
	if err != nil {
		t.Fatalf("help: %v", err)
	}
	for _, cmd := range []string{"prepare", "status", "approve", "reject", "serve", "llm"} {
		if !strings.Contains(out, cmd) {
			t.Errorf("help missing command %q:\n%s", cmd, out)
		}
	}
	_ = env
}
