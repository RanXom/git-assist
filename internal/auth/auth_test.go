package auth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSessionIssueAndVerify(t *testing.T) {
	s := NewSession("test-secret")
	v, err := s.Issue()
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	id, ok := s.Verify(v)
	if !ok || id == "" {
		t.Fatalf("Verify(%q) failed", v)
	}
	if _, ok := s.Verify(v + "x"); ok {
		t.Error("tampered signature accepted")
	}
	if _, ok := s.Verify("no-dot-here"); ok {
		t.Error("malformed value accepted")
	}
	if _, ok := s.Verify("abc.def"); ok {
		t.Error("forged value accepted")
	}
	other := NewSession("other-secret")
	if _, ok := other.Verify(v); ok {
		t.Error("value verified under a different secret")
	}
	v2, _ := s.Issue()
	if v == v2 {
		t.Error("two issued sessions should differ")
	}
}

func TestResolveGitHubTokenPrecedence(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("GITHUB_TOKEN", "")

	// No env, no file -> empty.
	if got := ResolveGitHubToken(); got != "" {
		t.Fatalf("expected empty token, got %q", got)
	}

	// Token file is used when env is empty.
	tokenPath := filepath.Join(cfgDir, "git-assist", "token")
	if err := os.MkdirAll(filepath.Dir(tokenPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenPath, []byte("file-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ResolveGitHubToken(); got != "file-token" {
		t.Fatalf("file token = %q, want file-token", got)
	}

	// Environment variable wins over the file.
	t.Setenv("GITHUB_TOKEN", "env-token")
	if got := ResolveGitHubToken(); got != "env-token" {
		t.Fatalf("env token = %q, want env-token", got)
	}
}

func TestTokenFilePath(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/tmp/xdg-test")
	if got := TokenFilePath(); got != filepath.Join("/tmp/xdg-test", "git-assist", "token") {
		t.Fatalf("TokenFilePath = %q", got)
	}
	if !strings.HasSuffix(TokenFilePath(), "token") {
		t.Fatal("unexpected token path")
	}
}
