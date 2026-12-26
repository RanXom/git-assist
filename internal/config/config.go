// Package config loads runtime settings from environment variables (.env is
// loaded automatically when present, without overriding real env vars).
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

const (
	PolicyVersion = "v1"

	DefaultLLMModel   = "qwen2.5-coder-1.5b-instruct"
	DefaultModelFile  = "qwen2.5-coder-1.5b-instruct-q4_k_m.gguf"
	DefaultModelLabel = "Qwen2.5-Coder-1.5B-Instruct Q4_K_M"

	// Default DB path relative to the working directory (matches .env.example).
	DefaultDBPath = "./data/assistant.db"
	// Default session secret; override SESSION_SECRET outside local demos.
	DefaultSessionSecret = "change-me-in-dev"

	LLMModeAuto      = "auto"
	LLMModeServer    = "server"
	LLMModeHeuristic = "heuristic"
)

// Config is the single resolved configuration object shared by CLI, API and
// pipeline.
type Config struct {
	// Storage
	DBPath  string
	DataDir string

	// Policy / UI session
	SessionSecret      string
	AllowForceOverride bool

	// Checks
	DefaultCheckCommand string
	CheckTimeout        time.Duration

	// Diff collection caps (bounded so prompts/payloads never explode).
	MaxDiffFiles      int
	MaxPatchBytes     int
	MaxTotalDiffBytes int
	MaxUntrackedBytes int

	// Summarizer (llama.cpp llama-server via OpenAI-compatible HTTP, or heuristic)
	LLMMode           string // auto | server | heuristic
	LLMBaseURL        string // external OpenAI-compatible server (e.g. http://127.0.0.1:8080/v1)
	LLMModel          string
	LLMModelPath      string // GGUF for managed llama-server
	LlamaServerBin    string // llama-server binary for managed mode
	LLMTimeout        time.Duration
	LLMContextSize    int
	LLMMaxTokens      int
	LLMPromptMaxBytes int

	// GitHub publishing
	GitHubToken       string
	GitHubDefaultBase string
	GitHubAPIVersion  string
	GitHubAPIBase     string
	GitRemote         string
	GitHubRemote      string // remote whose URL identifies the GitHub repo for PRs (default: GitRemote)

	// Autopilot (autonomous commit/push mode)
	AutopilotInterval            time.Duration
	AutopilotQuiet               time.Duration
	AutopilotPush                bool
	AutopilotPushProtected       bool // allow direct pushes to protected branches (no autosave mirror)
	AutopilotRequireChecks       bool
	AutopilotAutosavePrefix      string
	AutopilotProtectedBranches   []string
	AutopilotEscalateAfterCycles int
	AutopilotMinChangedLines     int
}

// Default returns built-in defaults with no environment applied.
func Default() Config {
	dataDir := defaultDataDir()
	return Config{
		DBPath:              DefaultDBPath,
		DataDir:             dataDir,
		SessionSecret:       DefaultSessionSecret,
		AllowForceOverride:  false,
		DefaultCheckCommand: "",
		CheckTimeout:        120 * time.Second,
		MaxDiffFiles:        60,
		MaxPatchBytes:       12000,
		MaxTotalDiffBytes:   48000,
		MaxUntrackedBytes:   2 * 1024 * 1024,
		LLMMode:             LLMModeAuto,
		LLMBaseURL:          "",
		LLMModel:            DefaultLLMModel,
		LLMModelPath:        "", // empty = derived from DataDir/models/<DefaultModelFile>
		LlamaServerBin:      "",
		LLMTimeout:          120 * time.Second,
		LLMContextSize:      8192,
		LLMMaxTokens:        400,
		LLMPromptMaxBytes:   14000,
		GitHubToken:         "",
		GitHubDefaultBase:   "main",
		GitHubAPIVersion:    "2026-03-10",
		GitHubAPIBase:       "https://api.github.com",
		GitRemote:           "origin",
		GitHubRemote:        "",

		AutopilotInterval:            300 * time.Second,
		AutopilotQuiet:               120 * time.Second,
		AutopilotPush:                true,
		AutopilotPushProtected:       false,
		AutopilotRequireChecks:       true,
		AutopilotAutosavePrefix:      "autosave/",
		AutopilotProtectedBranches:   []string{"main", "master"},
		AutopilotEscalateAfterCycles: 3,
		AutopilotMinChangedLines:     0,
	}
}

// Load reads .env (best effort) and environment overrides.
func Load() (Config, error) {
	_ = godotenv.Load()

	c := Default()
	c.DBPath = envString("APP_DB_PATH", c.DBPath)
	c.DataDir = envString("APP_DATA_DIR", c.DataDir)
	c.SessionSecret = envString("SESSION_SECRET", c.SessionSecret)
	c.DefaultCheckCommand = envString("DEFAULT_CHECK_COMMAND", c.DefaultCheckCommand)
	c.LLMMode = strings.ToLower(envString("LLM_MODE", c.LLMMode))
	c.LLMBaseURL = strings.TrimRight(envString("LLM_BASE_URL", c.LLMBaseURL), "/")
	c.LLMModel = envString("LLM_MODEL", c.LLMModel)
	c.LLMModelPath = envString("LLM_MODEL_PATH", c.LLMModelPath)
	c.LlamaServerBin = envString("LLAMA_SERVER_BIN", c.LlamaServerBin)
	c.GitHubToken = envString("GITHUB_TOKEN", c.GitHubToken)
	c.GitHubDefaultBase = envString("GITHUB_DEFAULT_BASE_BRANCH", c.GitHubDefaultBase)
	c.GitHubAPIVersion = envString("GITHUB_API_VERSION", c.GitHubAPIVersion)
	c.GitHubAPIBase = strings.TrimRight(envString("GITHUB_API_BASE", c.GitHubAPIBase), "/")
	c.GitRemote = envString("GIT_REMOTE", c.GitRemote)
	c.GitHubRemote = envString("GITHUB_REMOTE", c.GitHubRemote)

	var err error
	if c.AllowForceOverride, err = envBool("ALLOW_FORCE_OVERRIDE", c.AllowForceOverride); err != nil {
		return c, err
	}
	if c.CheckTimeout, err = envSeconds("CHECK_TIMEOUT_SECONDS", c.CheckTimeout); err != nil {
		return c, err
	}
	if c.LLMTimeout, err = envSeconds("LLM_TIMEOUT_SECONDS", c.LLMTimeout); err != nil {
		return c, err
	}
	if c.LLMContextSize, err = envInt("LLM_CTX", c.LLMContextSize); err != nil {
		return c, err
	}
	if c.LLMMaxTokens, err = envInt("LLM_MAX_TOKENS", c.LLMMaxTokens); err != nil {
		return c, err
	}
	if c.LLMPromptMaxBytes, err = envInt("LLM_PROMPT_MAX_BYTES", c.LLMPromptMaxBytes); err != nil {
		return c, err
	}
	if c.AutopilotInterval, err = envSeconds("AUTOPILOT_INTERVAL_SECONDS", c.AutopilotInterval); err != nil {
		return c, err
	}
	if c.AutopilotQuiet, err = envSeconds("AUTOPILOT_QUIET_SECONDS", c.AutopilotQuiet); err != nil {
		return c, err
	}
	if c.AutopilotPush, err = envBool("AUTOPILOT_PUSH", c.AutopilotPush); err != nil {
		return c, err
	}
	if c.AutopilotPushProtected, err = envBool("AUTOPILOT_PUSH_PROTECTED", c.AutopilotPushProtected); err != nil {
		return c, err
	}
	if c.AutopilotRequireChecks, err = envBool("AUTOPILOT_REQUIRE_CHECKS", c.AutopilotRequireChecks); err != nil {
		return c, err
	}
	if c.AutopilotEscalateAfterCycles, err = envInt("AUTOPILOT_ESCALATE_AFTER_CYCLES", c.AutopilotEscalateAfterCycles); err != nil {
		return c, err
	}
	if c.AutopilotMinChangedLines, err = envInt("AUTOPILOT_MIN_CHANGED_LINES", c.AutopilotMinChangedLines); err != nil {
		return c, err
	}
	if prefix := strings.Trim(envString("AUTOPILOT_AUTOSAVE_PREFIX", c.AutopilotAutosavePrefix), "/"); prefix != "" {
		c.AutopilotAutosavePrefix = prefix + "/"
	}
	c.AutopilotProtectedBranches = splitCSV(envString("AUTOPILOT_PROTECTED_BRANCHES", strings.Join(c.AutopilotProtectedBranches, ",")))
	if err := c.Validate(); err != nil {
		return c, err
	}
	return c, nil
}

func splitCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Validate checks the resolved configuration for obviously invalid values.
func (c Config) Validate() error {
	switch c.LLMMode {
	case LLMModeAuto, LLMModeServer, LLMModeHeuristic:
	default:
		return fmt.Errorf("invalid LLM_MODE %q: must be auto, server or heuristic", c.LLMMode)
	}
	if c.LLMMode == LLMModeServer && c.LLMBaseURL == "" {
		return fmt.Errorf("LLM_MODE=server requires LLM_BASE_URL (e.g. http://127.0.0.1:8080/v1)")
	}
	if c.LLMTimeout <= 0 || c.CheckTimeout <= 0 {
		return fmt.Errorf("timeouts must be positive")
	}
	if c.LLMContextSize < 1024 {
		return fmt.Errorf("LLM_CTX too small (%d)", c.LLMContextSize)
	}
	if c.LLMMaxTokens <= 0 || c.LLMMaxTokens >= c.LLMContextSize {
		return fmt.Errorf("LLM_MAX_TOKENS (%d) must be positive and smaller than LLM_CTX (%d)", c.LLMMaxTokens, c.LLMContextSize)
	}
	if c.DBPath == "" {
		return fmt.Errorf("APP_DB_PATH must not be empty")
	}
	if c.AutopilotInterval <= 0 {
		return fmt.Errorf("AUTOPILOT_INTERVAL_SECONDS must be positive")
	}
	if c.AutopilotQuiet < 0 {
		return fmt.Errorf("AUTOPILOT_QUIET_SECONDS must be >= 0")
	}
	if c.AutopilotEscalateAfterCycles < 1 {
		return fmt.Errorf("AUTOPILOT_ESCALATE_AFTER_CYCLES must be >= 1")
	}
	if c.AutopilotMinChangedLines < 0 {
		return fmt.Errorf("AUTOPILOT_MIN_CHANGED_LINES must be >= 0")
	}
	if strings.Trim(c.AutopilotAutosavePrefix, "/") == "" {
		return fmt.Errorf("AUTOPILOT_AUTOSAVE_PREFIX must not be empty")
	}
	if len(c.AutopilotProtectedBranches) == 0 {
		return fmt.Errorf("AUTOPILOT_PROTECTED_BRANCHES must list at least one branch")
	}
	return nil
}

func defaultDataDir() string {
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "git-assist")
	}
	if runtime.GOOS == "windows" {
		// Windows convention: %LOCALAPPDATA%\git-assist (matches scripts/install.ps1).
		if cache, err := os.UserCacheDir(); err == nil && cache != "" {
			return filepath.Join(cache, "git-assist")
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = "."
	}
	return filepath.Join(home, ".local", "share", "git-assist")
}

// envString treats an empty environment value as unset (falls back to def).
func envString(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return def
}

func envBool(key string, def bool) (bool, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		return def, fmt.Errorf("invalid boolean for %s: %q", key, v)
	}
	return b, nil
}

func envInt(key string, def int) (int, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return def, fmt.Errorf("invalid integer for %s: %q", key, v)
	}
	return n, nil
}

func envSeconds(key string, def time.Duration) (time.Duration, error) {
	n, err := envInt(key, int(def/time.Second))
	if err != nil {
		return def, err
	}
	return time.Duration(n) * time.Second, nil
}
