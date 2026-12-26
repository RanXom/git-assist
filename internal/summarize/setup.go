package summarize

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"git-assist/internal/config"
)

// Pinned local engine artifacts. llm setup downloads exactly these versions
// and verifies their SHA-256 checksums, so flags and behavior are reproducible.
const (
	PinnedLlamaTag     = "b13718"
	ModelDownloadURL   = "https://huggingface.co/Qwen/Qwen2.5-Coder-1.5B-Instruct-GGUF/resolve/main/qwen2.5-coder-1.5b-instruct-q4_k_m.gguf"
	ModelSHA256        = "cc324af070c2ecbfd324a30884d2f951a7ff756aba85cb811a6ec436933bb046"
	llamaReleaseURLFmt = "https://github.com/ggml-org/llama.cpp/releases/download/%s/%s"
)

type llamaAsset struct {
	name   string
	sha256 string
}

// llamaAssets maps GOOS/GOARCH to the pinned llama.cpp CPU release for that
// platform. Binaries total 16-28 MB per platform.
var llamaAssets = map[string]llamaAsset{
	"linux/amd64":   {"llama-" + PinnedLlamaTag + "-bin-ubuntu-x64.tar.gz", "0aeb71e7a2227da4e52ce64b9af50a5eb7d232730f846cd3d586392cbd50e0ff"},
	"linux/arm64":   {"llama-" + PinnedLlamaTag + "-bin-ubuntu-arm64.tar.gz", "1c5379eb3ff660da4472248c08b17ea96bba4b433c4350ce69fe2aa017d7891b"},
	"darwin/arm64":  {"llama-" + PinnedLlamaTag + "-bin-macos-arm64.tar.gz", "51e7cdb802fd2cf885bee0ef85ae0af97c4d39527b25d0cc19825ac86fbfd852"},
	"windows/amd64": {"llama-" + PinnedLlamaTag + "-bin-win-cpu-x64.zip", "ca89c205048e38ec40f2408b8b9d1b5092db20c12e1ad4c71596c2c6f96a5c78"},
	"windows/arm64": {"llama-" + PinnedLlamaTag + "-bin-win-cpu-arm64.zip", "6497a5d62c2417701ce5d7ec1080df771ca4f9cb6acee4f2d6c2785d67832ed9"},
}

// LlamaAssetURL returns the pinned download URL, SHA-256 and file name for a
// platform.
func LlamaAssetURL(goos, goarch string) (url, sha, name string, ok bool) {
	a, ok := llamaAssets[goos+"/"+goarch]
	if !ok {
		return "", "", "", false
	}
	return fmt.Sprintf(llamaReleaseURLFmt, PinnedLlamaTag, a.name), a.sha256, a.name, true
}

// ProgressFunc reports download progress (total may be -1 when unknown).
type ProgressFunc func(name string, done, total int64)

// SetupOptions configures SetupLLM.
type SetupOptions struct {
	DataDir     string
	GOOS        string
	GOARCH      string
	ModelURL    string
	ModelSHA256 string
	Force       bool
	HTTP        *http.Client
	Progress    ProgressFunc

	// Test seams: override the pinned llama.cpp archive URL/checksum/name.
	LlamaAssetURL  string
	LlamaAssetSHA  string
	LlamaAssetName string
}

// SetupResult describes what SetupLLM installed or found already present.
type SetupResult struct {
	ServerBin     string `json:"server_bin"`
	ServerSkipped bool   `json:"server_skipped"`
	ModelPath     string `json:"model_path"`
	ModelSkipped  bool   `json:"model_skipped"`
	Tag           string `json:"tag"`
}

// SetupLLM downloads (if missing) the pinned llama-server CPU build and the
// default GGUF model into <DataDir>/{bin,models}, verifying checksums.
func SetupLLM(ctx context.Context, opts SetupOptions) (*SetupResult, error) {
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	if opts.GOARCH == "" {
		opts.GOARCH = runtime.GOARCH
	}
	if opts.HTTP == nil {
		opts.HTTP = &http.Client{}
	}
	if opts.ModelURL == "" {
		opts.ModelURL = ModelDownloadURL
	}
	if opts.ModelSHA256 == "" {
		opts.ModelSHA256 = ModelSHA256
	}
	if opts.DataDir == "" {
		return nil, fmt.Errorf("setup: data dir is required")
	}

	assetURL, assetSHA, assetName, ok := LlamaAssetURL(opts.GOOS, opts.GOARCH)
	if opts.LlamaAssetURL != "" {
		assetURL, assetSHA, assetName, ok = opts.LlamaAssetURL, opts.LlamaAssetSHA, opts.LlamaAssetName, true
	}
	if !ok {
		return nil, fmt.Errorf("no pinned llama-server build for %s/%s; install llama.cpp manually and set LLAMA_SERVER_BIN (or LLM_BASE_URL)", opts.GOOS, opts.GOARCH)
	}

	binRoot := filepath.Join(opts.DataDir, "bin")
	tagDir := filepath.Join(binRoot, "llama-"+PinnedLlamaTag)
	downloadsDir := filepath.Join(opts.DataDir, "downloads")
	res := &SetupResult{Tag: PinnedLlamaTag}

	// 1. llama-server release archive.
	if existing := findServerBin(tagDir); existing != "" && !opts.Force {
		res.ServerBin = existing
		res.ServerSkipped = true
	} else {
		if err := os.MkdirAll(downloadsDir, 0o750); err != nil {
			return nil, fmt.Errorf("create downloads dir: %w", err)
		}
		if opts.Force {
			_ = os.RemoveAll(tagDir)
		}
		archive := filepath.Join(downloadsDir, assetName)
		defer os.Remove(archive)
		if err := downloadVerified(ctx, opts.HTTP, assetURL, archive, assetSHA, assetName, opts.Progress); err != nil {
			return nil, err
		}
		if strings.HasSuffix(assetName, ".zip") {
			if err := os.RemoveAll(tagDir); err != nil {
				return nil, err
			}
			if err := os.MkdirAll(tagDir, 0o750); err != nil {
				return nil, err
			}
			if err := extractZip(archive, tagDir); err != nil {
				return nil, fmt.Errorf("extract %s: %w", assetName, err)
			}
		} else {
			if err := os.MkdirAll(binRoot, 0o750); err != nil {
				return nil, err
			}
			if err := extractTarGz(archive, binRoot); err != nil {
				return nil, fmt.Errorf("extract %s: %w", assetName, err)
			}
		}
		bin := findServerBin(tagDir)
		if bin == "" {
			return nil, fmt.Errorf("extracted %s but no llama-server binary found under %s", assetName, tagDir)
		}
		res.ServerBin = bin
	}

	// 2. GGUF model.
	modelDir := filepath.Join(opts.DataDir, "models")
	modelPath := filepath.Join(modelDir, config.DefaultModelFile)
	if match, _ := fileSHA256Matches(modelPath, opts.ModelSHA256); match && !opts.Force {
		res.ModelPath = modelPath
		res.ModelSkipped = true
	} else {
		if err := os.MkdirAll(modelDir, 0o750); err != nil {
			return nil, err
		}
		part := modelPath + ".part"
		if err := downloadVerified(ctx, opts.HTTP, opts.ModelURL, part, opts.ModelSHA256, config.DefaultModelFile, opts.Progress); err != nil {
			return nil, err
		}
		// On Windows os.Rename fails when the destination exists, so drop any
		// outdated/corrupt model first (it is about to be replaced by a
		// checksum-verified download).
		_ = os.Remove(modelPath)
		if err := os.Rename(part, modelPath); err != nil {
			return nil, fmt.Errorf("move model into place: %w", err)
		}
		res.ModelPath = modelPath
	}
	return res, nil
}

// findServerBin locates llama-server (or llama-server.exe) under dir.
func findServerBin(dir string) string {
	var found string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		switch d.Name() {
		case "llama-server", "llama-server.exe":
			found = p
			return fs.SkipAll
		}
		return nil
	})
	return found
}

func fileSHA256Matches(path, want string) (bool, error) {
	if want == "" {
		return false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return strings.EqualFold(hex.EncodeToString(h.Sum(nil)), want), nil
}

type progressWriter struct {
	w        io.Writer
	name     string
	total    int64
	done     int64
	last     time.Time
	progress ProgressFunc
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.done += int64(n)
	if p.progress != nil && time.Since(p.last) > 200*time.Millisecond {
		p.last = time.Now()
		p.progress(p.name, p.done, p.total)
	}
	return n, err
}

// downloadVerified downloads url to dest and verifies its SHA-256 (when
// wantSHA is non-empty). On failure dest is removed.
func downloadVerified(ctx context.Context, client *http.Client, url, dest, wantSHA, name string, progress ProgressFunc) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("download %s: %w", name, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: HTTP %s", name, resp.Status)
	}
	f, err := os.Create(dest)
	if err != nil {
		return fmt.Errorf("create %s: %w", dest, err)
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(dest)
	}
	h := sha256.New()
	pw := &progressWriter{w: io.MultiWriter(f, h), name: name, total: resp.ContentLength, progress: progress}
	if _, err := io.Copy(pw, resp.Body); err != nil {
		cleanup()
		return fmt.Errorf("download %s: %w", name, err)
	}
	if progress != nil {
		progress(name, pw.done, resp.ContentLength)
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync %s: %w", dest, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(dest)
		return fmt.Errorf("close %s: %w", dest, err)
	}
	if wantSHA != "" {
		got := hex.EncodeToString(h.Sum(nil))
		if !strings.EqualFold(got, wantSHA) {
			_ = os.Remove(dest)
			return fmt.Errorf("checksum mismatch for %s: got %s, want %s", name, got, wantSHA)
		}
	}
	return nil
}

// safeJoin joins base and an archive entry name, rejecting escapes.
func safeJoin(base, name string) (string, error) {
	cleanBase := filepath.Clean(base)
	target := filepath.Clean(filepath.Join(cleanBase, filepath.FromSlash(name)))
	if target != cleanBase && !strings.HasPrefix(target, cleanBase+string(os.PathSeparator)) {
		return "", fmt.Errorf("archive entry %q escapes destination", name)
	}
	return target, nil
}

func extractTarGz(archivePath, destDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open gzip: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read tar: %w", err)
		}
		target, err := safeJoin(destDir, hdr.Name)
		if err != nil {
			return err
		}
		mode := hdr.FileInfo().Mode()
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode.Perm()|0o600)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		case tar.TypeLink:
			linkTarget, err := safeJoin(destDir, hdr.Linkname)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Link(linkTarget, target); err != nil {
				return err
			}
		}
	}
}

func extractZip(archivePath, destDir string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, zf := range zr.File {
		target, err := safeJoin(destDir, zf.Name)
		if err != nil {
			return err
		}
		if zf.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, zf.Mode().Perm()|0o600)
		if err != nil {
			rc.Close()
			return err
		}
		if _, err := io.Copy(out, rc); err != nil {
			out.Close()
			rc.Close()
			return err
		}
		rc.Close()
		if err := out.Close(); err != nil {
			return err
		}
	}
	return nil
}
