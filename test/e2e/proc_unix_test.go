//go:build e2e && !windows

package e2e

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// canInterrupt reports whether a Ctrl-C can be sent to a child process.
const canInterrupt = true

// interrupt sends SIGINT, what a terminal's Ctrl-C delivers to `ciproxy run`.
func interrupt(p *os.Process) error { return p.Signal(os.Interrupt) }

// terminate asks a daemon to stop gracefully (SIGTERM).
func terminate(p *os.Process) error { return p.Signal(syscall.SIGTERM) }

// processAlive reports whether pid names a process that still exists.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// processArgs returns the command line of every process on the machine, one
// entry per process.
func processArgs() ([]string, error) {
	out, err := exec.Command("ps", "-axww", "-o", "args=").Output()
	if err != nil {
		return nil, err
	}
	return strings.Split(string(out), "\n"), nil
}
