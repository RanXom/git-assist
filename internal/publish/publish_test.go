package publish

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"git-assist/internal/testutil"
)

func TestParseGitHubRemote(t *testing.T) {
	good := []struct {
		remote, owner, repo string
	}{
		{"https://github.com/acme/demo.git", "acme", "demo"},
		{"https://github.com/acme/demo", "acme", "demo"},
		{"https://github.com/acme/demo/", "acme", "demo"},
		{"https://token@github.com/acme/demo.git", "acme", "demo"},
		{"http://github.com/acme/demo.git", "acme", "demo"},
		{"git@github.com:acme/demo.git", "acme", "demo"},
		{"git@github.com:acme/demo", "acme", "demo"},
		{"ssh://git@github.com/acme/demo.git", "acme", "demo"},
		{"ssh://git@github.com:22/acme/demo.git", "acme", "demo"},
		{"https://github.com/my-org/my.repo_name.git", "my-org", "my.repo_name"},
	}
	for _, tc := range good {
		owner, repo, ok := ParseGitHubRemote(tc.remote)
		if !ok || owner != tc.owner || repo != tc.repo {
			t.Errorf("ParseGitHubRemote(%q) = (%q, %q, %v), want (%q, %q, true)", tc.remote, owner, repo, ok, tc.owner, tc.repo)
		}
	}
	bad := []string{
		"",
		"https://gitlab.com/acme/demo.git",
		"/tmp/local/remote.git",
		"git@bitbucket.org:acme/demo.git",
		"https://github.com/acme",
		"https://github.com/acme/demo/tree/main",
		"not a url",
	}
	for _, remote := range bad {
		if owner, repo, ok := ParseGitHubRemote(remote); ok {
			t.Errorf("ParseGitHubRemote(%q) = (%q, %q, true), want false", remote, owner, repo)
		}
	}
}

func TestRedactRemote(t *testing.T) {
	if got := RedactRemote("https://user:supersecret@github.com/acme/demo.git"); got != "https://***@github.com/acme/demo.git" {
		t.Errorf("RedactRemote = %q", got)
	}
	for _, unchanged := range []string{
		"https://github.com/acme/demo.git",
		"git@github.com:acme/demo.git",
		"/tmp/remote.git",
	} {
		if got := RedactRemote(unchanged); got != unchanged {
			t.Errorf("RedactRemote(%q) = %q, want unchanged", unchanged, got)
		}
	}
}

func TestCreateDraftPRRequestShape(t *testing.T) {
	var (
		gotMethod, gotPath string
		gotHeaders         http.Header
		gotBody            map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotHeaders = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"number": 12, "html_url": "https://github.com/acme/demo/pull/12"}`))
	}))
	defer srv.Close()

	c := &GitHubClient{BaseURL: srv.URL, Token: "test-token-xyz", APIVersion: "2026-03-10", HTTP: srv.Client()}
	pr, err := c.CreateDraftPR(context.Background(), PRRequest{
		Owner: "acme",
		Repo:  "demo",
		Title: "Daily Update: auth refresh",
		Head:  "chore/daily-update-20261226-abc1234",
		Base:  "main",
		Body:  "## Summary\n- bullet",
		Draft: true,
	})
	if err != nil {
		t.Fatalf("CreateDraftPR: %v", err)
	}
	if pr.Number != 12 || pr.URL != "https://github.com/acme/demo/pull/12" {
		t.Fatalf("pr = %+v", pr)
	}
	if gotMethod != http.MethodPost || gotPath != "/repos/acme/demo/pulls" {
		t.Errorf("request = %s %s", gotMethod, gotPath)
	}
	if gotHeaders.Get("Authorization") != "Bearer test-token-xyz" {
		t.Errorf("Authorization = %q", gotHeaders.Get("Authorization"))
	}
	if gotHeaders.Get("X-GitHub-Api-Version") != "2026-03-10" {
		t.Errorf("X-GitHub-Api-Version = %q", gotHeaders.Get("X-GitHub-Api-Version"))
	}
	if gotHeaders.Get("Accept") != "application/vnd.github+json" {
		t.Errorf("Accept = %q", gotHeaders.Get("Accept"))
	}
	if gotHeaders.Get("Content-Type") != "application/json" {
		t.Errorf("Content-Type = %q", gotHeaders.Get("Content-Type"))
	}
	if gotBody["title"] != "Daily Update: auth refresh" || gotBody["head"] != "chore/daily-update-20261226-abc1234" ||
		gotBody["base"] != "main" || gotBody["draft"] != true || gotBody["body"] != "## Summary\n- bullet" {
		t.Errorf("payload = %v", gotBody)
	}
}

func TestCreateDraftPRErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"message":"Validation Failed","errors":[{"resource":"PullRequest","field":"head","code":"invalid"}]}`))
	}))
	defer srv.Close()

	c := &GitHubClient{BaseURL: srv.URL, Token: "super-secret-token", APIVersion: "2026-03-10", HTTP: srv.Client()}
	_, err := c.CreateDraftPR(context.Background(), PRRequest{Owner: "acme", Repo: "demo", Title: "t", Head: "h", Base: "main", Draft: true})
	if err == nil {
		t.Fatal("expected error for 422 response")
	}
	msg := err.Error()
	if !strings.Contains(msg, "422") || !strings.Contains(msg, "Validation Failed") || !strings.Contains(msg, "head") {
		t.Errorf("error message not descriptive: %q", msg)
	}
	if strings.Contains(msg, "super-secret-token") {
		t.Errorf("token leaked into error message: %q", msg)
	}

	// Validation of required fields happens before any request.
	if _, err := (&GitHubClient{BaseURL: srv.URL}).CreateDraftPR(context.Background(), PRRequest{Title: "t"}); err == nil {
		t.Error("expected validation error for missing owner/repo")
	}
	if _, err := (&GitHubClient{BaseURL: srv.URL}).CreateDraftPR(context.Background(), PRRequest{Owner: "a", Repo: "b", Title: "t"}); err == nil {
		t.Error("expected validation error for missing head/base")
	}
}

func TestCreateDraftPRConnectionError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	c := &GitHubClient{BaseURL: url, Token: "secret-token-value"}
	_, err := c.CreateDraftPR(context.Background(), PRRequest{Owner: "a", Repo: "b", Title: "t", Head: "h", Base: "main"})
	if err == nil {
		t.Fatal("expected connection error")
	}
	if strings.Contains(err.Error(), "secret-token-value") {
		t.Fatalf("token leaked into error: %v", err)
	}
}

func TestGitStageExactPathsAndBranch(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Write("a.txt", "a1\n")
	r.Write("b.txt", "b1\n")
	r.Write("c.txt", "c1\n")
	r.CommitAll("init")

	r.Write("a.txt", "a2\n")
	r.Write("b.txt", "b2\n")
	r.Write("c.txt", "c2\n")
	r.Write("new.txt", "n1\n")

	g := &Git{Dir: r.Dir}
	ctx := context.Background()

	head, err := g.HeadSHA(ctx)
	if err != nil || len(head) != 40 {
		t.Fatalf("HeadSHA = %q, %v", head, err)
	}
	if exists, err := g.BranchExists(ctx, "chore/test"); err != nil || exists {
		t.Fatalf("BranchExists = %v, %v", exists, err)
	}
	if err := g.StagePaths(ctx, []string{"a.txt", "new.txt"}); err != nil {
		t.Fatalf("StagePaths: %v", err)
	}
	staged, err := g.StagedPaths(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(staged, ",") != "a.txt,new.txt" && strings.Join(staged, ",") != "new.txt,a.txt" {
		t.Fatalf("staged = %v, want only a.txt and new.txt", staged)
	}
	if err := g.StagePaths(ctx, nil); err == nil {
		t.Error("StagePaths(nil) should error")
	}

	same, err := g.HeadSHA(ctx)
	if err != nil || same != head {
		t.Errorf("HEAD moved before commit")
	}

	sha, err := g.Commit(ctx, "test: exact paths")
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if sha == head || len(sha) != 40 {
		t.Fatalf("new commit sha = %q (old %q)", sha, head)
	}
	names := r.Git("show", "--pretty=format:", "--name-only", "HEAD")
	if names != "a.txt\nnew.txt" && names != "new.txt\na.txt" {
		t.Errorf("commit files = %q, want only a.txt and new.txt", names)
	}
	// Unstaged files remain dirty in the working tree, untouched by the commit.
	if unstaged := r.Git("diff", "--name-only"); unstaged != "b.txt\nc.txt" {
		t.Errorf("unstaged files were touched: %q", unstaged)
	}

	// New branch: staging a deletion then committing.
	if err := g.CheckoutNewBranch(ctx, "chore/test-branch"); err != nil {
		t.Fatalf("CheckoutNewBranch: %v", err)
	}
	if r.Branch() != "chore/test-branch" {
		t.Fatalf("branch = %q", r.Branch())
	}
	if exists, err := g.BranchExists(ctx, "chore/test-branch"); err != nil || !exists {
		t.Fatalf("BranchExists after checkout = %v, %v", exists, err)
	}
	if err := g.CheckoutNewBranch(ctx, "chore/test-branch"); err == nil {
		t.Error("creating an existing branch should fail")
	}
}

func TestGitPushToLocalBareRemote(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Write("a.txt", "a1\n")
	r.CommitAll("init")

	remote := filepath.Join(t.TempDir(), "remote.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", remote).CombinedOutput(); err != nil {
		t.Fatalf("init bare: %v\n%s", err, out)
	}
	r.Git("remote", "add", "origin", remote)

	g := &Git{Dir: r.Dir, Remote: "origin"}
	ctx := context.Background()
	if err := g.CheckoutNewBranch(ctx, "chore/push-me"); err != nil {
		t.Fatal(err)
	}
	r.Write("a.txt", "a2\n")
	if err := g.StagePaths(ctx, []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Commit(ctx, "feat: pushable"); err != nil {
		t.Fatal(err)
	}
	if err := g.Push(ctx, "chore/push-me"); err != nil {
		t.Fatalf("Push: %v", err)
	}
	ref := exec.Command("git", "--git-dir="+remote, "show-ref", "--verify", "refs/heads/chore/push-me")
	if err := ref.Run(); err != nil {
		t.Fatalf("pushed branch missing in remote: %v", err)
	}
	url, err := g.RemoteURL(ctx, "origin")
	if err != nil || url != remote {
		t.Fatalf("RemoteURL = %q, %v", url, err)
	}
	// Upstream tracking configured by -u.
	if got := r.Git("rev-parse", "--abbrev-ref", "chore/push-me@{upstream}"); got != "origin/chore/push-me" {
		t.Errorf("upstream = %q", got)
	}
}

func TestPushHeadToBranchMirrorsWithoutTouchingProtectedRef(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Write("a.txt", "a1\n")
	r.CommitAll("init")

	bare := filepath.Join(t.TempDir(), "remote.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", bare).CombinedOutput(); err != nil {
		t.Fatalf("init bare: %v\n%s", err, out)
	}
	r.Git("remote", "add", "origin", bare)

	g := &Git{Dir: r.Dir, Remote: "origin"}
	ctx := context.Background()
	r.Write("a.txt", "a2\n")
	if err := g.StagePaths(ctx, []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	tip, err := g.Commit(ctx, "feat: autosave me")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.PushHeadToBranch(ctx, "origin", "autosave/main"); err != nil {
		t.Fatalf("PushHeadToBranch: %v", err)
	}
	out, err := exec.Command("git", "--git-dir="+bare, "rev-parse", "refs/heads/autosave/main").Output()
	if err != nil || strings.TrimSpace(string(out)) != tip {
		t.Fatalf("remote autosave/main = %q, %v; want %q", strings.TrimSpace(string(out)), err, tip)
	}
	// The protected ref must NOT have been created/updated on the remote.
	if err := exec.Command("git", "--git-dir="+bare, "show-ref", "--verify", "--quiet", "refs/heads/main").Run(); err == nil {
		t.Fatal("PushHeadToBranch must not create refs/heads/main on the remote")
	}
	// Local branch is untouched (still main, no upstream required).
	if got := r.Branch(); got != "main" {
		t.Errorf("local branch = %q", got)
	}
}

func TestGitPushFailureAndBadRemote(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Write("a.txt", "a1\n")
	r.CommitAll("init")
	r.Git("remote", "add", "broken", filepath.Join(t.TempDir(), "does", "not", "exist.git"))

	g := &Git{Dir: r.Dir, Remote: "broken"}
	if err := g.Push(context.Background(), "main"); err == nil {
		t.Fatal("expected push to missing remote to fail")
	}
	if _, err := (&Git{Dir: r.Dir}).RemoteURL(context.Background(), "nosuchremote"); err == nil {
		t.Fatal("expected error for unknown remote")
	}
}
