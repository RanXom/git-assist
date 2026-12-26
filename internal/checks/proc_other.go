//go:build !unix

package checks

import (
	"os/exec"
	"runtime"
)

func isWindows() bool { return runtime.GOOS == "windows" }

func configureProcess(cmd *exec.Cmd) {}

func killProcessTree(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
