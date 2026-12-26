package schema

import (
	"encoding/json"
	"strings"
	"testing"
)

func splitPayload() *DiffPayload {
	return &DiffPayload{
		Repo: "local/demo", Branch: "main", BaseRef: "HEAD", HeadSHA: "abc1234",
		Files: []DiffFile{
			{Path: "src/auth.go", Status: "M", Additions: 10, Deletions: 2},
			{Path: "src/auth_test.go", Status: "A", Additions: 8, Deletions: 0},
			{Path: "README.md", Status: "M", Additions: 1, Deletions: 0},
		},
	}
}

func TestAutoDecisionNormalize(t *testing.T) {
	d := AutoDecision{
		Verdict: " split ",
		Reason:  "  two features\nplus docs  ",
		Commits: []PlannedCommit{
			{Message: "  feat(auth): add guard  \r\n\r\nbody  ", Files: []string{" src/auth.go ", "src/auth.go", ""}},
			{Message: "test(auth): cover guard", Files: []string{"src/auth_test.go"}},
			{Message: "docs: note the guard", Files: []string{"README.md"}},
		},
	}
	d.Normalize()
	if d.Verdict != VerdictSplit {
		t.Errorf("verdict = %q", d.Verdict)
	}
	if d.Reason != "two features plus docs" {
		t.Errorf("reason = %q", d.Reason)
	}
	if d.Commits[0].Message != "feat(auth): add guard\n\nbody" {
		t.Errorf("message = %q", d.Commits[0].Message)
	}
	if len(d.Commits[0].Files) != 1 || d.Commits[0].Files[0] != "src/auth.go" {
		t.Errorf("files = %v", d.Commits[0].Files)
	}

	// WAIT drops any commits.
	w := AutoDecision{Verdict: "wait", Reason: "mid-edit", Commits: []PlannedCommit{{Message: "x", Files: []string{"a"}}}}
	w.Normalize()
	if w.Verdict != VerdictWait || len(w.Commits) != 0 {
		t.Errorf("wait normalize = %+v", w)
	}

	// COMMIT with several commits becomes SPLIT.
	c := AutoDecision{Verdict: "commit", Commits: []PlannedCommit{
		{Message: "feat: a", Files: []string{"a.go"}},
		{Message: "feat: b", Files: []string{"b.go"}},
	}}
	c.Normalize()
	if c.Verdict != VerdictSplit {
		t.Errorf("multi-commit COMMIT should normalize to SPLIT, got %q", c.Verdict)
	}

	// Long reason is truncated on rune boundaries.
	long := AutoDecision{Verdict: "wait", Reason: strings.Repeat("é", 300)}
	long.Normalize()
	if r := []rune(long.Reason); len(r) > 240 || !strings.HasPrefix(long.Reason, "éé") {
		t.Errorf("long reason not truncated cleanly: %d runes", len(r))
	}
}

func TestAutoDecisionValidate(t *testing.T) {
	p := splitPayload()

	wait := AutoDecision{Verdict: VerdictWait, Reason: "half done"}
	if err := wait.Validate(p); err != nil {
		t.Fatalf("WAIT rejected: %v", err)
	}

	commit := AutoDecision{Verdict: VerdictCommit, Reason: "one change", Commits: []PlannedCommit{
		{Message: "feat(auth): add guard", Files: []string{"src/auth.go", "src/auth_test.go", "README.md"}},
	}}
	if err := commit.Validate(p); err != nil {
		t.Fatalf("COMMIT rejected: %v", err)
	}

	split := AutoDecision{Verdict: VerdictSplit, Reason: "two changes", Commits: []PlannedCommit{
		{Message: "feat(auth): add guard", Files: []string{"src/auth.go", "src/auth_test.go"}},
		{Message: "docs: note the guard", Files: []string{"README.md"}},
	}}
	if err := split.Validate(p); err != nil {
		t.Fatalf("SPLIT rejected: %v", err)
	}

	bad := []struct {
		name string
		d    AutoDecision
		want string
	}{
		{"bad verdict", AutoDecision{Verdict: "YOLO"}, "not COMMIT, SPLIT or WAIT"},
		{"wait with commits", AutoDecision{Verdict: VerdictWait, Commits: []PlannedCommit{{Message: "feat: x", Files: []string{"src/auth.go"}}}}, "WAIT must not propose commits"},
		{"commit no commits", AutoDecision{Verdict: VerdictCommit}, "requires at least one commit"},
		{"commit two commits", AutoDecision{Verdict: VerdictCommit, Commits: []PlannedCommit{
			{Message: "feat: a", Files: []string{"src/auth.go"}},
			{Message: "feat: b", Files: []string{"src/auth_test.go"}},
		}}, "COMMIT requires exactly one commit"},
		{"split single commit", AutoDecision{Verdict: VerdictSplit, Commits: []PlannedCommit{
			{Message: "feat: a", Files: []string{"src/auth.go", "src/auth_test.go", "README.md"}},
		}}, "SPLIT requires at least two commits"},
		{"missing file", AutoDecision{Verdict: VerdictCommit, Commits: []PlannedCommit{
			{Message: "feat: a", Files: []string{"src/auth.go", "src/auth_test.go"}},
		}}, "not assigned"},
		{"unknown file", AutoDecision{Verdict: VerdictCommit, Commits: []PlannedCommit{
			{Message: "feat: a", Files: []string{"src/auth.go", "src/auth_test.go", "README.md", "nope.go"}},
		}}, "unknown file"},
		{"duplicate file", AutoDecision{Verdict: VerdictSplit, Commits: []PlannedCommit{
			{Message: "feat: a", Files: []string{"src/auth.go", "README.md"}},
			{Message: "feat: b", Files: []string{"src/auth.go", "src/auth_test.go"}},
		}}, "assigned to both"},
		{"empty message", AutoDecision{Verdict: VerdictCommit, Commits: []PlannedCommit{
			{Message: "  ", Files: []string{"src/auth.go", "src/auth_test.go", "README.md"}},
		}}, "commit message"},
		{"no files in commit", AutoDecision{Verdict: VerdictSplit, Commits: []PlannedCommit{
			{Message: "feat: a", Files: []string{}},
			{Message: "feat: b", Files: []string{"src/auth.go", "src/auth_test.go", "README.md"}},
		}}, "has no files"},
		{"too many commits", AutoDecision{Verdict: VerdictSplit, Commits: func() []PlannedCommit {
			out := make([]PlannedCommit, 9)
			for i := range out {
				out[i] = PlannedCommit{Message: "feat: x", Files: []string{"src/auth.go"}}
			}
			return out
		}()}, "too many planned commits"},
	}
	for _, tc := range bad {
		err := tc.d.Validate(p)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want substring %q", tc.name, err, tc.want)
		}
	}
}

func TestAutoDecisionJSONSchemaMatchesContract(t *testing.T) {
	var doc struct {
		Required   []string `json:"required"`
		Properties map[string]struct {
			Type string   `json:"type"`
			Enum []string `json:"enum"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(AutoDecisionJSONSchema), &doc); err != nil {
		t.Fatalf("schema invalid: %v", err)
	}
	if strings.Join(doc.Required, ",") != "verdict,reason,commits" {
		t.Errorf("required = %v", doc.Required)
	}
	enum := doc.Properties["verdict"].Enum
	if strings.Join(enum, ",") != "COMMIT,SPLIT,WAIT" {
		t.Errorf("verdict enum = %v", enum)
	}
	if doc.Properties["commits"].Type != "array" {
		t.Errorf("commits type = %q", doc.Properties["commits"].Type)
	}
}

func TestAllPayloadFiles(t *testing.T) {
	got := AllPayloadFiles(splitPayload())
	if strings.Join(got, ",") != "src/auth.go,src/auth_test.go,README.md" {
		t.Errorf("AllPayloadFiles = %v", got)
	}
}
