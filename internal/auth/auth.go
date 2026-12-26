// Package auth resolves the optional GitHub token (never logged or sent to the
// LLM) and signs the local dashboard session cookie.
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
)

// ResolveGitHubToken returns the GitHub token from GITHUB_TOKEN, or from the
// local token file ($XDG_CONFIG_HOME/git-assist/token or ~/.config/git-assist/token).
// It returns "" when no token is configured. PR creation is the only feature
// that needs it; the token is never logged or included in prompts.
func ResolveGitHubToken() string {
	if v := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); v != "" {
		return v
	}
	if p := TokenFilePath(); p != "" {
		if b, err := os.ReadFile(p); err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return ""
}

// TokenFilePath is the conventional local token file location.
func TokenFilePath() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "git-assist", "token")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "git-assist", "token")
}

// Session signs and verifies opaque dashboard session IDs using SESSION_SECRET.
type Session struct {
	secret []byte
}

// NewSession creates a signer from the configured secret.
func NewSession(secret string) *Session {
	if secret == "" {
		secret = "change-me-in-dev"
	}
	return &Session{secret: []byte(secret)}
}

// Issue returns a fresh signed session value: "<id>.<hmac>".
func (s *Session) Issue() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	id := hex.EncodeToString(buf)
	return id + "." + s.sign(id), nil
}

// Verify checks the signature of a session value and returns its ID.
func (s *Session) Verify(value string) (string, bool) {
	id, sig, ok := strings.Cut(value, ".")
	if !ok || id == "" || sig == "" {
		return "", false
	}
	want := s.sign(id)
	if subtle.ConstantTimeCompare([]byte(sig), []byte(want)) != 1 {
		return "", false
	}
	return id, true
}

func (s *Session) sign(id string) string {
	m := hmac.New(sha256.New, s.secret)
	m.Write([]byte("git-assist-session:"))
	m.Write([]byte(id))
	return hex.EncodeToString(m.Sum(nil))
}
