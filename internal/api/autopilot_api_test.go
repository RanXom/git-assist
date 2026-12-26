package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"git-assist/internal/autopilot"
	"git-assist/internal/config"
	"git-assist/internal/pipeline"
	"git-assist/internal/schema"
	"git-assist/internal/store"
	"git-assist/internal/summarize"
	"git-assist/internal/testutil"
)

type fakeAutopilot struct {
	mu          sync.Mutex
	status      autopilot.Status
	cycleResult *autopilot.Result
	cycleErr    error
	cycles      int
	paused      bool
}

func (f *fakeAutopilot) Status(context.Context) (*autopilot.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.status
	st.Paused = f.paused
	return &st, nil
}

func (f *fakeAutopilot) Cycle(context.Context) (*autopilot.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cycles++
	if f.cycleErr != nil {
		return nil, f.cycleErr
	}
	if f.cycleResult == nil {
		return &autopilot.Result{Action: "idle", Verdict: "IDLE", Reason: "no uncommitted changes"}, nil
	}
	res := *f.cycleResult
	return &res, nil
}

func (f *fakeAutopilot) Pause(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paused = true
	return nil
}

func (f *fakeAutopilot) Resume(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paused = false
	return nil
}

func newAPIEnvWithAuto(t *testing.T, tweak func(*config.Config), auto AutopilotControl) *apiEnv {
	t.Helper()
	repo := testutil.NewRepo(t)
	repo.Write("src/app.go", "package app\n")
	repo.CommitAll("initial commit")

	cfg := config.Default()
	cfg.DBPath = filepath.Join(t.TempDir(), "api.db")
	cfg.DataDir = t.TempDir()
	cfg.LLMMode = config.LLMModeHeuristic
	cfg.CheckTimeout = 20 * time.Second
	cfg.LLMTimeout = 5 * time.Second
	if tweak != nil {
		tweak(&cfg)
	}
	st, err := store.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sm := summarize.NewService(cfg, discardLogger())
	pipe := pipeline.New(cfg, st, sm, discardLogger())
	t.Cleanup(func() { _ = pipe.Close() })
	srv, err := NewServer(pipe, discardLogger(), auto)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	return &apiEnv{t: t, repo: repo, pipe: pipe, srv: hs, cfg: cfg}
}

func (e *apiEnv) insertAutoRun(id string, status store.Status, commitsJSON, message string) *store.Run {
	e.t.Helper()
	now := store.FormatTime(time.Now())
	p := &schema.DiffPayload{
		Repo: "local/demo", Branch: "main", BaseRef: "HEAD", HeadSHA: "abc1234",
		Files: []schema.DiffFile{{Path: "src/app.go", Status: "M", Additions: 1, Deletions: 0, Patch: "@@ -1 +1,2 @@\n package app\n+// updated\n"}},
	}
	rep := &schema.VerificationReport{CheckCommand: "go test ./...", CheckPassed: true, RedactedPaths: []string{}}
	d := schema.UpdateDraft{CommitMessage: message, PRTitle: "Daily Update: auto", SummaryBullets: []string{"auto bullet"}, RiskFlags: []string{}, RecommendedAction: schema.ActionReadyForApproval}
	pb, _ := json.Marshal(p)
	rb, _ := json.Marshal(rep)
	db, _ := json.Marshal(d)
	run := &store.Run{
		ID: id, IdempotencyKey: "key-" + id, RepoPath: e.repo.Dir, Branch: "main",
		Status: status, Mode: store.ModeAuto, DiffFingerprint: "fp-" + id,
		DiffJSON: string(pb), VerificationJSON: string(rb), DraftJSON: string(db),
		CommitsJSON: commitsJSON, CreatedAt: now, UpdatedAt: now,
	}
	if message != "" {
		run.FinalCommitMessage = &message
	}
	if status == store.StatusCommitted {
		sha := "1111111111111111111111111111111111111111"
		run.CommitSHA = &sha
	}
	if ok, err := e.pipe.Store().InsertRun(context.Background(), run); err != nil || !ok {
		e.t.Fatalf("insert auto run: ok=%v err=%v", ok, err)
	}
	return run
}

func TestAutopilotEndpointsDisabledByDefault(t *testing.T) {
	env := newAPIEnv(t, nil)

	resp, body := env.get("/autopilot")
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(body), "autopilot_not_enabled") {
		t.Errorf("GET /autopilot without watcher = %d %s", resp.StatusCode, body)
	}
	resp, m, _ := env.postJSON("/autopilot/tick", map[string]any{})
	if resp.StatusCode != http.StatusNotFound || m["error"] != "autopilot_not_enabled" {
		t.Errorf("POST /autopilot/tick without watcher = %d %v", resp.StatusCode, m)
	}
	resp, _, _ = env.postJSON("/autopilot/pause", map[string]any{})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("POST /autopilot/pause without watcher = %d", resp.StatusCode)
	}
	resp, _, _ = env.postJSON("/autopilot/resume", map[string]any{})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("POST /autopilot/resume without watcher = %d", resp.StatusCode)
	}
	_, html := env.get("/")
	if strings.Contains(string(html), `id="autopilot"`) {
		t.Error("dashboard should not render the autopilot strip without a watcher")
	}
}

func TestAutopilotStatusTickPauseResumeAndDashboard(t *testing.T) {
	fake := &fakeAutopilot{
		status: autopilot.Status{
			Exists: true, RepoPath: "/tmp/watched-repo", Paused: false,
			IntervalSeconds: 300, QuietSeconds: 120, Push: true, PushProtected: true, RequireChecks: true,
			ProtectedBranches: []string{"main", "master"}, AutosavePrefix: "autosave/",
			EscalateAfterCycles: 3,
			LastTickAt:          "2026-12-26T10:00:00.000Z",
			LastVerdict:         "WAIT",
			LastReason:          "waiting for quiet period (0s / 2m0s)",
			LastCommitSHA:       "abcdef1234567890abcdef1234567890abcdef12",
			LastCommitAt:        "2026-12-26T09:55:00.000Z",
		},
		cycleResult: &autopilot.Result{
			Action: "committed", Verdict: "SPLIT", Reason: "committed 2 commit(s): two features",
			RunID: "run-auto-1", Commits: 2,
			CommitSHAs: []string{"aaaa111111111111111111111111111111111111", "bbbb222222222222222222222222222222222222"},
			PushedTo:   "origin/autosave/main",
		},
	}
	env := newAPIEnvWithAuto(t, nil, fake)
	env.insertAutoRun("run-auto-1", store.StatusCommitted,
		`[{"message":"feat: first auto commit","sha":"aaaa111111111111111111111111111111111111","files":["src/app.go"]},{"message":"docs: second auto commit","sha":"bbbb222222222222222222222222222222222222","files":["README.md"]}]`,
		"feat: first auto commit")

	// GET /autopilot: status + recent auto runs only.
	resp, body := env.get("/autopilot")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /autopilot = %d %s", resp.StatusCode, body)
	}
	var stResp struct {
		Autopilot  autopilot.Status `json:"autopilot"`
		RecentRuns []map[string]any `json:"recent_runs"`
	}
	if err := json.Unmarshal(body, &stResp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !stResp.Autopilot.Exists || stResp.Autopilot.RepoPath != "/tmp/watched-repo" || stResp.Autopilot.IntervalSeconds != 300 ||
		stResp.Autopilot.QuietSeconds != 120 || !stResp.Autopilot.Push || !stResp.Autopilot.PushProtected || !stResp.Autopilot.RequireChecks {
		t.Errorf("autopilot status = %+v", stResp.Autopilot)
	}
	if stResp.Autopilot.LastVerdict != "WAIT" || stResp.Autopilot.LastReason == "" || stResp.Autopilot.LastCommitSHA == "" {
		t.Errorf("autopilot last fields = %+v", stResp.Autopilot)
	}
	if len(stResp.RecentRuns) != 1 || stResp.RecentRuns[0]["id"] != "run-auto-1" || stResp.RecentRuns[0]["mode"] != "auto" {
		t.Fatalf("recent_runs = %v", stResp.RecentRuns)
	}
	if _, ok := stResp.RecentRuns[0]["diff"]; ok {
		t.Error("recent_runs should be slim DTOs without diff")
	}
	if _, ok := stResp.RecentRuns[0]["events"]; ok {
		t.Error("recent_runs should be slim DTOs without events")
	}

	// POST /autopilot/tick
	resp, m, raw := env.postJSON("/autopilot/tick", map[string]any{})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tick = %d %s", resp.StatusCode, raw)
	}
	result, _ := m["result"].(map[string]any)
	if result["action"] != "committed" || result["verdict"] != "SPLIT" || result["run_id"] != "run-auto-1" || result["commits"].(float64) != 2 {
		t.Errorf("tick result = %v", result)
	}
	if result["pushed_to"] != "origin/autosave/main" {
		t.Errorf("tick pushed_to = %v", result["pushed_to"])
	}
	if _, ok := m["autopilot"].(map[string]any); !ok {
		t.Errorf("tick response missing autopilot status: %v", m)
	}
	if fake.cycles != 1 {
		t.Errorf("cycle calls = %d, want 1", fake.cycles)
	}

	// Tick requires JSON content type.
	resp, _ = env.request(http.MethodPost, "/autopilot/tick", "text/plain", []byte(`{}`))
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("tick with text/plain = %d, want 415", resp.StatusCode)
	}

	// Pause / resume.
	resp, m, _ = env.postJSON("/autopilot/pause", map[string]any{})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pause = %d", resp.StatusCode)
	}
	if paused := m["autopilot"].(map[string]any)["paused"]; paused != true {
		t.Errorf("pause response paused = %v", paused)
	}
	resp, m, _ = env.postJSON("/autopilot/resume", map[string]any{})
	if resp.StatusCode != http.StatusOK || m["autopilot"].(map[string]any)["paused"] != false {
		t.Errorf("resume = %d %v", resp.StatusCode, m)
	}

	// Dashboard renders the autopilot strip and auto history badges.
	_, htmlBytes := env.get("/")
	html := string(htmlBytes)
	for _, want := range []string{
		`id="autopilot"`, "AUTOPILOT · WATCHING", "/tmp/watched-repo", "every 5m0s", "quiet 2m0s",
		"push on · direct push to main, master", "checks required", "Run cycle now", "Pause", "waiting for quiet period",
		`class="badge badge-auto">AUTO</span>`, "feat: first auto commit", "docs: second auto commit",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("dashboard missing %q", want)
		}
	}

	// Paused state renders differently.
	fake.Pause(context.Background())
	_, htmlBytes = env.get("/")
	html = string(htmlBytes)
	if !strings.Contains(html, "AUTOPILOT · PAUSED") || !strings.Contains(html, "Resume") {
		t.Error("paused dashboard strip not rendered")
	}
}

func TestAutopilotPendingEscalationBadge(t *testing.T) {
	fake := &fakeAutopilot{status: autopilot.Status{Exists: true, RepoPath: "/tmp/watched-repo", IntervalSeconds: 300, QuietSeconds: 120, Push: true, RequireChecks: true, LastVerdict: "ESCALATE", LastReason: "blocked: secrets detected"}}
	env := newAPIEnvWithAuto(t, func(c *config.Config) { c.AllowForceOverride = true }, fake)
	env.insertAutoRun("run-esc-1", store.StatusPendingApproval, "", "feat: blocked change")

	_, htmlBytes := env.get("/")
	html := string(htmlBytes)
	for _, want := range []string{"AUTOPILOT ESCALATION", "PENDING_APPROVAL", "feat: blocked change", "ESCALATE", "blocked: secrets detected"} {
		if !strings.Contains(html, want) {
			t.Errorf("dashboard missing %q", want)
		}
	}
	// GET run detail includes mode and (when present) commits.
	resp, body := env.get("/runs/run-auto-none")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown run = %d", resp.StatusCode)
	}
	_ = body
	env.insertAutoRun("run-split-1", store.StatusCommitted, `[{"message":"feat: one","sha":"aaaa111111111111111111111111111111111111","files":["a"]},{"message":"feat: two","sha":"bbbb222222222222222222222222222222222222","files":["b"]}]`, "feat: one")
	resp, body = env.get("/runs/run-split-1")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get auto run = %d %s", resp.StatusCode, body)
	}
	var dto map[string]any
	_ = json.Unmarshal(body, &dto)
	if dto["mode"] != "auto" {
		t.Errorf("mode = %v", dto["mode"])
	}
	commits, ok := dto["commits"].([]any)
	if !ok || len(commits) != 2 {
		t.Fatalf("commits = %v", dto["commits"])
	}
	evs, _ := dto["events"].([]any)
	if len(evs) != 0 {
		t.Errorf("events = %v (inserted directly, none expected)", evs)
	}
}

func TestAutopilotTickErrorMapsTo500(t *testing.T) {
	fake := &fakeAutopilot{status: autopilot.Status{Exists: true}, cycleErr: errors.New("cycle exploded")}
	env := newAPIEnvWithAuto(t, nil, fake)
	resp, m, _ := env.postJSON("/autopilot/tick", map[string]any{})
	if resp.StatusCode != http.StatusInternalServerError || m["error"] != "internal_error" {
		t.Errorf("tick error = %d %v", resp.StatusCode, m)
	}
	if !strings.Contains(m["message"].(string), "cycle exploded") {
		t.Errorf("message = %v", m["message"])
	}
}
