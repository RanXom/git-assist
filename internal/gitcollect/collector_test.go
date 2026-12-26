package gitcollect

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git-assist/internal/testutil"
)

func baseRepo(t *testing.T) *testutil.Repo {
	t.Helper()
	r := testutil.NewRepo(t)
	r.Write("src/app.py", "def a():\n    return 1\n")
	r.Write("docs/old.md", "old doc\n")
	r.Write("docs/delete_me.txt", "bye\n")
	r.CommitAll("initial commit")
	return r
}

func TestCollectBasicWorkingTree(t *testing.T) {
	r := baseRepo(t)
	head := r.Git("rev-parse", "--short=7", "HEAD")

	r.Write("src/app.py", "def a():\n    return 1\n\ndef b():\n    return 2\n")
	r.Write("tests/test_app.py", "def test_b():\n    assert b() == 2\n")
	r.Remove("docs/delete_me.txt")
	if err := os.Rename(filepath.Join(r.Dir, "docs/old.md"), filepath.Join(r.Dir, "docs/new.md")); err != nil {
		t.Fatal(err)
	}
	r.Write("asset.dat", "abc\x00def") // untracked binary

	payload, root, err := Collect(context.Background(), r.Dir, DefaultOptions())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if root != r.Dir {
		t.Errorf("root = %q, want %q", root, r.Dir)
	}
	if payload.Repo != "local/"+filepath.Base(r.Dir) {
		t.Errorf("repo = %q", payload.Repo)
	}
	if payload.Branch != "main" || payload.BaseRef != "HEAD" || payload.HeadSHA != head {
		t.Errorf("refs wrong: branch=%q base=%q head=%q (want %q)", payload.Branch, payload.BaseRef, payload.HeadSHA, head)
	}
	if payload.Truncated {
		t.Error("payload unexpectedly truncated")
	}
	if err := payload.Validate(); err != nil {
		t.Fatalf("payload invalid: %v", err)
	}

	byPath := map[string]int{}
	for i, f := range payload.Files {
		byPath[f.Path] = i
	}
	wantPaths := []string{"docs/delete_me.txt", "docs/new.md", "docs/old.md", "src/app.py", "tests/test_app.py"}
	if len(payload.Files) != len(wantPaths) {
		t.Fatalf("files = %d (%v), want %d", len(payload.Files), keys(byPath), len(wantPaths))
	}
	// sorted by path
	var gotPaths []string
	for _, f := range payload.Files {
		gotPaths = append(gotPaths, f.Path)
	}
	if strings.Join(gotPaths, ",") != strings.Join(wantPaths, ",") {
		t.Errorf("paths not sorted: %v", gotPaths)
	}

	app := payload.Files[byPath["src/app.py"]]
	if app.Status != "M" || app.Additions != 3 || app.Deletions != 0 {
		t.Errorf("src/app.py = %+v", app)
	}
	if !strings.Contains(app.Patch, "+def b():") {
		t.Errorf("src/app.py patch missing addition: %q", app.Patch)
	}

	newTest := payload.Files[byPath["tests/test_app.py"]]
	if newTest.Status != "A" || newTest.Additions != 2 || newTest.Deletions != 0 {
		t.Errorf("tests/test_app.py = %+v", newTest)
	}
	if !strings.Contains(newTest.Patch, "--- /dev/null") || !strings.Contains(newTest.Patch, "+def test_b():") {
		t.Errorf("untracked patch unexpected: %q", newTest.Patch)
	}

	del := payload.Files[byPath["docs/delete_me.txt"]]
	if del.Status != "D" || del.Deletions != 1 {
		t.Errorf("deleted file = %+v", del)
	}
	if !strings.Contains(del.Patch, "-bye") {
		t.Errorf("deleted patch missing removal: %q", del.Patch)
	}

	// Rename is normalized to D (old) + A (new, untracked).
	if old := payload.Files[byPath["docs/old.md"]]; old.Status != "D" {
		t.Errorf("old rename path = %+v", old)
	}
	if nw := payload.Files[byPath["docs/new.md"]]; nw.Status != "A" || !strings.Contains(nw.Patch, "+old doc") {
		t.Errorf("new rename path = %+v", nw)
	}

	if _, ok := byPath["asset.dat"]; ok {
		t.Error("binary untracked file should be stripped")
	}
}

func keys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestCollectStagedOnly(t *testing.T) {
	r := baseRepo(t)
	r.Write("src/app.py", "def a():\n    return 1\n# staged line\n")
	r.Git("add", "src/app.py")
	// Unstaged edit on top of the staged version, plus another unstaged file.
	r.Write("src/app.py", "def a():\n    return 1\n# staged line\n# unstaged line\n")
	r.Write("docs/delete_me.txt", "unstaged edit\n")
	r.Write("scratch.txt", "untracked\n")

	payload, _, err := Collect(context.Background(), r.Dir, Options{Staged: true})
	if err != nil {
		t.Fatalf("Collect staged: %v", err)
	}
	if len(payload.Files) != 1 {
		t.Fatalf("staged payload files = %d, want 1: %+v", len(payload.Files), payload.Files)
	}
	f := payload.Files[0]
	if f.Path != "src/app.py" || f.Status != "M" || f.Additions != 1 {
		t.Errorf("staged file = %+v", f)
	}
	if !strings.Contains(f.Patch, "+# staged line") {
		t.Errorf("staged patch missing staged addition: %q", f.Patch)
	}
	if strings.Contains(f.Patch, "unstaged line") {
		t.Errorf("staged patch leaked unstaged content: %q", f.Patch)
	}
}

func TestCollectNoiseFiltering(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Write("README.md", "hello\n")
	r.CommitAll("init")

	r.Write("README.md", "hello\nworld\n")
	r.Write("package-lock.json", `{"lockfileVersion": 3}`)
	r.Write("go.sum", "github.com/x/y v1.0.0 h1:abc=\n")
	r.Write("yarn.lock", "# yarn\n")
	r.Write("dist/bundle.js", "console.log(1)\n")
	r.Write("node_modules/pkg/index.js", "module.exports = 1\n")
	r.Write("src/app.min.js", "var a=1;\n")
	r.Write("assets/logo.png", "\x89PNG\r\n\x1a\n\x00\x00")
	r.Write("debug.log.lock", "locked\n")

	payload, _, err := Collect(context.Background(), r.Dir, DefaultOptions())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(payload.Files) != 1 || payload.Files[0].Path != "README.md" {
		t.Fatalf("noise not filtered: %+v", payload.Files)
	}
	if payload.Truncated {
		t.Error("noise filtering should not set truncated")
	}
}

func TestCollectOnlyNoiseIsError(t *testing.T) {
	r := testutil.NewRepo(t)
	r.WriteCommit("README.md", "hi\n", "init")
	r.Write("package-lock.json", "{}\n")
	r.Write("dist/out.js", "x\n")

	_, _, err := Collect(context.Background(), r.Dir, DefaultOptions())
	if !errors.Is(err, ErrNoReviewableChanges) {
		t.Fatalf("err = %v, want ErrNoReviewableChanges", err)
	}
}

func TestCollectCleanRepoIsError(t *testing.T) {
	r := baseRepo(t)
	_, _, err := Collect(context.Background(), r.Dir, DefaultOptions())
	if !errors.Is(err, ErrNoReviewableChanges) {
		t.Fatalf("err = %v, want ErrNoReviewableChanges", err)
	}
}

func TestCollectTruncation(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Write("a.txt", "base\n")
	r.CommitAll("init")

	long := strings.Repeat("0123456789abcdef\n", 40) // 680 bytes
	r.Write("a.txt", long)
	r.Write("b.txt", long)
	r.Write("c.txt", long)

	// Per-file patch cap.
	p, _, err := Collect(context.Background(), r.Dir, Options{MaxPatchBytes: 200, MaxTotalBytes: 100000})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if !p.Truncated {
		t.Error("expected truncated=true for per-file cap")
	}
	for _, f := range p.Files {
		if len(f.Patch) > 260 {
			t.Errorf("patch for %s not bounded: %d bytes", f.Path, len(f.Patch))
		}
		if !strings.Contains(f.Patch, "[patch truncated]") {
			t.Errorf("patch for %s missing truncation marker", f.Path)
		}
	}

	// Max file count.
	p, _, err = Collect(context.Background(), r.Dir, Options{MaxFiles: 1, MaxPatchBytes: 100000, MaxTotalBytes: 100000})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(p.Files) != 1 || !p.Truncated {
		t.Errorf("MaxFiles: files=%d truncated=%v", len(p.Files), p.Truncated)
	}

	// Total budget: one ~800 byte patch fits under 1200, a second does not.
	p, _, err = Collect(context.Background(), r.Dir, Options{MaxFiles: 10, MaxPatchBytes: 100000, MaxTotalBytes: 1200})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(p.Files) != 1 || !p.Truncated {
		t.Errorf("MaxTotalBytes: files=%d truncated=%v", len(p.Files), p.Truncated)
	}
}

func TestCollectLargeUntrackedTruncated(t *testing.T) {
	r := baseRepo(t)
	r.Write("big.txt", strings.Repeat("x", 500))
	r.Write("src/app.py", "changed\n") // keep one reviewable file so the payload is non-empty

	p, _, err := Collect(context.Background(), r.Dir, Options{MaxUntrackedBytes: 100, MaxPatchBytes: 100000, MaxTotalBytes: 100000, MaxFiles: 10})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if !p.Truncated {
		t.Error("oversized untracked file should mark payload truncated")
	}
	if len(p.Files) != 1 || p.Files[0].Path != "src/app.py" {
		t.Errorf("unexpected files: %+v", p.Files)
	}
}

func TestCollectErrors(t *testing.T) {
	t.Run("not a repo", func(t *testing.T) {
		dir := t.TempDir()
		_, _, err := Collect(context.Background(), dir, DefaultOptions())
		if err == nil || !strings.Contains(err.Error(), "not a git repository") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("missing path", func(t *testing.T) {
		_, _, err := Collect(context.Background(), filepath.Join(t.TempDir(), "nope"), DefaultOptions())
		if err == nil {
			t.Fatal("expected error for missing path")
		}
	})

	t.Run("not a directory", func(t *testing.T) {
		dir := t.TempDir()
		f := filepath.Join(dir, "file.txt")
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Collect(context.Background(), f, DefaultOptions()); err == nil {
			t.Fatal("expected error for file path")
		}
	})

	t.Run("no commits yet", func(t *testing.T) {
		r := testutil.NewRepo(t)
		r.Write("a.txt", "x")
		_, _, err := Collect(context.Background(), r.Dir, DefaultOptions())
		if err == nil || !strings.Contains(err.Error(), "no commits yet") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("detached head", func(t *testing.T) {
		r := baseRepo(t)
		r.Write("src/app.py", "changed\n")
		r.Git("checkout", "-q", "--detach", "HEAD")
		_, _, err := Collect(context.Background(), r.Dir, DefaultOptions())
		if err == nil || !strings.Contains(err.Error(), "detached HEAD") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("merge in progress", func(t *testing.T) {
		r := baseRepo(t)
		r.Write("src/app.py", "changed\n")
		if err := os.WriteFile(filepath.Join(r.Dir, ".git", "MERGE_HEAD"), []byte("deadbeef\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, _, err := Collect(context.Background(), r.Dir, DefaultOptions())
		if err == nil || !strings.Contains(err.Error(), "merge") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("subdirectory input resolves to root", func(t *testing.T) {
		r := baseRepo(t)
		r.Write("src/app.py", "changed\n")
		_, root, err := Collect(context.Background(), filepath.Join(r.Dir, "src"), DefaultOptions())
		if err != nil {
			t.Fatalf("Collect: %v", err)
		}
		if root != r.Dir {
			t.Errorf("root = %q, want %q", root, r.Dir)
		}
	})
}

func TestIsNoisePath(t *testing.T) {
	noise := []string{
		"package-lock.json", "web/yarn.lock", "pnpm-lock.yaml", "go.sum", "Cargo.lock",
		"dir/go.sum", "poetry.lock", "flake.lock", "foo.lock",
		"node_modules/a/b.js", "vendor/x/y.go", "dist/app.js", "build/out.bin",
		"coverage/lcov.info", "__pycache__/x.pyc", ".venv/lib/site.py",
		"static/app.min.js", "static/app.min.css", "src/app.js.map",
		"img/logo.PNG", "docs/manual.pdf", "release/app.tar.gz", "models/model.gguf",
		".DS_Store",
	}
	for _, p := range noise {
		if !IsNoisePath(p) {
			t.Errorf("IsNoisePath(%q) = false, want true", p)
		}
	}
	kn := []string{
		"src/app.py", "README.md", "go.mod", "internal/scan/scanner.go",
		"docs/design.md", "Makefile", "pkg/builder/plan.go", ".env", ".env.example",
		"fixtures/sample_diff.json", "src/builder.go", "config.yaml",
	}
	for _, p := range kn {
		if IsNoisePath(p) {
			t.Errorf("IsNoisePath(%q) = true, want false", p)
		}
	}
}
