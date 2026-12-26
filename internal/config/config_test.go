package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestDefault(t *testing.T) {
	c := Default()
	if c.LLMMode != LLMModeAuto {
		t.Errorf("LLMMode = %q", c.LLMMode)
	}
	if c.LLMModel != DefaultLLMModel {
		t.Errorf("LLMModel = %q", c.LLMModel)
	}
	if c.AllowForceOverride {
		t.Error("force override must default to false")
	}
	if c.DefaultCheckCommand != "" {
		t.Errorf("DefaultCheckCommand = %q, want empty", c.DefaultCheckCommand)
	}
	if c.LLMTimeout != 120*time.Second || c.CheckTimeout != 120*time.Second {
		t.Errorf("unexpected default timeouts: %v / %v", c.LLMTimeout, c.CheckTimeout)
	}
	if c.GitHubAPIVersion != "2026-03-10" {
		t.Errorf("GitHubAPIVersion = %q", c.GitHubAPIVersion)
	}
	if c.GitHubDefaultBase != "main" {
		t.Errorf("GitHubDefaultBase = %q", c.GitHubDefaultBase)
	}
	if c.LLMModelPath != "" {
		t.Errorf("LLMModelPath = %q, want empty (derived from DataDir at resolve time)", c.LLMModelPath)
	}
	// Autopilot defaults.
	if c.AutopilotInterval != 300*time.Second || c.AutopilotQuiet != 120*time.Second {
		t.Errorf("autopilot timing defaults = %v / %v", c.AutopilotInterval, c.AutopilotQuiet)
	}
	if !c.AutopilotPush || !c.AutopilotRequireChecks {
		t.Errorf("autopilot push/checks should default to true: push=%v checks=%v", c.AutopilotPush, c.AutopilotRequireChecks)
	}
	if c.AutopilotPushProtected {
		t.Error("AutopilotPushProtected must default to false (protected branches mirror to autosave/*)")
	}
	if c.AutopilotAutosavePrefix != "autosave/" {
		t.Errorf("AutopilotAutosavePrefix = %q", c.AutopilotAutosavePrefix)
	}
	if strings.Join(c.AutopilotProtectedBranches, ",") != "main,master" {
		t.Errorf("AutopilotProtectedBranches = %v", c.AutopilotProtectedBranches)
	}
	if c.AutopilotEscalateAfterCycles != 3 || c.AutopilotMinChangedLines != 0 {
		t.Errorf("autopilot escalation/min-lines defaults = %d / %d", c.AutopilotEscalateAfterCycles, c.AutopilotMinChangedLines)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("default config must validate: %v", err)
	}
}

// clearConfigEnv unsets every env var Load reads so tests are hermetic.
func clearConfigEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"APP_DB_PATH", "APP_DATA_DIR", "SESSION_SECRET", "DEFAULT_CHECK_COMMAND", "CHECK_TIMEOUT_SECONDS",
		"LLM_MODE", "LLM_BASE_URL", "LLM_MODEL", "LLM_MODEL_PATH", "LLAMA_SERVER_BIN", "LLM_TIMEOUT_SECONDS",
		"LLM_CTX", "LLM_MAX_TOKENS", "LLM_PROMPT_MAX_BYTES", "GITHUB_TOKEN", "GITHUB_DEFAULT_BASE_BRANCH",
		"GITHUB_API_VERSION", "GITHUB_API_BASE", "GIT_REMOTE", "GITHUB_REMOTE", "ALLOW_FORCE_OVERRIDE",
		"AUTOPILOT_INTERVAL_SECONDS", "AUTOPILOT_QUIET_SECONDS", "AUTOPILOT_PUSH", "AUTOPILOT_PUSH_PROTECTED", "AUTOPILOT_REQUIRE_CHECKS",
		"AUTOPILOT_AUTOSAVE_PREFIX", "AUTOPILOT_PROTECTED_BRANCHES", "AUTOPILOT_ESCALATE_AFTER_CYCLES",
		"AUTOPILOT_MIN_CHANGED_LINES",
	} {
		t.Setenv(k, "")
	}
}

func TestLoadOverrides(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("APP_DB_PATH", "/tmp/test.db")
	t.Setenv("APP_DATA_DIR", "/tmp/data")
	t.Setenv("SESSION_SECRET", "s3cret")
	t.Setenv("DEFAULT_CHECK_COMMAND", "go test ./...")
	t.Setenv("CHECK_TIMEOUT_SECONDS", "30")
	t.Setenv("LLM_MODE", "SERVER")
	t.Setenv("LLM_BASE_URL", "http://127.0.0.1:8080/v1/")
	t.Setenv("LLM_MODEL", "custom-model")
	t.Setenv("LLM_MODEL_PATH", "/models/custom.gguf")
	t.Setenv("LLAMA_SERVER_BIN", "/bin/llama-server")
	t.Setenv("LLM_TIMEOUT_SECONDS", "45")
	t.Setenv("LLM_CTX", "4096")
	t.Setenv("LLM_MAX_TOKENS", "200")
	t.Setenv("LLM_PROMPT_MAX_BYTES", "9000")
	t.Setenv("GITHUB_TOKEN", "ghp_dummy")
	t.Setenv("GITHUB_DEFAULT_BASE_BRANCH", "develop")
	t.Setenv("GITHUB_API_VERSION", "2022-11-28")
	t.Setenv("GITHUB_API_BASE", "https://ghe.example.com/api/v3/")
	t.Setenv("GIT_REMOTE", "upstream")
	t.Setenv("GITHUB_REMOTE", "fork")
	t.Setenv("ALLOW_FORCE_OVERRIDE", "true")
	t.Setenv("AUTOPILOT_INTERVAL_SECONDS", "60")
	t.Setenv("AUTOPILOT_QUIET_SECONDS", "0")
	t.Setenv("AUTOPILOT_PUSH", "false")
	t.Setenv("AUTOPILOT_PUSH_PROTECTED", "true")
	t.Setenv("AUTOPILOT_REQUIRE_CHECKS", "false")
	t.Setenv("AUTOPILOT_AUTOSAVE_PREFIX", "/wip/copy/")
	t.Setenv("AUTOPILOT_PROTECTED_BRANCHES", " main , release ,, ")
	t.Setenv("AUTOPILOT_ESCALATE_AFTER_CYCLES", "5")
	t.Setenv("AUTOPILOT_MIN_CHANGED_LINES", "12")

	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.DBPath != "/tmp/test.db" || c.DataDir != "/tmp/data" || c.SessionSecret != "s3cret" {
		t.Errorf("paths not applied: %+v", c)
	}
	if c.DefaultCheckCommand != "go test ./..." || c.CheckTimeout != 30*time.Second {
		t.Errorf("checks not applied: %+v", c)
	}
	if c.LLMMode != LLMModeServer || c.LLMBaseURL != "http://127.0.0.1:8080/v1" {
		t.Errorf("llm mode/base not applied: mode=%q base=%q", c.LLMMode, c.LLMBaseURL)
	}
	if c.LLMModel != "custom-model" || c.LLMModelPath != "/models/custom.gguf" || c.LlamaServerBin != "/bin/llama-server" {
		t.Errorf("llm model settings not applied: %+v", c)
	}
	if c.LLMTimeout != 45*time.Second || c.LLMContextSize != 4096 || c.LLMMaxTokens != 200 || c.LLMPromptMaxBytes != 9000 {
		t.Errorf("llm numeric settings not applied: %+v", c)
	}
	if c.GitHubToken != "ghp_dummy" || c.GitHubDefaultBase != "develop" || c.GitHubAPIVersion != "2022-11-28" {
		t.Errorf("github settings not applied: %+v", c)
	}
	if c.GitHubAPIBase != "https://ghe.example.com/api/v3" || c.GitRemote != "upstream" || c.GitHubRemote != "fork" {
		t.Errorf("remote settings not applied: %+v", c)
	}
	if !c.AllowForceOverride {
		t.Error("ALLOW_FORCE_OVERRIDE not applied")
	}
	if c.AutopilotInterval != 60*time.Second || c.AutopilotQuiet != 0 {
		t.Errorf("autopilot timing not applied: %v / %v", c.AutopilotInterval, c.AutopilotQuiet)
	}
	if c.AutopilotPush || c.AutopilotRequireChecks {
		t.Errorf("autopilot bools not applied: push=%v checks=%v", c.AutopilotPush, c.AutopilotRequireChecks)
	}
	if !c.AutopilotPushProtected {
		t.Error("AUTOPILOT_PUSH_PROTECTED not applied")
	}
	if c.AutopilotAutosavePrefix != "wip/copy/" {
		t.Errorf("AutopilotAutosavePrefix = %q, want wip/copy/", c.AutopilotAutosavePrefix)
	}
	if strings.Join(c.AutopilotProtectedBranches, ",") != "main,release" {
		t.Errorf("AutopilotProtectedBranches = %v", c.AutopilotProtectedBranches)
	}
	if c.AutopilotEscalateAfterCycles != 5 || c.AutopilotMinChangedLines != 12 {
		t.Errorf("autopilot numbers not applied: %d / %d", c.AutopilotEscalateAfterCycles, c.AutopilotMinChangedLines)
	}
}

func TestLoadValidation(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"bad mode", map[string]string{"LLM_MODE": "magic"}, "invalid LLM_MODE"},
		{"server without base", map[string]string{"LLM_MODE": "server", "LLM_BASE_URL": ""}, "requires LLM_BASE_URL"},
		{"bad bool", map[string]string{"ALLOW_FORCE_OVERRIDE": "maybe"}, "invalid boolean"},
		{"bad int", map[string]string{"LLM_CTX": "big"}, "invalid integer"},
		{"bad timeout", map[string]string{"CHECK_TIMEOUT_SECONDS": "nope"}, "invalid integer"},
		{"zero timeout", map[string]string{"LLM_TIMEOUT_SECONDS": "0"}, "timeouts must be positive"},
		{"max tokens too big", map[string]string{"LLM_CTX": "2048", "LLM_MAX_TOKENS": "2048"}, "smaller than LLM_CTX"},
		{"zero interval", map[string]string{"AUTOPILOT_INTERVAL_SECONDS": "0"}, "AUTOPILOT_INTERVAL_SECONDS must be positive"},
		{"negative quiet", map[string]string{"AUTOPILOT_QUIET_SECONDS": "-1"}, "AUTOPILOT_QUIET_SECONDS must be >= 0"},
		{"zero escalate", map[string]string{"AUTOPILOT_ESCALATE_AFTER_CYCLES": "0"}, "AUTOPILOT_ESCALATE_AFTER_CYCLES must be >= 1"},
		{"negative min lines", map[string]string{"AUTOPILOT_MIN_CHANGED_LINES": "-5"}, "AUTOPILOT_MIN_CHANGED_LINES must be >= 0"},
		{"bad autopilot bool", map[string]string{"AUTOPILOT_PUSH": "sometimes"}, "invalid boolean"},
		{"empty protected branches", map[string]string{"AUTOPILOT_PROTECTED_BRANCHES": " , "}, "AUTOPILOT_PROTECTED_BRANCHES must list at least one branch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load() error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestLoadIgnoresDotEnvOverExistingEnv(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/.env", []byte("LLM_MODEL=from-dotenv\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LLM_MODEL", "from-env")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.LLMModel != "from-env" {
		t.Fatalf("LLMModel = %q, want env value to win over .env", c.LLMModel)
	}
}
