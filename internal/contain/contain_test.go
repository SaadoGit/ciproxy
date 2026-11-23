package contain

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Helper processes are this test binary re-executed with helperEnv set, so
// the tests need no shell on any OS. Modes:
//
//	sleep          sleep a minute
//	sleep-noterm   ignore SIGTERM, write HELPER_FILE when ready, sleep
//	spawn          start a grandchild in mode HELPER_CHILD (its HELPER_FILE is
//	               ours + ".child"), write its pid to HELPER_FILE, then exit
//	               (HELPER_THEN=exit) or sleep
//	marker         create HELPER_FILE and exit 0
//	echo           "out" to stdout, "err" to stderr, exit 3
const helperEnv = "GO_WANT_HELPER_PROCESS"

func TestMain(m *testing.M) {
	if mode := os.Getenv(helperEnv); mode != "" {
		os.Exit(helper(mode))
	}
	os.Exit(m.Run())
}

func helper(mode string) int {
	file := os.Getenv("HELPER_FILE")
	switch mode {
	case "sleep":
		time.Sleep(time.Minute)
	case "sleep-noterm":
		signal.Ignore(syscall.SIGTERM)
		if file != "" {
			writeAtomic(file, "ready")
		}
		time.Sleep(time.Minute)
	case "spawn":
		exe, _ := os.Executable()
		c := exec.Command(exe)
		c.Env = append(os.Environ(), helperEnv+"="+os.Getenv("HELPER_CHILD"), "HELPER_FILE="+file+".child")
		c.Stdout, c.Stderr = os.Stdout, os.Stderr
		if err := c.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		writeAtomic(file, strconv.Itoa(c.Process.Pid))
		if os.Getenv("HELPER_THEN") != "exit" {
			time.Sleep(time.Minute)
		}
	case "marker":
		writeAtomic(file, "ran")
	case "echo":
		fmt.Fprint(os.Stdout, "out")
		fmt.Fprint(os.Stderr, "err")
		return 3
	default:
		return 99
	}
	return 0
}

func writeAtomic(path, s string) {
	tmp := path + ".tmp"
	_ = os.WriteFile(tmp, []byte(s), 0o600)
	_ = os.Rename(tmp, path)
}

// helperCmd is a Cmd running this binary in mode with extra env.
func helperCmd(t *testing.T, mode string, env ...string) Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Cmd{
		Path:    exe,
		Args:    []string{exe},
		Env:     append(append(os.Environ(), helperEnv+"="+mode), env...),
		Attempt: "att-" + strings.ReplaceAll(t.Name(), "/", "-"),
	}
}

// waitFile polls for path and returns its content.
func waitFile(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil {
			return string(b)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s never appeared", path)
	return ""
}

func pidFrom(t *testing.T, path string) int {
	t.Helper()
	pid, err := strconv.Atoi(waitFile(t, path))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

// waitDead polls until pid is no longer a live process.
func waitDead(pid int, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for alive(pid) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

func mustStart(t *testing.T, c Cmd) *Proc {
	t.Helper()
	p, err := Start(c)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = p.Fence(); _, _ = p.Wait() })
	return p
}

func TestContain_TimeoutKillsGrandchild(t *testing.T) {
	old := killGrace
	killGrace = 300 * time.Millisecond // the grandchild ignores SIGTERM: escalation must happen
	t.Cleanup(func() { killGrace = old })

	pidFile := filepath.Join(t.TempDir(), "gc.pid")
	p := mustStart(t, helperCmd(t, "spawn", "HELPER_FILE="+pidFile, "HELPER_CHILD=sleep-noterm"))
	gc := pidFrom(t, pidFile)
	waitFile(t, pidFile+".child")      // SIGTERM is ignored from here on
	time.Sleep(100 * time.Millisecond) // the job's "timeout"

	done := make(chan struct{})
	var ex Exit
	var werr error
	go func() { ex, werr = p.Wait(); close(done) }()
	t0 := time.Now()
	if err := p.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if d := time.Since(t0); runtime.GOOS != "windows" && d < killGrace {
		t.Fatalf("Kill returned after %s, before the grace: SIGKILL was not the escalation", d)
	}
	if alive(gc) {
		t.Fatalf("grandchild %d alive after Kill returned", gc)
	}
	<-done
	if werr != nil {
		t.Fatalf("Wait: %v", werr)
	}
	if ex.Code == 0 {
		t.Fatalf("killed leader reported exit 0: %+v", ex)
	}
	if runtime.GOOS != "windows" && ex.Signal != int(syscall.SIGTERM) {
		t.Fatalf("leader exit %+v, want SIGTERM", ex)
	}
}

func TestContain_ImmediateChildSpawnDies(t *testing.T) {
	delayContainment(t)
	pidFile := filepath.Join(t.TempDir(), "gc.pid")
	p := mustStart(t, helperCmd(t, "spawn", "HELPER_FILE="+pidFile, "HELPER_CHILD=sleep", "HELPER_THEN=exit"))
	ex, err := p.Wait()
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if ex.Code != 0 {
		t.Fatalf("leader exit %+v, want 0", ex)
	}
	gc := pidFrom(t, pidFile)
	if alive(gc) {
		t.Fatalf("grandchild %d outlived Wait: it escaped containment", gc)
	}
}

func TestContain_FenceKillsWithoutGrace(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "ready")
	p := mustStart(t, helperCmd(t, "sleep-noterm", "HELPER_FILE="+ready))
	waitFile(t, ready)
	t0 := time.Now()
	if err := p.Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	ex, err := p.Wait()
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if d := time.Since(t0); d > 2*time.Second {
		t.Fatalf("Fence took %s: it waited for a grace period", d)
	}
	want := Exit{Code: 1}
	if runtime.GOOS != "windows" {
		want = Exit{Code: 128 + int(syscall.SIGKILL), Signal: int(syscall.SIGKILL)}
	}
	if ex != want {
		t.Fatalf("exit %+v, want %+v", ex, want)
	}
}

func TestContain_OutputMergedAndExitCode(t *testing.T) {
	var out bytes.Buffer
	c := helperCmd(t, "echo")
	c.Output = &out
	p := mustStart(t, c)
	ex, err := p.Wait()
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if ex != (Exit{Code: 3}) {
		t.Fatalf("exit %+v, want code 3", ex)
	}
	if got := out.String(); got != "outerr" {
		t.Fatalf("output %q, want %q", got, "outerr")
	}
}

func TestContain_StderrApartFromOutput(t *testing.T) {
	for _, withOutput := range []bool{true, false} {
		var out, errOut bytes.Buffer
		c := helperCmd(t, "echo")
		if withOutput {
			c.Output = &out
		}
		c.Stderr = &errOut
		ex, err := mustStart(t, c).Wait()
		if err != nil || ex != (Exit{Code: 3}) {
			t.Fatalf("Wait = %+v, %v; want code 3", ex, err)
		}
		if want := map[bool]string{true: "out", false: ""}[withOutput]; out.String() != want || errOut.String() != "err" {
			t.Fatalf("Output %v: stdout %q, stderr %q; want %q and %q", withOutput, out.String(), errOut.String(), want, "err")
		}
	}
}

func TestContain_JournalCalledTwiceInOrder(t *testing.T) {
	var mu sync.Mutex
	var got []Entry
	c := helperCmd(t, "sleep")
	c.Journal = func(e Entry) error {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, e)
		return nil
	}
	p := mustStart(t, c)
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("journal called %d times, want 2: %+v", len(got), got)
	}
	if got[0] != (Entry{Lease: c.Attempt}) {
		t.Fatalf("first entry %+v, want only the lease", got[0])
	}
	pid := p.cmd.Process.Pid
	if got[1].Lease != c.Attempt || got[1].PGID != pid || got[1].LeaderStart == 0 {
		t.Fatalf("second entry %+v, want lease %s, pgid %d and a start time", got[1], c.Attempt, pid)
	}
}

func TestContain_JournalErrorFailsClosed(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		t.Run(fmt.Sprintf("call%d", failAt), func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "marker")
			c := helperCmd(t, "marker", "HELPER_FILE="+marker)
			calls, pid := 0, 0
			c.Journal = func(e Entry) error {
				calls++
				pid = e.PGID
				if calls == failAt {
					return errors.New("disk full")
				}
				return nil
			}
			p, err := Start(c)
			if err == nil {
				_, _ = p.Wait()
				t.Fatal("Start succeeded although the journal failed")
			}
			if failAt == 1 || runtime.GOOS == "windows" {
				// Never created (1), or killed while still suspended (2, Windows).
				if _, err := os.Stat(marker); err == nil {
					t.Fatal("the process ran although the journal failed")
				}
			}
			if pid != 0 && alive(pid) {
				t.Fatalf("process %d alive after the failed start", pid)
			}
		})
	}
}

func TestSweep_UnrelatedProcessSurvives(t *testing.T) {
	var e Entry
	c := helperCmd(t, "sleep")
	c.Journal = func(j Entry) error { e = j; return nil }
	p := mustStart(t, c)

	// The journal's number now belongs to a process that started at another
	// time: a reused pid. It is a group leader, so a wrong kill would land.
	reused := e
	reused.LeaderStart++
	if err := Sweep([]Entry{reused}, ""); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if !alive(e.PGID) {
		t.Fatal("Sweep killed an unrelated process that reused the pid")
	}

	if runtime.GOOS == "windows" {
		return // native Windows entries are never swept: the job died with its handle
	}
	// The same entry with the true start time is ours: Sweep kills it.
	if err := Sweep([]Entry{e}, ""); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	ex, err := p.Wait()
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if ex.Signal != int(syscall.SIGKILL) {
		t.Fatalf("swept leader exit %+v, want SIGKILL", ex)
	}
}

func TestLookPath_UsesCmdEnvPath(t *testing.T) {
	exe, _ := os.Executable()
	got, err := lookPath(filepath.Base(exe), []string{"PATH=" + filepath.Dir(exe)})
	if err != nil || got != exe {
		t.Fatalf("lookPath = %q, %v; want %q", got, err, exe)
	}
	if _, err := lookPath(filepath.Base(exe), nil); err == nil {
		t.Fatal("found an executable with no PATH in Cmd.Env")
	}
}
