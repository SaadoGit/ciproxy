package gitx

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// stallHelper is the name this test binary runs under when git starts it as
// the remote helper of a "stall::<pidfile>" URL. Like git-remote-http on a
// connection that never answers, it writes nothing and does not watch its
// stdin, so it outlives git unless git's whole tree is killed.
const stallHelper = "git-remote-stall"

// helperComm is the prefix of the helper's process name that every platform
// keeps (Linux truncates it to 15 bytes, macOS to 16).
const helperComm = "git-remote-st"

func TestMain(m *testing.M) {
	if strings.HasPrefix(filepath.Base(os.Args[0]), stallHelper) {
		if len(os.Args) == 2 && os.Args[1] == "--warm" {
			os.Exit(0)
		}
		if len(os.Args) == 3 { // git-remote-stall <remote> <pidfile>
			tmp := os.Args[2] + ".tmp"
			_ = os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o600)
			_ = os.Rename(tmp, os.Args[2])
		}
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// installStallHelper copies this test binary onto PATH as git-remote-stall
// and runs it once, so its first start (on Windows, scanned as a new
// executable) is not what the timeout measures.
func installStallHelper(t *testing.T) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	bin := t.TempDir()
	name := stallHelper
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	dst, err := os.OpenFile(filepath.Join(bin, name), os.O_CREATE|os.O_WRONLY, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(dst.Name(), "--warm").CombinedOutput(); err != nil {
		t.Fatalf("warm the helper: %v\n%s", err, out)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// helperOutlives reports whether the helper is still alive teardownGrace
// after the call returned. The tree is killed before the call returns, but
// on Windows the job counts a killed process as gone a moment before its
// process object is signalled; the defect this catches is a helper that
// keeps running for minutes, until git's own low-speed limit.
func helperOutlives(pid int) bool {
	for deadline := time.Now().Add(teardownGrace); helperAlive(pid); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			return true
		}
	}
	return false
}

const teardownGrace = time.Second

func readPid(t *testing.T, file string) int {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("the remote helper never started: %v", err)
	}
	pid, err := strconv.Atoi(string(b))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

// Every remote command that times out or is cancelled takes git's whole
// process tree down with it: the transport helper git started is gone when
// the call returns, and holds nothing in the hub's repository (on Windows a
// live helper, whose working directory is the repository, keeps it from
// being removed).
func TestRemote_TimeoutKillsTheWholeGitTree(t *testing.T) {
	installStallHelper(t)
	defer func(d time.Duration) { RemoteTimeout = d }(RemoteTimeout)
	RemoteTimeout = 2 * time.Second // time for git to start the helper on a loaded host
	sha := strings.Repeat("a", 40)
	ref := OwnedPrefix + "run1"
	ops := map[string]func(ctx context.Context, hub, url string) error{
		"fetch": func(ctx context.Context, hub, url string) error { return FetchHeads(ctx, hub, url, "a-token-value") },
		"ls-remote": func(ctx context.Context, hub, url string) error {
			_, err := RemoteTip(ctx, hub, url, "", ref)
			return err
		},
		"push":   func(ctx context.Context, hub, url string) error { return PushCreate(ctx, hub, url, "", sha, ref) },
		"delete": func(ctx context.Context, hub, url string) error { return DeleteIfAt(ctx, hub, url, "", ref, sha) },
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			hub := filepath.Join(t.TempDir(), "example-app.git")
			if err := ensureBare(context.Background(), hub); err != nil {
				t.Fatal(err)
			}
			pidfile := filepath.Join(t.TempDir(), "helper.pid")
			start := time.Now()
			err := op(context.Background(), hub, "stall::"+pidfile)
			if !errors.Is(err, ErrRemoteTimeout) || time.Since(start) > 10*time.Second {
				t.Fatalf("%s = %v after %s, want ErrRemoteTimeout", name, err, time.Since(start))
			}
			if pid := readPid(t, pidfile); helperOutlives(pid) {
				t.Fatalf("the remote helper (pid %d) outlived the timed-out git %s", pid, name)
			}
			if err := os.RemoveAll(hub); err != nil {
				t.Fatalf("the hub repository is still held after the timeout: %v", err)
			}
		})
	}

	t.Run("cancel", func(t *testing.T) {
		RemoteTimeout = time.Minute // only the caller's cancel ends it
		hub := filepath.Join(t.TempDir(), "example-app.git")
		pidfile := filepath.Join(t.TempDir(), "helper.pid")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- FetchHeads(ctx, hub, "stall::"+pidfile, "") }()
		deadline := time.Now().Add(10 * time.Second)
		for _, err := os.Stat(pidfile); err != nil; _, err = os.Stat(pidfile) {
			if time.Now().After(deadline) {
				t.Fatal("the remote helper never started")
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("FetchHeads = %v, want context.Canceled", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("FetchHeads did not return after its context was cancelled")
		}
		if pid := readPid(t, pidfile); helperOutlives(pid) {
			t.Fatalf("the remote helper (pid %d) outlived the cancelled fetch", pid)
		}
		if err := os.RemoveAll(hub); err != nil {
			t.Fatalf("the hub repository is still held after the cancel: %v", err)
		}
	})
}

// The probe the test above relies on can fail: it sees a live helper as
// alive and a killed one as gone.
func TestHelperAlive_SeesALiveHelperAndADeadOne(t *testing.T) {
	installStallHelper(t)
	name := stallHelper
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path, err := exec.LookPath(name)
	if err != nil {
		t.Fatal(err)
	}
	pidfile := filepath.Join(t.TempDir(), "helper.pid")
	c := exec.Command(path, "probe", pidfile)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Process.Kill(); _ = c.Wait() }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(pidfile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the helper never started")
		}
	}
	if !helperAlive(c.Process.Pid) {
		t.Fatalf("helperAlive(%d) = false for a running helper", c.Process.Pid)
	}
	_ = c.Process.Kill()
	_ = c.Wait()
	if helperAlive(c.Process.Pid) {
		t.Fatalf("helperAlive(%d) = true after the helper was killed", c.Process.Pid)
	}
}
