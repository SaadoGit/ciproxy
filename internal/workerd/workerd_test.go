package workerd

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/contain"
	"github.com/SaadoGit/ciproxy/internal/sysload"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// lists reports whether a sync of the hub listed the lease in the state.
func (h *fakeHub) lists(lease string, st wire.LeaseState) bool {
	syncs, _, _, _ := h.snapshot()
	return slices.ContainsFunc(syncs, func(s syncSeen) bool {
		return slices.ContainsFunc(s.req.Leases, func(l wire.LeaseReport) bool { return l.ID == lease && l.State == st })
	})
}

// quiet asserts that nothing more arrives for d: no result, no closed log.
func (h *fakeHub) assertNoResult(t *testing.T, d time.Duration) {
	t.Helper()
	time.Sleep(d)
	if _, res, _, done := h.snapshot(); len(res) != 0 || done {
		t.Fatalf("a fenced job posted: results %+v, log complete %v", res, done)
	}
}

func TestWorker_SelfFencesAtLocalDeadline(t *testing.T) {
	needShell(t)
	h := newFakeHub(t)
	h.give(testLease, heartbeat)
	clock := &testClock{}
	opt := h.opts(t, t.TempDir())
	opt.Now = clock.Now
	r := startWorker(t, opt)
	beat := filepath.Join(r.jobDir(), "beat.txt")
	eventually(t, "the job to run", func() bool { return fileSize(beat) > 0 && h.lists(testLease, wire.LeaseRunning) })

	// The hub stops answering: the last successful sync set deadline = its send time + 45s.
	h.set(func() { h.mode = "block" })
	clock.Advance(44 * time.Second)
	before := fileSize(beat)
	time.Sleep(300 * time.Millisecond)
	if fileSize(beat) == before {
		t.Fatal("the job was killed before the deadline")
	}
	clock.Advance(2 * time.Second) // the deadline passes
	stopsGrowing(t, beat, 400*time.Millisecond, 10*time.Second)
	h.assertNoResult(t, 300*time.Millisecond)

	// The worker keeps syncing: once the hub answers again, the lease is not
	// listed (it was discarded), not resumed, and still no result.
	close(h.release)
	eventually(t, "a sync without the lease", func() bool {
		syncs, _, _, _ := h.snapshot()
		last := syncs[len(syncs)-1].req
		return last.Session != 0 && len(last.Leases) == 0 && len(syncs) > 5
	})
	h.assertNoResult(t, 100*time.Millisecond)
}

func TestWorker_503DoesNotMoveDeadline(t *testing.T) {
	needShell(t)
	h := newFakeHub(t)
	h.give(testLease, heartbeat)
	clock := &testClock{}
	opt := h.opts(t, t.TempDir())
	opt.Now = clock.Now
	r := startWorker(t, opt)
	beat := filepath.Join(r.jobDir(), "beat.txt")
	eventually(t, "the job to run", func() bool { return fileSize(beat) > 0 && h.lists(testLease, wire.LeaseRunning) })

	h.set(func() { h.mode = "503" })
	clock.Advance(30 * time.Second)
	syncs, _, _, _ := h.snapshot()
	seen := len(syncs)
	eventually(t, "503 answers sent after the clock moved", func() bool {
		s, _, _, _ := h.snapshot()
		return len(s) >= seen+3
	})
	// 50s after the last successful sync. Were a 503 taken for a success, its
	// send time (30s) would have moved the deadline to 75s and the job would live.
	clock.Advance(20 * time.Second)
	stopsGrowing(t, beat, 400*time.Millisecond, 10*time.Second)
	h.assertNoResult(t, 200*time.Millisecond)
}

func TestWorker_KillsUnknownLease(t *testing.T) {
	needShell(t)
	h := newFakeHub(t)
	h.give(testLease, heartbeat)
	r := startWorker(t, h.opts(t, t.TempDir()))
	beat := filepath.Join(r.jobDir(), "beat.txt")
	eventually(t, "the job to run", func() bool { return fileSize(beat) > 0 && h.lists(testLease, wire.LeaseRunning) })

	h.set(func() { h.unknown = []string{testLease} })
	stopsGrowing(t, beat, 400*time.Millisecond, 10*time.Second)
	h.assertNoResult(t, 200*time.Millisecond)
	syncs, _, _, _ := h.snapshot()
	if n := len(syncs); n == 0 || len(syncs[n-1].req.Leases) != 0 {
		t.Fatalf("the killed lease is still listed: %+v", syncs[len(syncs)-1].req.Leases)
	}
}

func TestWorker_RewindsSpoolOn409(t *testing.T) {
	needShell(t)
	h := newFakeHub(t)
	h.give(testLease, threeLines)
	fired := false
	h.set(func() {
		// The hub keeps only 3 raw bytes of what it had acknowledged (as after a
		// restart that lost its tail) and says so once, at the next post.
		h.wrongOff = func(offset int64, have int) (int64, bool) {
			if !fired && offset > 3 && have > 3 {
				fired = true
				return 3, true
			}
			return 0, false
		}
	})
	startWorker(t, h.opts(t, t.TempDir()))
	eventually(t, "the result", func() bool { return h.resultCount() == 1 })
	_, res, log, done := h.snapshot()
	h.mu.Lock()
	didFire := fired
	h.mu.Unlock()
	if !didFire {
		t.Fatal("the hub never answered 409 wrong_offset: the test did not exercise the rewind")
	}
	if want := "line-one\nline-two\nline-three\n"; strings.ReplaceAll(log, "\r\n", "\n") != want {
		t.Fatalf("the hub's log after the rewind is %q, want %q", log, want)
	}
	if !done || res[0].Outcome != wire.OutcomePassed {
		t.Fatalf("log complete %v, result %+v", done, res[0])
	}
}

// max_cpu 1 turns the CPU check off: a saturated host (the sample is capped at
// 1) still accepts, and only the memory floor applies.
func TestWorker_MaxCPUOneDisablesTheCPUCheck(t *testing.T) {
	h := newFakeHub(t)
	opt := h.opts(t, t.TempDir())
	opt.MaxCPU = 1
	opt.Load = func(string) (sysload.Sample, error) {
		return sysload.Sample{CPU: 1, MemFreeMB: 8192, DiskFreeMB: 80000}, nil
	}
	startWorker(t, opt)
	eventually(t, "two syncs", func() bool { syncs, _, _, _ := h.snapshot(); return len(syncs) >= 2 })
	syncs, _, _, _ := h.snapshot()
	for i, s := range syncs[:2] {
		if !s.req.Load.Accepting {
			t.Fatalf("sync %d at CPU 1.0 with max_cpu 1: accepting = false, want true", i)
		}
	}
}

func TestWorker_NotAcceptingUnderLoad(t *testing.T) {
	h := newFakeHub(t)
	type step struct {
		cpu    float64
		mem    int64
		accept bool
	}
	steps := []step{
		{0.50, 8192, true},
		{0.95, 8192, false}, // over max_cpu 0.85
		{0.83, 8192, false}, // under max_cpu, not under 90% of it: still not accepting
		{0.50, 8192, true},  // back
		{0.10, 1000, false}, // under min_free_mem_mb 2048
		{0.10, 2100, false}, // above the floor, not a quarter above it
		{0.10, 4000, true},
	}
	var calls int
	opt := h.opts(t, t.TempDir())
	opt.Load = func(string) (sysload.Sample, error) {
		s := steps[min(calls, len(steps)-1)]
		calls++
		return sysload.Sample{CPU: s.cpu, MemFreeMB: s.mem, DiskFreeMB: 80000}, nil
	}
	startWorker(t, opt)
	eventually(t, "every load step to be sent", func() bool {
		syncs, _, _, _ := h.snapshot()
		return len(syncs) >= len(steps)+1
	})
	syncs, _, _, _ := h.snapshot()
	for i, s := range steps {
		if got := syncs[i].req.Load; got.Accepting != s.accept || got.CPU != s.cpu || got.MemFreeMB != s.mem {
			t.Errorf("sync %d: sent %+v, want cpu %.2f mem %d accepting %v", i, got, s.cpu, s.mem, s.accept)
		}
	}
	if c := syncs[0].req.Caps; c.Slots != 2 || c.OS == "" || c.Arch == "" || !slices.Equal(c.Tags, []string{"rust"}) || c.Docker {
		t.Errorf("caps = %+v", c)
	}
	if syncs[0].req.Session != 0 || syncs[0].req.Version != "0.0.0-test" || syncs[0].req.Leases == nil {
		t.Errorf("hello = %+v", syncs[0].req)
	}
}

func TestWorker_RestartSweepsAndStartsNewSession(t *testing.T) {
	dir := t.TempDir()
	h := newFakeHub(t)
	prev, err := wire.NewID(time.Now(), rand.Reader) // the boot ID of the dead worker
	if err != nil {
		t.Fatal(err)
	}

	// What the dead worker left: a journaled process group of this machine boot.
	jr := &journal{path: filepath.Join(dir, "leases.json")}
	exited := make(chan struct{})
	if runtime.GOOS != "windows" {
		p, err := contain.Start(contain.Cmd{Path: "sleep", Args: []string{"sleep", "60"}, Env: os.Environ(),
			Attempt: "old-lease", Worker: "mac-1", Journal: jr.upsert})
		if err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = p.Wait(); close(exited) }()
		t.Cleanup(func() { _ = p.Fence(); <-exited })
	} else {
		// A native Windows entry is not swept: its Job Object died with the worker's handle.
		close(exited)
		if err := jr.upsert(contain.Entry{Lease: "old-lease", PGID: 4242, LeaderStart: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if e, err := jr.load(); err != nil || len(e) != 1 {
		t.Fatalf("journal of the dead worker: %v, %v", e, err)
	}
	// Spool leftovers of its jobs go too.
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "logs", "old-lease.log"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	clock := &testClock{}
	clock.Advance(time.Minute) // this boot is later than prev
	opt := h.opts(t, dir)
	opt.Now = clock.Now
	w, err := newWorker(opt)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.start(context.Background()); err != nil {
		t.Fatal(err)
	}

	// start has returned and the hub has heard nothing: the sweep came first.
	if syncs, _, _, _ := h.snapshot(); len(syncs) != 0 {
		t.Fatalf("%d syncs before the sweep finished", len(syncs))
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the journaled process group of the dead worker survived the sweep")
	}
	if e, err := jr.load(); err != nil || len(e) != 0 {
		t.Fatalf("the journal still lists %v (%v)", e, err)
	}
	if fileExists(filepath.Join(dir, "logs", "old-lease.log")) {
		t.Fatal("the spool of the dead worker's job was kept")
	}

	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() { w.serve(ctx); close(served) }()
	defer func() { cancel(); <-served }()
	eventually(t, "the hello", func() bool { s, _, _, _ := h.snapshot(); return len(s) > 0 })
	syncs, _, _, _ := h.snapshot()
	hello := syncs[0].req
	if hello.Session != 0 || hello.BootID <= prev || len(hello.Leases) != 0 {
		t.Fatalf("first sync = session %d boot %s leases %v; want a hello with a boot ID after %s", hello.Session, hello.BootID, hello.Leases, prev)
	}
}

func TestWorker_StaleSessionKillsJobsAndSaysHelloAgain(t *testing.T) {
	needShell(t)
	h := newFakeHub(t)
	h.give(testLease, heartbeat)
	r := startWorker(t, h.opts(t, t.TempDir()))
	beat := filepath.Join(r.jobDir(), "beat.txt")
	eventually(t, "the job to run", func() bool { return fileSize(beat) > 0 && h.lists(testLease, wire.LeaseRunning) })

	h.set(func() { h.staleOne = true })
	stopsGrowing(t, beat, 400*time.Millisecond, 10*time.Second)
	eventually(t, "a second hello", func() bool {
		syncs, _, _, _ := h.snapshot()
		n := 0
		for _, s := range syncs {
			if s.req.Session == 0 {
				n++
			}
		}
		return n == 2
	})
	syncs, _, _, _ := h.snapshot()
	var boots []string
	for _, s := range syncs {
		if s.req.Session == 0 {
			boots = append(boots, s.req.BootID)
			if len(s.req.Leases) != 0 {
				t.Errorf("a hello lists leases: %+v", s.req.Leases)
			}
		}
	}
	if boots[1] <= boots[0] {
		t.Errorf("second boot ID %s is not greater than the first %s", boots[1], boots[0])
	}
	h.assertNoResult(t, 200*time.Millisecond)
}

// The old session's trees are dead before the hub hears the new hello (§5.2).
func TestWorker_StaleSessionWaitsForTreesBeforeHello(t *testing.T) {
	needShell(t)
	h := newFakeHub(t)
	h.give(testLease, heartbeat)
	r := startWorker(t, h.opts(t, t.TempDir()))
	beat := filepath.Join(r.jobDir(), "beat.txt")
	eventually(t, "the job to run", func() bool { return fileSize(beat) > 0 && h.lists(testLease, wire.LeaseRunning) })
	h.set(func() { h.staleOne = true })
	eventually(t, "a second hello", func() bool {
		syncs, _, _, _ := h.snapshot()
		n := 0
		for _, s := range syncs {
			if s.req.Session == 0 {
				n++
			}
		}
		return n == 2
	})
	syncs, _, _, _ := h.snapshot()
	var hello2 time.Time
	for _, s := range syncs {
		if s.req.Session == 0 {
			hello2 = s.at
		}
	}
	// The poll sees a write up to 10ms after it happened; the tree was dead before the hello.
	if last := stopsGrowing(t, beat, 400*time.Millisecond, 10*time.Second); last.After(hello2.Add(10 * time.Millisecond)) {
		t.Fatalf("the job still wrote at %s, after the new hello at %s", last, hello2)
	}
}

func TestWorker_RunsJobAndPostsLogArtifactResult(t *testing.T) {
	needShell(t)
	h := newFakeHub(t)
	write := scriptFor("echo building; mkdir -p out; echo report-body > out/report.txt",
		"Write-Output building; New-Item -ItemType Directory -Force out | Out-Null; Set-Content out/report.txt report-body")
	h.give(testLease, write, "out/**")
	dir := t.TempDir()
	startWorker(t, h.opts(t, dir))
	eventually(t, "the result", func() bool { return h.resultCount() == 1 })

	_, res, log, done := h.snapshot()
	r := res[0]
	if r.Outcome != wire.OutcomePassed || r.ExitCode != 0 || r.Attempt != testLease || r.ExpectedSHA != h.commit ||
		r.ObservedSHA != h.commit || r.Artifacts != wire.ArtifactsComplete {
		t.Fatalf("result = %+v", r)
	}
	if !done || !strings.Contains(log, "building") {
		t.Fatalf("log complete %v, log %q", done, log)
	}
	h.mu.Lock()
	art := strings.TrimSpace(string(h.arts["out/report.txt"]))
	haves := h.haves
	h.mu.Unlock()
	if art != "report-body" || len(haves) != 1 || len(haves[0]) != 0 {
		t.Fatalf("artifact %q, bundle requests with have %v", art, haves)
	}
	// What the lease held is released once the result is accepted.
	eventually(t, "the lease to be released", func() bool {
		entries, _ := (&journal{path: filepath.Join(dir, "leases.json")}).load()
		return len(entries) == 0 && !fileExists(filepath.Join(dir, "logs", testLease+".log"))
	})
	syncs, _, _, _ := h.snapshot()
	var states []wire.LeaseState
	for _, s := range syncs {
		for _, l := range s.req.Leases {
			if len(states) == 0 || states[len(states)-1] != l.State {
				states = append(states, l.State)
			}
		}
	}
	// A job this short may end before a sync lists it as running (the heartbeat
	// tests cover that report): it is at least listed as starting.
	if len(states) == 0 || states[0] != wire.LeaseStarting {
		t.Fatalf("lease states reported: %v", states)
	}
}

func TestWorker_CancelPostsFailedResult(t *testing.T) {
	needShell(t)
	h := newFakeHub(t)
	h.give(testLease, heartbeat)
	r := startWorker(t, h.opts(t, t.TempDir()))
	beat := filepath.Join(r.jobDir(), "beat.txt")
	eventually(t, "the job to run", func() bool { return fileSize(beat) > 0 && h.lists(testLease, wire.LeaseRunning) })

	h.set(func() { h.cancel = []string{testLease} })
	eventually(t, "the result of the canceled job", func() bool { return h.resultCount() == 1 })
	stopsGrowing(t, beat, 400*time.Millisecond, 10*time.Second)
	_, res, _, done := h.snapshot()
	if res[0].Outcome != wire.OutcomeFailed || res[0].ExitCode != exitCanceled || res[0].Artifacts != "" || !done {
		t.Fatalf("result %+v, log complete %v; want failed, exit %d, artifacts absent (so incomplete at the hub)", res[0], done, exitCanceled)
	}
}

// Host sleep stops the monotonic clock but not the wall clock: the window ends
// when either has run lease_ttl_s since the last successful send.
func TestWorker_SelfFencesWhenOnlyWallClockAdvances(t *testing.T) {
	needShell(t)
	h := newFakeHub(t)
	h.give(testLease, heartbeat)
	mono, wall := &testClock{}, &testClock{}
	opt := h.opts(t, t.TempDir())
	opt.Now, opt.Wall = mono.Now, wall.Now // the monotonic clock never moves
	r := startWorker(t, opt)
	beat := filepath.Join(r.jobDir(), "beat.txt")
	eventually(t, "the job to run", func() bool { return fileSize(beat) > 0 && h.lists(testLease, wire.LeaseRunning) })

	h.set(func() { h.mode = "block" })
	wall.Advance(44 * time.Second)
	before := fileSize(beat)
	time.Sleep(300 * time.Millisecond)
	if fileSize(beat) == before {
		t.Fatal("the job was killed before the wall-clock deadline")
	}
	wall.Advance(2 * time.Second)
	stopsGrowing(t, beat, 400*time.Millisecond, 10*time.Second)
	h.assertNoResult(t, 200*time.Millisecond)
}

// A reply that arrives after its own window (sent + lease_ttl_s) starts nothing;
// the lease is listed once so that the hub stops sending it.
func TestWorker_ReplyPastItsOwnDeadlineStartsNothing(t *testing.T) {
	h := newFakeHub(t)
	w, err := newWorker(h.opts(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	a := wire.Assignment{LeaseID: "lease-9", Project: testProject, Commit: h.commit, TimeoutS: 60}
	sent := w.now().Add(-time.Minute) // the sync was sent a minute ago, the TTL is 45s
	w.accept(wire.SyncResponse{Session: 1, LeaseTTLS: 45, Assign: []wire.Assignment{a}}, sent, sent.Round(0), nil)
	if len(w.jobs) != 0 {
		t.Fatal("an assignment of a reply past its own window was started")
	}
	req := w.request()
	if len(req.Leases) != 1 || req.Leases[0].ID != "lease-9" || req.Leases[0].State != wire.LeaseStarting {
		t.Fatalf("the unstarted lease is not listed once as starting: %+v", req.Leases)
	}
	// The hub took the listing and no longer sends it: it is forgotten.
	w.accept(wire.SyncResponse{Session: 1, LeaseTTLS: 45}, w.now(), w.wall(), req.Leases)
	if len(w.gone) != 0 || len(w.request().Leases) != 0 {
		t.Fatalf("an acknowledged lease is still remembered: %v", w.gone)
	}
}

// A job that ends before any sync listed it leaves its lease unacknowledged, and
// the hub re-sends an assignment until a sync lists it: the worker lists it once
// and then forgets it (§5.2).
func TestWorker_UnstartedLeaseIsListedOnceThenForgotten(t *testing.T) {
	h := newFakeHub(t)
	h.set(func() { h.bundleStatus = http.StatusNotFound }) // the bundle is refused: the job cannot start
	h.give(testLease, "echo never")
	startWorker(t, h.opts(t, t.TempDir()))
	eventually(t, "the lease to be listed", func() bool { n, _ := h.listings(testLease); return n >= 1 })
	time.Sleep(300 * time.Millisecond)
	listed, _ := h.listings(testLease)
	h.mu.Lock()
	sentAt := h.sentCount[testLease]
	h.mu.Unlock()
	syncsThen, _, log, done := h.snapshot()
	time.Sleep(300 * time.Millisecond)
	syncsNow, res, _, _ := h.snapshot()
	listedNow, _ := h.listings(testLease)
	h.mu.Lock()
	sentNow, pending := h.sentCount[testLease], len(h.assign)
	h.mu.Unlock()
	if listedNow != listed || sentNow != sentAt || pending != 0 {
		t.Fatalf("the lease keeps coming back: listed %d→%d times, sent %d→%d times, %d still unacknowledged", listed, listedNow, sentAt, sentNow, pending)
	}
	if listed > 2 || sentAt > 3 {
		t.Fatalf("listed %d times, sent %d times", listed, sentAt)
	}
	if len(syncsNow) <= len(syncsThen) { // the sync loop goes on
		t.Fatal("no syncs while idle")
	}
	if len(res) != 0 || !done || !strings.Contains(log, "could not be run") {
		t.Fatalf("results %v, log complete %v, log %q: want the reason in a closed log and no result", res, done, log)
	}
}

func TestWorker_ShutdownPostsNoResultAndFlushesTheLog(t *testing.T) {
	needShell(t)
	h := newFakeHub(t)
	h.give(testLease, scriptFor("echo job-started; while true; do sleep 0.1; done",
		"Write-Output job-started; while ($true) { Start-Sleep -Milliseconds 100 }"))
	r := startWorker(t, h.opts(t, t.TempDir()))
	eventually(t, "the job's first output at the hub", func() bool { _, _, log, _ := h.snapshot(); return strings.Contains(log, "job-started") })
	r.stop() // returns once the job's tree is gone and the worker has posted what it can
	_, res, log, done := h.snapshot()
	if len(res) != 0 || done || !strings.Contains(log, "job-started") {
		t.Fatalf("results %v, log complete %v, log %q: want the log so far, not closed, and no result", res, done, log)
	}
}

func TestWorker_SweepFailsClosed(t *testing.T) {
	h := newFakeHub(t)
	dir := t.TempDir()
	jr := &journal{path: filepath.Join(dir, "leases.json")}
	entry := contain.Entry{Lease: "old-lease", PGID: 4242, LeaderStart: 1}
	if err := jr.upsert(entry); err != nil {
		t.Fatal(err)
	}
	orig := sweep
	t.Cleanup(func() { sweep = orig })

	// A sweep that fails twice and then works is retried, and only then is the journal cleared.
	calls := 0
	sweep = func(es []contain.Entry, id string) error {
		calls++
		if len(es) != 1 || id != "mac-1" {
			t.Errorf("sweep(%v, %q)", es, id)
		}
		if calls < 3 {
			return errors.New("docker unreachable")
		}
		return nil
	}
	w, err := newWorker(h.opts(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.start(context.Background()); err != nil || calls != 3 {
		t.Fatalf("start = %v after %d sweeps, want success on the third", err, calls)
	}
	if e, _ := jr.load(); len(e) != 0 {
		t.Fatalf("journal after a successful sweep: %v", e)
	}

	// A sweep that never works: start fails, the journal still lists the entry, the hub heard nothing.
	if err := jr.upsert(entry); err != nil {
		t.Fatal(err)
	}
	calls = 0
	sweep = func([]contain.Entry, string) error { calls++; return errors.New("docker unreachable") }
	w, err = newWorker(h.opts(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.start(context.Background()); err == nil || calls != sweepTries {
		t.Fatalf("start = %v after %d sweeps, want an error after %d", err, calls, sweepTries)
	}
	if e, _ := jr.load(); len(e) != 1 || e[0] != entry {
		t.Fatalf("the journal of a failed sweep was changed: %v", e)
	}
	if syncs, _, _, _ := h.snapshot(); len(syncs) != 0 {
		t.Fatal("the worker spoke to the hub before its sweep succeeded")
	}
}

// waitJobs is what keeps a new hello behind the old session's trees: it returns
// only once the job table is empty (a job leaves it after execjob.Run returned),
// or after staleWait.
func TestWorker_WaitJobsBlocksUntilTheTableIsEmpty(t *testing.T) {
	h := newFakeHub(t)
	w, err := newWorker(h.opts(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	w.jobs["lease-1"] = &job{}
	go func() {
		time.Sleep(200 * time.Millisecond)
		w.mu.Lock()
		delete(w.jobs, "lease-1")
		w.mu.Unlock()
	}()
	start := time.Now()
	w.waitJobs(context.Background())
	if d := time.Since(start); d < 190*time.Millisecond || d > 2*time.Second {
		t.Fatalf("waitJobs returned after %s, want about 200ms (when the job left the table)", d)
	}

	old := staleWait
	staleWait = 100 * time.Millisecond
	t.Cleanup(func() { staleWait = old })
	w.jobs["lease-2"] = &job{} // never leaves: the wait is bounded
	start = time.Now()
	w.waitJobs(context.Background())
	if d := time.Since(start); d < 90*time.Millisecond || d > 2*time.Second {
		t.Fatalf("a stuck job held waitJobs for %s, want about %s", d, staleWait)
	}
}

// R6-9: a leg routed to the Docker daemon's platform never runs on the host:
// without a container (or without Docker) the worker refuses it before any
// checkout, says why in the log, and posts no result.
func TestWorker_ForeignPlatformNeverRunsNatively(t *testing.T) {
	needShell(t)
	h := newFakeHub(t)
	h.give(testLease, scriptFor("echo ran > marker.txt", "Set-Content marker.txt ran"))
	h.set(func() { h.assign[0].Platform = "plan9/mips" })
	r := startWorker(t, h.opts(t, t.TempDir()))
	eventually(t, "the complete log", func() bool { _, _, _, done := h.snapshot(); return done })

	_, res, log, _ := h.snapshot()
	if len(res) != 0 || !strings.Contains(log, "needs plan9/mips") {
		t.Fatalf("results %+v, log %q; want none and the refusal", res, log)
	}
	h.mu.Lock()
	bundles := h.bundles
	h.mu.Unlock()
	if bundles != 0 || fileExists(filepath.Join(r.jobDir(), "marker.txt")) {
		t.Fatalf("bundles fetched %d, marker present %v; want no checkout and no run", bundles, fileExists(filepath.Join(r.jobDir(), "marker.txt")))
	}
}

func TestContainerPlatform(t *testing.T) {
	tests := []struct {
		daemon string
		up     bool
		want   string
	}{
		{"linux/amd64", true, "linux/amd64"}, // Docker Desktop on a Windows host
		{"windows/amd64", true, ""},          // Windows containers: the host itself
		{"linux/amd64", false, ""},           // daemon down
		{"", true, ""},
		{"linux", true, ""},
		{"linux/amd64/v2", true, ""},
	}
	for _, tc := range tests {
		if got := containerPlatform("windows", "amd64", tc.daemon, tc.up); got != tc.want {
			t.Errorf("containerPlatform(windows/amd64, %q, %v) = %q, want %q", tc.daemon, tc.up, got, tc.want)
		}
	}
}
