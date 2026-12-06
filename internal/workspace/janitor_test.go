package workspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/manifest"
)

var jt0 = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

// setClock makes the store clock return jt0+secs seconds.
func setClock(s *Store, secs int) {
	s.SetClock(func() time.Time { return jt0.Add(time.Duration(secs) * time.Second) })
}

func (e *env) acquireJob(job, commit string, j manifest.Job) *Workspace {
	e.t.Helper()
	w, err := e.store.Acquire(context.Background(), "example-app", job, commit, j)
	if err != nil {
		e.t.Fatal(err)
	}
	return w
}

func bigFile(t *testing.T, dir, rel string) {
	t.Helper()
	write(t, dir, rel, strings.Repeat("x", 50_000))
}

func (e *env) wsDir(job string, n int) string {
	return filepath.Join(e.store.root, "ws", "example-app", job, string(rune('0'+n)))
}

func cacheKeyDir(e *env, key string) string {
	return filepath.Join(e.store.root, "cache", "example-app", key)
}

func TestRelease_CleanTrimsBuildOutputSparingCaches(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit("one", map[string]string{"src.txt": "v1\n", ".gitignore": "out/\ntarget/\n"})
	e.deliver(c1)
	j := manifest.Job{Workspace: manifest.WorkspaceClean, Cache: []manifest.CacheDir{{Key: "k", Paths: []string{"target"}}}}

	w := e.acquire(c1, j)
	write(t, w.Dir(), "out/build.o", "object")
	write(t, w.Dir(), "junk.txt", "untracked")
	write(t, w.Dir(), "target/dep.rlib", "warm")
	w.Release()

	for _, gone := range []string{"out/build.o", "junk.txt"} {
		if exists(w.Dir(), gone) {
			t.Errorf("%s survived Release of a clean job", gone)
		}
	}
	if got := read(t, w.Dir(), "target/dep.rlib"); got != "warm" {
		t.Errorf("declared cache = %q after Release", got)
	}
	if !exists(w.Dir(), "src.txt") {
		t.Error("tracked file removed")
	}
	w.Release() // idempotent
}

func TestRelease_ReuseKeepsIgnoredFiles(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit("one", map[string]string{"src.txt": "v1\n", ".gitignore": "*.o\n"})
	e.deliver(c1)
	w := e.acquire(c1, manifest.Job{Workspace: manifest.WorkspaceReuse})
	write(t, w.Dir(), "build.o", "object")
	w.Release()
	if got := read(t, w.Dir(), "build.o"); got != "object" {
		t.Errorf("ignored build.o = %q: Release of a reuse job must not clean", got)
	}
}

func TestSweep_TTLEvictsExpiredSparesFreshAndBusy(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit("one", map[string]string{"src.txt": "v1\n"})
	e.deliver(c1)
	setClock(e.store, 0)
	e.acquireJob("old", c1, manifest.Job{}).Release()
	held := e.acquireJob("held", c1, manifest.Job{}) // stamped at t0 but running
	defer held.Release()
	setClock(e.store, 2*3600)
	e.acquireJob("fresh", c1, manifest.Job{}).Release()

	rep, err := e.store.Sweep(context.Background(), SweepOptions{WSTTL: time.Hour, Now: jt0.Add(150 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if rep.RemovedWorktrees != 1 || rep.RemovedCaches != 0 {
		t.Fatalf("report = %+v, want one worktree", rep)
	}
	if _, err := os.Stat(e.wsDir("old", 0)); !os.IsNotExist(err) {
		t.Error("expired worktree still there")
	}
	if _, err := os.Stat(filepath.Join(e.store.root, "ws", "example-app", "old")); !os.IsNotExist(err) {
		t.Error("empty job directory left behind")
	}
	for _, job := range []string{"held", "fresh"} {
		if _, err := os.Stat(e.wsDir(job, 0)); err != nil {
			t.Errorf("%s worktree removed: %v", job, err)
		}
	}
	if out := rawGit(t, e.store.mirror("example-app"), "worktree", "list", "--porcelain"); strings.Contains(out, "/old/0") {
		t.Errorf("mirror still registers the evicted worktree:\n%s", out)
	}
	// The slot of an evicted worktree is usable again.
	w := e.acquireJob("old", c1, manifest.Job{})
	defer w.Release()
	if !exists(w.Dir(), "src.txt") {
		t.Error("re-acquired worktree is empty")
	}
}

func TestSweep_TTLFallsBackToDirModTimeWithoutStamp(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit("one", map[string]string{"src.txt": "v1\n"})
	e.deliver(c1)
	setClock(e.store, 0)
	w := e.acquireJob("legacy", c1, manifest.Job{})
	w.Release()
	if err := os.Remove(filepath.Join(e.store.root, "ws", "example-app", "legacy", ".used-0")); err != nil {
		t.Fatal(err)
	}
	old := jt0.Add(-48 * time.Hour)
	if err := os.Chtimes(w.Dir(), old, old); err != nil {
		t.Fatal(err)
	}
	rep, err := e.store.Sweep(context.Background(), SweepOptions{WSTTL: time.Hour, Now: jt0})
	if err != nil || rep.RemovedWorktrees != 1 {
		t.Fatalf("Sweep = %+v, %v; want the unstamped old worktree evicted", rep, err)
	}
}

// budgetEnv holds: worktrees A/0 (primary, t=1500), A/1 (burst, t=2000), A/2
// (burst, busy), B/0 (primary, t=100), D1/0 and D2/0 (primaries, t=50, t=60,
// each with a cache key used at the same time), and C/0 (busy, active cache).
type budgetEnv struct {
	*env
	held []*Workspace
}

func newBudgetEnv(t *testing.T) *budgetEnv {
	e := newEnv(t)
	c1 := e.commit("one", map[string]string{"src.txt": "v1\n", ".gitignore": "*.bin\n"})
	e.deliver(c1)
	b := &budgetEnv{env: e}
	reuse := manifest.Job{Workspace: manifest.WorkspaceReuse}

	setClock(e.store, 1500)
	a0 := e.acquireJob("a", c1, reuse)
	setClock(e.store, 2000)
	a1 := e.acquireJob("a", c1, reuse)
	setClock(e.store, 2500)
	a2 := e.acquireJob("a", c1, reuse)
	for _, w := range []*Workspace{a0, a1, a2} {
		bigFile(t, w.Dir(), "big.bin")
	}
	setClock(e.store, 1500)
	a0.Release()
	setClock(e.store, 2000)
	a1.Release()
	b.held = append(b.held, a2)

	setClock(e.store, 100)
	b0 := e.acquireJob("b", c1, reuse)
	bigFile(t, b0.Dir(), "big.bin")
	b0.Release()

	for i, key := range []string{"old1", "old2"} {
		setClock(e.store, 50+10*i)
		d := e.acquireJob("d"+string(rune('1'+i)), c1, manifest.Job{Cache: []manifest.CacheDir{{Key: key, Paths: []string{"cdir"}}}})
		mounts, err := d.CacheMounts(context.Background(), func(c manifest.CacheDir) (string, error) { return c.Key, nil }, nil)
		if err != nil {
			t.Fatal(err)
		}
		bigFile(t, mounts[0].Host, "data.bin")
		d.Release()
	}

	setClock(e.store, 3000)
	c := e.acquireJob("c", c1, manifest.Job{Cache: []manifest.CacheDir{{Key: "active", Paths: []string{"cdir"}}}})
	mounts, err := c.CacheMounts(context.Background(), func(c manifest.CacheDir) (string, error) { return c.Key, nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	bigFile(t, mounts[0].Host, "data.bin")
	b.held = append(b.held, c)
	t.Cleanup(func() {
		for _, w := range b.held {
			w.Release()
		}
	})
	return b
}

func (b *budgetEnv) used(t *testing.T) int64 {
	t.Helper()
	rep, err := b.store.Sweep(context.Background(), SweepOptions{})
	if err != nil || rep.RemovedWorktrees+rep.RemovedCaches != 0 {
		t.Fatalf("no-limit Sweep = %+v, %v", rep, err)
	}
	return rep.UsedBytes
}

func (b *budgetEnv) wsSize(job string, n int) int64 {
	return entrySize(context.Background(), b.wsDir(job, n), filepath.Join(b.store.root, "ws", "example-app", job, ".used-"+string(rune('0'+n))))
}

func (b *budgetEnv) cacheSize(key string) int64 {
	return entrySize(context.Background(), cacheKeyDir(b.env, key), filepath.Join(b.store.root, "cache", "example-app", ".used-"+key))
}

func TestSweep_MaxWorkBytesEvictionOrder(t *testing.T) {
	b := newBudgetEnv(t)
	ctx := context.Background()

	type victim struct {
		path  string
		size  int64
		cache bool
	}
	// Expected order: burst A/1 (A/2 is busy), then primaries oldest first,
	// then unused caches oldest first. C/0, A/2 and the active cache survive.
	order := []victim{
		{b.wsDir("a", 1), b.wsSize("a", 1), false},
		{b.wsDir("d1", 0), b.wsSize("d1", 0), false},
		{b.wsDir("d2", 0), b.wsSize("d2", 0), false},
		{b.wsDir("b", 0), b.wsSize("b", 0), false},
		{b.wsDir("a", 0), b.wsSize("a", 0), false},
		{cacheKeyDir(b.env, "old1"), b.cacheSize("old1"), true},
		{cacheKeyDir(b.env, "old2"), b.cacheSize("old2"), true},
	}
	for i, v := range order {
		used := b.used(t)
		// A budget that exactly one more eviction satisfies.
		rep, err := b.store.Sweep(ctx, SweepOptions{MaxWorkBytes: used - v.size})
		if err != nil {
			t.Fatal(err)
		}
		if rep.RemovedWorktrees+rep.RemovedCaches != 1 {
			t.Fatalf("step %d: report = %+v, want exactly one eviction", i, rep)
		}
		if _, err := os.Stat(v.path); !os.IsNotExist(err) {
			t.Fatalf("step %d: %s not evicted (err=%v)", i, v.path, err)
		}
		if rep.ReclaimedBytes != v.size || rep.UsedBytes != used-v.size {
			t.Errorf("step %d: reclaimed %d used %d, want %d and %d", i, rep.ReclaimedBytes, rep.UsedBytes, v.size, used-v.size)
		}
		for _, later := range order[i+1:] {
			if _, err := os.Stat(later.path); err != nil {
				t.Fatalf("step %d evicted %s too early: %v", i, later.path, err)
			}
		}
	}

	// Everything evictable is gone: busy slots and the active key stay, and
	// the sweep stops cleanly although still over budget.
	rep, err := b.store.Sweep(ctx, SweepOptions{MaxWorkBytes: 1})
	if err != nil || rep.RemovedWorktrees+rep.RemovedCaches != 0 || rep.UsedBytes <= 1 {
		t.Fatalf("final Sweep = %+v, %v", rep, err)
	}
	for _, keep := range []string{b.wsDir("a", 2), b.wsDir("c", 0), cacheKeyDir(b.env, "active")} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("busy/active %s removed: %v", keep, err)
		}
	}
}

func TestSweep_OneSweepFallsThroughToCachesOnlyAfterWorktrees(t *testing.T) {
	b := newBudgetEnv(t)
	rep, err := b.store.Sweep(context.Background(), SweepOptions{MaxWorkBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	if rep.RemovedWorktrees != 5 || rep.RemovedCaches != 2 {
		t.Fatalf("report = %+v, want 5 worktrees then 2 caches", rep)
	}
}

func TestSweep_MinFreeDiskEvictsUntilFloorHolds(t *testing.T) {
	b := newBudgetEnv(t)
	start := b.used(t)
	const free0 = int64(1_000_000)
	// The fake volume gains whatever the work directory loses.
	diskFree := func() (int64, error) {
		now := dirSize(context.Background(), filepath.Join(b.store.root, "ws")) + dirSize(context.Background(), filepath.Join(b.store.root, "cache"))
		return free0 + start - now, nil
	}
	// 90 KB back is reached after A/1, D1, D2 and B/0 (about 100 KB): A/0 stays.
	floor := free0 + 90_000
	rep, err := b.store.Sweep(context.Background(), SweepOptions{MinFreeDiskBytes: floor, DiskFree: diskFree})
	if err != nil {
		t.Fatal(err)
	}
	if free, _ := diskFree(); free < floor {
		t.Fatalf("free = %d, still below floor %d", free, floor)
	}
	if rep.RemovedWorktrees != 4 || rep.RemovedCaches != 0 {
		t.Fatalf("report = %+v, want exactly 4 worktrees", rep)
	}
	for _, gone := range []string{b.wsDir("a", 1), b.wsDir("d1", 0), b.wsDir("d2", 0), b.wsDir("b", 0)} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("%s not evicted", gone)
		}
	}
	for _, keep := range []string{b.wsDir("a", 0), b.wsDir("a", 2)} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("%s removed: %v", keep, err)
		}
	}

	// An unreachable floor with nothing evictable left stops cleanly.
	rep, err = b.store.Sweep(context.Background(), SweepOptions{MinFreeDiskBytes: 1 << 40, DiskFree: diskFree})
	if err != nil {
		t.Fatal(err)
	}
	if rep.UsedBytes <= 0 {
		t.Errorf("report = %+v", rep)
	}
	for _, keep := range []string{b.wsDir("a", 2), b.wsDir("c", 0), cacheKeyDir(b.env, "active")} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("busy/active %s removed: %v", keep, err)
		}
	}
	rep, err = b.store.Sweep(context.Background(), SweepOptions{MinFreeDiskBytes: 1 << 40, DiskFree: diskFree})
	if err != nil || rep.RemovedWorktrees+rep.RemovedCaches != 0 {
		t.Errorf("nothing evictable: Sweep = %+v, %v", rep, err)
	}
}
