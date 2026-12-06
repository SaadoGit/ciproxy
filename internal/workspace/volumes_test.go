package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/manifest"
)

// fakeVolumes is a Docker daemon's cache volumes: name -> bytes.
type fakeVolumes struct {
	mu        sync.Mutex
	bytes     map[string]int64
	removed   [][]string
	sizesErr  error
	removeHit chan struct{} // when set (buffered), Remove signals here, then waits for unblock
	unblock   chan struct{}
}

func newFakeVolumes() *fakeVolumes { return &fakeVolumes{bytes: map[string]int64{}} }

func (f *fakeVolumes) hook() *CacheVolumes {
	return &CacheVolumes{
		Sizes: func(context.Context) (map[string]int64, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.sizesErr != nil {
				return nil, f.sizesErr
			}
			out := map[string]int64{}
			for k, v := range f.bytes {
				out[k] = v
			}
			return out, nil
		},
		Remove: func(_ context.Context, names []string) error {
			if f.removeHit != nil {
				select {
				case f.removeHit <- struct{}{}:
				default:
				}
				<-f.unblock
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			f.removed = append(f.removed, slices.Clone(names))
			for _, n := range names {
				delete(f.bytes, n)
			}
			return nil
		},
	}
}

// fill is what a job's container does: Docker creates each volume on first
// use and the job writes n bytes into it.
func (f *fakeVolumes) fill(names []string, n int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, name := range names {
		f.bytes[name] = n
	}
}

func (f *fakeVolumes) has(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.bytes[name]
	return ok
}

func (f *fakeVolumes) removals() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.removed)
}

// volumeNames mounts w's caches and returns the volume names, sorted.
func volumeNames(t *testing.T, w *Workspace) []string {
	t.Helper()
	mounts, err := w.CacheMounts(context.Background(), func(c manifest.CacheDir) (string, error) { return c.Key, nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range mounts {
		out = append(out, m.Host)
	}
	slices.Sort(out)
	return out
}

// wantVolume is the R6-10 name, computed here from the rule itself:
// prefix + 16 hex of sha256(project/key) + "-" + 8 hex of sha256(path name).
func wantVolume(key, safePath string) string {
	k := sha256.Sum256([]byte("example-app/" + key))
	p := sha256.Sum256([]byte(safePath))
	return "ciproxy-cache-" + hex.EncodeToString(k[:])[:16] + "-" + hex.EncodeToString(p[:])[:8]
}

func TestCacheMounts_VolumesAreDeterministicNamedVolumes(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit("one", map[string]string{"src.txt": "v1\n"})
	e.deliver(c1)
	e.store.UseCacheVolumes(newFakeVolumes().hook())
	j := manifest.Job{Cache: []manifest.CacheDir{
		{Key: "gradle-linux-abc", Paths: []string{"build", "/root/.gradle", "~/.android"}},
		{Key: "npm-linux-def", Paths: []string{"build"}},
	}}
	w := e.acquire(c1, j)
	mounts, err := w.CacheMounts(context.Background(), func(c manifest.CacheDir) (string, error) { return c.Key, nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ host, target string }{
		{wantVolume("gradle-linux-abc", "build"), "/work/build"},
		{wantVolume("gradle-linux-abc", safeName("/root/.gradle")), "/root/.gradle"},
		{wantVolume("npm-linux-def", "build"), "/work/build"},
	}
	if len(mounts) != len(want) {
		t.Fatalf("mounts = %+v, want %d (the ~ path is not mounted)", mounts, len(want))
	}
	for i, m := range mounts {
		if m.Host != want[i].host || m.Target != want[i].target {
			t.Errorf("mount %d = %+v, want %+v", i, m, want[i])
		}
	}
	if mounts[0].Host == mounts[1].Host || mounts[0].Host == mounts[2].Host {
		t.Errorf("another path or key shares a volume: %+v", mounts)
	}
	if !strings.HasPrefix(mounts[1].Host, mounts[0].Host[:len(mounts[0].Host)-8]) {
		t.Errorf("volumes of one key do not share its prefix: %q, %q", mounts[0].Host, mounts[1].Host)
	}

	// The bookkeeping is the bind-mount layout's: key directory and stamp,
	// but no per-path directory (Docker holds the data).
	for _, key := range []string{"gradle-linux-abc", "npm-linux-def"} {
		if fi, err := os.Stat(cacheKeyDir(e, key)); err != nil || !fi.IsDir() {
			t.Errorf("key directory %s missing: %v", key, err)
		}
		if _, err := os.Stat(filepath.Join(e.store.root, "cache", "example-app", ".used-"+key)); err != nil {
			t.Errorf("stamp of %s missing: %v", key, err)
		}
	}
	if _, err := os.Stat(filepath.Join(cacheKeyDir(e, "gradle-linux-abc"), "build")); !os.IsNotExist(err) {
		t.Errorf("a host directory was made for a volume path: %v", err)
	}
	if !exists(w.Dir(), "build") {
		t.Error("the in-workspace mount point was not created")
	}

	// Exclusive: a second job of the key waits until the first releases it,
	// then gets the same volumes.
	second := e.acquire(c1, j)
	defer second.Release()
	done := make(chan []string, 1)
	go func() {
		ms, err := second.CacheMounts(context.Background(), func(c manifest.CacheDir) (string, error) { return c.Key, nil }, nil)
		if err != nil {
			t.Error(err)
		}
		var hs []string
		for _, m := range ms {
			hs = append(hs, m.Host)
		}
		done <- hs
	}()
	select {
	case <-done:
		t.Fatal("a second job mounted the volumes of a key the first holds")
	case <-time.After(200 * time.Millisecond):
	}
	w.Release()
	select {
	case hs := <-done:
		if len(hs) != 3 || hs[0] != want[0].host || hs[1] != want[1].host || hs[2] != want[2].host {
			t.Errorf("second job's volumes = %v, want the same names", hs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the second job never got the key")
	}
}

// volumeEnv: keys old (t=50) and mid (t=60), two paths each, released; key
// held (t=3000) mounted by a running job. Every volume holds 100 kB.
type volumeEnv struct {
	*env
	vols           *fakeVolumes
	old, mid, held []string
	running        *Workspace
}

func newVolumeEnv(t *testing.T) *volumeEnv {
	e := newEnv(t)
	c1 := e.commit("one", map[string]string{"src.txt": "v1\n"})
	e.deliver(c1)
	v := &volumeEnv{env: e, vols: newFakeVolumes()}
	e.store.UseCacheVolumes(v.vols.hook())
	for i, key := range []string{"old", "mid"} {
		setClock(e.store, 50+10*i)
		w := e.acquireJob(key, c1, manifest.Job{Cache: []manifest.CacheDir{{Key: key, Paths: []string{"build", "/root/.gradle"}}}})
		names := volumeNames(t, w)
		v.vols.fill(names, 100_000)
		w.Release()
		if key == "old" {
			v.old = names
		} else {
			v.mid = names
		}
	}
	setClock(e.store, 3000)
	v.running = e.acquireJob("held", c1, manifest.Job{Cache: []manifest.CacheDir{{Key: "held", Paths: []string{"build"}}}})
	v.held = volumeNames(t, v.running)
	v.vols.fill(v.held, 100_000)
	t.Cleanup(v.running.Release)
	return v
}

func (v *volumeEnv) dirs() int64 {
	return dirSize(context.Background(), filepath.Join(v.store.root, "ws")) + dirSize(context.Background(), filepath.Join(v.store.root, "cache"))
}

func TestSweep_VolumesCountAndGoWithTheirKeyOldestFirst(t *testing.T) {
	v := newVolumeEnv(t)
	ctx := context.Background()

	rep, err := v.store.Sweep(ctx, SweepOptions{})
	if err != nil || rep.RemovedCaches != 0 || len(v.vols.removals()) != 0 {
		t.Fatalf("no-limit Sweep = %+v, %v, removals %v", rep, err, v.vols.removals())
	}
	if want := v.dirs() + 500_000; rep.UsedBytes != want {
		t.Fatalf("UsedBytes = %d, want directories + 5 volumes = %d", rep.UsedBytes, want)
	}

	// 50 kB over: the idle worktrees go first (a few hundred bytes), then the
	// oldest key with its two volumes, and that is enough.
	rep, err = v.store.Sweep(ctx, SweepOptions{MaxWorkBytes: rep.UsedBytes - 50_000})
	if err != nil {
		t.Fatal(err)
	}
	if rep.RemovedCaches != 1 || rep.ReclaimedBytes < 200_000 {
		t.Fatalf("report = %+v, want key old and its 200 kB of volumes", rep)
	}
	if got := v.vols.removals(); len(got) != 1 || !slices.Equal(got[0], v.old) {
		t.Fatalf("removed volumes %v, want exactly %v", got, v.old)
	}
	if _, err := os.Stat(cacheKeyDir(v.env, "old")); !os.IsNotExist(err) {
		t.Errorf("key directory old survived: %v", err)
	}
	if want := v.dirs() + 300_000; rep.UsedBytes != want {
		t.Errorf("UsedBytes = %d, want %d", rep.UsedBytes, want)
	}

	// Nothing may stay: mid goes, held survives with its volumes.
	rep, err = v.store.Sweep(ctx, SweepOptions{MaxWorkBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	if got := v.vols.removals(); rep.RemovedCaches != 1 || len(got) != 2 || !slices.Equal(got[1], v.mid) {
		t.Fatalf("report %+v, removals %v; want key mid alone", rep, got)
	}
	for _, n := range v.held {
		if !v.vols.has(n) {
			t.Errorf("volume %s of a held key was removed", n)
		}
	}
	if _, err := os.Stat(cacheKeyDir(v.env, "held")); err != nil {
		t.Errorf("held key directory removed: %v", err)
	}
}

func TestSweep_OrphanVolumesAreRemovedHeldOnesKept(t *testing.T) {
	v := newVolumeEnv(t)
	orphan := wantVolume("gone", "build")
	v.vols.fill([]string{orphan}, 70_000)
	// A held key whose directory went (a wiped work directory) is still held.
	if err := os.RemoveAll(cacheKeyDir(v.env, "held")); err != nil {
		t.Fatal(err)
	}

	rep, err := v.store.Sweep(context.Background(), SweepOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := v.vols.removals(); len(got) != 1 || !slices.Equal(got[0], []string{orphan}) {
		t.Fatalf("removed %v, want only the orphan %s", got, orphan)
	}
	if rep.ReclaimedBytes != 70_000 || rep.RemovedCaches != 0 {
		t.Errorf("report = %+v, want 70000 reclaimed and no key evicted", rep)
	}
	for _, n := range slices.Concat(v.old, v.mid, v.held) {
		if !v.vols.has(n) {
			t.Errorf("volume %s removed", n)
		}
	}
}

func TestSweep_VolumeSizesErrorStillEvictsDirectories(t *testing.T) {
	v := newVolumeEnv(t)
	v.vols.sizesErr = errors.New("docker daemon not answering")

	rep, err := v.store.Sweep(context.Background(), SweepOptions{MaxWorkBytes: 1})
	if err == nil || !strings.Contains(err.Error(), "docker daemon not answering") {
		t.Fatalf("err = %v, want the Sizes error reported", err)
	}
	if rep.RemovedCaches != 2 || len(v.vols.removals()) != 0 {
		t.Fatalf("report %+v, removals %v; want both idle key directories and no volume touched", rep, v.vols.removals())
	}
	for _, key := range []string{"old", "mid"} {
		if _, err := os.Stat(cacheKeyDir(v.env, key)); !os.IsNotExist(err) {
			t.Errorf("key directory %s survived: %v", key, err)
		}
	}

	// Docker answers again: the volumes left behind are orphans now.
	v.vols.sizesErr = nil
	rep, err = v.store.Sweep(context.Background(), SweepOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var removed []string
	for _, r := range v.vols.removals() {
		removed = append(removed, r...)
	}
	slices.Sort(removed)
	if want := slices.Sorted(slices.Values(slices.Concat(v.old, v.mid))); !slices.Equal(removed, want) || rep.ReclaimedBytes != 400_000 {
		t.Fatalf("removed %v (%d bytes), want %v (400000)", removed, rep.ReclaimedBytes, want)
	}
	for _, n := range v.held {
		if !v.vols.has(n) {
			t.Errorf("volume %s of a held key was removed", n)
		}
	}
}

// A job never mounts a key's volumes while Sweep is removing them: it waits.
func TestSweep_CacheMountsWaitsForVolumeRemoval(t *testing.T) {
	v := newVolumeEnv(t)
	v.vols.removeHit, v.vols.unblock = make(chan struct{}, 1), make(chan struct{})

	swept := make(chan error, 1)
	go func() {
		_, err := v.store.Sweep(context.Background(), SweepOptions{MaxWorkBytes: v.dirs() + 450_000})
		swept <- err
	}()
	select {
	case <-v.vols.removeHit: // removing key old now
	case <-time.After(2 * time.Second):
		t.Fatal("Sweep never removed a volume")
	}

	c1 := strings.TrimSpace(rawGit(t, v.src, "rev-parse", "HEAD"))
	w := v.acquireJob("again", c1, manifest.Job{Cache: []manifest.CacheDir{{Key: "old", Paths: []string{"build"}}}})
	defer w.Release()
	var waited []string
	mounted := make(chan error, 1)
	go func() {
		_, err := w.CacheMounts(context.Background(), func(c manifest.CacheDir) (string, error) { return c.Key, nil },
			func(keys []string) { waited = keys })
		mounted <- err
	}()
	select {
	case <-mounted:
		t.Fatal("CacheMounts took a key whose volumes are being removed")
	case <-time.After(200 * time.Millisecond):
	}
	close(v.vols.unblock)
	if err := <-swept; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-mounted:
		if err != nil || len(waited) != 1 || waited[0] != "example-app/old" {
			t.Fatalf("CacheMounts = %v, waited for %v", err, waited)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CacheMounts never got the key after the removal")
	}
}
