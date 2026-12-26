package summarize

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"git-assist/internal/config"
)

// ManagedServer runs a llama-server child process on an ephemeral localhost
// port for the lifetime of the calling command (or service), so no background
// daemon is ever installed.
type ManagedServer struct {
	Bin       string
	ModelPath string
	Alias     string
	CtxSize   int
	LogPath   string
	Logger    *slog.Logger

	mu      sync.Mutex
	cmd     *exec.Cmd
	port    int
	logFile *os.File
	done    chan struct{}
	waitErr error
}

const (
	startupTimeout = 90 * time.Second
	healthPoll     = 150 * time.Millisecond
	stopGrace      = 3 * time.Second
)

// Start spawns llama-server and waits until /health returns 200 or the
// process exits / times out.
func (m *ManagedServer) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cmd != nil {
		return nil
	}
	if _, err := os.Stat(m.Bin); err != nil {
		return fmt.Errorf("llama-server binary not found at %s (run `update-assistant llm setup` or set LLAMA_SERVER_BIN)", m.Bin)
	}
	if _, err := os.Stat(m.ModelPath); err != nil {
		return fmt.Errorf("model file not found at %s (run `update-assistant llm setup` or set LLM_MODEL_PATH)", m.ModelPath)
	}

	port, err := freePort()
	if err != nil {
		return fmt.Errorf("pick local port: %w", err)
	}
	logPath := m.LogPath
	if logPath == "" {
		logPath = filepath.Join(os.TempDir(), "git-assist-llama-server.log")
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o750); err != nil {
		return fmt.Errorf("create llama-server log dir: %w", err)
	}
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return fmt.Errorf("open llama-server log: %w", err)
	}

	alias := m.Alias
	if alias == "" {
		alias = config.DefaultLLMModel
	}
	ctxSize := m.CtxSize
	if ctxSize <= 0 {
		ctxSize = 8192
	}
	args := []string{
		"-m", m.ModelPath,
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(port),
		"--alias", alias,
		"-c", strconv.Itoa(ctxSize),
		"-np", "1",
		"--no-webui",
		"--jinja",
	}
	cmd := exec.Command(m.Bin, args...)
	cmd.Dir = filepath.Dir(m.Bin)
	cmd.Env = withLibraryPath(os.Environ(), filepath.Dir(m.Bin))
	cmd.Stdout = lf
	cmd.Stderr = lf
	if err := cmd.Start(); err != nil {
		lf.Close()
		return fmt.Errorf("start llama-server: %w", err)
	}

	done := make(chan struct{})
	m.cmd = cmd
	m.port = port
	m.logFile = lf
	m.done = done
	m.waitErr = nil
	// waitErr is written before close(done); readers synchronize via <-done.
	go func() {
		m.waitErr = cmd.Wait()
		close(done)
		_ = lf.Close()
	}()

	healthURL := fmt.Sprintf("http://127.0.0.1:%d/health", port)
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(startupTimeout)
	for {
		select {
		case <-ctx.Done():
			m.stopLocked()
			return fmt.Errorf("llama-server startup canceled: %w", ctx.Err())
		case <-done:
			m.cmd = nil
			return fmt.Errorf("llama-server exited during startup (%v): %s", m.waitErr, readTail(logPath, 600))
		default:
		}
		if time.Now().After(deadline) {
			m.stopLocked()
			return fmt.Errorf("llama-server did not become healthy within %s: %s", startupTimeout, readTail(logPath, 600))
		}
		resp, err := client.Get(healthURL)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			m.stopLocked()
			return fmt.Errorf("llama-server startup canceled: %w", ctx.Err())
		case <-done:
			m.cmd = nil
			return fmt.Errorf("llama-server exited during startup (%v): %s", m.waitErr, readTail(logPath, 600))
		case <-time.After(healthPoll):
		}
	}
}

// BaseURL returns the OpenAI-compatible base URL (without /v1).
func (m *ManagedServer) BaseURL() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return fmt.Sprintf("http://127.0.0.1:%d", m.port)
}

// Running reports whether the child process is still alive.
func (m *ManagedServer) Running() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cmd == nil || m.done == nil {
		return false
	}
	select {
	case <-m.done:
		return false
	default:
		return true
	}
}

// Stop gracefully terminates the child process (SIGTERM, then SIGKILL).
func (m *ManagedServer) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()
}

func (m *ManagedServer) stopLocked() {
	if m.cmd == nil {
		return
	}
	if m.cmd.Process != nil {
		_ = gracefulSignal(m.cmd.Process)
	}
	if m.done != nil {
		select {
		case <-m.done:
		case <-time.After(stopGrace):
			if m.cmd.Process != nil {
				_ = m.cmd.Process.Kill()
			}
			<-m.done
		}
	}
	m.cmd = nil
	m.done = nil
}

func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return 0, fmt.Errorf("unexpected listener address %v", ln.Addr())
	}
	return addr.Port, nil
}

func withLibraryPath(env []string, binDir string) []string {
	dirs := []string{binDir}
	if st, err := os.Stat(filepath.Join(binDir, "lib")); err == nil && st.IsDir() {
		dirs = append(dirs, filepath.Join(binDir, "lib"))
	}
	prefix := strings.Join(dirs, string(os.PathListSeparator))
	env = setEnv(env, "LD_LIBRARY_PATH", prefix)
	env = setEnv(env, "DYLD_FALLBACK_LIBRARY_PATH", prefix)
	return env
}

func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			existing := strings.TrimPrefix(kv, prefix)
			if existing != "" {
				value = value + string(os.PathListSeparator) + existing
			}
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

func readTail(path string, max int) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "(no log available)"
	}
	s := strings.TrimSpace(string(b))
	if len(s) > max {
		s = s[len(s)-max:]
	}
	s = strings.ReplaceAll(s, "\n", " | ")
	if s == "" {
		return "(empty log)"
	}
	return s
}

// ResolveServerBin finds the llama-server binary: explicit config, then the
// pinned install under <data>/bin/*/llama-server, then PATH.
func ResolveServerBin(cfg config.Config) string {
	if cfg.LlamaServerBin != "" {
		return cfg.LlamaServerBin
	}
	names := []string{"llama-server"}
	if runtime.GOOS == "windows" {
		names = append([]string{"llama-server.exe"}, names...)
	}
	var found []string
	for _, n := range names {
		matches, _ := filepath.Glob(filepath.Join(cfg.DataDir, "bin", "*", n))
		found = append(found, matches...)
		direct := filepath.Join(cfg.DataDir, "bin", n)
		if st, err := os.Stat(direct); err == nil && !st.IsDir() {
			found = append(found, direct)
		}
	}
	if len(found) > 0 {
		sort.Strings(found)
		return found[len(found)-1]
	}
	for _, n := range names {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return ""
}

// ResolveModelPath returns the existing GGUF path, or "" when missing.
func ResolveModelPath(cfg config.Config) string {
	p := cfg.LLMModelPath
	if p == "" {
		p = filepath.Join(cfg.DataDir, "models", config.DefaultModelFile)
	}
	if st, err := os.Stat(p); err == nil && !st.IsDir() {
		return p
	}
	return ""
}
