package summarize

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"git-assist/internal/config"
	"git-assist/internal/schema"
)

// Summarizer is the interface the pipeline depends on.
type Summarizer interface {
	Summarize(ctx context.Context, payload *schema.DiffPayload, report *schema.VerificationReport) (DraftResult, error)
	Close() error
}

// DraftResult is the summarizer output plus engine metadata.
type DraftResult struct {
	Draft          schema.UpdateDraft `json:"draft"`
	Engine         string             `json:"engine"`
	Fallback       bool               `json:"fallback"`
	FallbackReason string             `json:"fallback_reason,omitempty"`
}

// Service implements Summarizer with three modes:
//   - external OpenAI-compatible server (LLM_BASE_URL set)
//   - managed llama-server child process (default when binary + model exist)
//   - deterministic heuristic fallback (always available)
type Service struct {
	cfg    config.Config
	logger *slog.Logger
	client *ChatClient

	mu      sync.Mutex
	managed *ManagedServer
}

// NewService creates the summarizer service.
func NewService(cfg config.Config, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{cfg: cfg, logger: logger, client: NewChatClient(cfg.LLMMaxTokens)}
}

// Summarize produces a draft for the (already redacted) payload.
func (s *Service) Summarize(ctx context.Context, payload *schema.DiffPayload, report *schema.VerificationReport) (DraftResult, error) {
	prompt := BuildPrompt(payload, report, s.cfg.LLMPromptMaxBytes)

	if s.cfg.LLMMode == config.LLMModeHeuristic {
		d := HeuristicDraft(payload, report)
		ApplyPolicy(&d, payload, report, false)
		return DraftResult{Draft: d, Engine: "heuristic"}, nil
	}

	// External OpenAI-compatible server takes precedence when LLM_BASE_URL is set.
	if s.cfg.LLMBaseURL != "" {
		draft, err := s.runRemote(ctx, s.cfg.LLMBaseURL, prompt)
		if err == nil {
			ApplyPolicy(&draft, payload, report, false)
			return DraftResult{Draft: draft, Engine: "server:" + s.cfg.LLMBaseURL}, nil
		}
		if ctx.Err() != nil {
			return DraftResult{}, ctx.Err()
		}
		if s.cfg.LLMMode == config.LLMModeServer {
			return DraftResult{}, fmt.Errorf("summarizer server %s failed: %w", s.cfg.LLMBaseURL, err)
		}
		s.logger.Warn("external summarizer failed; using heuristic fallback", "err", err)
		return s.fallbackResult(payload, report, fmt.Sprintf("external server failed: %v", err)), nil
	}

	// Managed llama-server child process.
	ms, err := s.ensureManaged(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return DraftResult{}, ctx.Err()
		}
		s.logger.Warn("managed llama-server unavailable; using heuristic fallback", "err", err)
		return s.fallbackResult(payload, report, err.Error()), nil
	}
	draft, err := s.runRemote(ctx, ms.BaseURL()+"/v1", prompt)
	if err == nil {
		ApplyPolicy(&draft, payload, report, false)
		return DraftResult{Draft: draft, Engine: "llama-server"}, nil
	}
	if ctx.Err() != nil {
		return DraftResult{}, ctx.Err()
	}
	s.logger.Warn("llama-server summarization failed; using heuristic fallback", "err", err)
	return s.fallbackResult(payload, report, fmt.Sprintf("llama-server failed: %v", err)), nil
}

func (s *Service) fallbackResult(payload *schema.DiffPayload, report *schema.VerificationReport, reason string) DraftResult {
	d := HeuristicDraft(payload, report)
	ApplyPolicy(&d, payload, report, true)
	if len(reason) > 240 {
		reason = reason[:240]
	}
	s.logger.Info("heuristic summary used", "fallback", true, "reason", reason)
	return DraftResult{Draft: d, Engine: "heuristic", Fallback: true, FallbackReason: reason}
}

// runRemote calls the model with one repair retry if the output fails JSON or
// semantic validation.
func (s *Service) runRemote(ctx context.Context, baseURL string, prompt Prompt) (schema.UpdateDraft, error) {
	actx, cancel := context.WithTimeout(ctx, s.cfg.LLMTimeout)
	defer cancel()

	messages := prompt.Messages()
	content, err := s.client.ChatDraft(actx, baseURL, s.cfg.LLMModel, messages)
	if err != nil {
		return schema.UpdateDraft{}, err
	}
	draft, verr := parseDraft(content)
	if verr == nil {
		return draft, nil
	}
	// One repair attempt: feed the validation error back.
	messages = append(messages,
		ChatMessage{Role: "assistant", Content: content},
		ChatMessage{Role: "user", Content: "Your previous reply was rejected: " + verr.Error() + ". Reply again with corrected JSON only."},
	)
	content, err = s.client.ChatDraft(actx, baseURL, s.cfg.LLMModel, messages)
	if err != nil {
		return schema.UpdateDraft{}, err
	}
	draft, verr = parseDraft(content)
	if verr != nil {
		return schema.UpdateDraft{}, fmt.Errorf("invalid draft after repair attempt: %w", verr)
	}
	return draft, nil
}

// Close stops any managed llama-server process.
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.managed != nil {
		s.managed.Stop()
		s.managed = nil
	}
	return nil
}

func (s *Service) ensureManaged(ctx context.Context) (*ManagedServer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.managed != nil {
		if s.managed.Running() {
			return s.managed, nil
		}
		s.managed.Stop()
		s.managed = nil
	}
	bin := ResolveServerBin(s.cfg)
	model := ResolveModelPath(s.cfg)
	if bin == "" || model == "" {
		return nil, fmt.Errorf("local LLM not set up (llama-server: %q, model: %q); run `update-assistant llm setup` or set LLM_BASE_URL", bin, model)
	}
	ms := &ManagedServer{
		Bin:       bin,
		ModelPath: model,
		Alias:     s.cfg.LLMModel,
		CtxSize:   s.cfg.LLMContextSize,
		LogPath:   filepath.Join(s.cfg.DataDir, "logs", "llama-server.log"),
		Logger:    s.logger,
	}
	if err := ms.Start(ctx); err != nil {
		return nil, err
	}
	s.managed = ms
	return ms, nil
}

var fenceRe = regexp.MustCompile("(?s)^```[a-zA-Z0-9_-]*\\s*\\n?(.*?)\\n?```\\s*$")

// parseDraft decodes, normalizes and validates model output.
func parseDraft(content string) (schema.UpdateDraft, error) {
	s := strings.TrimSpace(content)
	if m := fenceRe.FindStringSubmatch(s); m != nil {
		s = strings.TrimSpace(m[1])
	}
	var d schema.UpdateDraft
	if err := json.Unmarshal([]byte(s), &d); err != nil {
		return d, fmt.Errorf("invalid JSON: %v", err)
	}
	d.Normalize()
	if err := d.Validate(); err != nil {
		return d, err
	}
	return d, nil
}

// ApplyPolicy layers deterministic safety rules over a draft. The model's
// recommended_action and risk_flags are advisory; checks/secrets/truncation
// flags and escalation are derived here from the verification report.
func ApplyPolicy(d *schema.UpdateDraft, payload *schema.DiffPayload, report *schema.VerificationReport, fallback bool) {
	if d.SummaryBullets == nil {
		d.SummaryBullets = []string{}
	}
	if d.RiskFlags == nil {
		d.RiskFlags = []string{}
	}
	escalate := false
	if fallback {
		d.AddRiskFlag(schema.FlagFallbackSummary)
		escalate = true
	}
	if payload != nil && payload.Truncated {
		d.AddRiskFlag(schema.FlagDiffTruncated)
	}
	if report != nil {
		if report.CheckSkipped() {
			d.AddRiskFlag(schema.FlagNoCheckConfigured)
		}
		if !report.CheckSkipped() && !report.CheckPassed {
			d.AddRiskFlag(schema.FlagChecksFailed)
			escalate = true
		}
		if report.SecretsFound > 0 {
			d.AddRiskFlag(schema.FlagSecretsRedacted)
			d.RecommendedAction = schema.ActionBlock
		}
		if report.BlockedReason != nil && strings.Contains(*report.BlockedReason, "protected path") {
			d.AddRiskFlag(schema.FlagProtectedPath)
			escalate = true
		}
	}
	if escalate && d.RecommendedAction == schema.ActionReadyForApproval {
		d.RecommendedAction = schema.ActionNeedsReview
	}
}
