package workerd

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/sysload"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// fakeClock is a clock the test moves by hand.
type fakeClock struct{ ns atomic.Int64 }

func newFakeClock() *fakeClock {
	c := &fakeClock{}
	c.ns.Store(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).UnixNano())
	return c
}
func (c *fakeClock) Now() time.Time          { return time.Unix(0, c.ns.Load()).UTC() }
func (c *fakeClock) Advance(d time.Duration) { c.ns.Add(int64(d)) }

// diskGauge is a settable free-disk reading.
type diskGauge struct{ mb atomic.Int64 }

func (g *diskGauge) load(string) (sysload.Sample, error) {
	return sysload.Sample{CPU: 0.1, MemFreeMB: 8192, DiskFreeMB: g.mb.Load()}, nil
}

// janitorWorker is a worker with no hub, driven by direct calls.
func janitorWorker(t *testing.T, opt Options) (*worker, *fakeClock) {
	t.Helper()
	clk := newFakeClock()
	opt.Hub, opt.Token, opt.ID, opt.Slots, opt.WorkDir = "http://hub.example.internal", testToken, "mac-1", 2, t.TempDir()
	opt.MaxCPU, opt.MinFreeMemMB, opt.Logf, opt.Now = 0.85, 2048, t.Logf, clk.Now
	w, err := newWorker(opt)
	if err != nil {
		t.Fatal(err)
	}
	return w, clk
}

// dockerStubs replaces the docker hooks for the test; the returned counters
// say how often usage, dangling prune, and aggressive prune ran.
func dockerStubs(t *testing.T, usage int64) (usages, prunes *atomic.Int32) {
	t.Helper()
	oldUsage, oldPrune, oldAvail := dockerDiskUsage, dockerPrune, dockerProbe
	usages, prunes = new(atomic.Int32), new(atomic.Int32)
	dockerDiskUsage = func(context.Context) (int64, error) { usages.Add(1); return usage, nil }
	dockerPrune = func(_ context.Context, _ bool) error {
		prunes.Add(1)
		return nil
	}
	t.Cleanup(func() { dockerDiskUsage, dockerPrune, dockerProbe = oldUsage, oldPrune, oldAvail })
	return usages, prunes
}

// staleWorktree makes ws/<project>/<job>/<n> with a body, last used long ago.
func staleWorktree(t *testing.T, root, project, job string, n int, age time.Duration) string {
	t.Helper()
	dir := filepath.Join(root, "ws", project, job, string(rune('0'+n)))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-age)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSample_DiskGateHysteresis(t *testing.T) {
	g := &diskGauge{}
	w, _ := janitorWorker(t, Options{MinFreeDiskGB: 10, Load: g.load}) // floor 10240 MB, resume 12800 MB
	steps := []struct {
		freeMB int64
		accept bool
		reason string
	}{
		{20000, true, ""},
		{5000, false, "disk low"},  // under the floor, nothing to sweep
		{11000, false, "disk low"}, // above the floor, inside the hysteresis band
		{12799, false, "disk low"},
		{12800, true, ""}, // 1.25 × floor
		{10241, true, ""}, // accepting again is not undone inside the band
		{10239, false, "disk low"},
	}
	for i, s := range steps {
		g.mb.Store(s.freeMB)
		got := w.sample()
		if got.Accepting != s.accept || got.Reason != s.reason || got.DiskFreeMB != s.freeMB {
			t.Errorf("step %d (free %d MB): sample = %+v, want accepting %v reason %q", i, s.freeMB, got, s.accept, s.reason)
		}
	}
}

func TestSample_LowDiskTriggersAsyncSweepAndRecovers(t *testing.T) {
	var stale string
	free := func(string) (sysload.Sample, error) {
		mb := int64(20000)
		if fileExists(stale) {
			mb = 5000 // the stale worktree is what fills the disk
		}
		return sysload.Sample{CPU: 0.1, MemFreeMB: 8192, DiskFreeMB: mb}, nil
	}
	w, _ := janitorWorker(t, Options{MinFreeDiskGB: 10, Load: free})
	stale = staleWorktree(t, w.workDir, "example-app", "fast", 1, time.Hour)

	// sample() must not block on disk IO (I6); it reports disk low and queues sweepCh.
	got := w.sample()
	if got.Accepting || got.Reason != "disk low" {
		t.Fatalf("first low-disk sample = %+v, want not accepting (disk low)", got)
	}
	select {
	case <-w.sweepCh:
	default:
		t.Fatal("low-disk sample did not wake the background janitor")
	}

	// Once the janitor runs off the sync loop, the next sample recovers cleanly.
	w.runSweep(context.Background())
	if fileExists(stale) {
		t.Fatal("the stale worktree survived the sweep")
	}
	got = w.sample()
	if !got.Accepting || got.Reason != "" || got.DiskFreeMB != 20000 {
		t.Fatalf("sample after the sweep = %+v, want accepting with 20000 MB", got)
	}
}

func TestSample_IndependentHysteresisLatches(t *testing.T) {
	up := true
	old := dockerProbe
	dockerProbe = func() (string, bool) { return "linux/amd64", up }
	t.Cleanup(func() { dockerProbe = old })
	g := &diskGauge{}
	// floor 10240 MB, resume 12800 MB; disk sits at 11000 MB (inside band, never below floor)
	g.mb.Store(11000)
	w, clk := janitorWorker(t, Options{MinFreeDiskGB: 10, DockerOnly: true, Load: g.load})

	if r := w.request(); !r.Load.Accepting {
		t.Fatalf("initial sample = %+v, want accepting", r.Load)
	}
	// Transient docker outage flips accepting=false with reason "docker unavailable".
	up = false
	clk.Advance(dockerEvery + time.Second)
	if r := w.request(); r.Load.Accepting || r.Load.Reason != "docker unavailable" {
		t.Fatalf("docker down sample = %+v, want not accepting (docker unavailable)", r.Load)
	}
	// When docker recovers, disk was never latched low so accepting MUST return true.
	up = true
	clk.Advance(dockerEvery + time.Second)
	if r := w.request(); !r.Load.Accepting || r.Load.Reason != "" {
		t.Fatalf("after docker recovery = %+v, want accepting (not wedged by disk band)", r.Load)
	}
}

func TestSample_DiskSweepCooldownAndDockerPrune(t *testing.T) {
	_, prunes := dockerStubs(t, 0)
	g := &diskGauge{}
	w, clk := janitorWorker(t, Options{MinFreeDiskGB: 10, Load: g.load})
	w.docker.Store(true)
	g.mb.Store(5000)

	if got := w.sample(); got.Accepting || got.Reason != "disk low" {
		t.Fatalf("sample = %+v, want not accepting (disk low)", got)
	}
	select {
	case <-w.sweepCh:
		w.runSweep(context.Background())
	default:
		t.Fatal("first low-disk sample did not wake janitor")
	}
	if n := prunes.Load(); n < 1 {
		t.Fatalf("docker prunes after the first low-disk sweep = %d, want >= 1", n)
	}
	// Inside cooldown, sample must not re-wake janitor.
	clk.Advance(diskSweepCooldown / 2)
	w.sample()
	select {
	case <-w.sweepCh:
		t.Fatal("sample woke janitor inside diskSweepCooldown")
	default:
	}
	// After cooldown, sample wakes janitor again.
	clk.Advance(diskSweepCooldown)
	w.sample()
	select {
	case <-w.sweepCh:
	default:
		t.Fatal("sample did not wake janitor after diskSweepCooldown")
	}
}

func TestSweep_DockerPruneByCap(t *testing.T) {
	cases := []struct {
		name        string
		docker      bool
		liveJob     bool
		usage       int64
		wantNonAggr int32
		wantAggr    int32
	}{
		{"over cap idle runs dangling then aggressive", true, false, 16 << 30, 1, 1},
		{"over cap with live job skips aggressive", true, true, 16 << 30, 1, 0},
		{"at the cap", true, false, 15 << 30, 0, 0},
		{"under the cap", true, false, 3 << 30, 0, 0},
		{"over the cap without docker", false, false, 16 << 30, 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			oldUsage, oldPrune := dockerDiskUsage, dockerPrune
			t.Cleanup(func() { dockerDiskUsage, dockerPrune = oldUsage, oldPrune })
			var nonAggr, aggr atomic.Int32
			dockerDiskUsage = func(context.Context) (int64, error) { return c.usage, nil }
			dockerPrune = func(_ context.Context, aggressive bool) error {
				if aggressive {
					aggr.Add(1)
				} else {
					nonAggr.Add(1)
				}
				return nil
			}
			g := &diskGauge{}
			g.mb.Store(80000)
			w, _ := janitorWorker(t, Options{DockerMaxGB: 15, Load: g.load})
			w.docker.Store(c.docker)
			if c.liveJob {
				w.jobs["live-1"] = &job{}
			}
			w.runSweep(context.Background())
			if nonAggr.Load() != c.wantNonAggr || aggr.Load() != c.wantAggr {
				t.Fatalf("nonAggr=%d (want %d), aggr=%d (want %d)", nonAggr.Load(), c.wantNonAggr, aggr.Load(), c.wantAggr)
			}
		})
	}
}

func TestSweep_DockerPruneOnLowDiskNeedsDocker(t *testing.T) {
	for _, docker := range []bool{true, false} {
		_, prunes := dockerStubs(t, 0)
		g := &diskGauge{}
		g.mb.Store(5000)
		w, _ := janitorWorker(t, Options{MinFreeDiskGB: 10, Load: g.load})
		w.docker.Store(docker)
		w.runSweep(context.Background())
		if docker && prunes.Load() < 1 {
			t.Errorf("docker up: prunes = %d, want >= 1", prunes.Load())
		}
		if !docker && prunes.Load() != 0 {
			t.Errorf("docker down: prunes = %d, want 0", prunes.Load())
		}
	}
}

func TestSweep_SerializedWithTheGate(t *testing.T) {
	var inSweep, overlap atomic.Int32
	oldUsage, oldPrune := dockerDiskUsage, dockerPrune
	t.Cleanup(func() { dockerDiskUsage, dockerPrune = oldUsage, oldPrune })
	dockerDiskUsage = func(context.Context) (int64, error) {
		if inSweep.Add(1) > 1 {
			overlap.Add(1)
		}
		time.Sleep(20 * time.Millisecond)
		inSweep.Add(-1)
		return 0, nil
	}
	dockerPrune = func(context.Context, bool) error { return nil }
	g := &diskGauge{}
	g.mb.Store(5000)
	w, clk := janitorWorker(t, Options{MinFreeDiskGB: 10, DockerMaxGB: 1, Load: g.load})
	w.docker.Store(true)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); w.runSweep(context.Background()) }()
	}
	wg.Add(1)
	go func() { // the sync loop is the only caller of sample
		defer wg.Done()
		for range 4 {
			clk.Advance(time.Minute)
			w.sample()
		}
	}()
	wg.Wait()
	if overlap.Load() != 0 {
		t.Fatalf("%d sweeps overlapped", overlap.Load())
	}
}

func TestSample_DockerOnly(t *testing.T) {
	up := false
	old := dockerProbe
	dockerProbe = func() (string, bool) { return "linux/amd64", up }
	t.Cleanup(func() { dockerProbe = old })
	w, clk := janitorWorker(t, Options{DockerOnly: true, Load: (&diskGauge{}).load})

	req := w.request()
	if !req.Caps.DockerOnly || req.Caps.Docker {
		t.Fatalf("caps with docker down = %+v, want docker_only and no docker", req.Caps)
	}
	if got := req.Load; got.Accepting || got.Reason != "docker unavailable" {
		t.Fatalf("load with docker down = %+v, want not accepting (docker unavailable)", got)
	}

	up = true
	clk.Advance(dockerEvery + time.Second) // the probe holds for dockerEvery
	req = w.request()
	if !req.Caps.DockerOnly || !req.Caps.Docker {
		t.Fatalf("caps with docker up = %+v", req.Caps)
	}
	if got := req.Load; !got.Accepting || got.Reason != "" {
		t.Fatalf("load with docker up = %+v, want accepting", got)
	}

	// Without DockerOnly the cap is not advertised and a missing Docker is no reason.
	w2, _ := janitorWorker(t, Options{Load: (&diskGauge{}).load})
	up = false
	if r := w2.request(); r.Caps.DockerOnly || !r.Load.Accepting {
		t.Fatalf("plain worker: %+v", r)
	}
}

// ---- through the whole daemon -----------------------------------------------------

// A finished lease wakes the janitor, which evicts what the budget no longer
// holds: here a 2 GiB (sparse) stale worktree against max_work_gb 1.
func TestWorker_PostJobSweepEvictsStaleWorktrees(t *testing.T) {
	needShell(t)
	h := newFakeHub(t)
	h.give(testLease, scriptFor("echo ok", "Write-Output ok"))
	dir := t.TempDir()
	stale := staleWorktree(t, dir, "old-project", "build", 0, 48*time.Hour)
	if err := os.Truncate(filepath.Join(stale, "file"), 2<<30); err != nil {
		t.Skipf("no sparse files here: %v", err)
	}
	opt := h.opts(t, dir)
	opt.MaxWorkGB = 1
	startWorker(t, opt)

	eventually(t, "the result", func() bool { return h.resultCount() == 1 })
	eventually(t, "the post-job sweep to evict the stale worktree", func() bool { return !fileExists(stale) })
}

func TestWorker_PostJobSweepHonorsWorktreeTTL(t *testing.T) {
	needShell(t)
	h := newFakeHub(t)
	h.give(testLease, scriptFor("echo ok", "Write-Output ok"))
	dir := t.TempDir()
	stale := staleWorktree(t, dir, "old-project", "build", 0, 48*time.Hour)
	recent := staleWorktree(t, dir, "other-project", "build", 0, time.Minute)
	opt := h.opts(t, dir)
	opt.WSTTL = 24 * time.Hour
	startWorker(t, opt)

	eventually(t, "the result", func() bool { return h.resultCount() == 1 })
	eventually(t, "the post-job sweep to evict the expired worktree", func() bool { return !fileExists(stale) })
	if !fileExists(recent) {
		t.Fatal("a worktree inside its TTL was evicted")
	}
}

// A lease with container.fallback: native runs natively on a worker without
// Docker, and takes no cache mounts (which are the container's).
func TestWorker_ContainerFallbackNativeRunsWithoutDocker(t *testing.T) {
	needShell(t)
	old := dockerProbe
	dockerProbe = func() (string, bool) { return "", false }
	t.Cleanup(func() { dockerProbe = old })
	h := newFakeHub(t)
	h.give(testLease, scriptFor("echo ran-natively", "Write-Output ran-natively"))
	h.set(func() {
		j := &h.assign[0].Job
		j.Container = &manifest.Container{Image: "example/builder:1", Fallback: manifest.ContainerFallbackNative}
		j.Cache = []manifest.CacheDir{{Key: "deps", Paths: []string{"cachedir"}}}
	})
	dir := t.TempDir()
	startWorker(t, h.opts(t, dir))

	eventually(t, "the result", func() bool { return h.resultCount() == 1 })
	_, res, log, _ := h.snapshot()
	if res[0].Outcome != wire.OutcomePassed || res[0].ExitCode != 0 {
		t.Fatalf("result = %+v, log %q", res[0], log)
	}
	if fileExists(filepath.Join(dir, "cache")) {
		t.Fatal("cache mounts were allocated for a job that ran natively")
	}
}

// A worker latched "disk low" accepts again only at 1.25 × the floor, so the
// janitor must sweep to that level: stopping at the floor left an idle worker
// refused for good, with free space parked inside the hysteresis band.
func TestSweep_ReachesTheResumeLevelNotJustTheFloor(t *testing.T) {
	var wt string
	dip := true
	load := func(string) (sysload.Sample, error) {
		mb := int64(20000)
		switch {
		case dip:
			mb = 5000
		case fileExists(wt):
			mb = 11000 // above the 10240 MB floor, below the 12800 MB resume level
		}
		return sysload.Sample{CPU: 0.1, MemFreeMB: 8192, DiskFreeMB: mb}, nil
	}
	w, _ := janitorWorker(t, Options{MinFreeDiskGB: 10, Load: load})
	wt = staleWorktree(t, w.workDir, "example-app", "fast", 1, time.Minute) // within any TTL

	if got := w.sample(); got.Accepting || got.Reason != "disk low" {
		t.Fatalf("dip sample = %+v, want not accepting (disk low)", got)
	}
	<-w.sweepCh
	dip = false // a job ended and freed space, but not enough to accept

	if got := w.sample(); got.Accepting {
		t.Fatalf("band sample = %+v, want still latched", got)
	}
	select {
	case <-w.sweepCh:
	default:
		t.Fatal("a worker latched inside the band did not ask for a sweep")
	}
	w.runSweep(context.Background())
	if fileExists(wt) {
		t.Fatal("the sweep stopped at the floor: the worktree that holds the band survived")
	}
	if got := w.sample(); !got.Accepting || got.Reason != "" {
		t.Fatalf("sample after the sweep = %+v, want accepting", got)
	}
}
