// Package schema holds the JSON contracts shared by the pipeline, the
// database, the CLI and the HTTP API.
package schema

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// ---------------------------------------------------------------------------
// Diff payload
// ---------------------------------------------------------------------------

// DiffFile is one reviewable file change.
type DiffFile struct {
	Path      string `json:"path"`
	Status    string `json:"status"` // A, M, D, T (renames are normalized to D + A)
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Patch     string `json:"patch"`
}

// DiffPayload is the redacted, noise-filtered diff handed to the summarizer.
type DiffPayload struct {
	Repo      string     `json:"repo"`
	Branch    string     `json:"branch"`
	BaseRef   string     `json:"base_ref"`
	HeadSHA   string     `json:"head_sha"`
	Files     []DiffFile `json:"files"`
	Truncated bool       `json:"truncated"`
}

// Stats returns file count, total additions and total deletions.
func (p DiffPayload) Stats() (files, additions, deletions int) {
	for _, f := range p.Files {
		additions += f.Additions
		deletions += f.Deletions
	}
	return len(p.Files), additions, deletions
}

// Validate checks the structural invariants of a diff payload.
func (p DiffPayload) Validate() error {
	if p.Repo == "" {
		return fmt.Errorf("diff payload: repo is required")
	}
	if p.Branch == "" {
		return fmt.Errorf("diff payload: branch is required")
	}
	if p.BaseRef == "" {
		return fmt.Errorf("diff payload: base_ref is required")
	}
	if p.HeadSHA == "" {
		return fmt.Errorf("diff payload: head_sha is required")
	}
	if len(p.Files) == 0 {
		return fmt.Errorf("diff payload: at least one file is required")
	}
	for i, f := range p.Files {
		if f.Path == "" {
			return fmt.Errorf("diff payload: files[%d] has empty path", i)
		}
		if len(f.Status) != 1 {
			return fmt.Errorf("diff payload: file %q has invalid status %q", f.Path, f.Status)
		}
		if f.Additions < 0 || f.Deletions < 0 {
			return fmt.Errorf("diff payload: file %q has negative line counts", f.Path)
		}
	}
	return nil
}

// Fingerprint returns a deterministic hash of the payload content (files,
// patches, refs). It is computed on the raw payload before redaction so that
// drift detection notices even changed secret values; only the hash is stored.
func Fingerprint(p *DiffPayload) string {
	type fp struct {
		Branch    string     `json:"branch"`
		BaseRef   string     `json:"base_ref"`
		HeadSHA   string     `json:"head_sha"`
		Truncated bool       `json:"truncated"`
		Files     []DiffFile `json:"files"`
	}
	b, _ := json.Marshal(fp{
		Branch:    p.Branch,
		BaseRef:   p.BaseRef,
		HeadSHA:   p.HeadSHA,
		Truncated: p.Truncated,
		Files:     p.Files,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ---------------------------------------------------------------------------
// Verification report (checks + secret scan)
// ---------------------------------------------------------------------------

// VerificationReport is the deterministic safety result for one run.
type VerificationReport struct {
	CheckCommand  string   `json:"check_command"`
	CheckPassed   bool     `json:"check_passed"`
	CheckExitCode int      `json:"check_exit_code"`
	CheckLogTail  string   `json:"check_log_tail"`
	SecretsFound  int      `json:"secrets_found"`
	RedactedPaths []string `json:"redacted_paths"`
	BlockedReason *string  `json:"blocked_reason"`
}

// Blocking reports whether this report must block commit/push unless an
// explicit force override is recorded.
func (v VerificationReport) Blocking() bool {
	return (!v.CheckSkipped() && !v.CheckPassed) ||
		(v.BlockedReason != nil && strings.TrimSpace(*v.BlockedReason) != "")
}

// CheckSkipped reports whether no check command was configured.
func (v VerificationReport) CheckSkipped() bool {
	return strings.TrimSpace(v.CheckCommand) == ""
}

// BlockingReasons lists human readable reasons why the run is blocked.
func (v VerificationReport) BlockingReasons() []string {
	var reasons []string
	if !v.CheckSkipped() && !v.CheckPassed {
		reasons = append(reasons, fmt.Sprintf("checks failed (exit code %d): %s", v.CheckExitCode, v.CheckCommand))
	}
	if v.BlockedReason != nil && strings.TrimSpace(*v.BlockedReason) != "" {
		reasons = append(reasons, *v.BlockedReason)
	}
	return reasons
}

// BlockedReasonString returns the blocked reason or "" when none is set.
func (v VerificationReport) BlockedReasonString() string {
	if v.BlockedReason == nil {
		return ""
	}
	return *v.BlockedReason
}

// ---------------------------------------------------------------------------
// Gemini-style structured output contract -> UpdateDraft (llama.cpp JSON schema)
// ---------------------------------------------------------------------------

// RecommendedAction is the summarizer's advisory verdict. The pipeline never
// auto-approves based on it; it is displayed to the human approver.
type RecommendedAction string

const (
	ActionReadyForApproval RecommendedAction = "READY_FOR_APPROVAL"
	ActionNeedsReview      RecommendedAction = "NEEDS_REVIEW"
	ActionBlock            RecommendedAction = "BLOCK"
)

// Deterministic risk flags added by the pipeline (not trusted to the model).
const (
	FlagFallbackSummary   = "FALLBACK_SUMMARY"
	FlagSecretsRedacted   = "SECRETS_REDACTED"
	FlagChecksFailed      = "CHECKS_FAILED"
	FlagDiffTruncated     = "DIFF_TRUNCATED"
	FlagProtectedPath     = "PROTECTED_PATH_CHANGED"
	FlagNoCheckConfigured = "NO_CHECK_CONFIGURED"
)

// UpdateDraft is the structured summary produced by the local LLM (or the
// deterministic heuristic fallback).
type UpdateDraft struct {
	CommitMessage     string            `json:"commit_message"`
	PRTitle           string            `json:"pr_title"`
	SummaryBullets    []string          `json:"summary_bullets"`
	RiskFlags         []string          `json:"risk_flags"`
	RecommendedAction RecommendedAction `json:"recommended_action"`
}

// DraftJSONSchema is the JSON schema sent to llama-server as
// response_format.json_schema so generation is grammar-constrained.
const DraftJSONSchema = `{
  "type": "object",
  "properties": {
    "commit_message": {"type": "string", "description": "Conventional commit message. Subject line at most 72 chars, optionally followed by a blank line and a short body."},
    "pr_title": {"type": "string", "description": "Short pull request title, max 80 chars."},
    "summary_bullets": {"type": "array", "items": {"type": "string"}, "description": "2 to 4 short plain sentences describing the change."},
    "risk_flags": {"type": "array", "items": {"type": "string"}, "description": "Short UPPER_SNAKE_CASE risk tags such as SCHEMA_CHANGE, DEPENDENCY_UPDATE, TESTS_MISSING. Empty when none."},
    "recommended_action": {"type": "string", "enum": ["READY_FOR_APPROVAL", "NEEDS_REVIEW", "BLOCK"]}
  },
  "required": ["commit_message", "pr_title", "summary_bullets", "risk_flags", "recommended_action"],
  "additionalProperties": false
}`

var (
	riskFlagRe = regexp.MustCompile(`^[A-Z0-9][A-Z0-9_\-]{0,39}$`)
	// Control characters except newline and tab are rejected in messages.
	ctrlRe = regexp.MustCompile(`[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]`)
)

// Normalize trims whitespace, drops empty bullets/flags and de-duplicates
// flags while preserving order.
func (d *UpdateDraft) Normalize() {
	d.CommitMessage = trimMessageLines(strings.ReplaceAll(d.CommitMessage, "\r\n", "\n"))
	d.PRTitle = strings.TrimSpace(strings.ReplaceAll(d.PRTitle, "\r\n", "\n"))
	d.RecommendedAction = RecommendedAction(strings.ToUpper(strings.TrimSpace(string(d.RecommendedAction))))

	bullets := make([]string, 0, len(d.SummaryBullets))
	for _, b := range d.SummaryBullets {
		b = strings.TrimSpace(b)
		b = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(b, "-"), "*"))
		if b != "" {
			bullets = append(bullets, b)
		}
	}
	d.SummaryBullets = bullets

	flags := make([]string, 0, len(d.RiskFlags))
	seen := map[string]bool{}
	for _, f := range d.RiskFlags {
		f = strings.ToUpper(strings.TrimSpace(f))
		f = strings.ReplaceAll(f, " ", "_")
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		flags = append(flags, f)
	}
	d.RiskFlags = flags
}

// trimMessageLines trims trailing spaces/tabs on every line (like git's
// default commit-message cleanup) and outer whitespace.
func trimMessageLines(s string) string {
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// AddRiskFlag appends flag unless already present.
func (d *UpdateDraft) AddRiskFlag(flag string) {
	for _, f := range d.RiskFlags {
		if f == flag {
			return
		}
	}
	d.RiskFlags = append(d.RiskFlags, flag)
}

// Validate enforces the human-facing limits of a draft.
func (d UpdateDraft) Validate() error {
	if d.CommitMessage == "" {
		return fmt.Errorf("commit_message is empty")
	}
	if len(d.CommitMessage) > 800 {
		return fmt.Errorf("commit_message too long (%d chars, max 800)", len(d.CommitMessage))
	}
	if ctrlRe.MatchString(d.CommitMessage) {
		return fmt.Errorf("commit_message contains control characters")
	}
	subject := strings.SplitN(d.CommitMessage, "\n", 2)[0]
	if strings.TrimSpace(subject) == "" {
		return fmt.Errorf("commit_message subject line is empty")
	}
	if len(subject) > 120 {
		return fmt.Errorf("commit_message subject too long (%d chars, max 120)", len(subject))
	}
	if d.PRTitle == "" {
		return fmt.Errorf("pr_title is empty")
	}
	if len(d.PRTitle) > 150 {
		return fmt.Errorf("pr_title too long (%d chars, max 150)", len(d.PRTitle))
	}
	if strings.Contains(d.PRTitle, "\n") {
		return fmt.Errorf("pr_title must be a single line")
	}
	if ctrlRe.MatchString(d.PRTitle) {
		return fmt.Errorf("pr_title contains control characters")
	}
	if len(d.SummaryBullets) < 1 {
		return fmt.Errorf("summary_bullets must contain at least one bullet")
	}
	if len(d.SummaryBullets) > 10 {
		return fmt.Errorf("summary_bullets has too many entries (%d, max 10)", len(d.SummaryBullets))
	}
	for i, b := range d.SummaryBullets {
		if strings.TrimSpace(b) == "" {
			return fmt.Errorf("summary_bullets[%d] is empty", i)
		}
		if len(b) > 240 {
			return fmt.Errorf("summary_bullets[%d] too long (%d chars, max 240)", i, len(b))
		}
		if ctrlRe.MatchString(b) {
			return fmt.Errorf("summary_bullets[%d] contains control characters", i)
		}
	}
	if len(d.RiskFlags) > 12 {
		return fmt.Errorf("risk_flags has too many entries (%d, max 12)", len(d.RiskFlags))
	}
	for i, f := range d.RiskFlags {
		if !riskFlagRe.MatchString(f) {
			return fmt.Errorf("risk_flags[%d] %q is not UPPER_SNAKE_CASE", i, f)
		}
	}
	switch d.RecommendedAction {
	case ActionReadyForApproval, ActionNeedsReview, ActionBlock:
	default:
		return fmt.Errorf("recommended_action %q is not one of READY_FOR_APPROVAL, NEEDS_REVIEW, BLOCK", d.RecommendedAction)
	}
	return nil
}

// ValidateCommitMessage checks a human-edited commit message.
func ValidateCommitMessage(msg string) error {
	msg = strings.TrimSpace(strings.ReplaceAll(msg, "\r\n", "\n"))
	if msg == "" {
		return fmt.Errorf("commit message must not be empty")
	}
	if len(msg) > 800 {
		return fmt.Errorf("commit message too long (%d chars, max 800)", len(msg))
	}
	if ctrlRe.MatchString(msg) {
		return fmt.Errorf("commit message contains control characters")
	}
	subject := strings.SplitN(msg, "\n", 2)[0]
	if strings.TrimSpace(subject) == "" {
		return fmt.Errorf("commit message subject line must not be empty")
	}
	if len(subject) > 120 {
		return fmt.Errorf("commit message subject too long (%d chars, max 120)", len(subject))
	}
	for _, r := range msg {
		if !unicode.IsPrint(r) && r != '\n' && r != '\t' {
			return fmt.Errorf("commit message contains non-printable characters")
		}
	}
	return nil
}
