package contain

import "golang.org/x/sys/unix"

// alive: the process exists and is not a zombie.
func alive(pid int) bool {
	ps, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	return err == nil && len(ps) == 1 && ps[0].Proc.P_stat != sZomb
}

// otherBoot returns a start time from before the current boot.
func otherBoot(int64) int64 {
	tv, _ := unix.SysctlTimeval("kern.boottime")
	return tv.Sec*1_000_000 + int64(tv.Usec) - 1_000_000
}
