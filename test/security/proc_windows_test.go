//go:build e2e

package security

import (
	"os"
	"os/exec"
	"strings"
)

// unixModes is false: Windows file modes carry no unix permission bits, and
// the 0600 rules are not checked there (a limit docs/security.md declares).
const unixModes = false

// terminate stops a daemon. Windows has no SIGTERM: the process is killed.
func terminate(p *os.Process) error { return p.Kill() }

// processArgs returns the command line of every process on the machine.
func processArgs() ([]string, error) {
	out, err := exec.Command("powershell", "-NoProfile", "-Command",
		"Get-CimInstance Win32_Process | ForEach-Object { $_.CommandLine }").Output()
	if err != nil {
		return nil, err
	}
	return strings.Split(string(out), "\n"), nil
}
