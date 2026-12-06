package workspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/gitx"
	"github.com/SaadoGit/ciproxy/internal/manifest"
)

var testNow = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

// rawGit runs real git with the user's configuration out of the way.
func rawGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=Dev", "GIT_AUTHOR_EMAIL=dev@example.com",
		"GIT_COMMITTER_NAME=Dev", "GIT_COMMITTER_EMAIL=dev@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, dir, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(dir, rel string) bool {
	_, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel)))
	return err == nil
}

// env is a source repository, a hub repository and a worker Store.
type env struct {
	t        *testing.T
	src, hub string
	store    *Store
	runs     int
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, src: t.TempDir(), hub: t.TempDir()}
	rawGit(t, e.src, "-c", "init.defaultBranch=main", "init", "-q", ".")
	rawGit(t, e.hub, "-c", "init.defaultBranch=main", "init", "--bare", "-q", ".")
	st, err := Open(filepath.Join(t.TempDir(), "work"))
	if err != nil {
		t.Fatal(err)
	}
	e.store = st
	return e
}

// commit writes files (an empty content deletes the file) and commits them.
func (e *env) commit(msg string, files map[string]string) string {
	e.t.Helper()
	for rel, content := range files {
		if content == "" {
			_ = os.Remove(filepath.Join(e.src, filepath.FromSlash(rel)))
		} else {
			write(e.t, e.src, rel, content)
		}
	}
	rawGit(e.t, e.src, "add", "-A")
	rawGit(e.t, e.src, "commit", "-q", "-m", msg)
	return rawGit(e.t, e.src, "rev-parse", "HEAD")
}

// deliver does what a lease does: the client bundle is pinned on the hub, the
// hub makes the worker's bundle from the worker's tips, the worker fetches it.
func (e *env) deliver(commit string) {
	e.t.Helper()
	ctx := context.Background()
	e.runs++
	runID := "run" + string(rune('a'+e.runs))
	b, err := gitx.CreateBundle(ctx, e.src, commit, nil, testNow)
	if err != nil {
		e.t.Fatal(err)
	}
	defer b.Close()
	if err := gitx.VerifyAndPin(ctx, e.hub, b.Path, runID, commit); err != nil {
		e.t.Fatal(err)
	}
	if err := b.Confirm(ctx); err != nil {
		e.t.Fatal(err)
	}
	have, err := e.store.Have(ctx, "example-app")
	if err != nil {
		e.t.Fatal(err)
	}
	path, err := gitx.LeaseBundle(ctx, e.hub, runID, have)
	if err != nil {
		e.t.Fatal(err)
	}
	defer os.Remove(path)
	if err := e.store.Fetch(ctx, "example-app", path); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) acquire(commit string, j manifest.Job) *Workspace {
	e.t.Helper()
	w, err := e.store.Acquire(context.Background(), "example-app", "fast", commit, j)
	if err != nil {
		e.t.Fatal(err)
	}
	return w
}

func TestWorkspace_CleanKeepsDeclaredCaches(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit("one", map[string]string{"src.txt": "v1\n", ".gitignore": "out/\ntarget/\na/\n"})
	e.deliver(c1)
	j := manifest.Job{Workspace: manifest.WorkspaceClean, Cache: []manifest.CacheDir{
		{Key: "k", Paths: []string{"target", "./a/b/", "~/.cargo/registry", "/opt/cache"}},
	}}

	w := e.acquire(c1, j)
	write(t, w.Dir(), "out/build.o", "object")
	write(t, w.Dir(), "junk.txt", "left by the last job")
	write(t, w.Dir(), "target/dep.rlib", "warm")
	write(t, w.Dir(), "a/b/c.dat", "warm too")
	write(t, w.Dir(), "a/other.txt", "not a cache")
	write(t, w.Dir(), "src.txt", "edited by the job\n")
	rawGit(t, filepath.Join(w.Dir()), "-c", "init.defaultBranch=main", "init", "-q", "nested")
	w.Release()

	w = e.acquire(c1, j)
	defer w.Release()
	for _, gone := range []string{"out/build.o", "junk.txt", "a/other.txt", "nested/.git"} {
		if exists(w.Dir(), gone) {
			t.Errorf("%s survived clean", gone)
		}
	}
	if got := read(t, w.Dir(), "target/dep.rlib"); got != "warm" {
		t.Errorf("target/dep.rlib = %q, the declared cache was cleaned", got)
	}
	if got := read(t, w.Dir(), "a/b/c.dat"); got != "warm too" {
		t.Errorf("a/b/c.dat = %q, the nested declared cache was cleaned", got)
	}
	if got := read(t, w.Dir(), "src.txt"); got != "v1\n" {
		t.Errorf("src.txt = %q, a tracked edit survived checkout -f", got)
	}
}

func TestWorkspace_ReuseKeepsIgnored(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit("one", map[string]string{"src.txt": "v1\n", ".gitignore": "*.o\n"})
	e.deliver(c1)
	j := manifest.Job{Workspace: manifest.WorkspaceReuse}

	w := e.acquire(c1, j)
	write(t, w.Dir(), "build.o", "object")
	write(t, w.Dir(), "junk.txt", "untracked, not ignored")
	write(t, w.Dir(), "src.txt", "edited\n")
	w.Release()

	w = e.acquire(c1, j)
	defer w.Release()
	if got := read(t, w.Dir(), "build.o"); got != "object" {
		t.Errorf("ignored build.o = %q, reuse must keep ignored files", got)
	}
	if got := read(t, w.Dir(), "src.txt"); got != "v1\n" {
		t.Errorf("src.txt = %q, a tracked change must be reset", got)
	}
	if exists(w.Dir(), "junk.txt") {
		t.Error("an untracked file that is not ignored survived reuse")
	}
}

func TestWorkspace_LowestFreeIndex(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit("one", map[string]string{"src.txt": "v1\n"})
	e.deliver(c1)

	var mu sync.Mutex
	got := map[int]*Workspace{}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w, err := e.store.Acquire(context.Background(), "example-app", "fast", c1, manifest.Job{})
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if got[w.Index()] != nil {
				t.Errorf("index %d handed out twice", w.Index())
			}
			got[w.Index()] = w
		}()
	}
	wg.Wait()
	if got[0] == nil || got[1] == nil {
		t.Fatalf("indexes = %v, want 0 and 1", slices.Sorted(mapKeys(got)))
	}
	if got[0].Dir() == got[1].Dir() {
		t.Fatalf("both slots share %s", got[0].Dir())
	}
	want := filepath.Join(e.store.root, "ws", "example-app", "fast", "0")
	if got[0].Dir() != want {
		t.Errorf("Dir = %s, want %s", got[0].Dir(), want)
	}

	got[0].Release()
	got[0].Release() // idempotent
	w := e.acquire(c1, manifest.Job{})
	if w.Index() != 0 {
		t.Errorf("after releasing 0 the next index is %d, want 0", w.Index())
	}
	other, err := e.store.Acquire(context.Background(), "example-app", "other", c1, manifest.Job{})
	if err != nil || other.Index() != 0 {
		t.Errorf("another job's first index = %v, %v; want 0", other, err)
	}
}

func mapKeys[V any](m map[int]V) func(func(int) bool) {
	return func(yield func(int) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func TestWorkspace_SecondBundleChecksOutInExistingWorktree(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	c1 := e.commit("one", map[string]string{"keep.txt": "k\n", "gone.txt": "g\n"})
	if have, err := e.store.Have(ctx, "example-app"); err != nil || len(have) != 0 {
		t.Fatalf("Have before any fetch = %v, %v", have, err)
	}
	e.deliver(c1)
	if have, _ := e.store.Have(ctx, "example-app"); !slices.Equal(have, []string{c1}) {
		t.Fatalf("Have = %v, want [%s]", have, c1)
	}
	w := e.acquire(c1, manifest.Job{})
	dir := w.Dir()
	w.Release()

	c2 := e.commit("two", map[string]string{"keep.txt": "k2\n", "gone.txt": "", "new.txt": "n\n"})
	e.deliver(c2)
	if have, _ := e.store.Have(ctx, "example-app"); !slices.Equal(have, []string{c1, c2}) {
		t.Fatalf("Have = %v, want [%s %s]", have, c1, c2)
	}
	w = e.acquire(c2, manifest.Job{})
	defer w.Release()
	if w.Dir() != dir {
		t.Fatalf("Dir = %s, want the existing worktree %s", w.Dir(), dir)
	}
	if head := rawGit(t, w.Dir(), "rev-parse", "HEAD"); head != c2 {
		t.Errorf("HEAD = %s, want %s", head, c2)
	}
	if read(t, dir, "keep.txt") != "k2\n" || read(t, dir, "new.txt") != "n\n" || exists(dir, "gone.txt") {
		t.Error("the tree is not the second commit's")
	}
}

func TestWorkspace_BrokenWorktreeIsRebuilt(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit("one", map[string]string{"src.txt": "v1\n"})
	e.deliver(c1)
	w := e.acquire(c1, manifest.Job{})
	dir := w.Dir()
	w.Release()

	// A killed git leaves its index lock in the worktree's admin directory.
	link := strings.TrimPrefix(read(t, dir, ".git"), "gitdir: ")
	write(t, strings.TrimSpace(link), "index.lock", "")

	w = e.acquire(c1, manifest.Job{})
	defer w.Release()
	if read(t, w.Dir(), "src.txt") != "v1\n" {
		t.Error("rebuilt worktree has the wrong content")
	}
}

func TestWorkspace_CacheMounts(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit("one", map[string]string{"src.txt": "v1\n"})
	e.deliver(c1)
	w := e.acquire(c1, manifest.Job{Cache: []manifest.CacheDir{
		{Key: "cargo-linux-abc", Paths: []string{"target", "~/.cargo/registry", "/root/.cache/go"}},
		{Key: "other key/1", Paths: []string{"node_modules"}},
	}})
	defer w.Release()

	mounts, err := w.CacheMounts(context.Background(), func(c manifest.CacheDir) (string, error) { return c.Key, nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(mounts) != 3 {
		t.Fatalf("mounts = %+v, want 3 (the ~ path is not mounted)", mounts)
	}
	base := filepath.Join(e.store.root, "cache", "example-app")
	if mounts[0].Host != filepath.Join(base, "cargo-linux-abc", "target") || mounts[0].Target != "/work/target" {
		t.Errorf("mount 0 = %+v", mounts[0])
	}
	if mounts[1].Target != "/root/.cache/go" {
		t.Errorf("mount 1 = %+v", mounts[1])
	}
	if mounts[2].Target != "/work/node_modules" || strings.ContainsAny(filepath.Base(filepath.Dir(mounts[2].Host)), "/ ") {
		t.Errorf("mount 2 = %+v", mounts[2])
	}
	for _, m := range mounts {
		if fi, err := os.Stat(m.Host); err != nil || !fi.IsDir() || !filepath.IsAbs(m.Host) {
			t.Errorf("host dir %s missing or not absolute: %v", m.Host, err)
		}
	}
	if !exists(w.Dir(), "target") {
		t.Error("the in-workspace mount point was not created")
	}
}

func TestWorkspace_RejectsBadInput(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit("one", map[string]string{"src.txt": "v1\n"})
	e.deliver(c1)
	ctx := context.Background()
	bad := []struct {
		name, project, job, commit string
		j                          manifest.Job
	}{
		{"project", "../x", "fast", c1, manifest.Job{}},
		{"job", "example-app", "../x", c1, manifest.Job{}},
		{"commit", "example-app", "fast", "HEAD", manifest.Job{}},
		{"cache escapes", "example-app", "fast", c1, manifest.Job{Cache: []manifest.CacheDir{{Key: "k", Paths: []string{"../up"}}}}},
		{"cache is the workspace", "example-app", "fast", c1, manifest.Job{Cache: []manifest.CacheDir{{Key: "k", Paths: []string{"."}}}}},
		{"no mirror", "other-app", "fast", c1, manifest.Job{}},
	}
	for _, b := range bad {
		if w, err := e.store.Acquire(ctx, b.project, b.job, b.commit, b.j); err == nil {
			w.Release()
			t.Errorf("%s: Acquire succeeded", b.name)
		}
	}
	if w := e.acquire(c1, manifest.Job{}); w.Index() != 0 {
		t.Errorf("failed Acquires leaked an index: next is %d", w.Index())
	}
}

// Two concurrent jobs of one worker never share a cache directory: the second
// waits, says so once, and mounts it when the first releases (a race on a
// shared Android SDK install corrupted both jobs live).
func TestWorkspace_CacheKeyIsOneJobsAtATime(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit("one", map[string]string{"src.txt": "v1\n"})
	e.deliver(c1)
	keyed := func(keys ...string) manifest.Job {
		var j manifest.Job
		for _, k := range keys {
			j.Cache = append(j.Cache, manifest.CacheDir{Key: k, Paths: []string{"c-" + k}})
		}
		return j
	}
	render := func(c manifest.CacheDir) (string, error) { return c.Key, nil }
	mount := func(w *Workspace, ctx context.Context) (<-chan error, *[]string) {
		var waited []string
		done := make(chan error, 1)
		go func() {
			_, err := w.CacheMounts(ctx, render, func(keys []string) { waited = append(waited, keys...) })
			done <- err
		}()
		return done, &waited
	}
	settled := func(ch <-chan error) (error, bool) {
		select {
		case err := <-ch:
			return err, true
		case <-time.After(200 * time.Millisecond):
			return nil, false
		}
	}

	first := e.acquire(c1, keyed("sdk"))
	if _, err := first.CacheMounts(context.Background(), render, nil); err != nil {
		t.Fatal(err)
	}
	// A burst job of the same job needs sdk and its own key: it waits for
	// sdk and, while waiting, holds neither.
	second := e.acquire(c1, keyed("own", "sdk"))
	defer second.Release()
	done, waited := mount(second, context.Background())
	if _, ok := settled(done); ok {
		t.Fatal("the second job mounted a cache key the first still holds")
	}
	third := e.acquireJob("other", c1, keyed("own"))
	if _, err := third.CacheMounts(context.Background(), render, nil); err != nil {
		t.Fatalf("a waiting job held a key it had not got all of its keys for: %v", err)
	}
	third.Release()

	// A canceled wait takes nothing.
	ctx, cancel := context.WithCancel(context.Background())
	fourth := e.acquireJob("fourth", c1, keyed("sdk"))
	defer fourth.Release()
	canceled, _ := mount(fourth, ctx)
	cancel()
	if err, ok := settled(canceled); !ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled wait = %v (returned %v), want context.Canceled", err, ok)
	}

	first.Release()
	err, ok := settled(done)
	if !ok || err != nil {
		t.Fatalf("after release: returned %v, err %v; want the second job to mount", ok, err)
	}
	if len(*waited) != 1 || (*waited)[0] != "example-app/sdk" {
		t.Fatalf("onWait got %v, want once [example-app/sdk]", *waited)
	}
	e.store.mu.Lock()
	held := e.store.active["example-app/sdk"]
	e.store.mu.Unlock()
	if held != 1 {
		t.Fatalf("sdk held %d times, want 1 (the canceled waiter took nothing)", held)
	}
}
