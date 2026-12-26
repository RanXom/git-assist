package summarize

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"git-assist/internal/config"
)

type tarEntry struct {
	name    string
	typ     byte
	mode    int64
	content string
	link    string
}

func makeTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		hdr := &tar.Header{Name: e.name, Mode: mode, Typeflag: typ, Linkname: e.link}
		if typ == tar.TypeReg {
			hdr.Size = int64(len(e.content))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.content)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func TestSetupLLMDownloadVerifyAndSkip(t *testing.T) {
	tarBytes := makeTarGz(t, []tarEntry{
		{name: "llama-" + PinnedLlamaTag + "/", typ: tar.TypeDir, mode: 0o755},
		{name: "llama-" + PinnedLlamaTag + "/llama-server", mode: 0o755, content: "#!/bin/sh\necho fake server\n"},
		{name: "llama-" + PinnedLlamaTag + "/libggml.so.1", mode: 0o644, content: "fake lib"},
		{name: "llama-" + PinnedLlamaTag + "/libggml.so", typ: tar.TypeSymlink, link: "libggml.so.1"},
	})
	modelBytes := []byte("fake gguf weights for setup test")

	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		switch r.URL.Path {
		case "/asset.tar.gz":
			_, _ = w.Write(tarBytes)
		case "/model.gguf":
			_, _ = w.Write(modelBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dataDir := t.TempDir()
	var progressCalls int
	opts := SetupOptions{
		DataDir:        dataDir,
		GOOS:           "linux",
		GOARCH:         "amd64",
		ModelURL:       srv.URL + "/model.gguf",
		ModelSHA256:    sha256Hex(modelBytes),
		LlamaAssetURL:  srv.URL + "/asset.tar.gz",
		LlamaAssetSHA:  sha256Hex(tarBytes),
		LlamaAssetName: "llama-test.tar.gz",
		Progress: func(name string, done, total int64) {
			progressCalls++
		},
	}

	res, err := SetupLLM(context.Background(), opts)
	if err != nil {
		t.Fatalf("SetupLLM: %v", err)
	}
	wantBin := filepath.Join(dataDir, "bin", "llama-"+PinnedLlamaTag, "llama-server")
	if res.ServerBin != wantBin || res.ServerSkipped {
		t.Errorf("ServerBin = %q skipped=%v, want %q", res.ServerBin, res.ServerSkipped, wantBin)
	}
	fi, err := os.Stat(wantBin)
	if err != nil {
		t.Fatalf("stat server binary: %v", err)
	}
	if fi.Mode().Perm()&0o111 == 0 {
		t.Errorf("server binary not executable: %v", fi.Mode())
	}
	if data, _ := os.ReadFile(wantBin); !strings.Contains(string(data), "fake server") {
		t.Errorf("server content unexpected: %q", data)
	}
	// Symlink inside the archive must resolve to its target.
	if data, err := os.ReadFile(filepath.Join(dataDir, "bin", "llama-"+PinnedLlamaTag, "libggml.so")); err != nil || string(data) != "fake lib" {
		t.Errorf("symlink not extracted correctly: %q, %v", data, err)
	}

	wantModel := filepath.Join(dataDir, "models", config.DefaultModelFile)
	if res.ModelPath != wantModel || res.ModelSkipped {
		t.Errorf("ModelPath = %q skipped=%v, want %q", res.ModelPath, res.ModelSkipped, wantModel)
	}
	if data, _ := os.ReadFile(wantModel); !bytes.Equal(data, modelBytes) {
		t.Errorf("model content mismatch")
	}
	if res.Tag != PinnedLlamaTag {
		t.Errorf("Tag = %q", res.Tag)
	}
	if progressCalls == 0 {
		t.Error("progress callback never called")
	}
	if hits["/asset.tar.gz"] != 1 || hits["/model.gguf"] != 1 {
		t.Fatalf("unexpected download hits: %v", hits)
	}

	// Second run verifies existing files and skips downloads.
	res2, err := SetupLLM(context.Background(), opts)
	if err != nil {
		t.Fatalf("second SetupLLM: %v", err)
	}
	if !res2.ServerSkipped || !res2.ModelSkipped {
		t.Errorf("expected both skipped: %+v", res2)
	}
	if hits["/asset.tar.gz"] != 1 || hits["/model.gguf"] != 1 {
		t.Fatalf("second run re-downloaded: %v", hits)
	}

	// Force re-downloads.
	opts.Force = true
	res3, err := SetupLLM(context.Background(), opts)
	if err != nil {
		t.Fatalf("forced SetupLLM: %v", err)
	}
	if res3.ServerSkipped || res3.ModelSkipped {
		t.Errorf("force should re-download: %+v", res3)
	}
	if hits["/asset.tar.gz"] != 2 || hits["/model.gguf"] != 2 {
		t.Fatalf("force did not re-download: %v", hits)
	}
}

func TestSetupLLMChecksumMismatch(t *testing.T) {
	tarBytes := makeTarGz(t, []tarEntry{
		{name: "llama-" + PinnedLlamaTag + "/llama-server", mode: 0o755, content: "bin"},
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(tarBytes)
	}))
	defer srv.Close()

	t.Run("archive mismatch", func(t *testing.T) {
		dataDir := t.TempDir()
		_, err := SetupLLM(context.Background(), SetupOptions{
			DataDir:        dataDir,
			GOOS:           "linux",
			GOARCH:         "amd64",
			ModelURL:       srv.URL + "/model.gguf",
			ModelSHA256:    sha256Hex([]byte("model")),
			LlamaAssetURL:  srv.URL + "/asset.tar.gz",
			LlamaAssetSHA:  strings.Repeat("0", 64),
			LlamaAssetName: "llama-test.tar.gz",
		})
		if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
			t.Fatalf("err = %v, want checksum mismatch", err)
		}
		if entries, _ := os.ReadDir(filepath.Join(dataDir, "bin")); len(entries) != 0 {
			t.Errorf("nothing should be extracted on checksum failure: %v", entries)
		}
	})

	t.Run("model mismatch leaves no file", func(t *testing.T) {
		dataDir := t.TempDir()
		_, err := SetupLLM(context.Background(), SetupOptions{
			DataDir:        dataDir,
			GOOS:           "linux",
			GOARCH:         "amd64",
			ModelURL:       srv.URL + "/model.gguf",
			ModelSHA256:    strings.Repeat("1", 64),
			LlamaAssetURL:  srv.URL + "/asset.tar.gz",
			LlamaAssetSHA:  sha256Hex(tarBytes),
			LlamaAssetName: "llama-test.tar.gz",
		})
		if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
			t.Fatalf("err = %v, want checksum mismatch", err)
		}
		modelDir := filepath.Join(dataDir, "models")
		if entries, _ := os.ReadDir(modelDir); len(entries) != 0 {
			t.Errorf("model part file should be removed on mismatch: %v", entries)
		}
	})
}

func TestSetupLLMUnsupportedPlatform(t *testing.T) {
	_, err := SetupLLM(context.Background(), SetupOptions{DataDir: t.TempDir(), GOOS: "plan9", GOARCH: "mips"})
	if err == nil || !strings.Contains(err.Error(), "no pinned llama-server build") {
		t.Fatalf("err = %v", err)
	}
}

func TestExtractTarGzRejectsTraversal(t *testing.T) {
	bad := makeTarGz(t, []tarEntry{{name: "../evil.txt", content: "pwned"}})
	dir := t.TempDir()
	src := filepath.Join(t.TempDir(), "bad.tar.gz")
	if err := os.WriteFile(src, bad, 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "dest")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	err := extractTarGz(src, dest)
	if err == nil || !strings.Contains(err.Error(), "escapes destination") {
		t.Fatalf("err = %v, want traversal rejection", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "evil.txt")); statErr == nil {
		t.Fatal("traversal file was written outside destination")
	}
}

func TestExtractZipAndSetupWindowsAsset(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range map[string]string{
		"llama-server.exe": "fake exe",
		"ggml.dll":         "fake dll",
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(content))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	zipBytes := buf.Bytes()
	modelBytes := []byte("win model")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/asset.zip":
			_, _ = w.Write(zipBytes)
		case "/model.gguf":
			_, _ = w.Write(modelBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dataDir := t.TempDir()
	res, err := SetupLLM(context.Background(), SetupOptions{
		DataDir:        dataDir,
		GOOS:           "windows",
		GOARCH:         "amd64",
		ModelURL:       srv.URL + "/model.gguf",
		ModelSHA256:    sha256Hex(modelBytes),
		LlamaAssetURL:  srv.URL + "/asset.zip",
		LlamaAssetSHA:  sha256Hex(zipBytes),
		LlamaAssetName: "llama-test.zip",
	})
	if err != nil {
		t.Fatalf("SetupLLM windows zip: %v", err)
	}
	want := filepath.Join(dataDir, "bin", "llama-"+PinnedLlamaTag, "llama-server.exe")
	if res.ServerBin != want {
		t.Errorf("ServerBin = %q, want %q", res.ServerBin, want)
	}
	if data, _ := os.ReadFile(want); string(data) != "fake exe" {
		t.Errorf("exe content = %q", data)
	}
	if data, _ := os.ReadFile(filepath.Join(dataDir, "bin", "llama-"+PinnedLlamaTag, "ggml.dll")); string(data) != "fake dll" {
		t.Errorf("dll content = %q", data)
	}
}

func TestLlamaAssetURLPins(t *testing.T) {
	for _, platform := range []struct{ goos, goarch string }{
		{"linux", "amd64"}, {"linux", "arm64"}, {"darwin", "arm64"}, {"windows", "amd64"}, {"windows", "arm64"},
	} {
		url, sha, name, ok := LlamaAssetURL(platform.goos, platform.goarch)
		if !ok {
			t.Errorf("%s/%s not pinned", platform.goos, platform.goarch)
			continue
		}
		if !strings.Contains(url, "github.com/ggml-org/llama.cpp/releases/download/"+PinnedLlamaTag+"/") {
			t.Errorf("url = %q", url)
		}
		if len(sha) != 64 {
			t.Errorf("%s/%s sha = %q", platform.goos, platform.goarch, sha)
		}
		if name == "" {
			t.Errorf("%s/%s empty asset name", platform.goos, platform.goarch)
		}
	}
	if _, _, _, ok := LlamaAssetURL("plan9", "386"); ok {
		t.Error("unsupported platform should not be pinned")
	}
	if len(ModelSHA256) != 64 {
		t.Errorf("ModelSHA256 length = %d", len(ModelSHA256))
	}
}
