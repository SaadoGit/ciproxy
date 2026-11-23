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
