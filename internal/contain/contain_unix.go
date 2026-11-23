//go:build unix

package contain

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// sysTree is the process group of the leader; its ID is the leader's pid.
type sysTree struct{ pgid int }

// startContained starts cmd as the leader of a new process group. The child
// joins the group between fork and exec, so its first instruction already
// runs inside it. The journal hook runs right after the fork; if it fails,
// the group is killed and reaped.
func startContained(cmd *exec.Cmd, ready func(pid int, leaderStart int64) error) (sysTree, error) {
	cmd.SysProcAttr = sysProcAttr()
	if err := cmd.Start(); err != nil {
		return sysTree{}, err
	}
	t := sysTree{pgid: cmd.Process.Pid}
	start, _, err := procStart(t.pgid)
	if err == nil {
		err = ready(t.pgid, start)
	}
	if err != nil {
		t.signal(true)
		_ = cmd.Wait()
		for groupAlive(t.pgid) {
			t.signal(true)
			time.Sleep(pollEvery)
		}
		return sysTree{}, err
	}
	return t, nil
}

func (t sysTree) signal(force bool) {
	sig := syscall.SIGTERM
	if force {
		sig = syscall.SIGKILL
	}
	_ = syscall.Kill(-t.pgid, sig)
}

// alive reports whether a member of the group is still running. Zombies do
// not count: an orphan reparented to a PID 1 that never reaps (a container
// without an init) is dead for our purpose.
func (t sysTree) alive() bool { return groupAlive(t.pgid) }

func (t sysTree) release() {}

func exitOf(st *os.ProcessState) Exit {
	ws, ok := st.Sys().(syscall.WaitStatus)
	if ok && ws.Signaled() {
		return Exit{Code: 128 + int(ws.Signal()), Signal: int(ws.Signal())}
	}
	return Exit{Code: st.ExitCode()}
}

// sweepNative kills a journaled group left by a dead worker, but only if
// sweepTarget proves it ours.
func sweepNative(e Entry) error {
	ok, err := sweepTarget(e)
	if !ok || err != nil {
		return err
	}
	if err := syscall.Kill(-e.PGID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

// sweepTarget decides whether group e.PGID is ours: the entry is from this
// boot, and either no process has pid == PGID (within one boot the kernel
// does not reuse a number while a group carries it) or that process started
// at LeaderStart. PGID 0 and 1 (kill(-1) is everyone), the worker's own
// group, and an entry of unknown start are never targets.
func sweepTarget(e Entry) (bool, error) {
	if e.PGID <= 1 || e.PGID == syscall.Getpgrp() || e.LeaderStart == 0 {
		return false, nil
	}
	if cur, err := thisBoot(e.LeaderStart); !cur || err != nil {
		return false, err // a reboot came between: the number means nothing now
	}
	start, exists, err := procStart(e.PGID)
	if err != nil {
		return false, err
	}
	return !exists || start == e.LeaderStart, nil
}
