//go:build e2e && !windows

package security

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// unixModes: file modes carry the unix permission bits the 0600 rules check.
const unixModes = true

// terminate asks a daemon to stop gracefully (SIGTERM).
func terminate(p *os.Process) error { return p.Signal(syscall.SIGTERM) }

// processArgs returns the command line of every process on the machine.
func processArgs() ([]string, error) {
	out, err := exec.Command("ps", "-axww", "-o", "args=").Output()
	if err != nil {
		return nil, err
	}
	return strings.Split(string(out), "\n"), nil
}
