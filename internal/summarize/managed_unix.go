//go:build unix

package summarize

import (
	"os"
	"syscall"
)

func gracefulSignal(p *os.Process) error {
	return p.Signal(syscall.SIGTERM)
}
