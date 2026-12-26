// Package checks runs the configured check command with a timeout, capturing
// a bounded tail of its combined output.
package checks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// DefaultTailBytes bounds how much check output is kept.
const DefaultTailBytes = 4096

// Result is the outcome of running the check command.
type Result struct {
	Command  string
	ExitCode int
	Passed   bool
	TimedOut bool
	Duration time.Duration
	LogTail  string
}

type tailBuffer struct {
	mu      sync.Mutex
	buf     []byte
	max     int
	dropped bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		excess := len(t.buf) - t.max
		t.buf = append(t.buf[:0], t.buf[excess:]...)
		t.dropped = true
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := string(t.buf)
	if t.dropped {
		return "[... output truncated ...]\n" + s
	}
	return s
}

// Run executes command via /bin/sh in dir, killing the whole process group on
// timeout. An empty command means "checks skipped" and counts as passed.
func Run(ctx context.Context, dir, command string, timeout time.Duration, tailBytes int) Result {
	if tailBytes <= 0 {
		tailBytes = DefaultTailBytes
	}
	res := Result{Command: strings.TrimSpace(command)}
	if res.Command == "" {
		res.Passed = true
		res.ExitCode = 0
		res.LogTail = "no check command configured"
		return res
	}
	if timeout <= 0 {
		timeout = 120 * time.Second
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := shellCommand(runCtx, res.Command)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	tb := &tailBuffer{max: tailBytes}
	cmd.Stdout = tb
	cmd.Stderr = tb
	configureProcess(cmd)
	cmd.Cancel = func() error { return killProcessTree(cmd) }
	cmd.WaitDelay = 2 * time.Second

	start := time.Now()
	err := cmd.Run()
	res.Duration = time.Since(start)

	switch {
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		res.TimedOut = true
		res.ExitCode = -1
		res.Passed = false
		_, _ = tb.Write([]byte(fmt.Sprintf("\n[check timed out after %s]", timeout)))
	case err != nil:
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			res.ExitCode = ee.ExitCode()
		} else {
			res.ExitCode = -1
			_, _ = tb.Write([]byte("\n[check failed to run: " + err.Error() + "]"))
		}
		res.Passed = false
	default:
		res.ExitCode = 0
		res.Passed = true
	}
	res.LogTail = tb.String()
	return res
}

func shellCommand(ctx context.Context, command string) *exec.Cmd {
	if isWindows() {
		return exec.CommandContext(ctx, "cmd.exe", "/C", command)
	}
	return exec.CommandContext(ctx, "/bin/sh", "-c", command)
}
