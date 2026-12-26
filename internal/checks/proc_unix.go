//go:build unix

package checks

import (
	"os/exec"
	"syscall"
)

func isWindows() bool { return false }

// configureProcess puts the child in its own process group so a timeout can
// kill shell and all its descendants together.
func configureProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killProcessTree(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
		return err
	}
	return nil
}
