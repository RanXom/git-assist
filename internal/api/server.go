// Package api serves the JSON endpoints and the server-rendered approval
// dashboard. Everything is embedded in the binary (no external assets).
package api

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"git-assist/internal/auth"
	"git-assist/internal/autopilot"
	"git-assist/internal/pipeline"
	"git-assist/internal/store"
)

// AutopilotControl is implemented by *autopilot.Controller. It is nil when the
// server was started without --watch-repo.
type AutopilotControl interface {
	Status(ctx context.Context) (*autopilot.Status, error)
	Cycle(ctx context.Context) (*autopilot.Result, error)
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
}

//go:embed templates/*.html static/*
var assets embed.FS

const (
	sessionCookieName = "ga_session"
	maxBodyBytes      = 1 << 20
)

// Server is the HTTP handler for the API and dashboard.
type Server struct {
	pipe    *pipeline.Pipeline
	logger  *slog.Logger
	session *auth.Session
	tpl     *template.Template
	auto    AutopilotControl
	handler http.Handler
}

// NewServer builds the API server around a pipeline. auto may be nil (manual
// mode only); pass a controller to enable the autopilot endpoints and panel.
func NewServer(pipe *pipeline.Pipeline, logger *slog.Logger, auto AutopilotControl) (*Server, error) {
	if logger == nil {
		logger = slog.Default()
	}
	funcs := template.FuncMap{
		"shortSHA": func(s string) string {
			if len(s) > 7 {
				return s[:7]
			}
			return s
		},
		"firstLine": func(s string) string {
			if i := strings.IndexByte(s, '\n'); i >= 0 {
				return s[:i]
			}
			return s
		},
	}
	tpl, err := template.New("approvals.html").Funcs(funcs).ParseFS(assets, "templates/*.html")
	if err != nil {
		return nil, fmt.Errorf("parse templates: %w", err)
	}
	s := &Server{
		pipe:    pipe,
		logger:  logger,
		session: auth.NewSession(pipe.Config().SessionSecret),
		tpl:     tpl,
		auto:    auto,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("POST /runs/prepare", s.handlePrepare)
	mux.HandleFunc("GET /runs", s.handleListRuns)
	mux.HandleFunc("GET /runs/{run_id}", s.handleGetRun)
	mux.HandleFunc("POST /runs/{run_id}/approve", s.handleApprove)
	mux.HandleFunc("POST /runs/{run_id}/reject", s.handleReject)
	mux.HandleFunc("GET /autopilot", s.handleAutopilotStatus)
	mux.HandleFunc("POST /autopilot/tick", s.handleAutopilotTick)
	mux.HandleFunc("POST /autopilot/pause", s.handleAutopilotPause)
	mux.HandleFunc("POST /autopilot/resume", s.handleAutopilotResume)
	mux.HandleFunc("GET /", s.handleIndex)

	staticFS, err := fs.Sub(assets, "static")
	if err != nil {
		return nil, fmt.Errorf("static assets: %w", err)
	}
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(staticFS)))

	s.handler = logRequests(mux, logger)
	return s, nil
}

// Handler returns the root http.Handler.
func (s *Server) Handler() http.Handler { return s.handler }

// ---------------------------------------------------------------------------
// Middleware / helpers
// ---------------------------------------------------------------------------

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func logRequests(next http.Handler, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		logger.Info("http", "method", r.Method, "path", r.URL.Path, "status", rec.status, "duration_ms", time.Since(start).Milliseconds())
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": code, "message": msg})
}

func requireJSON(w http.ResponseWriter, r *http.Request) bool {
	ct := r.Header.Get("Content-Type")
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil || mt != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return false
	}
	return true
}

func decodeBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func (s *Server) mapError(w http.ResponseWriter, r *http.Request, err error) {
	var blocked *pipeline.BlockedError
	var inv *store.InvalidStateError
	switch {
	case errors.Is(err, store.ErrRunNotFound):
		writeError(w, http.StatusNotFound, "not_found", "run not found")
	case errors.As(err, &blocked):
		writeError(w, http.StatusConflict, "blocked",
			blocked.Error()+" — pass force_override=true to approve anyway (if ALLOW_FORCE_OVERRIDE=true)")
	case errors.Is(err, pipeline.ErrForceOverrideDisabled):
		writeError(w, http.StatusConflict, "force_override_disabled", err.Error())
	case errors.Is(err, pipeline.ErrExecutionInProgress):
		writeError(w, http.StatusConflict, "execution_in_progress", "run execution is already in progress")
	case errors.Is(err, pipeline.ErrWorkingTreeChanged):
		writeError(w, http.StatusConflict, "working_tree_changed", err.Error())
	case errors.As(err, &inv):
		writeError(w, http.StatusConflict, "invalid_state", inv.Error())
	case errors.Is(err, pipeline.ErrValidation):
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
	default:
		s.logger.Error("api error", "method", r.Method, "path", r.URL.Path, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
	}
}

// ---------------------------------------------------------------------------
// Handlers: JSON API
// ---------------------------------------------------------------------------

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.pipe.Store().Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "degraded", "error": "database unreachable", "time": time.Now().UTC().Format(time.RFC3339)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"time":   time.Now().UTC().Format(time.RFC3339),
		"llm":    s.pipe.Config().LLMMode,
	})
}

type prepareBody struct {
	RepoPath     string  `json:"repo_path"`
	Repo         string  `json:"repo"` // alias for repo_path
	Staged       bool    `json:"staged"`
	CheckCommand *string `json:"check_command"`
	Actor        string  `json:"actor"`
}

func (s *Server) handlePrepare(w http.ResponseWriter, r *http.Request) {
	if !requireJSON(w, r) {
		return
	}
	var body prepareBody
	if !decodeBody(w, r, &body) {
		return
	}
	if body.CheckCommand != nil {
		writeError(w, http.StatusBadRequest, "bad_request",
			"check_command is not accepted via the API; configure DEFAULT_CHECK_COMMAND or use the CLI --check flag")
		return
	}
	repoPath := strings.TrimSpace(body.RepoPath)
	if repoPath == "" {
		repoPath = strings.TrimSpace(body.Repo)
	}
	actor := strings.TrimSpace(body.Actor)
	if actor == "" {
		actor = "api"
	}
	res, err := s.pipe.Prepare(r.Context(), pipeline.PrepareRequest{
		RepoPath: repoPath,
		Staged:   body.Staged,
		Actor:    actor,
	})
	if err != nil {
		s.mapError(w, r, err)
		return
	}
	events, _ := s.pipe.Store().ListEvents(r.Context(), res.Run.ID)
	status := http.StatusCreated
	if res.Existing {
		status = http.StatusOK
	}
	dto := buildRunDTO(res.Run, events, true)
	dto.AlreadyDone = &res.Existing
	writeJSON(w, status, dto)
}

func (s *Server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var statusFilter store.Status
	if raw := strings.TrimSpace(q.Get("status")); raw != "" {
		st := store.Status(strings.ToUpper(raw))
		if !st.IsValid() {
			writeError(w, http.StatusBadRequest, "bad_request", "unknown status filter: "+raw)
			return
		}
		statusFilter = st
	}
	limit := 100
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > 500 {
			writeError(w, http.StatusBadRequest, "bad_request", "limit must be an integer between 1 and 500")
			return
		}
		limit = n
	}
	runs, err := s.pipe.ListRuns(r.Context(), statusFilter, limit)
	if err != nil {
		s.mapError(w, r, err)
		return
	}
	out := make([]runDTO, 0, len(runs))
	for i := range runs {
		dto := buildRunDTO(&runs[i], nil, false)
		out = append(out, dto)
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": out})
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	run, events, err := s.pipe.GetRun(r.Context(), r.PathValue("run_id"))
	if err != nil {
		s.mapError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, buildRunDTO(run, events, true))
}

type approveBody struct {
	EditedCommitMessage *string `json:"edited_commit_message"`
	Push                bool    `json:"push"`
	OpenDraftPR         bool    `json:"open_draft_pr"`
	ForceOverride       bool    `json:"force_override"`
	Actor               string  `json:"actor"`
	Note                string  `json:"note"`
}

func (s *Server) handleApprove(w http.ResponseWriter, r *http.Request) {
	if !requireJSON(w, r) {
		return
	}
	var body approveBody
	if !decodeBody(w, r, &body) {
		return
	}
	edited := ""
	if body.EditedCommitMessage != nil {
		if strings.TrimSpace(*body.EditedCommitMessage) == "" {
			writeError(w, http.StatusBadRequest, "bad_request", "edited_commit_message must not be empty")
			return
		}
		edited = *body.EditedCommitMessage
	}
	actor := strings.TrimSpace(body.Actor)
	if actor == "" {
		actor = "api"
	}
	res, err := s.pipe.Approve(r.Context(), pipeline.ApproveRequest{
		RunID:         r.PathValue("run_id"),
		EditedMessage: edited,
		Push:          body.Push,
		OpenPR:        body.OpenDraftPR,
		ForceOverride: body.ForceOverride,
		Actor:         actor,
		Note:          body.Note,
	})
	if err != nil {
		s.mapError(w, r, err)
		return
	}
	dto := buildRunDTO(res.Run, res.Events, true)
	dto.AlreadyDone = &res.AlreadyDone
	writeJSON(w, http.StatusOK, dto)
}

type rejectBody struct {
	Reason string `json:"reason"`
	Note   string `json:"note"` // alias for reason
	Actor  string `json:"actor"`
}

func (s *Server) handleReject(w http.ResponseWriter, r *http.Request) {
	if !requireJSON(w, r) {
		return
	}
	var body rejectBody
	if !decodeBody(w, r, &body) {
		return
	}
	reason := strings.TrimSpace(body.Reason)
	if reason == "" {
		reason = strings.TrimSpace(body.Note)
	}
	actor := strings.TrimSpace(body.Actor)
	if actor == "" {
		actor = "api"
	}
	run, err := s.pipe.Reject(r.Context(), r.PathValue("run_id"), actor, reason)
	if err != nil {
		s.mapError(w, r, err)
		return
	}
	events, _ := s.pipe.Store().ListEvents(r.Context(), run.ID)
	writeJSON(w, http.StatusOK, buildRunDTO(run, events, true))
}

// ---------------------------------------------------------------------------
// Autopilot endpoints
// ---------------------------------------------------------------------------

func (s *Server) autopilotUnavailable(w http.ResponseWriter) bool {
	if s.auto == nil {
		writeError(w, http.StatusNotFound, "autopilot_not_enabled",
			"autopilot is not enabled; start `update-assistant serve --watch-repo <path>`")
		return true
	}
	return false
}

func (s *Server) handleAutopilotStatus(w http.ResponseWriter, r *http.Request) {
	if s.autopilotUnavailable(w) {
		return
	}
	status, err := s.auto.Status(r.Context())
	if err != nil {
		s.mapError(w, r, err)
		return
	}
	runs, err := s.pipe.ListRuns(r.Context(), "", 100)
	if err != nil {
		s.mapError(w, r, err)
		return
	}
	recent := make([]runDTO, 0, 10)
	for i := range runs {
		if runs[i].Mode != store.ModeAuto {
			continue
		}
		recent = append(recent, buildRunDTO(&runs[i], nil, false))
		if len(recent) >= 10 {
			break
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"autopilot": status, "recent_runs": recent})
}

func (s *Server) handleAutopilotTick(w http.ResponseWriter, r *http.Request) {
	if s.autopilotUnavailable(w) {
		return
	}
	if !requireJSON(w, r) {
		return
	}
	res, err := s.auto.Cycle(r.Context())
	if err != nil {
		s.mapError(w, r, err)
		return
	}
	status, err := s.auto.Status(r.Context())
	if err != nil {
		s.mapError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"autopilot": status, "result": res})
}

func (s *Server) handleAutopilotPause(w http.ResponseWriter, r *http.Request) {
	if s.autopilotUnavailable(w) {
		return
	}
	if !requireJSON(w, r) {
		return
	}
	if err := s.auto.Pause(r.Context()); err != nil {
		s.mapError(w, r, err)
		return
	}
	status, err := s.auto.Status(r.Context())
	if err != nil {
		s.mapError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"autopilot": status})
}

func (s *Server) handleAutopilotResume(w http.ResponseWriter, r *http.Request) {
	if s.autopilotUnavailable(w) {
		return
	}
	if !requireJSON(w, r) {
		return
	}
	if err := s.auto.Resume(r.Context()); err != nil {
		s.mapError(w, r, err)
		return
	}
	status, err := s.auto.Status(r.Context())
	if err != nil {
		s.mapError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"autopilot": status})
}

// ---------------------------------------------------------------------------
// Dashboard
// ---------------------------------------------------------------------------

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	// Issue (or refresh) a signed session cookie for the dashboard.
	if c, err := r.Cookie(sessionCookieName); err != nil || func() bool { _, ok := s.session.Verify(c.Value); return !ok }() {
		if val, err := s.session.Issue(); err == nil {
			http.SetCookie(w, &http.Cookie{
				Name:     sessionCookieName,
				Value:    val,
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteLaxMode,
				MaxAge:   24 * 60 * 60,
			})
		}
	}

	runs, err := s.pipe.ListRuns(r.Context(), "", 200)
	if err != nil {
		s.logger.Error("dashboard list runs", "err", err)
		http.Error(w, "failed to load runs", http.StatusInternalServerError)
		return
	}
	allowOverride := s.pipe.Config().AllowForceOverride
	view := indexView{
		AllowForceOverride: allowOverride,
		GeneratedAt:        store.FormatTime(time.Now()),
		Pending:            []runView{},
		History:            []runView{},
	}
	if s.auto != nil {
		if st, err := s.auto.Status(r.Context()); err == nil {
			view.Autopilot = buildAutoView(st)
		} else {
			s.logger.Warn("dashboard autopilot status", "err", err)
		}
	}
	for i := range runs {
		run := &runs[i]
		events, _ := s.pipe.Store().ListEvents(r.Context(), run.ID)
		rv := buildRunView(run, events, allowOverride)
		if run.Status == store.StatusPendingApproval {
			view.Pending = append(view.Pending, rv)
		} else {
			view.History = append(view.History, rv)
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := s.tpl.ExecuteTemplate(w, "approvals.html", view); err != nil {
		s.logger.Error("render dashboard", "err", err)
	}
}
