//go:build unix

package contain

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// leaderlessGroup starts a group leader with plain exec + Setpgid (no
// contain, as a dead worker would have left it) that spawns a sleeper and
// exits. It returns the journal entry of the leader and the sleeper's pid;
// the leader is reaped, so no process has pid == PGID any more.
func leaderlessGroup(t *testing.T) (Entry, int) {
	t.Helper()
	exe, _ := os.Executable()
	pidFile := filepath.Join(t.TempDir(), "gc.pid")
	c := exec.Command(exe)
	c.Env = append(os.Environ(), helperEnv+"=spawn", "HELPER_FILE="+pidFile, "HELPER_CHILD=sleep", "HELPER_THEN=exit")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	// Read before the reap: until then the leader exists (a zombie at worst).
	start, ok, err := procStart(c.Process.Pid)
	if !ok || err != nil {
		t.Fatalf("procStart: %v, %v", ok, err)
	}
	gc := pidFrom(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(gc, syscall.SIGKILL) })
	_ = c.Wait()
	if _, exists, _ := procStart(c.Process.Pid); exists {
		t.Skip("the leader's pid was reused at once; cannot build a leaderless group")
	}
	if !alive(gc) {
		t.Fatal("sleeper died with its leader")
	}
	return Entry{Lease: "a1", PGID: c.Process.Pid, LeaderStart: start}, gc
}

func TestSweep_LeaderlessGroupKilled(t *testing.T) {
	e, gc := leaderlessGroup(t)
	if err := Sweep([]Entry{e}, ""); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if !waitDead(gc, 5*time.Second) {
		t.Fatalf("sleeper %d of a journaled leaderless group survived Sweep", gc)
	}
}

func TestSweep_OtherBootLeftAlone(t *testing.T) {
	e, gc := leaderlessGroup(t)
	// The same numbers journaled before a reboot: the group belongs to
	// whoever got that number in this boot.
	old := e
	old.LeaderStart = otherBoot(e.LeaderStart)
	if err := Sweep([]Entry{old}, ""); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if !alive(gc) {
		t.Fatal("Sweep killed a group on the strength of an entry from another boot")
	}
}

// The guard is tested on the decision, never by sending: a broken guard
// must not get to kill(-1) or the test's own group.
func TestSweepTarget_RefusesUnsafeGroups(t *testing.T) {
	own := syscall.Getpgrp()
	ownStart, _, _ := procStart(own)
	initStart, _, _ := procStart(1)
	selfStart, _, _ := procStart(os.Getpid())
	for name, e := range map[string]Entry{
		"pgid 0":        {PGID: 0, LeaderStart: selfStart},
		"pgid 1":        {PGID: 1, LeaderStart: initStart},
		"negative":      {PGID: -5, LeaderStart: selfStart},
		"own group":     {PGID: own, LeaderStart: ownStart},
		"unknown start": {PGID: os.Getpid() + 100000, LeaderStart: 0},
	} {
		if ok, err := sweepTarget(e); ok || err != nil {
			t.Errorf("%s: sweepTarget(%+v) = %v, %v; want refused", name, e, ok, err)
		}
	}
}

// A docker CLI whose daemon does not answer: with no journaled container the
// sweep has nothing to do and succeeds (a worker still starts for native jobs);
// with a journaled container it still fails closed.
func TestSweep_DaemonDownWithoutJournaledContainerSucceeds(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "docker")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho 'Cannot connect to the Docker daemon' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	if err := Sweep(nil, "mac-1"); err != nil {
		t.Fatalf("Sweep with nothing journaled and the daemon down = %v, want nil", err)
	}
	native := []Entry{{Lease: "a1"}} // a native entry whose process was never created
	if err := Sweep(native, "mac-1"); err != nil {
		t.Fatalf("Sweep of a native-only journal with the daemon down = %v, want nil", err)
	}
	container := []Entry{{Lease: "a2", Label: LabelAttempt + "=a2"}}
	if err := Sweep(container, "mac-1"); err == nil {
		t.Fatal("Sweep with a journaled container and the daemon down succeeded; it must fail closed")
	}
}
