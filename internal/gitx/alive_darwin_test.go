package gitx

import (
	"strings"

	"golang.org/x/sys/unix"
)

// helperAlive: pid is a live (not zombie, SZOMB = 5) stall helper. The name
// check keeps a reused pid from passing for the helper.
func helperAlive(pid int) bool {
	ps, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil || len(ps) != 1 || ps[0].Proc.P_stat == 5 {
		return false
	}
	return strings.HasPrefix(unix.ByteSliceToString(ps[0].Proc.P_comm[:]), helperComm)
}
