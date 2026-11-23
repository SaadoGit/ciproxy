package gitx

import "golang.org/x/sys/unix"

// processAlive: the process exists and is not a zombie (SZOMB = 5).
func processAlive(pid int) bool {
	ps, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	return err == nil && len(ps) == 1 && ps[0].Proc.P_stat != 5
}
