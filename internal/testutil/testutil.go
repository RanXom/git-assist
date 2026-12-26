// Package testutil provides temporary git repository helpers for tests. It is
// only imported from _test files.
package testutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Repo is a temporary git repository with a deterministic local identity.
type Repo struct {
	t   *testing.T
	Dir string
}

// NewRepo creates an empty initialized repo on branch "main" (no commits yet).
func NewRepo(t *testing.T) *Repo {
	t.Helper()
	dir := t.TempDir()
	// Resolve symlinks so paths match what git reports as toplevel.
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	r := &Repo{t: t, Dir: dir}
	r.Git("init", "-q", "-b", "main")
	r.Git("config", "user.email", "test@example.com")
	r.Git("config", "user.name", "Test User")
	r.Git("config", "commit.gpgsign", "false")
	r.Git("config", "core.hooksPath", filepath.Join(dir, ".git", "no-hooks"))
	return r
}

// Git runs a git command in the repo and fails the test on error.
func (r *Repo) Git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.Dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// Write creates or overwrites a repo-relative file.
func (r *Repo) Write(rel, content string) {
	r.t.Helper()
	full := filepath.Join(r.Dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

// Remove deletes a repo-relative file.
func (r *Repo) Remove(rel string) {
	r.t.Helper()
	if err := os.Remove(filepath.Join(r.Dir, filepath.FromSlash(rel))); err != nil {
		r.t.Fatal(err)
	}
}

// Read returns a repo-relative file's content.
func (r *Repo) Read(rel string) string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.Dir, filepath.FromSlash(rel)))
	if err != nil {
		r.t.Fatal(err)
	}
	return string(b)
}

// CommitAll stages everything and commits; returns the new short SHA.
func (r *Repo) CommitAll(msg string) string {
	r.t.Helper()
	r.Git("add", "-A")
	r.Git("commit", "-q", "-m", msg)
	return r.Git("rev-parse", "--short=7", "HEAD")
}

// WriteCommit writes a file and commits it; returns the new short SHA.
func (r *Repo) WriteCommit(rel, content, msg string) string {
	r.t.Helper()
	r.Write(rel, content)
	return r.CommitAll(msg)
}

// Branch returns the current branch name.
func (r *Repo) Branch() string {
	r.t.Helper()
	return r.Git("rev-parse", "--abbrev-ref", "HEAD")
}

// Branches returns local branch names.
func (r *Repo) Branches() []string {
	r.t.Helper()
	out := r.Git("for-each-ref", "--format=%(refname:short)", "refs/heads")
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}
