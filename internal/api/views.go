package api

import (
	"encoding/json"
	"strings"

	"git-assist/internal/store"
)

// runDTO is the JSON representation of a run.
type runDTO struct {
	ID                 string               `json:"id"`
	Status             store.Status         `json:"status"`
	RepoPath           string               `json:"repo_path"`
	Branch             string               `json:"branch"`
	Staged             bool                 `json:"staged"`
	IdempotencyKey     string               `json:"idempotency_key,omitempty"`
	CreatedAt          string               `json:"created_at"`
	UpdatedAt          string               `json:"updated_at"`
	Diff               json.RawMessage       `json:"diff,omitempty"`
	Verification       json.RawMessage       `json:"verification,omitempty"`
	Draft              json.RawMessage       `json:"draft,omitempty"`
	FinalCommitMessage *string               `json:"final_commit_message"`
	CommitSHA          *string              `json:"commit_sha"`
	PRURL              *string              `json:"pr_url"`
	ErrorMessage       *string              `json:"error_message"`
	Events             []store.ApprovalEvent `json:"events,omitempty"`
	AlreadyDone        *bool                `json:"already_done,omitempty"`
}

func rawOrNull(s string) json.RawMessage {
	s = strings.TrimSpace(s)
	if s == "" || s == "null" {
		return nil
	}
	return json.RawMessage(s)
}

// buildRunDTO serializes a run. With detail=true it includes the full diff,
// verification report, draft and approval events; list responses omit the
// heavy fields.
func buildRunDTO(run *store.Run, events []store.ApprovalEvent, detail bool) runDTO {
	dto := runDTO{
		ID:                 run.ID,
		Status:             run.Status,
		RepoPath:           run.RepoPath,
		Branch:             run.Branch,
		Staged:             run.Staged,
		IdempotencyKey:     run.IdempotencyKey,
		CreatedAt:          run.CreatedAt,
		UpdatedAt:          run.UpdatedAt,
		FinalCommitMessage: run.FinalCommitMessage,
		CommitSHA:          run.CommitSHA,
		PRURL:              run.PRURL,
		ErrorMessage:       run.ErrorMessage,
	}
	if detail {
		dto.Diff = rawOrNull(run.DiffJSON)
		dto.Verification = rawOrNull(run.VerificationJSON)
		dto.Draft = rawOrNull(run.DraftJSON)
		if events == nil {
			events = []store.ApprovalEvent{}
		}
		dto.Events = events
	}
	return dto
}

// ---------------------------------------------------------------------------
// Dashboard view models
// ---------------------------------------------------------------------------

type indexView struct {
	Pending            []runView
	History            []runView
	AllowForceOverride bool
	GeneratedAt        string
}

type fileView struct {
	Path      string
	Status    string
	Additions int
	Deletions int
	Patch     string
}

type checkView struct {
	Command  string
	Passed   bool
	Skipped  bool
	ExitCode int
	LogTail  string
}

type eventView struct {
	Action    string
	Label     string
	Actor     string
	Note      string
	CreatedAt string
}

type runView struct {
	ID              string
	Status          string
	StatusClass     string
	RepoPath        string
	RepoName        string
	Branch          string
	CreatedAt       string
	UpdatedAt       string
	Staged          bool
	Files           []fileView
	FilesCount      int
	Additions       int
	Deletions       int
	Truncated       bool
	Check           checkView
	SecretsFound    int
	RedactedPaths   []string
	BlockedReason   string
	Blocking        bool
	BlockingReasons []string
	DraftAvailable  bool
	CommitMessage   string
	PRTitle         string
	SummaryBullets  []string
	RiskFlags       []string
	Recommended     string
	RecommendedCls  string
	CommitSHA       string
	PRURL           string
	ErrorMessage    string
	FinalMessage    string
	Events          []eventView
	// UI helpers
	IsPending     bool
	CanOverride   bool // blocking && AllowForceOverride
	IsCommitted   bool
	IsRejected    bool
	IsFailed      bool
}

func statusClass(s string) string {
	switch s {
	case "PENDING_APPROVAL":
		return "pending"
	case "APPROVED", "EDITED":
		return "approved"
	case "COMMITTED":
		return "committed"
	case "REJECTED":
		return "rejected"
	case "FAILED":
		return "failed"
	default:
		return "neutral"
	}
}

func recommendedClass(a string) string {
	switch a {
	case "READY_FOR_APPROVAL":
		return "ready"
	case "NEEDS_REVIEW":
		return "review"
	case "BLOCK":
		return "block"
	default:
		return "neutral"
	}
}

func buildRunView(run *store.Run, events []store.ApprovalEvent, allowOverride bool) runView {
	v := runView{
		ID:          run.ID,
		Status:      string(run.Status),
		StatusClass: statusClass(string(run.Status)),
		RepoPath:    run.RepoPath,
		RepoName:    run.RepoPath,
		Branch:      run.Branch,
		CreatedAt:   run.CreatedAt,
		UpdatedAt:   run.UpdatedAt,
		Staged:      run.Staged,
		// initialized slices so templates range safely
		Files:           []fileView{},
		RedactedPaths:   []string{},
		BlockingReasons: []string{},
		SummaryBullets:  []string{},
		RiskFlags:       []string{},
		IsPending:       run.Status == store.StatusPendingApproval,
		IsCommitted:     run.Status == store.StatusCommitted,
		IsRejected:      run.Status == store.StatusRejected,
		IsFailed:        run.Status == store.StatusFailed,
	}
	if run.FinalCommitMessage != nil {
		v.FinalMessage = *run.FinalCommitMessage
	}
	if run.CommitSHA != nil {
		v.CommitSHA = *run.CommitSHA
	}
	if run.PRURL != nil {
		v.PRURL = *run.PRURL
	}
	if run.ErrorMessage != nil {
		v.ErrorMessage = *run.ErrorMessage
	}

	if p, err := run.DiffPayload(); err == nil && p != nil {
		v.FilesCount, v.Additions, v.Deletions = p.Stats()
		v.Truncated = p.Truncated
		for _, f := range p.Files {
			v.Files = append(v.Files, fileView{Path: f.Path, Status: f.Status, Additions: f.Additions, Deletions: f.Deletions, Patch: f.Patch})
		}
	}
	if r, err := run.Verification(); err == nil && r != nil {
		v.Check = checkView{
			Command:  r.CheckCommand,
			Passed:   r.CheckPassed,
			Skipped:  r.CheckSkipped(),
			ExitCode: r.CheckExitCode,
			LogTail:  r.CheckLogTail,
		}
		v.SecretsFound = r.SecretsFound
		if r.RedactedPaths != nil {
			v.RedactedPaths = r.RedactedPaths
		}
		v.BlockedReason = r.BlockedReasonString()
		v.Blocking = r.Blocking()
		v.BlockingReasons = r.BlockingReasons()
	}
	if d, err := run.Draft(); err == nil && d != nil {
		v.DraftAvailable = true
		v.CommitMessage = d.CommitMessage
		v.PRTitle = d.PRTitle
		v.SummaryBullets = d.SummaryBullets
		v.RiskFlags = d.RiskFlags
		v.Recommended = string(d.RecommendedAction)
		v.RecommendedCls = recommendedClass(v.Recommended)
	}
	v.CanOverride = v.Blocking && allowOverride
	for _, e := range events {
		ev := eventView{
			Action:    e.Action,
			Label:     strings.ReplaceAll(e.Action, "_", " "),
			Actor:     e.Actor,
			CreatedAt: e.CreatedAt,
		}
		if e.Note != nil {
			ev.Note = *e.Note
		}
		v.Events = append(v.Events, ev)
	}
	return v
}
