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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ciproxy/ciproxy/internal/contain"
	"github.com/ciproxy/ciproxy/internal/execjob"
	"github.com/ciproxy/ciproxy/internal/sysload"
	"github.com/ciproxy/ciproxy/internal/wire"
	"github.com/ciproxy/ciproxy/internal/workspace"
)

// Options configures one worker (the `worker:` block of §2.2, resolved).
type Options struct {
	Hub          string // base URL of the hub
	Token        string // resolved bearer token; only ever sent in the Authorization header
	CA           string // PEM file trusted for the hub's TLS certificate, "" = system roots
	ID           string // worker ID: labels containers
	Slots        int
	Tags         []string
	WorkDir      string
	MaxCPU       float64 // accepting is false from this CPU fraction up
	MinFreeMemMB int     // ... or below this much free memory
	Version      string

	// HTTP replaces the default client (tests). It must not follow redirects.
	HTTP *http.Client
	// Now is the clock of the self-fence and of boot IDs; nil = time.Now. It
	// must keep time.Now's monotonic reading.
	Now func() time.Time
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
	busyPause     = time.Second            // wait when an assignment found no free slot
	fencePoll     = 200 * time.Millisecond // the deadline watcher re-reads the clock at least this often
	shutdownGrace = 30 * time.Second       // how long a stopping worker lets jobs end and post
	dockerEvery   = time.Minute            // how long a docker probe holds

	dockerAvailable = contain.DockerAvailable
)

const (
	syncSlack   = 20 * time.Second // beyond the hub's hold, before a sync is given up
	callTimeout = 30 * time.Second // small calls: log chunks, results
	maxReply    = 1 << 20
	resumeCPU   = 0.9 // accepting returns below max_cpu × this, and ...
	// ... at min_free_mem_mb + a quarter of it.
)

var leaseRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// Causes of a job's cancellation besides execjob.ErrFenced.
var (
	errHubCancel = errors.New("workerd: the hub requested a cancel")
	errShutdown  = errors.New("workerd: the worker is stopping")
)

type worker struct {
	opt     Options
	base    *url.URL
	hc      *http.Client
	ws      *workspace.Store
	jr      *journal
	now     func() time.Time
	logf    func(string, ...any)
	workDir string
	logs    string // work/logs: the spool, one file per lease
	out     string // work/out: result files and collected artifacts, per lease
	tmp     string // work/tmp: bundles in transit

	// Touched by the sync loop only.
	why      string // why the last sync failed
	load     wire.WorkerLoad
	docker   bool
	dockerAt time.Time

	mu        sync.Mutex // guards what follows
	session   int64
	boot      string
	deadline  time.Time // zero: no successful sync to measure from
	jobs      map[string]*job
	abandoned map[string]bool // leases this session will not (re)start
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
	if err := w.start(); err != nil {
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
	root, err := filepath.Abs(opt.WorkDir)
	if err != nil {
		return nil, err
	}
	w := &worker{opt: opt, base: base, hc: opt.HTTP, now: opt.Now, logf: opt.Logf, workDir: root,
		logs: filepath.Join(root, "logs"), out: filepath.Join(root, "out"), tmp: filepath.Join(root, "tmp"),
		jobs: map[string]*job{}, abandoned: map[string]bool{}, load: wire.WorkerLoad{Accepting: true}}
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
	if w.hc == nil {
		if w.hc, err = defaultClient(opt.CA); err != nil {
			return nil, err
		}
	}
	if w.ws, err = workspace.Open(root); err != nil {
		return nil, err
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
func (w *worker) start() error {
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
	if err := contain.Sweep(entries, w.opt.ID); err != nil {
		w.logf("sweep of the previous run: %v", err)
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
	w.syncLoop(ctx)
	w.drain()
	stopWatch()
	<-watched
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
		case syncBusy:
			failures, stale = 0, 0
			sleep(ctx, busyPause)
		case syncStale:
			stale++
			if stale > 1 { // a hello answered 409 again: do not spin
				sleep(ctx, backoff(stale-1))
			}
		case syncFailed:
			if ctx.Err() != nil {
				return
			}
			if failures++; failures == 1 { // one line per streak
				w.logf("sync failed: %s (retrying; the lease window keeps running)", w.why)
			}
			sleep(ctx, backoff(failures))
		}
	}
}

type syncResult int

const (
	syncOK     syncResult = iota
	syncBusy              // ok, but an assignment found no free slot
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
	sent := w.now() // the deadline counts from the send, before the hub can have received it
	status, data, err := w.do(ctx, "POST", []string{"v1", "worker", "sync"}, nil, 0, bytes.NewReader(body),
		"application/json", wire.SyncHold+syncSlack)
	if ctx.Err() != nil {
		return syncFailed
	}
	if err == nil && status == http.StatusConflict {
		w.logf("the hub says session %d is not current: stopping every job, new boot", req.Session)
		w.fenceAll()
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
	if w.accept(resp, sent) {
		return syncBusy
	}
	return syncOK
}

// request builds the sync body: the caps of the host, the load with its
// hysteresis, and every lease this session still holds.
func (w *worker) request() wire.SyncRequest {
	osName, arch := execjob.HostPlatform()
	now := w.now()
	if w.dockerAt.IsZero() || now.Sub(w.dockerAt) >= dockerEvery {
		w.docker, w.dockerAt = dockerAvailable(), now
	}
	req := wire.SyncRequest{Version: w.opt.Version, Load: w.sample(), Leases: []wire.LeaseReport{},
		Caps: wire.WorkerCaps{OS: osName, Arch: arch, Docker: w.docker, Tags: w.opt.Tags, Slots: w.opt.Slots}}
	w.mu.Lock()
	defer w.mu.Unlock()
	req.Session, req.BootID = w.session, w.boot
	if w.session != 0 { // a hello lists nothing: every job of an earlier session is gone
		for id, j := range w.jobs {
			if j.dead.Load() {
				continue
			}
			st := wire.LeaseStarting
			if j.running.Load() {
				st = wire.LeaseRunning
			}
			req.Leases = append(req.Leases, wire.LeaseReport{ID: id, State: st, RawLogOffset: j.pos.Load()})
		}
		slices.SortFunc(req.Leases, func(a, b wire.LeaseReport) int { return strings.Compare(a.ID, b.ID) })
	}
	return req
}

// sample reads the load and decides accepting with hysteresis: not accepting
// from max_cpu or below min_free_mem_mb, accepting again only once the CPU is
// under 90% of max_cpu and free memory is a quarter above its floor. A failed
// reading keeps the previous answer.
func (w *worker) sample() wire.WorkerLoad {
	s, err := w.opt.Load(w.workDir)
	if err != nil {
		w.logf("load: %v", err)
		return w.load
	}
	minMem := int64(w.opt.MinFreeMemMB)
	acc := w.load.Accepting
	switch {
	case s.CPU >= w.opt.MaxCPU || s.MemFreeMB < minMem:
		acc = false
	case s.CPU < w.opt.MaxCPU*resumeCPU && s.MemFreeMB >= minMem+minMem/4:
		acc = true
	}
	w.load = wire.WorkerLoad{CPU: s.CPU, MemFreeMB: s.MemFreeMB, DiskFreeMB: s.DiskFreeMB, Accepting: acc}
	return w.load
}

// accept applies a successful reply: it moves the deadline, kills the unknown
// leases, cancels the canceled ones and starts the assignments. It reports
// whether an assignment had to be left for later (no free slot).
func (w *worker) accept(resp wire.SyncResponse, sent time.Time) (busy bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.session = resp.Session
	if d := sent.Add(time.Duration(resp.LeaseTTLS) * time.Second); d.After(w.deadline) {
		w.deadline = d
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
		switch {
		case w.jobs[a.LeaseID] != nil || w.abandoned[a.LeaseID]:
			// Listed already, or given up: the hub repeats an assignment until a sync lists it.
		case !leaseRe.MatchString(a.LeaseID):
			w.logf("assignment with an unusable lease ID ignored")
		case !w.deadline.After(w.now()):
			// The reply outlived its own window: the lease cannot be held.
		case len(w.jobs) >= w.opt.Slots:
			busy = true
		default:
			w.launch(a)
		}
	}
	return busy
}

// watch is the self-fence (I6): at the deadline every job is stopped at once.
// It re-reads the clock at least every fencePoll, so a clock that jumps is seen.
func (w *worker) watch(ctx context.Context) {
	for {
		wait := fencePoll
		w.mu.Lock()
		if !w.deadline.IsZero() {
			if d := w.deadline.Sub(w.now()); d <= 0 {
				w.logf("lease window over: no successful sync for the lease TTL, killing every job")
				w.deadline = time.Time{}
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
	w.deadline = time.Time{}
	w.abandoned = map[string]bool{}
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
