//go:build e2e

package e2e

import (
	"errors"
	"os"
	"os/exec"
	"strings"

	"golang.org/x/sys/windows"
)

// canInterrupt is false on Windows: there is no portable way to deliver a
// Ctrl-C to one child process, so the interrupt test skips with that reason.
const canInterrupt = false

func interrupt(*os.Process) error {
	return errors.New("cannot send an interrupt to a child process on Windows")
}

// terminate stops a daemon. Windows has no SIGTERM: the process is killed, and
// a worker's job object takes its tree down with it.
func terminate(p *os.Process) error { return p.Kill() }

// processAlive reports whether pid names a process that is still running.
func processAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == 259 // STILL_ACTIVE
}

// processArgs returns the command line of every process on the machine.
func processArgs() ([]string, error) {
	out, err := exec.Command("powershell", "-NoProfile", "-Command",
		"Get-CimInstance Win32_Process | ForEach-Object { $_.CommandLine }").Output()
	if err != nil {
		return nil, err
	}
	return strings.Split(string(out), "\n"), nil
}
