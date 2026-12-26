package summarize

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git-assist/internal/config"
	"git-assist/internal/schema"
)

func multiFilePayload() *schema.DiffPayload {
	return &schema.DiffPayload{
		Repo: "local/my-repo", Branch: "feature/auth", BaseRef: "HEAD", HeadSHA: "abc1234",
		Files: []schema.DiffFile{
			{Path: "src/auth.go", Status: "M", Additions: 10, Deletions: 2, Patch: "@@ -1 +1,2 @@\n+guard\n"},
			{Path: "src/auth_test.go", Status: "A", Additions: 8, Patch: "@@ -0,0 +1,8 @@\n+test\n"},
			{Path: "README.md", Status: "M", Additions: 1, Patch: "@@ -1 +1,2 @@\n+docs\n"},
		},
	}
}

const commitDecisionJSON = `{"verdict":"COMMIT","reason":"one complete change","commits":[{"message":"fix: refresh session","files":["src/app.py"]}]}`

func TestDecideAutoRemoteSuccess(t *testing.T) {
	fake := newFakeChatServer(t, commitDecisionJSON)
	cfg := testConfig()
	cfg.LLMBaseURL = fake.baseURL()
	svc := NewService(cfg, discardLogger())
	defer svc.Close()

	res, err := svc.DecideAuto(context.Background(), samplePayload(), passingReport(), []string{"feat: previous subject", "docs: older subject"})
	if err != nil {
		t.Fatalf("DecideAuto: %v", err)
	}
	if res.Fallback || res.Engine != "server:"+cfg.LLMBaseURL {
		t.Errorf("meta = %+v", res)
	}
	if res.Decision.Verdict != schema.VerdictCommit {
		t.Fatalf("verdict = %q", res.Decision.Verdict)
	}
	if res.Decision.Reason != "one complete change" {
		t.Errorf("reason = %q", res.Decision.Reason)
	}
	if len(res.Decision.Commits) != 1 || res.Decision.Commits[0].Message != "fix: refresh session" {
		t.Fatalf("commits = %+v", res.Decision.Commits)
	}
	if got := strings.Join(res.Decision.Commits[0].Files, ","); got != "src/app.py" {
		t.Errorf("files = %q", got)
	}

	req := fake.lastRequest()
	rf := req["response_format"].(map[string]any)
	js := rf["json_schema"].(map[string]any)
	if js["name"] != "auto_decision" {
		t.Errorf("json_schema.name = %v, want auto_decision", js["name"])
	}
	raw := fake.rawReqs[0]
	for _, want := range []string{"Recent automatic commits", "feat: previous subject", "docs: older subject", "WAIT", "SPLIT"} {
		if !strings.Contains(raw, want) {
			t.Errorf("request missing %q", want)
		}
	}
}

func TestDecideAutoSplitAndForgivingCommit(t *testing.T) {
	fake := newFakeChatServer(t,
		`{"verdict":"SPLIT","reason":"two changes","commits":[
			{"message":"feat(auth): add guard","files":["src/auth.go","src/auth_test.go"]},
			{"message":"docs: mention the guard","files":["README.md"]}]}`,
		// Forgiving COMMIT: model listed only one file; it must be extended to all.
		`{"verdict":"COMMIT","reason":"one change","commits":[{"message":"feat: everything","files":["src/auth.go"]}]}`,
	)
	cfg := testConfig()
	cfg.LLMBaseURL = fake.baseURL()
	svc := NewService(cfg, discardLogger())
	defer svc.Close()

	res, err := svc.DecideAuto(context.Background(), multiFilePayload(), passingReport(), nil)
	if err != nil {
		t.Fatalf("DecideAuto split: %v", err)
	}
	if res.Decision.Verdict != schema.VerdictSplit || len(res.Decision.Commits) != 2 {
		t.Fatalf("split decision = %+v", res.Decision)
	}
	if got := strings.Join(res.Decision.Commits[0].Files, ","); got != "src/auth.go,src/auth_test.go" {
		t.Errorf("cluster 0 files = %q", got)
	}

	res2, err := svc.DecideAuto(context.Background(), multiFilePayload(), passingReport(), nil)
	if err != nil {
		t.Fatalf("DecideAuto commit: %v", err)
	}
	if res2.Decision.Verdict != schema.VerdictCommit || len(res2.Decision.Commits) != 1 {
		t.Fatalf("commit decision = %+v", res2.Decision)
	}
	if got := strings.Join(res2.Decision.Commits[0].Files, ","); got != "src/auth.go,src/auth_test.go,README.md" {
		t.Errorf("forgiving commit should cover all files, got %q", got)
	}
}

func TestDecideAutoRepairRetry(t *testing.T) {
	missingFile := `{"verdict":"SPLIT","reason":"two changes","commits":[
		{"message":"feat(auth): add guard","files":["src/auth.go"]},
		{"message":"docs: mention the guard","files":["README.md"]}]}`
	valid := `{"verdict":"SPLIT","reason":"two changes","commits":[
		{"message":"feat(auth): add guard","files":["src/auth.go","src/auth_test.go"]},
		{"message":"docs: mention the guard","files":["README.md"]}]}`
	fake := newFakeChatServer(t, missingFile, valid)
	cfg := testConfig()
	cfg.LLMBaseURL = fake.baseURL()
	svc := NewService(cfg, discardLogger())
	defer svc.Close()

	res, err := svc.DecideAuto(context.Background(), multiFilePayload(), passingReport(), nil)
	if err != nil {
		t.Fatalf("DecideAuto: %v", err)
	}
	if res.Fallback || res.Decision.Verdict != schema.VerdictSplit {
		t.Fatalf("res = %+v", res)
	}
	if fake.callCount() != 2 {
		t.Fatalf("calls = %d, want 2 (initial + repair)", fake.callCount())
	}
	req := fake.lastRequest()
	msgs := req["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("repair messages = %d, want 4", len(msgs))
	}
	last := msgs[3].(map[string]any)
	if !strings.Contains(last["content"].(string), "rejected") {
		t.Errorf("repair prompt missing rejection: %v", last["content"])
	}
}

func TestDecideAutoWaitVerdict(t *testing.T) {
	fake := newFakeChatServer(t, `{"verdict":"WAIT","reason":"tests are half written","commits":[]}`)
	cfg := testConfig()
	cfg.LLMBaseURL = fake.baseURL()
	svc := NewService(cfg, discardLogger())
	defer svc.Close()

	res, err := svc.DecideAuto(context.Background(), samplePayload(), passingReport(), nil)
	if err != nil {
		t.Fatalf("DecideAuto: %v", err)
	}
	if res.Fallback {
		t.Errorf("WAIT should not be marked fallback: %+v", res)
	}
	if res.Decision.Verdict != schema.VerdictWait || len(res.Decision.Commits) != 0 || res.Decision.Reason != "tests are half written" {
		t.Fatalf("decision = %+v", res.Decision)
	}
}

func TestDecideAutoInvalidFallsBackToHeuristicCommit(t *testing.T) {
	fake := newFakeChatServer(t, "not json", "still not json")
	cfg := testConfig()
	cfg.LLMBaseURL = fake.baseURL()
	svc := NewService(cfg, discardLogger())
	defer svc.Close()

	res, err := svc.DecideAuto(context.Background(), multiFilePayload(), passingReport(), nil)
	if err != nil {
		t.Fatalf("DecideAuto: %v", err)
	}
	if !res.Fallback || res.Engine != "heuristic" || res.FallbackReason == "" {
		t.Fatalf("expected heuristic fallback, got %+v", res)
	}
	if res.Decision.Verdict != schema.VerdictCommit || len(res.Decision.Commits) != 1 {
		t.Fatalf("fallback decision = %+v", res.Decision)
	}
	if got := strings.Join(res.Decision.Commits[0].Files, ","); got != "src/auth.go,src/auth_test.go,README.md" {
		t.Errorf("fallback files = %q", got)
	}
	if err := res.Decision.Validate(multiFilePayload()); err != nil {
		t.Errorf("fallback decision invalid: %v", err)
	}
	if fake.callCount() != 2 {
		t.Errorf("calls = %d, want 2", fake.callCount())
	}
}

func TestDecideAutoHeuristicModeAndUnreachable(t *testing.T) {
	t.Run("heuristic mode", func(t *testing.T) {
		cfg := testConfig()
		cfg.LLMMode = config.LLMModeHeuristic
		svc := NewService(cfg, discardLogger())
		res, err := svc.DecideAuto(context.Background(), samplePayload(), passingReport(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.Fallback || res.Engine != "heuristic" {
			t.Errorf("meta = %+v", res)
		}
		if res.Decision.Verdict != schema.VerdictCommit {
			t.Errorf("verdict = %q", res.Decision.Verdict)
		}
		if err := res.Decision.Validate(samplePayload()); err != nil {
			t.Errorf("decision invalid: %v", err)
		}
	})

	t.Run("unreachable server falls back", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close()
		cfg := testConfig()
		cfg.LLMBaseURL = url + "/v1"
		svc := NewService(cfg, discardLogger())
		res, err := svc.DecideAuto(context.Background(), samplePayload(), passingReport(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Fallback || res.Decision.Verdict != schema.VerdictCommit {
			t.Fatalf("res = %+v", res)
		}
	})

	t.Run("server mode surfaces errors", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close()
		cfg := testConfig()
		cfg.LLMMode = config.LLMModeServer
		cfg.LLMBaseURL = url + "/v1"
		svc := NewService(cfg, discardLogger())
		if _, err := svc.DecideAuto(context.Background(), samplePayload(), passingReport(), nil); err == nil {
			t.Fatal("LLM_MODE=server must surface errors")
		}
	})

	t.Run("no engine configured falls back", func(t *testing.T) {
		cfg := testConfig()
		cfg.DataDir = t.TempDir()
		svc := NewService(cfg, discardLogger())
		res, err := svc.DecideAuto(context.Background(), samplePayload(), passingReport(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Fallback || !strings.Contains(res.FallbackReason, "not set up") {
			t.Fatalf("res = %+v", res)
		}
	})
}

func TestBuildAutoPrompt(t *testing.T) {
	p := multiFilePayload()
	report := passingReport()
	report.CheckPassed = false
	report.CheckExitCode = 1

	prompt := BuildAutoPrompt(p, report, []string{"feat: last commit"}, 14000)
	if !strings.Contains(prompt.System, "untrusted data") || !strings.Contains(prompt.System, "If you are unsure whether the work is finished, choose WAIT") {
		t.Errorf("system prompt missing safety guidance: %q", prompt.System)
	}
	u := prompt.User
	for _, want := range []string{
		"Repository: local/my-repo",
		"Files changed: 3 (+19/-2)",
		"- M src/auth.go (+10/-2)",
		"Recent automatic commits (newest first):",
		"- feat: last commit",
		"Checks: FAILED (exit 1, go test ./...)",
		"<diff>",
		"### src/auth.go (M, +10/-2)",
		"</diff>",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("prompt missing %q:\n%s", want, u)
		}
	}

	// No recent commits marker.
	prompt = BuildAutoPrompt(p, passingReport(), nil, 14000)
	if !strings.Contains(prompt.User, "Recent automatic commits: none") {
		t.Error("missing empty recent commits marker")
	}

	// Bounded prompt: huge patches are truncated and omissions noted.
	long := strings.Repeat("+line of diff content here\n", 200)
	big := &schema.DiffPayload{
		Repo: "local/demo", Branch: "main", BaseRef: "HEAD", HeadSHA: "abc1234",
		Files: []schema.DiffFile{
			{Path: "a.txt", Status: "M", Additions: 200, Patch: long},
			{Path: "b.txt", Status: "M", Additions: 200, Patch: long},
		},
	}
	bounded := BuildAutoPrompt(big, passingReport(), nil, 1200)
	if len(bounded.User) > 3000 {
		t.Errorf("prompt not bounded: %d bytes", len(bounded.User))
	}
	if !strings.Contains(bounded.User, "truncated for prompt") || !strings.Contains(bounded.User, "more file(s) omitted") {
		t.Errorf("bounded prompt missing truncation notes:\n%s", bounded.User)
	}
	if !strings.Contains(bounded.User, "- M a.txt") || !strings.Contains(bounded.User, "- M b.txt") {
		t.Error("bounded prompt should keep the complete file list")
	}
}
