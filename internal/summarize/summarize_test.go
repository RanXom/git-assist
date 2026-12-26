package summarize

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"git-assist/internal/config"
	"git-assist/internal/schema"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testConfig() config.Config {
	c := config.Default()
	c.LLMMode = config.LLMModeAuto
	c.LLMTimeout = 5 * time.Second
	c.LLMBaseURL = ""
	return c
}

func samplePayload() *schema.DiffPayload {
	return &schema.DiffPayload{
		Repo:    "local/my-repo",
		Branch:  "feature/auth",
		BaseRef: "HEAD",
		HeadSHA: "abc1234",
		Files: []schema.DiffFile{{
			Path:      "src/app.py",
			Status:    "M",
			Additions: 2,
			Deletions: 1,
			Patch:     "@@ -1,2 +1,3 @@\n def a():\n-    return 1\n+    return 2\n+    # refreshed\n",
		}},
	}
}

func passingReport() *schema.VerificationReport {
	return &schema.VerificationReport{
		CheckCommand:  "go test ./...",
		CheckPassed:   true,
		CheckExitCode: 0,
		CheckLogTail:  "ok",
		RedactedPaths: []string{},
	}
}

func validDraftJSON() string {
	d := schema.UpdateDraft{
		CommitMessage:     "fix: refresh session before expiry",
		PRTitle:           "Daily Update: session refresh",
		SummaryBullets:    []string{"Refreshes expired sessions", "Adds guard clause"},
		RiskFlags:         []string{},
		RecommendedAction: schema.ActionReadyForApproval,
	}
	b, _ := json.Marshal(d)
	return string(b)
}

// fakeChatServer is a scripted OpenAI-compatible /v1/chat/completions server.
type fakeChatServer struct {
	mu        sync.Mutex
	calls     int
	responses []string
	status    int
	requests  []map[string]any
	rawReqs   []string
	server    *httptest.Server
}

func newFakeChatServer(t *testing.T, responses ...string) *fakeChatServer {
	t.Helper()
	f := &fakeChatServer{responses: responses}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)

		f.mu.Lock()
		idx := f.calls
		f.calls++
		f.requests = append(f.requests, parsed)
		f.rawReqs = append(f.rawReqs, string(body))
		status := f.status
		content := ""
		if len(f.responses) > 0 {
			if idx >= len(f.responses) {
				idx = len(f.responses) - 1
			}
			content = f.responses[idx]
		}
		f.mu.Unlock()

		if status != 0 && status != http.StatusOK {
			http.Error(w, `{"message":"scripted failure"}`, status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]string{"role": "assistant", "content": content},
				"finish_reason": "stop",
			}},
		})
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeChatServer) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeChatServer) lastRequest() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		return nil
	}
	return f.requests[len(f.requests)-1]
}

func (f *fakeChatServer) baseURL() string { return f.server.URL + "/v1" }

func TestChatClientRequestShape(t *testing.T) {
	fake := newFakeChatServer(t, validDraftJSON())
	c := NewChatClient(321)
	msgs := []ChatMessage{{Role: "system", Content: "sys"}, {Role: "user", Content: "usr"}}
	content, err := c.ChatDraft(context.Background(), fake.baseURL(), "my-model", msgs)
	if err != nil {
		t.Fatalf("ChatDraft: %v", err)
	}
	if content != validDraftJSON() {
		t.Fatalf("content = %q", content)
	}
	req := fake.lastRequest()
	if req == nil {
		t.Fatal("no request captured")
	}
	if req["model"] != "my-model" {
		t.Errorf("model = %v", req["model"])
	}
	if req["stream"] != false {
		t.Errorf("stream = %v", req["stream"])
	}
	if req["max_tokens"].(float64) != 321 {
		t.Errorf("max_tokens = %v", req["max_tokens"])
	}
	rf, ok := req["response_format"].(map[string]any)
	if !ok {
		t.Fatalf("response_format missing: %v", req)
	}
	if rf["type"] != "json_schema" {
		t.Errorf("response_format.type = %v", rf["type"])
	}
	js := rf["json_schema"].(map[string]any)
	if js["name"] != "update_draft" {
		t.Errorf("json_schema.name = %v", js["name"])
	}
	if _, ok := js["schema"].(map[string]any); !ok {
		t.Errorf("json_schema.schema missing: %v", js["schema"])
	}
	raw := fake.rawReqs[0]
	if !strings.Contains(raw, `"required":["commit_message","pr_title","summary_bullets","risk_flags","recommended_action"]`) {
		// JSON key order may differ; just ensure required fields appear.
		for _, field := range []string{"commit_message", "pr_title", "summary_bullets", "risk_flags", "recommended_action"} {
			if !strings.Contains(raw, field) {
				t.Errorf("request missing schema field %q", field)
			}
		}
	}
}

func TestChatClientErrors(t *testing.T) {
	t.Run("http error", func(t *testing.T) {
		fake := newFakeChatServer(t)
		fake.status = http.StatusInternalServerError
		_, err := NewChatClient(100).ChatDraft(context.Background(), fake.baseURL(), "m", []ChatMessage{{Role: "user", Content: "x"}})
		if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("connection refused", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close()
		_, err := NewChatClient(100).ChatDraft(context.Background(), url+"/v1", "m", []ChatMessage{{Role: "user", Content: "x"}})
		if err == nil {
			t.Fatal("expected connection error")
		}
	})
	t.Run("empty content", func(t *testing.T) {
		fake := newFakeChatServer(t, "   ")
		_, err := NewChatClient(100).ChatDraft(context.Background(), fake.baseURL(), "m", []ChatMessage{{Role: "user", Content: "x"}})
		if err == nil || !strings.Contains(err.Error(), "empty content") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestParseDraft(t *testing.T) {
	d, err := parseDraft(validDraftJSON())
	if err != nil || d.CommitMessage != "fix: refresh session before expiry" {
		t.Fatalf("parseDraft valid = %+v, %v", d, err)
	}
	fenced := "```json\n" + validDraftJSON() + "\n```"
	if _, err := parseDraft(fenced); err != nil {
		t.Fatalf("fenced draft rejected: %v", err)
	}
	if _, err := parseDraft("not json at all"); err == nil {
		t.Fatal("expected error for non-JSON")
	}
	if _, err := parseDraft(`{"commit_message":"","pr_title":"x","summary_bullets":["b"],"risk_flags":[],"recommended_action":"READY_FOR_APPROVAL"}`); err == nil {
		t.Fatal("expected validation error for empty commit message")
	}
}

func TestServiceRemoteSuccess(t *testing.T) {
	fake := newFakeChatServer(t, validDraftJSON())
	cfg := testConfig()
	cfg.LLMBaseURL = fake.baseURL()
	svc := NewService(cfg, discardLogger())
	defer svc.Close()

	res, err := svc.Summarize(context.Background(), samplePayload(), passingReport())
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if res.Fallback || res.Engine != "server:"+cfg.LLMBaseURL {
		t.Errorf("result meta: %+v", res)
	}
	if res.Draft.CommitMessage != "fix: refresh session before expiry" {
		t.Errorf("draft = %+v", res.Draft)
	}
	if err := res.Draft.Validate(); err != nil {
		t.Errorf("draft invalid: %v", err)
	}
	if fake.callCount() != 1 {
		t.Errorf("calls = %d, want 1", fake.callCount())
	}
}

func TestServicePolicyEscalation(t *testing.T) {
	fake := newFakeChatServer(t, validDraftJSON())
	cfg := testConfig()
	cfg.LLMBaseURL = fake.baseURL()
	svc := NewService(cfg, discardLogger())
	defer svc.Close()

	t.Run("failed checks escalate", func(t *testing.T) {
		report := passingReport()
		report.CheckPassed = false
		report.CheckExitCode = 2
		res, err := svc.Summarize(context.Background(), samplePayload(), report)
		if err != nil {
			t.Fatal(err)
		}
		if res.Draft.RecommendedAction == schema.ActionReadyForApproval {
			t.Error("model said READY but checks failed; policy must escalate")
		}
		if !hasFlag(res.Draft.RiskFlags, schema.FlagChecksFailed) {
			t.Errorf("missing CHECKS_FAILED flag: %v", res.Draft.RiskFlags)
		}
	})

	t.Run("secrets force block action", func(t *testing.T) {
		report := passingReport()
		report.SecretsFound = 1
		report.RedactedPaths = []string{".env"}
		reason := "secrets detected and redacted (1) in: .env"
		report.BlockedReason = &reason
		res, err := svc.Summarize(context.Background(), samplePayload(), report)
		if err != nil {
			t.Fatal(err)
		}
		if res.Draft.RecommendedAction != schema.ActionBlock {
			t.Errorf("action = %q, want BLOCK", res.Draft.RecommendedAction)
		}
		if !hasFlag(res.Draft.RiskFlags, schema.FlagSecretsRedacted) {
			t.Errorf("missing SECRETS_REDACTED flag: %v", res.Draft.RiskFlags)
		}
	})

	t.Run("truncated diff flagged", func(t *testing.T) {
		p := samplePayload()
		p.Truncated = true
		res, err := svc.Summarize(context.Background(), p, passingReport())
		if err != nil {
			t.Fatal(err)
		}
		if !hasFlag(res.Draft.RiskFlags, schema.FlagDiffTruncated) {
			t.Errorf("missing DIFF_TRUNCATED flag: %v", res.Draft.RiskFlags)
		}
	})
}

func hasFlag(flags []string, want string) bool {
	for _, f := range flags {
		if f == want {
			return true
		}
	}
	return false
}

func TestServiceRepairRetry(t *testing.T) {
	invalid := `{"commit_message":"","pr_title":"x","summary_bullets":["b"],"risk_flags":[],"recommended_action":"READY_FOR_APPROVAL"}`
	fake := newFakeChatServer(t, invalid, validDraftJSON())
	cfg := testConfig()
	cfg.LLMBaseURL = fake.baseURL()
	svc := NewService(cfg, discardLogger())
	defer svc.Close()

	res, err := svc.Summarize(context.Background(), samplePayload(), passingReport())
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if res.Fallback {
		t.Fatalf("should have succeeded after repair: %+v", res)
	}
	if fake.callCount() != 2 {
		t.Fatalf("calls = %d, want 2 (initial + repair)", fake.callCount())
	}
	// The second request must include the rejected reply and the correction.
	req := fake.lastRequest()
	msgs := req["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("repair messages = %d, want 4", len(msgs))
	}
	last := msgs[3].(map[string]any)
	if !strings.Contains(last["content"].(string), "rejected") {
		t.Errorf("repair prompt missing rejection reason: %v", last["content"])
	}
}

func TestServiceInvalidOutputFallsBack(t *testing.T) {
	fake := newFakeChatServer(t, "this is not json", "still not json")
	cfg := testConfig()
	cfg.LLMBaseURL = fake.baseURL()
	svc := NewService(cfg, discardLogger())
	defer svc.Close()

	res, err := svc.Summarize(context.Background(), samplePayload(), passingReport())
	if err != nil {
		t.Fatalf("fallback should not return error, got %v", err)
	}
	if !res.Fallback || res.Engine != "heuristic" {
		t.Fatalf("expected heuristic fallback, got %+v", res)
	}
	if res.FallbackReason == "" {
		t.Error("FallbackReason is empty")
	}
	if !hasFlag(res.Draft.RiskFlags, schema.FlagFallbackSummary) {
		t.Errorf("missing FALLBACK_SUMMARY flag: %v", res.Draft.RiskFlags)
	}
	if res.Draft.RecommendedAction == schema.ActionReadyForApproval {
		t.Error("fallback summary must escalate away from READY_FOR_APPROVAL")
	}
	if err := res.Draft.Validate(); err != nil {
		t.Errorf("fallback draft invalid: %v", err)
	}
	if fake.callCount() != 2 {
		t.Errorf("calls = %d, want 2 (initial + repair)", fake.callCount())
	}
}

func TestServiceUnreachableFallsBack(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	cfg := testConfig()
	cfg.LLMBaseURL = url + "/v1"
	svc := NewService(cfg, discardLogger())
	res, err := svc.Summarize(context.Background(), samplePayload(), passingReport())
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if !res.Fallback || !hasFlag(res.Draft.RiskFlags, schema.FlagFallbackSummary) {
		t.Fatalf("expected fallback result, got %+v", res)
	}
}

func TestServiceNoEngineConfiguredFallsBack(t *testing.T) {
	cfg := testConfig()
	cfg.DataDir = t.TempDir() // no llama-server, no model
	svc := NewService(cfg, discardLogger())
	res, err := svc.Summarize(context.Background(), samplePayload(), passingReport())
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if !res.Fallback {
		t.Fatalf("expected fallback when no engine is configured: %+v", res)
	}
	if !strings.Contains(res.FallbackReason, "not set up") {
		t.Errorf("FallbackReason = %q", res.FallbackReason)
	}
}

func TestServiceServerModeReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	cfg := testConfig()
	cfg.LLMMode = config.LLMModeServer
	cfg.LLMBaseURL = url + "/v1"
	svc := NewService(cfg, discardLogger())
	if _, err := svc.Summarize(context.Background(), samplePayload(), passingReport()); err == nil {
		t.Fatal("LLM_MODE=server must surface server errors instead of falling back")
	}
}

func TestServiceHeuristicMode(t *testing.T) {
	cfg := testConfig()
	cfg.LLMMode = config.LLMModeHeuristic
	svc := NewService(cfg, discardLogger())
	res, err := svc.Summarize(context.Background(), samplePayload(), passingReport())
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if res.Fallback || res.Engine != "heuristic" {
		t.Fatalf("explicit heuristic mode should not be marked fallback: %+v", res)
	}
	if hasFlag(res.Draft.RiskFlags, schema.FlagFallbackSummary) {
		t.Error("explicit heuristic mode should not add FALLBACK_SUMMARY")
	}
	if res.Draft.RecommendedAction != schema.ActionReadyForApproval {
		t.Errorf("clean heuristic run action = %q", res.Draft.RecommendedAction)
	}
	if err := res.Draft.Validate(); err != nil {
		t.Errorf("heuristic draft invalid: %v", err)
	}
}

func TestHeuristicDraft(t *testing.T) {
	p := samplePayload()
	d := HeuristicDraft(p, passingReport())
	d.Normalize()
	if err := d.Validate(); err != nil {
		t.Fatalf("heuristic draft invalid: %v\n%+v", err, d)
	}
	if !strings.HasPrefix(d.CommitMessage, "chore(src):") {
		t.Errorf("commit message = %q", d.CommitMessage)
	}
	if !strings.Contains(d.PRTitle, "my-repo") {
		t.Errorf("pr title = %q", d.PRTitle)
	}
	if len(d.SummaryBullets) < 2 {
		t.Errorf("bullets = %v", d.SummaryBullets)
	}

	// All-new files -> feat(<dir>), single common scope.
	allNew := &schema.DiffPayload{
		Repo: "local/demo", Branch: "main", BaseRef: "HEAD", HeadSHA: "abc1234",
		Files: []schema.DiffFile{
			{Path: "auth/a.go", Status: "A", Additions: 3},
			{Path: "auth/b.go", Status: "A", Additions: 1},
		},
	}
	d2 := HeuristicDraft(allNew, nil)
	if !strings.HasPrefix(d2.CommitMessage, "feat(auth):") {
		t.Errorf("commit message = %q", d2.CommitMessage)
	}
	if err := d2.Validate(); err != nil {
		t.Errorf("valid: %v", err)
	}

	// Failed checks / secrets are reflected in bullets.
	report := passingReport()
	report.CheckPassed = false
	report.CheckExitCode = 1
	report.SecretsFound = 2
	report.RedactedPaths = []string{".env"}
	d3 := HeuristicDraft(p, report)
	joined := strings.Join(d3.SummaryBullets, " | ")
	if !strings.Contains(joined, "FAILED") || !strings.Contains(joined, "redacted") {
		t.Errorf("bullets missing failure info: %q", joined)
	}
	if err := d3.Validate(); err != nil {
		t.Errorf("valid: %v", err)
	}
}

func baseDraft() schema.UpdateDraft {
	return schema.UpdateDraft{
		CommitMessage:     "feat: draft message",
		PRTitle:           "Draft PR title",
		SummaryBullets:    []string{"First bullet"},
		RiskFlags:         []string{},
		RecommendedAction: schema.ActionReadyForApproval,
	}
}

func TestApplyPolicyNoCheckAndProtectedPath(t *testing.T) {
	d := baseDraft()
	report := &schema.VerificationReport{CheckCommand: "", CheckPassed: true, RedactedPaths: []string{}}
	ApplyPolicy(&d, samplePayload(), report, false)
	if !hasFlag(d.RiskFlags, schema.FlagNoCheckConfigured) {
		t.Errorf("missing NO_CHECK_CONFIGURED: %v", d.RiskFlags)
	}
	if d.RecommendedAction != schema.ActionReadyForApproval {
		t.Errorf("skipped checks should not escalate: %q", d.RecommendedAction)
	}

	d2 := baseDraft()
	reason := "protected path changed: .env"
	report2 := passingReport()
	report2.BlockedReason = &reason
	ApplyPolicy(&d2, samplePayload(), report2, false)
	if !hasFlag(d2.RiskFlags, schema.FlagProtectedPath) {
		t.Errorf("missing PROTECTED_PATH_CHANGED: %v", d2.RiskFlags)
	}
	if d2.RecommendedAction == schema.ActionReadyForApproval {
		t.Error("protected path change should escalate action")
	}

	// Fallback flag escalates and is deduped.
	d3 := baseDraft()
	ApplyPolicy(&d3, samplePayload(), passingReport(), true)
	ApplyPolicy(&d3, samplePayload(), passingReport(), true)
	if !hasFlag(d3.RiskFlags, schema.FlagFallbackSummary) {
		t.Errorf("missing FALLBACK_SUMMARY: %v", d3.RiskFlags)
	}
	if d3.RecommendedAction != schema.ActionNeedsReview {
		t.Errorf("fallback action = %q, want NEEDS_REVIEW", d3.RecommendedAction)
	}
	n := 0
	for _, f := range d3.RiskFlags {
		if f == schema.FlagFallbackSummary {
			n++
		}
	}
	if n != 1 {
		t.Errorf("FALLBACK_SUMMARY added %d times", n)
	}
}

func TestBuildPrompt(t *testing.T) {
	p := samplePayload()
	report := passingReport()
	report.SecretsFound = 1
	report.RedactedPaths = []string{"src/app.py"}
	report.CheckPassed = false
	report.CheckExitCode = 1

	prompt := BuildPrompt(p, report, 14000)
	if !strings.Contains(prompt.System, "untrusted data") {
		t.Errorf("system prompt missing injection guard: %q", prompt.System)
	}
	u := prompt.User
	for _, want := range []string{
		"Repository: local/my-repo",
		"Branch: feature/auth",
		"Checks: FAILED (exit 1, go test ./...)",
		"Secrets: 1 secret span(s) were redacted from: src/app.py",
		"<diff>",
		"### src/app.py (M, +2/-1)",
		"# refreshed",
		"</diff>",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("prompt missing %q:\n%s", want, u)
		}
	}
	if len(prompt.Messages()) != 2 || prompt.Messages()[0].Role != "system" {
		t.Errorf("messages malformed: %+v", prompt.Messages())
	}
}

func TestBuildPromptBounded(t *testing.T) {
	long := strings.Repeat("+line of diff content here\n", 200) // 5400 bytes
	p := &schema.DiffPayload{
		Repo: "local/demo", Branch: "main", BaseRef: "HEAD", HeadSHA: "abc1234",
		Files: []schema.DiffFile{
			{Path: "a.txt", Status: "M", Additions: 200, Patch: long},
			{Path: "b.txt", Status: "M", Additions: 200, Patch: long},
			{Path: "c.txt", Status: "M", Additions: 200, Patch: long},
		},
	}
	prompt := BuildPrompt(p, passingReport(), 1500)
	u := prompt.User
	if len(u) > 3200 {
		t.Errorf("prompt not bounded: %d bytes", len(u))
	}
	if !strings.Contains(u, "truncated for prompt") {
		t.Error("expected prompt truncation marker")
	}
	if !strings.Contains(u, "more file(s) omitted") {
		t.Error("expected omitted-files note")
	}
	// File list still lists every file.
	for _, path := range []string{"- M a.txt", "- M b.txt", "- M c.txt"} {
		if !strings.Contains(u, path) {
			t.Errorf("file list missing %q", path)
		}
	}

	// Truncated payload is called out explicitly.
	p.Truncated = true
	prompt = BuildPrompt(p, passingReport(), 1500)
	if !strings.Contains(prompt.User, "diff is truncated") {
		t.Error("expected truncated-diff note in prompt")
	}
}

func TestResolveModelAndServerWithoutInstall(t *testing.T) {
	cfg := testConfig()
	cfg.DataDir = t.TempDir()
	if got := ResolveModelPath(cfg); got != "" {
		t.Errorf("ResolveModelPath on empty data dir = %q", got)
	}
	// Explicit paths win.
	model := cfg.DataDir + "/custom.gguf"
	if err := os.WriteFile(model, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.LLMModelPath = model
	if got := ResolveModelPath(cfg); got != model {
		t.Errorf("ResolveModelPath explicit = %q", got)
	}
	cfg.LlamaServerBin = "/opt/custom/llama-server"
	if got := ResolveServerBin(cfg); got != cfg.LlamaServerBin {
		t.Errorf("ResolveServerBin explicit = %q", got)
	}
}
