package contain

import (
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

// sZomb is SZOMB of <sys/proc.h>: a zombie in kinfo_proc.kp_proc.p_stat.
const sZomb = 5

// sysProcAttr: a new group. macOS has no Pdeathsig; a dead worker's groups are
// killed by Sweep at its next start.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// procStart returns the process start time in microseconds (kern.proc.pid).
func procStart(pid int) (start int64, exists bool, err error) {
	ps, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil || len(ps) == 0 {
		return 0, false, err
	}
	t := ps[0].Proc.P_starttime
	return t.Sec*1_000_000 + int64(t.Usec), true, nil
}

// groupAlive reports whether a non-zombie process belongs to group pgid.
func groupAlive(pgid int) bool {
	ps, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return syscall.Kill(-pgid, 0) == nil
	}
	for _, p := range ps {
		if p.Proc.P_stat != sZomb {
			return true
		}
	}
	return false
}

// thisBoot reports whether a start time (µs since the epoch) is from the
// current boot: no process of this boot started before kern.boottime.
func thisBoot(start int64) (bool, error) {
	tv, err := unix.SysctlTimeval("kern.boottime")
	if err != nil {
		return false, fmt.Errorf("contain: kern.boottime: %w", err)
	}
	return start >= tv.Sec*1_000_000+int64(tv.Usec), nil
}
