//go:build !unix

package summarize

import "os"

func gracefulSignal(p *os.Process) error {
	return p.Kill()
}
