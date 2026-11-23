package gitx

import (
	"context"
	"errors"
	"io"
	"os"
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

func TestMain(m *testing.M) {
	if strings.HasPrefix(filepath.Base(os.Args[0]), stallHelper) {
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

// installStallHelper copies this test binary onto PATH as git-remote-stall.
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
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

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
	RemoteTimeout = 500 * time.Millisecond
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
			if pid := readPid(t, pidfile); processAlive(pid) {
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
		if pid := readPid(t, pidfile); processAlive(pid) {
			t.Fatalf("the remote helper (pid %d) outlived the cancelled fetch", pid)
		}
		if err := os.RemoveAll(hub); err != nil {
			t.Fatalf("the hub repository is still held after the cancel: %v", err)
		}
	})
}
