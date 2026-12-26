package schema

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func samplePayload() *DiffPayload {
	return &DiffPayload{
		Repo:    "local/demo",
		Branch:  "feature/auth",
		BaseRef: "HEAD",
		HeadSHA: "abc1234",
		Files: []DiffFile{
			{Path: "src/app.py", Status: "M", Additions: 2, Deletions: 1, Patch: "@@ -1 +1,2 @@\n-a\n+b\n+c\n"},
			{Path: "tests/test_app.py", Status: "A", Additions: 3, Deletions: 0, Patch: "@@ -0,0 +1,3 @@\n+1\n+2\n+3\n"},
		},
	}
}

func TestFingerprintDeterministicAndSensitive(t *testing.T) {
	a := Fingerprint(samplePayload())
	b := Fingerprint(samplePayload())
	if a == "" || a != b {
		t.Fatalf("fingerprint not deterministic: %q vs %q", a, b)
	}
	if len(a) != 64 {
		t.Fatalf("expected sha256 hex, got %d chars", len(a))
	}

	changedPatch := samplePayload()
	changedPatch.Files[0].Patch += "+d\n"
	if Fingerprint(changedPatch) == a {
		t.Fatal("fingerprint must change when a patch changes")
	}

	changedFiles := samplePayload()
	changedFiles.Files[1].Patch += "+4\n"
	if Fingerprint(changedFiles) == a {
		t.Fatal("fingerprint must change when another file's patch changes")
	}

	changedHead := samplePayload()
	changedHead.HeadSHA = "def5678"
	if Fingerprint(changedHead) == a {
		t.Fatal("fingerprint must change when head_sha changes")
	}

	changedBranch := samplePayload()
	changedBranch.Branch = "feature/other"
	if Fingerprint(changedBranch) == a {
		t.Fatal("fingerprint must change when branch changes")
	}

	reordered := samplePayload()
	reordered.Files[0], reordered.Files[1] = reordered.Files[1], reordered.Files[0]
	if Fingerprint(reordered) == a {
		t.Fatal("fingerprint must be order-sensitive so payload ordering is pinned")
	}

	// Repo display name is intentionally excluded (path is part of the key).
	renamed := samplePayload()
	renamed.Repo = "local/other"
	if Fingerprint(renamed) != a {
		t.Fatal("repo display name should not affect the fingerprint")
	}
}

func TestFixturePayloadIsValid(t *testing.T) {
	b, err := os.ReadFile("../../fixtures/sample_diff.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var p DiffPayload
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatalf("fixture JSON: %v", err)
	}
	if err := p.Validate(); err != nil {
		t.Fatalf("fixture payload invalid: %v", err)
	}
	files, adds, dels := p.Stats()
	if files != 2 || adds != 32 || dels != 4 {
		t.Fatalf("unexpected fixture stats: files=%d adds=%d dels=%d", files, adds, dels)
	}
}

func TestDiffPayloadValidate(t *testing.T) {
	if err := samplePayload().Validate(); err != nil {
		t.Fatalf("valid payload rejected: %v", err)
	}
	bad := []func(*DiffPayload){
		func(p *DiffPayload) { p.Repo = "" },
		func(p *DiffPayload) { p.Branch = "" },
		func(p *DiffPayload) { p.BaseRef = "" },
		func(p *DiffPayload) { p.HeadSHA = "" },
		func(p *DiffPayload) { p.Files = nil },
		func(p *DiffPayload) { p.Files[0].Path = "" },
		func(p *DiffPayload) { p.Files[0].Status = "MOD" },
		func(p *DiffPayload) { p.Files[0].Additions = -1 },
	}
	for i, mutate := range bad {
		p := samplePayload()
		mutate(p)
		if err := p.Validate(); err == nil {
			t.Errorf("case %d: expected validation error", i)
		}
	}
}

func validDraft() UpdateDraft {
	return UpdateDraft{
		CommitMessage:     "feat(auth): add session refresh",
		PRTitle:           "Daily Update: auth session refresh",
		SummaryBullets:    []string{"Refreshes expired sessions", "Adds tests"},
		RiskFlags:         []string{"TESTS_ADDED"},
		RecommendedAction: ActionReadyForApproval,
	}
}

func TestDraftNormalize(t *testing.T) {
	d := UpdateDraft{
		CommitMessage:     "  feat: x  \r\n\r\nbody  ",
		PRTitle:           "  title  ",
		SummaryBullets:    []string{" - first ", "* second", "   ", "third"},
		RiskFlags:         []string{" schema change ", "SCHEMA_CHANGE", "tests_missing", "", "dup", "DUP"},
		RecommendedAction: " needs_review ",
	}
	d.Normalize()
	if d.CommitMessage != "feat: x\n\nbody" {
		t.Errorf("commit message not normalized: %q", d.CommitMessage)
	}
	if d.PRTitle != "title" {
		t.Errorf("pr title not normalized: %q", d.PRTitle)
	}
	if len(d.SummaryBullets) != 3 || d.SummaryBullets[0] != "first" || d.SummaryBullets[1] != "second" {
		t.Errorf("bullets not normalized: %#v", d.SummaryBullets)
	}
	wantFlags := []string{"SCHEMA_CHANGE", "TESTS_MISSING", "DUP"}
	if len(d.RiskFlags) != len(wantFlags) {
		t.Fatalf("flags: %#v", d.RiskFlags)
	}
	for i := range wantFlags {
		if d.RiskFlags[i] != wantFlags[i] {
			t.Errorf("flag[%d] = %q, want %q", i, d.RiskFlags[i], wantFlags[i])
		}
	}
	if d.RecommendedAction != ActionNeedsReview {
		t.Errorf("action = %q", d.RecommendedAction)
	}
	if err := d.Validate(); err != nil {
		t.Errorf("normalized draft should validate: %v", err)
	}
}

func TestDraftValidate(t *testing.T) {
	if err := validDraft().Validate(); err != nil {
		t.Fatalf("valid draft rejected: %v", err)
	}
	bad := []struct {
		name   string
		mutate func(*UpdateDraft)
	}{
		{"empty commit", func(d *UpdateDraft) { d.CommitMessage = "" }},
		{"long subject", func(d *UpdateDraft) { d.CommitMessage = strings.Repeat("a", 121) }},
		{"control char", func(d *UpdateDraft) { d.CommitMessage = "feat: x\x00y" }},
		{"empty pr title", func(d *UpdateDraft) { d.PRTitle = "" }},
		{"multiline pr title", func(d *UpdateDraft) { d.PRTitle = "a\nb" }},
		{"long pr title", func(d *UpdateDraft) { d.PRTitle = strings.Repeat("a", 151) }},
		{"no bullets", func(d *UpdateDraft) { d.SummaryBullets = nil }},
		{"empty bullet", func(d *UpdateDraft) { d.SummaryBullets = []string{" "} }},
		{"long bullet", func(d *UpdateDraft) { d.SummaryBullets = []string{strings.Repeat("a", 241)} }},
		{"too many bullets", func(d *UpdateDraft) {
			d.SummaryBullets = make([]string, 11)
			for i := range d.SummaryBullets {
				d.SummaryBullets[i] = "b"
			}
		}},
		{"bad flag", func(d *UpdateDraft) { d.RiskFlags = []string{"not a flag!"} }},
		{"bad action", func(d *UpdateDraft) { d.RecommendedAction = "MAYBE" }},
	}
	for _, tc := range bad {
		d := validDraft()
		tc.mutate(&d)
		if err := d.Validate(); err == nil {
			t.Errorf("%s: expected validation error", tc.name)
		}
	}
}

func TestAddRiskFlagDedupes(t *testing.T) {
	d := validDraft()
	d.AddRiskFlag("CHECKS_FAILED")
	d.AddRiskFlag("CHECKS_FAILED")
	n := 0
	for _, f := range d.RiskFlags {
		if f == "CHECKS_FAILED" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("flag added %d times, want 1", n)
	}
}

func TestDraftJSONSchemaMatchesContract(t *testing.T) {
	var schemaDoc struct {
		Type       string   `json:"type"`
		Required   []string `json:"required"`
		Properties map[string]struct {
			Type string   `json:"type"`
			Enum []string `json:"enum"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(DraftJSONSchema), &schemaDoc); err != nil {
		t.Fatalf("DraftJSONSchema is not valid JSON: %v", err)
	}
	req := map[string]bool{}
	for _, r := range schemaDoc.Required {
		req[r] = true
	}
	for _, field := range []string{"commit_message", "pr_title", "summary_bullets", "risk_flags", "recommended_action"} {
		if !req[field] {
			t.Errorf("schema missing required field %q", field)
		}
		if _, ok := schemaDoc.Properties[field]; !ok {
			t.Errorf("schema missing property %q", field)
		}
	}
	enum := schemaDoc.Properties["recommended_action"].Enum
	want := []string{string(ActionReadyForApproval), string(ActionNeedsReview), string(ActionBlock)}
	if strings.Join(enum, ",") != strings.Join(want, ",") {
		t.Errorf("enum = %v, want %v", enum, want)
	}
}

func TestVerificationReportBlocking(t *testing.T) {
	skip := VerificationReport{CheckCommand: "", CheckPassed: true}
	if skip.Blocking() {
		t.Error("skipped checks must not block")
	}
	pass := VerificationReport{CheckCommand: "go test ./...", CheckPassed: true, CheckExitCode: 0}
	if pass.Blocking() {
		t.Error("passing report must not block")
	}
	fail := VerificationReport{CheckCommand: "go test ./...", CheckPassed: false, CheckExitCode: 2}
	if !fail.Blocking() {
		t.Error("failed checks must block")
	}
	if len(fail.BlockingReasons()) != 1 || !strings.Contains(fail.BlockingReasons()[0], "exit code 2") {
		t.Errorf("unexpected blocking reasons: %v", fail.BlockingReasons())
	}
	reason := "secrets detected"
	secret := VerificationReport{CheckCommand: "true", CheckPassed: true, BlockedReason: &reason}
	if !secret.Blocking() {
		t.Error("blocked_reason must block")
	}
	empty := ""
	if (VerificationReport{CheckCommand: "true", CheckPassed: true, BlockedReason: &empty}).Blocking() {
		t.Error("empty blocked_reason must not block")
	}
}

func TestValidateCommitMessage(t *testing.T) {
	good := []string{
		"feat(auth): add session refresh",
		"chore: update files\n\nLonger body line.\nSecond body line.",
		"fix: unicode ✓ ok",
	}
	for _, m := range good {
		if err := ValidateCommitMessage(m); err != nil {
			t.Errorf("ValidateCommitMessage(%q) = %v, want nil", m, err)
		}
	}
	bad := []string{
		"",
		"   ",
		strings.Repeat("x", 121),
		"feat: bad\x00null",
		"feat: x\x1b[31mansi",
	}
	for _, m := range bad {
		if err := ValidateCommitMessage(m); err == nil {
			t.Errorf("ValidateCommitMessage(%q) = nil, want error", m)
		}
	}
}
