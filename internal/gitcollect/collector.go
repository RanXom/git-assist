// Package gitcollect collects a reviewable diff payload from a local git
// working tree: tracked changes (staged and/or unstaged), untracked files,
// noise/binary filtering, and bounded truncation.
package gitcollect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"git-assist/internal/gitutil"
	"git-assist/internal/schema"
)

// ErrNoReviewableChanges is returned when a repo has changes but none survive
// noise/binary filtering (or there are no changes at all).
var ErrNoReviewableChanges = errors.New("no reviewable changes")

// Options controls collection bounds. Zero values fall back to defaults.
type Options struct {
	Staged            bool
	MaxFiles          int
	MaxPatchBytes     int
	MaxTotalBytes     int
	MaxUntrackedBytes int
}

// DefaultOptions returns the default collection bounds.
func DefaultOptions() Options {
	return Options{
		MaxFiles:          60,
		MaxPatchBytes:     12000,
		MaxTotalBytes:     48000,
		MaxUntrackedBytes: 2 * 1024 * 1024,
	}
}

func (o Options) withDefaults() Options {
	d := DefaultOptions()
	if o.MaxFiles <= 0 {
		o.MaxFiles = d.MaxFiles
	}
	if o.MaxPatchBytes <= 0 {
		o.MaxPatchBytes = d.MaxPatchBytes
	}
	if o.MaxTotalBytes <= 0 {
		o.MaxTotalBytes = d.MaxTotalBytes
	}
	if o.MaxUntrackedBytes <= 0 {
		o.MaxUntrackedBytes = d.MaxUntrackedBytes
	}
	return o
}

type change struct {
	path      string
	status    string
	untracked bool
}

// stableGitConfig keeps diff output independent of the user's git config.
var stableGitConfig = []string{
	"-c", "core.quotepath=false",
	"-c", "color.ui=false",
	"-c", "diff.noprefix=false",
	"-c", "diff.mnemonicPrefix=false",
}

func runGit(ctx context.Context, dir string, args ...string) (gitutil.Result, error) {
	full := append(append([]string{}, stableGitConfig...), args...)
	return gitutil.Run(ctx, dir, full...)
}

// Collect inspects repoPath and returns the raw (unredacted) diff payload plus
// the resolved repository root. Callers must scan/redact before persisting.
func Collect(ctx context.Context, repoPath string, opts Options) (*schema.DiffPayload, string, error) {
	opts = opts.withDefaults()

	abs, err := filepath.Abs(repoPath)
	if err != nil {
		return nil, "", fmt.Errorf("resolve repo path: %w", err)
	}
	st, err := os.Stat(abs)
	if err != nil {
		return nil, "", fmt.Errorf("repo path: %w", err)
	}
	if !st.IsDir() {
		return nil, "", fmt.Errorf("repo path %s is not a directory", abs)
	}

	topRes, err := gitutil.Run(ctx, abs, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, "", err
	}
	if topRes.ExitCode != 0 {
		return nil, "", fmt.Errorf("not a git repository: %s", abs)
	}
	root := strings.TrimSpace(topRes.Stdout)

	if err := checkNoOperationInProgress(ctx, root); err != nil {
		return nil, root, err
	}

	headRes, err := gitutil.Run(ctx, root, "rev-parse", "--short=7", "HEAD")
	if err != nil {
		return nil, root, err
	}
	if headRes.ExitCode != 0 {
		return nil, root, fmt.Errorf("repository %s has no commits yet (HEAD is unborn); create an initial commit first", root)
	}
	headSHA := strings.TrimSpace(headRes.Stdout)

	brRes, err := gitutil.Run(ctx, root, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return nil, root, err
	}
	branch := strings.TrimSpace(brRes.Stdout)
	if brRes.ExitCode != 0 || branch == "" || branch == "HEAD" {
		return nil, root, fmt.Errorf("detached HEAD is not supported; checkout a branch first")
	}

	changes, err := listChanges(ctx, root, opts.Staged)
	if err != nil {
		return nil, root, err
	}

	var kept []change
	skippedNoise := 0
	for _, ch := range changes {
		if IsNoisePath(ch.path) {
			skippedNoise++
			continue
		}
		kept = append(kept, ch)
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].path < kept[j].path })

	files := make([]schema.DiffFile, 0, len(kept))
	truncated := false
	skippedBinary := 0
	totalBytes := 0
	for _, ch := range kept {
		if len(files) >= opts.MaxFiles {
			truncated = true
			break
		}
		df, skip, trunc, err := buildFile(ctx, root, ch, opts)
		if err != nil {
			return nil, root, err
		}
		if trunc {
			truncated = true
		}
		if skip {
			skippedBinary++
			continue
		}
		if totalBytes+len(df.Patch) > opts.MaxTotalBytes {
			truncated = true
			break
		}
		totalBytes += len(df.Patch)
		files = append(files, df)
	}

	if len(files) == 0 {
		return nil, root, fmt.Errorf("%w: %d changed path(s), all filtered (noise/lockfiles/artifacts: %d, binary/oversized: %d)",
			ErrNoReviewableChanges, len(changes), skippedNoise, skippedBinary)
	}

	payload := &schema.DiffPayload{
		Repo:      "local/" + filepath.Base(root),
		Branch:    branch,
		BaseRef:   "HEAD",
		HeadSHA:   headSHA,
		Files:     files,
		Truncated: truncated,
	}
	return payload, root, nil
}

func checkNoOperationInProgress(ctx context.Context, root string) error {
	ops := []struct {
		name  string
		label string
	}{
		{"MERGE_HEAD", "merge"},
		{"REBASE_HEAD", "rebase"},
		{"rebase-merge", "rebase"},
		{"rebase-apply", "rebase/am"},
		{"CHERRY_PICK_HEAD", "cherry-pick"},
		{"REVERT_HEAD", "revert"},
		{"BISECT_LOG", "bisect"},
	}
	for _, op := range ops {
		res, err := gitutil.Run(ctx, root, "rev-parse", "--git-path", op.name)
		if err != nil {
			return err
		}
		if res.ExitCode != 0 {
			continue
		}
		p := strings.TrimSpace(res.Stdout)
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, p)
		}
		if _, err := os.Stat(p); err == nil {
			return fmt.Errorf("a %s operation is in progress; finish or abort it before preparing", op.label)
		}
	}
	return nil
}

func splitNul(s string) []string {
	parts := strings.Split(s, "\x00")
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}

func listChanges(ctx context.Context, root string, staged bool) ([]change, error) {
	args := []string{"diff", "--name-status", "-z", "--no-renames"}
	if staged {
		args = append(args, "--cached")
	}
	args = append(args, "HEAD")
	res, err := runGit(ctx, root, args...)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, gitutil.Failure(args, res)
	}
	tokens := splitNul(res.Stdout)
	var out []change
	for i := 0; i+1 < len(tokens); i += 2 {
		status, p := tokens[i], tokens[i+1]
		if status == "" || p == "" {
			continue
		}
		letter := status[:1]
		if letter == "T" {
			letter = "M" // typechange (e.g. symlink <-> file) treated as modify
		}
		out = append(out, change{path: p, status: letter})
	}
	if !staged {
		lsRes, err := runGit(ctx, root, "ls-files", "--others", "--exclude-standard", "-z")
		if err != nil {
			return nil, err
		}
		if lsRes.ExitCode != 0 {
			return nil, gitutil.Failure([]string{"ls-files", "--others"}, lsRes)
		}
		for _, p := range splitNul(lsRes.Stdout) {
			if p != "" {
				out = append(out, change{path: p, status: "A", untracked: true})
			}
		}
	}
	return out, nil
}

func buildFile(ctx context.Context, root string, ch change, opts Options) (df schema.DiffFile, skip bool, trunc bool, err error) {
	if ch.untracked {
		return buildUntracked(ctx, root, ch, opts)
	}

	// numstat first: gives line counts and reliably detects binary files.
	numArgs := []string{"diff", "--numstat", "-z", "--no-renames"}
	if opts.Staged {
		numArgs = append(numArgs, "--cached")
	}
	numArgs = append(numArgs, "HEAD", "--", ch.path)
	nres, err := runGit(ctx, root, numArgs...)
	if err != nil {
		return df, false, false, err
	}
	if nres.ExitCode != 0 {
		return df, false, false, gitutil.Failure(numArgs, nres)
	}
	fields := strings.Split(strings.TrimSuffix(splitNulFirst(nres.Stdout), "\x00"), "\t")
	if len(fields) < 3 {
		return df, true, false, nil // disappeared or nothing to diff
	}
	if fields[0] == "-" || fields[1] == "-" {
		return df, true, false, nil // binary
	}
	adds, err1 := strconv.Atoi(fields[0])
	dels, err2 := strconv.Atoi(fields[1])
	if err1 != nil || err2 != nil {
		return df, false, false, fmt.Errorf("parse numstat for %s: %q", ch.path, nres.Stdout)
	}

	patchArgs := []string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", "--unified=3", "--no-renames"}
	if opts.Staged {
		patchArgs = append(patchArgs, "--cached")
	}
	patchArgs = append(patchArgs, "HEAD", "--", ch.path)
	pres, err := runGit(ctx, root, patchArgs...)
	if err != nil {
		return df, false, false, err
	}
	if pres.ExitCode != 0 {
		return df, false, false, gitutil.Failure(patchArgs, pres)
	}
	patch, t := truncatePatch(pres.Stdout, opts.MaxPatchBytes)
	return schema.DiffFile{
		Path:      ch.path,
		Status:    ch.status,
		Additions: adds,
		Deletions: dels,
		Patch:     patch,
	}, false, t, nil
}

func splitNulFirst(s string) string {
	if i := strings.IndexByte(s, 0); i >= 0 {
		return s[:i]
	}
	return s
}

func buildUntracked(ctx context.Context, root string, ch change, opts Options) (df schema.DiffFile, skip bool, trunc bool, err error) {
	full := filepath.Join(root, filepath.FromSlash(ch.path))
	st, err := os.Stat(full)
	if err != nil {
		// File vanished between listing and reading: treat as skipped + incomplete.
		return df, true, true, nil
	}
	if st.Size() > int64(opts.MaxUntrackedBytes) {
		return df, true, true, nil
	}
	f, err := os.Open(full)
	if err != nil {
		return df, false, false, err
	}
	sniff := make([]byte, 8192)
	n, _ := f.Read(sniff)
	f.Close()
	if bytes.IndexByte(sniff[:n], 0) >= 0 {
		return df, true, false, nil // binary
	}

	// "/dev/null" rather than os.DevNull ("NUL" on Windows): Git for Windows is
	// an MSYS2 binary that resolves the POSIX null device on every platform,
	// while "NUL" is not reliably accepted by `git diff --no-index`.
	args := []string{"diff", "--no-index", "--no-color", "--no-ext-diff", "--no-textconv", "--unified=3", "--", "/dev/null", ch.path}
	res, err := runGit(ctx, root, args...)
	if err != nil {
		return df, false, false, err
	}
	if res.ExitCode != 0 && res.ExitCode != 1 {
		return df, false, false, gitutil.Failure(args, res)
	}
	adds, dels := countPatchLines(res.Stdout)
	patch, t := truncatePatch(res.Stdout, opts.MaxPatchBytes)
	return schema.DiffFile{
		Path:      ch.path,
		Status:    "A",
		Additions: adds,
		Deletions: dels,
		Patch:     patch,
	}, false, t, nil
}

// countPatchLines counts added/removed lines inside hunks (ignores headers).
func countPatchLines(patch string) (adds, dels int) {
	inHunk := false
	for _, line := range strings.Split(patch, "\n") {
		if strings.HasPrefix(line, "@@") {
			inHunk = true
			continue
		}
		if !inHunk {
			continue
		}
		switch {
		case strings.HasPrefix(line, "+"):
			adds++
		case strings.HasPrefix(line, "-"):
			dels++
		}
	}
	return adds, dels
}

func truncatePatch(patch string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(patch) <= maxBytes {
		return patch, false
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(patch[cut]) {
		cut--
	}
	return patch[:cut] + "\n... [patch truncated]\n", true
}

// Noise patterns: lockfiles, build artifacts, minified bundles, media and
// archives. Noise is stripped before secret scanning and summarization.
var noisePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(^|/)(node_modules|vendor|dist|build|out|target|coverage|__pycache__|\.next|\.nuxt|\.svelte-kit|\.venv|venv|\.cache|\.pytest_cache|\.mypy_cache|\.gradle|\.tox|\.terraform|\.parcel-cache|\.idea|\.vscode)/`),
	regexp.MustCompile(`(^|/)(package-lock\.json|npm-shrinkwrap\.json|yarn\.lock|pnpm-lock\.yaml|bun\.lockb?|go\.sum|go\.work\.sum|Cargo\.lock|poetry\.lock|Pipfile\.lock|uv\.lock|composer\.lock|Gemfile\.lock|flake\.lock|pubspec\.lock|mix\.lock|Podfile\.lock|Package\.resolved|gradle\.lockfile|packages\.lock\.json|\.DS_Store)$`),
	regexp.MustCompile(`\.lock$`),
	regexp.MustCompile(`\.min\.(js|css)$`),
	regexp.MustCompile(`\.(map|pyc|pyo|class|o|obj|so|dylib|dll|exe|a|lib|wasm)$`),
	regexp.MustCompile(`(?i)\.(png|jpe?g|gif|webp|ico|bmp|tiff?|pdf|zip|tar|gz|tgz|bz2|xz|7z|rar|jar|war|ear|mp3|mp4|m4a|mov|avi|mkv|webm|wav|flac|ogg|woff2?|ttf|otf|eot|db|sqlite3?|gguf)$`),
}

// IsNoisePath reports whether a repo-relative path should be stripped.
func IsNoisePath(p string) bool {
	sp := strings.ReplaceAll(p, "\\", "/")
	for _, re := range noisePatterns {
		if re.MatchString(sp) {
			return true
		}
	}
	return false
}
