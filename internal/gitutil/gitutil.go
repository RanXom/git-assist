// Package gitutil runs git subprocesses consistently (no prompts, stable
// locale, captured output, exit codes without losing stderr).
package gitutil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Result is the captured result of one git invocation.
type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Run executes git with args in dir. A non-zero exit code is NOT returned as
// an error; callers inspect Result.ExitCode. The error is non-nil only when
// the process could not be started or was killed by the context.
func Run(ctx context.Context, dir string, args ...string) (Result, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
		"LANG=C",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	if err == nil {
		return res, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		res.ExitCode = ee.ExitCode()
		if ctx.Err() != nil {
			return res, fmt.Errorf("git %s: %w", strings.Join(args, " "), ctx.Err())
		}
		return res, nil
	}
	return res, fmt.Errorf("run git: %w", err)
}

// Failure formats a failed git invocation for error messages.
func Failure(args []string, res Result) error {
	msg := strings.TrimSpace(res.Stderr)
	if msg == "" {
		msg = strings.TrimSpace(res.Stdout)
	}
	if len(msg) > 800 {
		msg = msg[len(msg)-800:]
	}
	return fmt.Errorf("git %s failed (exit %d): %s", strings.Join(args, " "), res.ExitCode, msg)
}
