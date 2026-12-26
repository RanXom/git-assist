package summarize

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"git-assist/internal/config"
)

// buildFakeServer compiles testdata/fakeserver into a temp llama-server stand-in.
func buildFakeServer(t *testing.T) string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not in PATH; skipping managed server test")
	}
	out := filepath.Join(t.TempDir(), "fake-llama-server")
	cmd := exec.Command(goBin, "build", "-o", out, "./testdata/fakeserver")
	cmd.Env = os.Environ()
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake server: %v\n%s", err, b)
	}
	return out
}

func writeFakeModel(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "model.gguf")
	if err := os.WriteFile(p, []byte("fake gguf weights"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestManagedServerLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake server shell test is unix-oriented")
	}
	bin := buildFakeServer(t)
	model := writeFakeModel(t, t.TempDir())
	ms := &ManagedServer{
		Bin:       bin,
		ModelPath: model,
		Alias:     "fake-alias",
		CtxSize:   2048,
		LogPath:   filepath.Join(t.TempDir(), "logs", "llama-server.log"),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := ms.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !ms.Running() {
		t.Fatal("Running() = false right after Start")
	}
	resp, err := http.Get(ms.BaseURL() + "/health")
	if err != nil {
		t.Fatalf("health request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d", resp.StatusCode)
	}

	ms.Stop()
	if ms.Running() {
		t.Fatal("Running() = true after Stop")
	}
	// Stopping twice is safe.
	ms.Stop()

	// Restarting after Stop works.
	if err := ms.Start(ctx); err != nil {
		t.Fatalf("restart: %v", err)
	}
	ms.Stop()
}

func TestManagedServerStartErrors(t *testing.T) {
	model := writeFakeModel(t, t.TempDir())
	ctx := context.Background()

	missing := &ManagedServer{Bin: filepath.Join(t.TempDir(), "nope", "llama-server"), ModelPath: model}
	if err := missing.Start(ctx); err == nil || !strings.Contains(err.Error(), "binary not found") {
		t.Fatalf("missing binary err = %v", err)
	}

	missingModel := &ManagedServer{Bin: "/bin/true", ModelPath: filepath.Join(t.TempDir(), "missing.gguf")}
	if err := missingModel.Start(ctx); err == nil || !strings.Contains(err.Error(), "model file not found") {
		t.Fatalf("missing model err = %v", err)
	}

	if runtime.GOOS != "windows" {
		// A binary that exits immediately must fail fast during startup.
		falseBin, err := exec.LookPath("false")
		if err == nil {
			crasher := &ManagedServer{Bin: falseBin, ModelPath: model, LogPath: filepath.Join(t.TempDir(), "crash.log")}
			start := time.Now()
			err := crasher.Start(ctx)
			if err == nil || !strings.Contains(err.Error(), "exited during startup") {
				t.Fatalf("crashing binary err = %v", err)
			}
			if time.Since(start) > 10*time.Second {
				t.Fatalf("crash detection too slow: %s", time.Since(start))
			}
		}
	}
}

func TestServiceManagedModeEndToEnd(t *testing.T) {
	bin := buildFakeServer(t)
	cfg := testConfig()
	cfg.DataDir = t.TempDir()
	cfg.LlamaServerBin = bin
	cfg.LLMModelPath = writeFakeModel(t, cfg.DataDir)
	cfg.LLMBaseURL = ""

	svc := NewService(cfg, discardLogger())
	res, err := svc.Summarize(context.Background(), samplePayload(), passingReport())
	if err != nil {
		t.Fatalf("Summarize managed: %v", err)
	}
	if res.Fallback {
		t.Fatalf("managed fake server should not fall back: %+v", res)
	}
	if res.Engine != "llama-server" {
		t.Errorf("Engine = %q", res.Engine)
	}
	if res.Draft.CommitMessage != "feat: managed fake summary" {
		t.Errorf("draft = %+v", res.Draft)
	}

	// Second call reuses the running child process.
	res2, err := svc.Summarize(context.Background(), samplePayload(), passingReport())
	if err != nil || res2.Fallback {
		t.Fatalf("second managed call failed: %+v, %v", res2, err)
	}

	if err := svc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// After Close, a new summarize call spawns a fresh managed server.
	res3, err := svc.Summarize(context.Background(), samplePayload(), passingReport())
	if err != nil || res3.Fallback {
		t.Fatalf("post-close call failed: %+v, %v", res3, err)
	}
	_ = svc.Close()
}

func TestResolveServerBinFindsInstalledLayout(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	dir := filepath.Join(cfg.DataDir, "bin", "llama-"+PinnedLlamaTag)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "llama-server")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ResolveServerBin(cfg); got != bin {
		t.Fatalf("ResolveServerBin = %q, want %q", got, bin)
	}
	cfg.LLMModelPath = ""
	model := filepath.Join(cfg.DataDir, "models", config.DefaultModelFile)
	if err := os.MkdirAll(filepath.Dir(model), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(model, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := ResolveModelPath(cfg); got != model {
		t.Fatalf("ResolveModelPath = %q, want %q", got, model)
	}
}
