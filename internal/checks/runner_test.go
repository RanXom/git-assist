package checks

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestRunSkippedWhenEmpty(t *testing.T) {
	res := Run(context.Background(), t.TempDir(), "   ", time.Second, 1024)
	if !res.Passed || res.ExitCode != 0 || res.TimedOut {
		t.Fatalf("empty command result = %+v", res)
	}
	if res.Command != "" {
		t.Errorf("Command = %q", res.Command)
	}
	if res.LogTail == "" {
		t.Error("expected explanatory LogTail")
	}
}

func TestRunPassing(t *testing.T) {
	dir := t.TempDir()
	res := Run(context.Background(), dir, "echo hello && pwd", 10*time.Second, 4096)
	if !res.Passed || res.ExitCode != 0 || res.TimedOut {
		t.Fatalf("result = %+v", res)
	}
	if !strings.Contains(res.LogTail, "hello") {
		t.Errorf("LogTail missing stdout: %q", res.LogTail)
	}
	if !strings.Contains(res.LogTail, dir) {
		t.Errorf("command did not run in dir %q: %q", dir, res.LogTail)
	}
	if res.Command != "echo hello && pwd" {
		t.Errorf("Command = %q", res.Command)
	}
	if res.Duration <= 0 {
		t.Error("Duration not recorded")
	}
}

func TestRunFailing(t *testing.T) {
	res := Run(context.Background(), t.TempDir(), "echo oops >&2; exit 3", 10*time.Second, 4096)
	if res.Passed || res.ExitCode != 3 || res.TimedOut {
		t.Fatalf("result = %+v", res)
	}
	if !strings.Contains(res.LogTail, "oops") {
		t.Errorf("LogTail missing stderr: %q", res.LogTail)
	}
}

func TestRunTimeoutKillsProcessGroup(t *testing.T) {
	// The shell spawns a child sleep; killing the process group must stop both.
	start := time.Now()
	res := Run(context.Background(), t.TempDir(), "echo started; sleep 30; echo never", 250*time.Millisecond, 4096)
	elapsed := time.Since(start)
	if !res.TimedOut || res.Passed || res.ExitCode != -1 {
		t.Fatalf("result = %+v", res)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("timeout took too long: %s", elapsed)
	}
	if !strings.Contains(res.LogTail, "timed out") {
		t.Errorf("LogTail missing timeout note: %q", res.LogTail)
	}
}

func TestRunTailIsBounded(t *testing.T) {
	res := Run(context.Background(), t.TempDir(), "seq 1 5000", 10*time.Second, 200)
	if !res.Passed {
		t.Fatalf("result = %+v", res)
	}
	if len(res.LogTail) > 260 {
		t.Errorf("LogTail too long: %d bytes", len(res.LogTail))
	}
	if !strings.Contains(res.LogTail, "... output truncated ...") {
		t.Errorf("expected truncation marker: %q", res.LogTail)
	}
	if !strings.Contains(res.LogTail, "5000") {
		t.Errorf("tail should keep the end of output: %q", res.LogTail)
	}
}

func TestRunEnvIsInherited(t *testing.T) {
	t.Setenv("GIT_ASSIST_CHECK_TEST", "marker-value")
	res := Run(context.Background(), t.TempDir(), "echo $GIT_ASSIST_CHECK_TEST", 5*time.Second, 1024)
	if !strings.Contains(res.LogTail, "marker-value") {
		t.Errorf("env not inherited: %q", res.LogTail)
	}
}
