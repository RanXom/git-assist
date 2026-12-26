package schema

import (
	"fmt"
	"strings"
)

// AutoVerdict is the autopilot's decision about uncommitted changes.
type AutoVerdict string

const (
	// VerdictCommit: the changes form one complete logical change.
	VerdictCommit AutoVerdict = "COMMIT"
	// VerdictSplit: the changes contain multiple independent changes and must
	// be partitioned into separate commits.
	VerdictSplit AutoVerdict = "SPLIT"
	// VerdictWait: the changes look incomplete / mid-edit; commit nothing.
	VerdictWait AutoVerdict = "WAIT"
)

// PlannedCommit is one commit proposed by the autopilot planner.
type PlannedCommit struct {
	Message string   `json:"message"`
	Files   []string `json:"files"`
}

// AutoDecision is the schema-constrained output of the autopilot planner.
type AutoDecision struct {
	Verdict AutoVerdict     `json:"verdict"`
	Reason  string          `json:"reason"`
	Commits []PlannedCommit `json:"commits"`
}

// AutoDecisionJSONSchema constrains llama-server generation for autopilot
// decisions.
const AutoDecisionJSONSchema = `{
  "type": "object",
  "properties": {
    "verdict": {"type": "string", "enum": ["COMMIT", "SPLIT", "WAIT"], "description": "COMMIT: one complete change. SPLIT: several independent changes. WAIT: work looks unfinished."},
    "reason": {"type": "string", "description": "A very short sentence (under 15 words) explaining the verdict."},
    "commits": {
      "type": "array",
      "description": "Empty for WAIT. One commit containing every changed file for COMMIT. For SPLIT, one commit per independent change covering all changed files.",
      "items": {
        "type": "object",
        "properties": {
          "message": {"type": "string", "description": "Conventional commit message of the form type(scope): imperative summary. Subject at most 72 chars."},
          "files": {"type": "array", "items": {"type": "string"}, "description": "Repository-relative paths from the changed-files list."}
        },
        "required": ["message", "files"],
        "additionalProperties": false
      }
    }
  },
  "required": ["verdict", "reason", "commits"],
  "additionalProperties": false
}`

// Normalize cleans up the decision: uppercase verdict, trimmed reason, cleaned
// messages, de-duplicated file lists. WAIT drops any proposed commits; a
// COMMIT carrying several commits is treated as SPLIT.
func (d *AutoDecision) Normalize() {
	d.Verdict = AutoVerdict(strings.ToUpper(strings.TrimSpace(string(d.Verdict))))
	d.Reason = strings.ReplaceAll(strings.TrimSpace(d.Reason), "\n", " ")
	if r := []rune(d.Reason); len(r) > 240 {
		d.Reason = strings.TrimSpace(string(r[:240]))
	}
	for i := range d.Commits {
		d.Commits[i].Message = trimMessageLines(strings.ReplaceAll(d.Commits[i].Message, "\r\n", "\n"))
		seen := map[string]bool{}
		files := make([]string, 0, len(d.Commits[i].Files))
		for _, f := range d.Commits[i].Files {
			f = strings.TrimSpace(f)
			if f == "" || seen[f] {
				continue
			}
			seen[f] = true
			files = append(files, f)
		}
		d.Commits[i].Files = files
	}
	switch d.Verdict {
	case VerdictWait:
		d.Commits = nil
	case VerdictCommit:
		if len(d.Commits) > 1 {
			d.Verdict = VerdictSplit
		}
	}
}

// Validate checks the decision against the payload's file set: COMMIT must be
// exactly one commit covering every file; SPLIT must partition every file into
// two or more commits, with no file assigned twice and no unknown files.
func (d AutoDecision) Validate(p *DiffPayload) error {
	switch d.Verdict {
	case VerdictWait:
		if len(d.Commits) != 0 {
			return fmt.Errorf("WAIT must not propose commits")
		}
		return nil
	case VerdictCommit, VerdictSplit:
	default:
		return fmt.Errorf("verdict %q is not COMMIT, SPLIT or WAIT", d.Verdict)
	}
	if len(d.Commits) == 0 {
		return fmt.Errorf("verdict %s requires at least one commit", d.Verdict)
	}
	if len(d.Commits) > 8 {
		return fmt.Errorf("too many planned commits (%d, max 8)", len(d.Commits))
	}
	if d.Verdict == VerdictCommit && len(d.Commits) != 1 {
		return fmt.Errorf("COMMIT requires exactly one commit")
	}
	if d.Verdict == VerdictSplit && len(d.Commits) < 2 {
		return fmt.Errorf("SPLIT requires at least two commits")
	}

	valid := map[string]bool{}
	if p != nil {
		for _, f := range p.Files {
			valid[f.Path] = true
		}
	}
	assigned := map[string]int{}
	for i, c := range d.Commits {
		if err := ValidateCommitMessage(c.Message); err != nil {
			return fmt.Errorf("commits[%d].message: %v", i, err)
		}
		if len(c.Files) == 0 {
			return fmt.Errorf("commits[%d] has no files", i)
		}
		for _, f := range c.Files {
			if p != nil && !valid[f] {
				return fmt.Errorf("commits[%d] references unknown file %q", i, f)
			}
			if prev, dup := assigned[f]; dup {
				return fmt.Errorf("file %q is assigned to both commits[%d] and commits[%d]", f, prev, i)
			}
			assigned[f] = i
		}
	}
	if p != nil {
		var missing []string
		for _, f := range p.Files {
			if _, ok := assigned[f.Path]; !ok {
				missing = append(missing, f.Path)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("files not assigned to any commit: %s", strings.Join(missing, ", "))
		}
	}
	return nil
}

// AllPayloadFiles returns the payload's paths in order (helper for planners).
func AllPayloadFiles(p *DiffPayload) []string {
	out := make([]string, 0, len(p.Files))
	for _, f := range p.Files {
		out = append(out, f.Path)
	}
	return out
}
