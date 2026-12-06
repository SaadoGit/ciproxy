// Package workerd is the worker daemon behind `ciproxy worker` (DESIGN §5.2,
// §5.3, §5.5, §5.6, §6.4). It dials the hub (no inbound port), keeps one
// session, syncs, runs the leases it is given through execjob, streams the
// logs, uploads the artifacts and posts the typed result.
//
// Invariant I6 lives here: the worker keeps
//
//	deadline = the time it sent the last successful sync + lease_ttl_s
//
// and at the deadline kills every job's tree at once (execjob.ErrFenced) and
// discards what it would have posted. Only a decoded 200 answer is a
// successful sync: a 503, any other non-2xx answer, an answer that does not
// decode and a transport error all leave the deadline where it was (C1-7).
//
// The deadline is measured twice, on the monotonic clock and on the wall
// clock, and the window ends when EITHER has run lease_ttl_s since the send.
// The monotonic clock stops while the host sleeps or a VM is paused (darwin
// mach_absolute_time, Linux CLOCK_MONOTONIC) while the hub's lease timers go
// on; the wall clock does not stop. A wall clock stepped forward only fences
// early, which is safe; one stepped back is covered by the monotonic reading.
//
// An assignment the worker does not run (a job that ends, fails or is fenced
// before a sync listed it; no free slot; a reply past its own window) is
// listed once, as starting, so the hub acknowledges it and stops re-sending
// it, and is then forgotten: the hub expires it 60s later into `lost`.
//
// Concurrency: the sync loop (the caller of Run), the deadline watcher, and
// per running lease one job goroutine plus one log poster. Slots are counted
// on the hub; the worker only refuses what exceeds its own slots.
//
// A job is never resumed. A lease the worker fenced, canceled before it ran,
// or could not run is left unlisted, so the hub expires it and applies its
// retry rule (§4.2).
package workerd

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SaadoGit/ciproxy/internal/contain"
	"github.com/SaadoGit/ciproxy/internal/execjob"
	"github.com/SaadoGit/ciproxy/internal/sysload"
	"github.com/SaadoGit/ciproxy/internal/wire"
	"github.com/SaadoGit/ciproxy/internal/workspace"
)

// Options configures one worker (the `worker:` block of §2.2, resolved).
type Options struct {
	Hub          string // base URL of the hub
	BackupHub    string // optional standby hub URL for active/standby failover (R6-5)
	Token        string // resolved bearer token; only ever sent in the Authorization header
	CA           string // PEM file trusted for the hub's TLS certificate, "" = system roots
	ID           string // worker ID: labels containers
	Slots        int
	Tags         []string
	WorkDir      string
	MaxCPU       float64 // accepting is false from this CPU fraction up
	MinFreeMemMB int     // ... or below this much free memory
	Version      string

	// Storage budget (R6-6). Zero disables each limit.
	MaxWorkGB     int           // GiB cap on work/ws + work/cache
	MinFreeDiskGB int           // free-disk floor of the work_dir volume, in GiB
	WSTTL         time.Duration // max idle age of a worktree
	DockerMaxGB   int           // GiB cap on Docker images + build cache
	// DockerOnly (R6-7) advertises docker_only and refuses work while Docker is down.
	DockerOnly bool

	// HTTP replaces the default client (tests). It must not follow redirects.
	HTTP *http.Client
	// Now is the monotonic clock of the self-fence and the clock of boot IDs;
	// nil = time.Now. It must keep time.Now's monotonic reading.
	Now func() time.Time
	// Wall is the wall clock of the self-fence; nil = Now. It is separate so
	// that a test can advance it alone, as a host sleep does.
	Wall func() time.Time
	// Load samples the machine; nil = sysload.Read.
	Load func(workDir string) (sysload.Sample, error)
	// Logf receives the worker's own messages (never job output); nil discards.
	Logf func(format string, args ...any)
}

// Pacing. Variables so that tests can shrink them.
var (
	logEvery      = time.Second            // cadence of log posts (§5.5)
	retryFirst    = 250 * time.Millisecond // backoff of failed calls: first wait, doubling,
	retryMax      = 5 * time.Second        // up to this
	minSyncGap    = 100 * time.Millisecond // a hub that answers at once is not hammered
	staleWait     = 15 * time.Second       // how long a 409 waits for the old session's jobs to end
	fencePoll     = 200 * time.Millisecond // the deadline watcher re-reads the clock at least this often
	shutdownGrace = 30 * time.Second       // how long a stopping worker lets jobs end and post
	dockerEvery   = time.Minute            // how long a docker probe holds

	janitorEvery      = time.Hour        // cadence of the periodic storage sweep (R6-6)
	diskSweepCooldown = 30 * time.Second // least gap between sweeps started by low disk

	sweepTries = 6 // attempts of the startup sweep (about 8s of backoff in all)

	dockerProbe     = contain.DockerServerPlatform
	sweep           = contain.Sweep
	dockerDiskUsage = contain.DockerDiskUsage
	dockerPrune     = contain.DockerPrune
)

const (
	syncSlack   = 20 * time.Second // beyond the hub's hold, before a sync is given up
	callTimeout = 30 * time.Second // small calls: log chunks, results
	maxReply    = 1 << 20
	resumeCPU   = 0.9 // accepting returns below max_cpu × this, and ...
	// ... at min_free_mem_mb + a quarter of it.

	reasonDiskLow  = "disk low"
	reasonNoDocker = "docker unavailable"
	sweepTimeout   = 10 * time.Minute // bound of one janitor sweep
)

var leaseRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// Causes of a job's cancellation besides execjob.ErrFenced.
var (
	errHubCancel = errors.New("workerd: the hub requested a cancel")
	errShutdown  = errors.New("workerd: the worker is stopping")
)

type worker struct {
	opt       Options
	baseMu    sync.RWMutex
	bases     []*url.URL
	activeIdx int
	hc        *http.Client
	ws        *workspace.Store
	jr        *journal
	now       func() time.Time
	wall      func() time.Time // stripped of its monotonic reading
	logf      func(string, ...any)
	workDir   string
	logs      string // work/logs: the spool, one file per lease
	out       string // work/out: result files and collected artifacts, per lease
	tmp       string // work/tmp: bundles in transit

	// Touched by the sync loop only.
	why      string // why the last sync failed
	load     wire.WorkerLoad
	cpuHigh  bool // independent hysteresis latches so one resource never wedges another
	memLow   bool
	diskLow  bool
	dockerAt time.Time
	// dockerPlat is the daemon's "os/arch" at the last probe (sync goroutine only).
	dockerPlat string
	// docker is the last probe; the janitor and the job goroutines read it.
	docker atomic.Bool

	// The janitor (R6-6). sweepMu serializes sweeps; sweepCh wakes the janitor.
	sweepMu     sync.Mutex
	lastSweepNs atomic.Int64 // unix nanos when the last sweep ended
	sweepCh     chan struct{}

	mu        sync.Mutex // guards what follows
	session   int64
	boot      string
	deadline  time.Time // monotonic reading; zero: no successful sync to measure from
	wallLimit time.Time // the same deadline on the wall clock
	jobs      map[string]*job
	gone      map[string]bool // leases this session will not run; true = not yet listed to the hub
	wg        sync.WaitGroup  // job goroutines
}

// Run starts the daemon and serves until ctx is canceled, then stops its jobs
// gracefully, lets them post what can be posted, and returns nil. It returns
// an error only when the worker cannot start.
func Run(ctx context.Context, opt Options) error {
	w, err := newWorker(opt)
	if err != nil {
		return err
	}
	if err := w.start(ctx); err != nil {
		return err
	}
	w.serve(ctx)
	return nil
}

func newWorker(opt Options) (*worker, error) {
	switch {
	case opt.ID == "" || opt.Token == "" || opt.WorkDir == "":
		return nil, errors.New("workerd: ID, Token and WorkDir are required")
	case opt.Slots < 1:
		return nil, errors.New("workerd: Slots must be at least 1")
	}
	base, err := url.Parse(opt.Hub)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return nil, fmt.Errorf("workerd: hub URL %q: want an http:// or https:// URL", opt.Hub)
	}
	bases := []*url.URL{base}
	if opt.BackupHub != "" {
		backup, err := url.Parse(opt.BackupHub)
		if err != nil || (backup.Scheme != "http" && backup.Scheme != "https") || backup.Host == "" {
			return nil, fmt.Errorf("workerd: backup hub URL %q: want an http:// or https:// URL", opt.BackupHub)
		}
		if backup.String() != base.String() {
			bases = append(bases, backup)
		}
	}
	root, err := filepath.Abs(opt.WorkDir)
	if err != nil {
		return nil, err
	}
	w := &worker{opt: opt, bases: bases, hc: opt.HTTP, now: opt.Now, logf: opt.Logf, workDir: root,
		logs: filepath.Join(root, "logs"), out: filepath.Join(root, "out"), tmp: filepath.Join(root, "tmp"),
		jobs: map[string]*job{}, gone: map[string]bool{}, load: wire.WorkerLoad{Accepting: true},
		sweepCh: make(chan struct{}, 1)}
	w.opt.Tags = append([]string{}, opt.Tags...)
	if w.opt.Version == "" {
		w.opt.Version = "dev"
	}
	if w.opt.Load == nil {
		w.opt.Load = sysload.Read
	}
	if w.now == nil {
		w.now = time.Now
	}
	if w.logf == nil {
		w.logf = func(string, ...any) {}
	}
	if opt.Wall == nil {
		w.wall = func() time.Time { return w.now().Round(0) }
	} else {
		w.wall = func() time.Time { return opt.Wall().Round(0) }
	}
	if w.hc == nil {
		if w.hc, err = defaultClient(opt.CA); err != nil {
			return nil, err
		}
	}
	if w.ws, err = workspace.Open(root); err != nil {
		return nil, err
	}
	w.ws.SetClock(w.now)
	if runtime.GOOS == "windows" {
		// Docker's engine on Windows is a VM: bind mounts of NTFS folders are
		// two orders of magnitude slower than named volumes for small files (R6-10).
		w.ws.UseCacheVolumes(&workspace.CacheVolumes{Sizes: contain.CacheVolumeSizes, Remove: contain.RemoveCacheVolumes})
	}
	w.jr = &journal{path: filepath.Join(root, "leases.json")}
	return w, nil
}

// defaultClient dials the hub with the system roots or the configured CA. It
// never follows a redirect: the token must not leave for another host (I8).
func defaultClient(ca string) (*http.Client, error) {
	tr := &http.Transport{Proxy: http.ProxyFromEnvironment, TLSHandshakeTimeout: 10 * time.Second}
	if ca != "" {
		pem, err := os.ReadFile(ca)
		if err != nil {
			return nil, fmt.Errorf("workerd: ca: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("workerd: ca: %s holds no PEM certificate", ca)
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

// start is everything that precedes the first sync (§5.2 "Worker restart"):
// sweep what the journal of the previous process recorded, drop the leftovers
// of its jobs, and choose a fresh boot ID. Jobs are not resumed.
//
// The sweep fails closed (§6.4): a sweep that reports an error is retried with
// backoff, sweepTries times, with the journal untouched; if it never succeeds
// start returns the error (the daemon exits non-zero) and the journal still
// lists everything, so the next start tries again. Nothing is said to the hub
// before the sweep has succeeded.
func (w *worker) start(ctx context.Context) error {
	for _, d := range []string{w.logs, w.out, w.tmp} {
		if err := os.RemoveAll(d); err != nil {
			return err
		}
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	entries, err := w.jr.load()
	if err != nil {
		return err
	}
	var swept error
	for n := 1; n <= sweepTries; n++ {
		if swept = sweep(entries, w.opt.ID); swept == nil {
			break
		}
		w.logf("sweep of the previous run failed (try %d of %d): %v", n, sweepTries, swept)
		if n < sweepTries && !sleep(ctx, backoff(n)) {
			return ctx.Err()
		}
	}
	if swept != nil {
		return fmt.Errorf("workerd: the sweep of the previous run kept failing, so stray jobs may be running; "+
			"the journal %s is kept: %w", w.jr.path, swept)
	}
	if err := w.jr.reset(); err != nil {
		return err
	}
	return w.newBoot()
}

// newBoot starts a new boot identity: session 0 (a hello) and a boot ID
// greater than any earlier one.
func (w *worker) newBoot() error {
	id, err := wire.NewID(w.now(), rand.Reader)
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.boot, w.session = id, 0
	w.mu.Unlock()
	return nil
}

// serve runs the sync loop until ctx ends, then stops the jobs.
func (w *worker) serve(ctx context.Context) {
	watchCtx, stopWatch := context.WithCancel(context.Background())
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		w.watch(watchCtx)
	}()
	janCtx, stopJanitor := context.WithCancel(context.Background())
	janitored := make(chan struct{})
	go func() {
		defer close(janitored)
		w.janitor(janCtx)
	}()
	w.syncLoop(ctx)
	w.drain()
	stopWatch()
	<-watched
	stopJanitor()
	<-janitored
}

// drain cancels every job gracefully and waits for them to post what they can;
// past shutdownGrace what is left is fenced.
func (w *worker) drain() {
	w.mu.Lock()
	for _, j := range w.jobs {
		j.stopRun(errShutdown)
	}
	w.mu.Unlock()
	done := make(chan struct{})
	go func() {
		w.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(shutdownGrace):
		w.fenceAll()
		<-done
	}
}

// syncLoop keeps one sync in flight. A failed sync is retried with backoff and
// never moves the deadline; a 409 means the session is gone.
func (w *worker) syncLoop(ctx context.Context) {
	failures, stale := 0, 0
	for ctx.Err() == nil {
		began := time.Now()
		switch res := w.syncOnce(ctx); res {
		case syncOK:
			if failures > 0 {
				w.logf("sync works again")
			}
			failures, stale = 0, 0
			if gap := minSyncGap - time.Since(began); gap > 0 {
				sleep(ctx, gap)
			}
		case syncStale:
			stale++
			if stale > 1 { // a hello answered 409 again: do not spin
				sleep(ctx, backoff(stale-1))
			}
		case syncFailed:
			if ctx.Err() != nil {
				return
			}
			if len(w.bases) > 1 {
				next := w.flipBase()
				if failures == 0 {
					w.logf("sync failed: %s (trying backup hub %s)", w.why, next)
				}
			} else if failures == 0 { // one line per streak
				w.logf("sync failed: %s (retrying; the lease window keeps running)", w.why)
			}
			failures++
			sleep(ctx, backoff(failures))
		}
	}
}

type syncResult int

const (
	syncOK     syncResult = iota
	syncFailed            // not a successful sync: the deadline did not move
	syncStale             // 409: the session is not current
)

func (w *worker) syncOnce(ctx context.Context) syncResult {
	req := w.request()
	body, err := json.Marshal(req)
	if err != nil {
		w.why = err.Error()
		return syncFailed
	}
	sent, sentWall := w.now(), w.wall() // the deadline counts from the send, before the hub can have received it
	status, data, err := w.do(ctx, "POST", []string{"v1", "worker", "sync"}, nil, 0, bytes.NewReader(body),
		"application/json", wire.SyncHold+syncSlack)
	if ctx.Err() != nil {
		return syncFailed
	}
	if err == nil && status == http.StatusConflict {
		w.logf("the hub says session %d is not current: stopping every job, new boot", req.Session)
		w.fenceAll()
		w.waitJobs(ctx) // their trees must be gone before the hub is told this is a new boot
		w.mu.Lock()
		w.gone = map[string]bool{} // leases of the dead session: the hello makes the hub forget them
		w.mu.Unlock()
		if err := w.newBoot(); err != nil {
			w.logf("boot id: %v", err)
			return syncFailed
		}
		return syncStale
	}
	var resp wire.SyncResponse
	switch {
	case err != nil:
		w.why = err.Error()
		return syncFailed
	case status != http.StatusOK:
		w.why = fmt.Sprintf("the hub answered %d", status)
		return syncFailed
	case json.Unmarshal(data, &resp) != nil || resp.Session <= 0 || resp.LeaseTTLS <= 0 ||
		(req.Session != 0 && resp.Session != req.Session):
		w.why = "the answer is not a sync reply"
		return syncFailed
	}
	w.accept(resp, sent, sentWall, req.Leases)
	return syncOK
}

// waitJobs waits, at most staleWait, until every job has ended: a job leaves
// the table only after its execjob.Run has returned, so its tree is gone.
func (w *worker) waitJobs(ctx context.Context) {
	end := time.Now().Add(staleWait)
	for time.Now().Before(end) {
		w.mu.Lock()
		n := len(w.jobs)
		w.mu.Unlock()
		if n == 0 || !sleep(ctx, 10*time.Millisecond) {
			return
		}
	}
	w.logf("jobs of the old session are still ending after %s", staleWait)
}

// request builds the sync body: the caps of the host, the load with its
// hysteresis, and every lease this session still holds, plus once every lease
// it dropped before the hub had acknowledged it (see the package comment).
func (w *worker) request() wire.SyncRequest {
	osName, arch := execjob.HostPlatform()
	now := w.now()
	if w.dockerAt.IsZero() || now.Sub(w.dockerAt) >= dockerEvery {
		plat, ok := dockerProbe()
		w.docker.Store(ok)
		w.dockerPlat, w.dockerAt = plat, now
	}
	req := wire.SyncRequest{Version: w.opt.Version, Load: w.sample(), Leases: []wire.LeaseReport{},
		Caps: wire.WorkerCaps{OS: osName, Arch: arch, Docker: w.hasDocker(), DockerOnly: w.opt.DockerOnly,
			ContainerPlatform: containerPlatform(osName, arch, w.dockerPlat, w.hasDocker()), Tags: w.opt.Tags, Slots: w.opt.Slots}}
	w.mu.Lock()
	defer w.mu.Unlock()
	req.Session, req.BootID = w.session, w.boot
	if w.session != 0 { // a hello lists nothing: every job of an earlier session is gone
		for id, j := range w.jobs {
			if j.dead.Load() && j.acked.Load() {
				continue // discarded after the hub acknowledged it: it expires
			}
			st := wire.LeaseStarting
			if j.running.Load() && !j.dead.Load() {
				st = wire.LeaseRunning
			}
			req.Leases = append(req.Leases, wire.LeaseReport{ID: id, State: st, RawLogOffset: j.pos.Load()})
		}
		for id, unlisted := range w.gone {
			if unlisted {
				req.Leases = append(req.Leases, wire.LeaseReport{ID: id, State: wire.LeaseStarting})
			}
		}
		slices.SortFunc(req.Leases, func(a, b wire.LeaseReport) int { return strings.Compare(a.ID, b.ID) })
	}
	return req
}

// containerPlatform is the Docker daemon's platform when it answers and is
// not the host's own (R6-9): "" for a Linux host's engine, or for a Windows
// engine running Windows containers.
func containerPlatform(hostOS, hostArch, daemon string, up bool) string {
	if !up || daemon == "" || daemon == hostOS+"/"+hostArch {
		return ""
	}
	osName, arch, ok := strings.Cut(daemon, "/")
	if !ok || osName == "" || arch == "" || strings.Contains(arch, "/") {
		return ""
	}
	return daemon
}

// hasDocker is the last Docker probe (request refreshes it every dockerEvery).
func (w *worker) hasDocker() bool { return w.docker.Load() }

// sample reads the load and decides accepting with per-resource hysteresis:
// CPU, memory, and disk each latch independently so a transient dip in one
// (or a docker restart) never wedges accepting on another resource's hysteresis
// band. A docker_only worker also refuses while Docker is down. When the disk
// is under its floor the background janitor is woken off the sync loop (never
// stalling the I6 lease heartbeat). A failed reading keeps the previous answer.
func (w *worker) sample() wire.WorkerLoad {
	s, err := w.opt.Load(w.workDir)
	if err != nil {
		w.logf("load: %v", err)
		return w.load
	}
	minMem := int64(w.opt.MinFreeMemMB)
	minDisk := int64(w.opt.MinFreeDiskGB) * 1024
	// Under the floor, or still latched low inside the band: only a sweep to
	// the resume level gives the worker its work back while it is idle.
	if minDisk > 0 && (s.DiskFreeMB < minDisk || (w.diskLow && s.DiskFreeMB < resumeDisk(minDisk))) {
		last := w.lastSweepNs.Load()
		if last == 0 || w.now().Sub(time.Unix(0, last)) >= diskSweepCooldown {
			w.triggerSweep()
		}
	}
	// max_cpu 1 turns the CPU check off: the sample never exceeds 1, so
	// "at or above 1" would refuse work exactly when the host is saturated,
	// which is not what an operator setting the maximum asks for.
	cpuOff := w.opt.MaxCPU >= 1
	if !cpuOff && s.CPU >= w.opt.MaxCPU {
		w.cpuHigh = true
	} else if cpuOff || s.CPU < w.opt.MaxCPU*resumeCPU {
		w.cpuHigh = false
	}
	if s.MemFreeMB < minMem {
		w.memLow = true
	} else if s.MemFreeMB >= minMem+minMem/4 {
		w.memLow = false
	}
	if minDisk > 0 && s.DiskFreeMB < minDisk {
		w.diskLow = true
	} else if minDisk == 0 || s.DiskFreeMB >= resumeDisk(minDisk) {
		w.diskLow = false
	}
	dockerBad := w.opt.DockerOnly && !w.hasDocker()
	acc := !(w.cpuHigh || w.memLow || w.diskLow || dockerBad)
	reason := ""
	switch {
	case acc:
	case w.diskLow:
		reason = reasonDiskLow
	case dockerBad:
		reason = reasonNoDocker
	}
	w.load = wire.WorkerLoad{CPU: s.CPU, MemFreeMB: s.MemFreeMB, DiskFreeMB: s.DiskFreeMB, Accepting: acc, Reason: reason}
	return w.load
}

// resumeDisk is the free disk at which a worker latched "disk low" accepts
// again: a quarter above the floor. The janitor sweeps to this level, not to
// the floor, or an idle worker would stay refused with nothing left to free it.
func resumeDisk(floor int64) int64 { return floor + floor/4 }

func (w *worker) hasLiveJobs() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.jobs) > 0
}

// ---- the janitor (R6-6) ---------------------------------------------------------

// budgeted reports whether any storage limit is configured.
func (w *worker) budgeted() bool {
	o := w.opt
	return o.MaxWorkGB > 0 || o.MinFreeDiskGB > 0 || o.WSTTL > 0 || o.DockerMaxGB > 0
}

// triggerSweep asks the janitor for a sweep; a sweep already pending is enough.
func (w *worker) triggerSweep() {
	if !w.budgeted() {
		return
	}
	select {
	case w.sweepCh <- struct{}{}:
	default:
	}
}

// janitor sweeps after jobs and every janitorEvery until ctx ends.
func (w *worker) janitor(ctx context.Context) {
	t := time.NewTicker(janitorEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.sweepCh:
		case <-t.C:
		}
		if !w.budgeted() {
			continue
		}
		sctx, cancel := context.WithTimeout(ctx, sweepTimeout)
		w.runSweep(sctx)
		cancel()
	}
}

// runSweep is one serialized sweep.
func (w *worker) runSweep(ctx context.Context) {
	w.sweepMu.Lock()
	defer w.sweepMu.Unlock()
	w.sweepLocked(ctx)
}

// sweepLocked evicts worktrees and caches to the limits, then prunes Docker
// when it is over docker_max_gb or the disk is still under its resume level. Dangling
// prune runs first; aggressive prune (-af) runs only if still over budget AND
// no jobs are live, so an active multi-step container job never loses its image.
// The caller holds sweepMu.
func (w *worker) sweepLocked(ctx context.Context) {
	defer func() { w.lastSweepNs.Store(w.now().UnixNano()) }()
	o := w.opt
	rep, err := w.ws.Sweep(ctx, workspace.SweepOptions{
		MaxWorkBytes:     int64(o.MaxWorkGB) << 30,
		MinFreeDiskBytes: resumeDisk(int64(o.MinFreeDiskGB) << 30),
		WSTTL:            o.WSTTL,
		Now:              w.now(),
		DiskFree: func() (int64, error) {
			s, err := o.Load(w.workDir)
			return s.DiskFreeMB << 20, err
		},
	})
	pruned := false
	if w.hasDocker() {
		dockerOver := func() bool {
			if o.DockerMaxGB > 0 {
				if used, derr := dockerDiskUsage(ctx); derr != nil {
					w.logf("janitor: docker disk usage: %v", derr)
				} else if used > int64(o.DockerMaxGB)<<30 {
					return true
				}
			}
			if o.MinFreeDiskGB > 0 {
				if s, lerr := o.Load(w.workDir); lerr == nil && s.DiskFreeMB < resumeDisk(int64(o.MinFreeDiskGB)*1024) {
					return true
				}
			}
			return false
		}
		if dockerOver() {
			if perr := dockerPrune(ctx, false); perr != nil {
				w.logf("janitor: docker prune: %v", perr)
			} else {
				pruned = true
			}
			if !w.hasLiveJobs() && dockerOver() {
				if perr := dockerPrune(ctx, true); perr != nil {
					w.logf("janitor: docker aggressive prune: %v", perr)
				} else {
					pruned = true
				}
			}
		}
	}
	if err != nil {
		w.logf("janitor: %v", err)
	}
	if rep.RemovedWorktrees+rep.RemovedCaches > 0 || pruned {
		w.logf("janitor: removed %d worktrees and %d caches (%d MB), work now %d MB, docker pruned: %v",
			rep.RemovedWorktrees, rep.RemovedCaches, rep.ReclaimedBytes>>20, rep.UsedBytes>>20, pruned)
	}
}

// accept applies a successful reply to a sync that listed `listed`: it moves
// the deadline, takes the acknowledgements, kills the unknown leases, cancels
// the canceled ones and starts the assignments.
func (w *worker) accept(resp wire.SyncResponse, sent, sentWall time.Time, listed []wire.LeaseReport) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.session = resp.Session
	ttl := time.Duration(resp.LeaseTTLS) * time.Second
	if d := sent.Add(ttl); d.After(w.deadline) {
		w.deadline = d
	}
	if d := sentWall.Add(ttl); d.After(w.wallLimit) {
		w.wallLimit = d
	}
	assigned := map[string]bool{}
	for _, a := range resp.Assign {
		assigned[a.LeaseID] = true
	}
	for _, l := range listed {
		if assigned[l.ID] { // the hub still sends it: it did not take the listing
			continue
		}
		if j := w.jobs[l.ID]; j != nil {
			j.acked.Store(true)
		}
		delete(w.gone, l.ID) // acknowledged: the hub sends it no more
	}
	for _, id := range resp.Unknown {
		if j := w.jobs[id]; j != nil {
			w.logf("lease %s: the hub does not hold it, killed", id)
			j.fence()
		}
	}
	for _, id := range resp.Cancel {
		if j := w.jobs[id]; j != nil && !j.dead.Load() {
			j.stopRun(errHubCancel)
		}
	}
	for _, a := range resp.Assign {
		id := a.LeaseID
		_, dropped := w.gone[id]
		switch {
		case w.jobs[id] != nil:
			// Ours: the next sync lists it.
		case dropped:
			w.gone[id] = true // dropped earlier and sent again: list it again
		case !leaseRe.MatchString(id):
			w.logf("assignment with an unusable lease ID: it will not run")
			w.gone[id] = true
		case w.left() <= 0:
			w.logf("lease %s: the reply outlived its own lease window, it will not run", id)
			w.gone[id] = true
		case len(w.jobs) >= w.opt.Slots:
			w.logf("lease %s: no free slot, it will not run", id)
			w.gone[id] = true
		case w.opt.DockerOnly && a.Job.Container == nil:
			w.logf("lease %s: docker_only worker refuses native-only job", id)
			w.gone[id] = true
		default:
			w.launch(a)
		}
	}
}

// left is how much of the lease window remains: the smaller of the monotonic
// and the wall-clock reading (see the package comment). The caller holds mu
// and a deadline is set.
func (w *worker) left() time.Duration {
	return min(w.deadline.Sub(w.now()), w.wallLimit.Sub(w.wall()))
}

// watch is the self-fence (I6): at the deadline every job is stopped at once.
// It re-reads the clock at least every fencePoll, so a clock that jumps is seen.
func (w *worker) watch(ctx context.Context) {
	for {
		wait := fencePoll
		w.mu.Lock()
		if !w.deadline.IsZero() {
			if d := w.left(); d <= 0 {
				w.logf("lease window over: no successful sync for the lease TTL, killing every job")
				w.deadline, w.wallLimit = time.Time{}, time.Time{}
				w.fenceJobs()
				wait = 0
			} else if d < wait {
				wait = d
			}
		}
		w.mu.Unlock()
		if wait == 0 {
			continue
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// fenceAll discards every job and forgets the deadline: nothing is held until
// a sync succeeds again.
func (w *worker) fenceAll() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deadline, w.wallLimit = time.Time{}, time.Time{}
	w.fenceJobs()
}

// fenceJobs fences every job. The caller holds mu.
func (w *worker) fenceJobs() {
	for _, j := range w.jobs {
		j.fence()
	}
}

// backoff is the wait before retry number n (1-based): doubling from
// retryFirst up to retryMax.
func backoff(n int) time.Duration {
	d := retryFirst
	for ; n > 1 && d < retryMax; n-- {
		d *= 2
	}
	return min(d, retryMax)
}

// sleep waits d or until ctx ends; it reports whether the full wait elapsed.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
