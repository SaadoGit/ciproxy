package contain

import "golang.org/x/sys/unix"

// alive: the process exists and is not a zombie.
func alive(pid int) bool {
	ps, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	return err == nil && len(ps) == 1 && ps[0].Proc.P_stat != sZomb
}
