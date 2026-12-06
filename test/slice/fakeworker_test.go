package slice

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/gitx"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// jobPlan is what a fake "job" does. Nothing is executed (that is M2): the
// worker only produces scripted bytes and posts them.
type jobPlan struct {
	Log       []byte
	Chunk     int               // bytes per log post
	Artifacts map[string][]byte // path → content
	Outcome   wire.Outcome      // default passed
	ExitCode  int
	// AfterPost runs after the n-th acknowledged log post (1-based); a test
	// blocks here to restart the hub while the lease is held.
	AfterPost func(n int)
	// DropAck makes the reply of the n-th post "lost": the hub accepted the
	// chunk but the worker never learns it, and must recover by 409 wrong_offset.
	DropAck int
}

// scriptedLog is n numbered lines, a deterministic log to compare byte for byte.
func scriptedLog(n int) []byte {
	var b bytes.Buffer
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "step %03d: scripted output of the fake worker\n", i)
	}
	return b.Bytes()
}

func defaultPlan() jobPlan {
	return jobPlan{Log: scriptedLog(40), Chunk: 200, Artifacts: map[string][]byte{"out/report.txt": []byte("report of the slice\n")}}
}

// fakeWorker speaks the worker protocol of DESIGN §5.2 over real HTTP: hello
// with a time-sortable boot ID, a sync loop that lists its leases, and for
// each assignment: fetch the bundle into its own bare mirror, "run" the job,
// post logs by raw offset, upload artifacts, post the typed result. It keeps
// the self-fence deadline (send time of the last successful sync + lease_ttl_s)
// and discards a job that outlives it.
type fakeWorker struct {
	t      *testing.T
	r      *rig
	mirror string
	http   *http.Client
	plan   func(wire.Assignment) jobPlan
	ctx    context.Context
	stopFn context.CancelFunc
	wg     sync.WaitGroup

	mu           sync.Mutex
	session      int64
	boot         string
	deadline     time.Time
	jobs         map[string]*fakeJob
	seen         map[string]bool
	assigned     []wire.Assignment
	hellos       int
	fenced       bool
	bundleBytes  map[string]int64
	wrongOffsets int
	shutdownErrs int // sync answers that failed while the hub was stopping (F1, F2)
}

type fakeJob struct {
	id      string
	state   wire.LeaseState
	pos     atomic.Int64 // acknowledged raw log offset
	stopped atomic.Bool  // cancel, unknown or fence
}

func startWorker(t *testing.T, r *rig, plan func(wire.Assignment) jobPlan) *fakeWorker {
	t.Helper()
	w := &fakeWorker{t: t, r: r, mirror: filepath.Join(t.TempDir(), "mirror.git"), plan: plan,
		http: &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}},
		jobs: map[string]*fakeJob{}, seen: map[string]bool{}, bundleBytes: map[string]int64{}}
	w.ctx, w.stopFn = context.WithCancel(context.Background())
	w.boot = newSubmissionID() // time-sortable, like a boot ID
	w.wg.Add(1)
	go w.syncLoop()
	t.Cleanup(w.stop)
	return w
}

func (w *fakeWorker) stop() {
	w.stopFn()
	w.wg.Wait()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.shutdownErrs > 0 {
		w.t.Logf("fake worker: %d sync answers failed while the hub was stopping (empty 200 or 500)", w.shutdownErrs)
	}
}

func (w *fakeWorker) call(method, path string, session int64, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(w.ctx, method, w.r.URL()+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+workerToken)
	if session > 0 {
		req.Header.Set(wire.HeaderSession, strconv.FormatInt(session, 10))
	}
	resp, err := w.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, data, err
}

func (w *fakeWorker) sleep(d time.Duration) {
	select {
	case <-time.After(d):
	case <-w.ctx.Done():
	}
}

func (w *fakeWorker) sync() {
	w.mu.Lock()
	req := wire.SyncRequest{Session: w.session, BootID: w.boot, Version: "0.0.0-slice",
		Caps: wire.WorkerCaps{OS: "linux", Arch: "amd64", Tags: []string{"slice"}, Slots: 2},
		Load: wire.WorkerLoad{MemFreeMB: 8192, DiskFreeMB: 80000, Accepting: true}, Leases: []wire.LeaseReport{}}
	for _, j := range w.jobs {
		req.Leases = append(req.Leases, wire.LeaseReport{ID: j.id, State: j.state, RawLogOffset: j.pos.Load()})
	}
	w.mu.Unlock()
	body, _ := json.Marshal(req)
	stops, sent := w.r.stops.Load(), time.Now()
	status, data, err := w.call("POST", "/v1/worker/sync", req.Session, body)
	if err != nil {
		w.sleep(50 * time.Millisecond) // the hub is away; the fence deadline keeps running
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	switch status {
	case http.StatusOK:
		var resp wire.SyncResponse
		if err := json.Unmarshal(data, &resp); err != nil {
			// A held sync released by the hub stopping is answered 200 with an empty
			// body (production finding F1). It is not a successful sync: the fence
			// deadline stays where it was, and the worker syncs again. With the hub
			// up, an undecodable reply is a defect.
			if !w.r.shutdownRelated(stops) {
				w.t.Errorf("sync reply: %v (%q)", err, data)
			}
			w.shutdownErrs++
			return
		}
		if req.Session == 0 {
			w.hellos++
		}
		w.session, w.deadline = resp.Session, sent.Add(time.Duration(resp.LeaseTTLS)*time.Second)
		for _, a := range resp.Assign {
			if !w.seen[a.LeaseID] { // an assignment is repeated until a sync lists it
				w.seen[a.LeaseID] = true
				w.assigned = append(w.assigned, a)
				j := &fakeJob{id: a.LeaseID, state: wire.LeaseStarting}
				w.jobs[a.LeaseID] = j
				w.wg.Add(1)
				go w.runJob(a, j)
			}
		}
		for _, id := range append(slices.Clone(resp.Cancel), resp.Unknown...) {
			if j := w.jobs[id]; j != nil {
				j.stopped.Store(true)
			}
		}
	case http.StatusConflict: // another session or a dead boot: stop everything, new boot
		for _, j := range w.jobs {
			j.stopped.Store(true)
		}
		w.session, w.boot = 0, newSubmissionID()
	default:
		// A 5xx while the hub stops (production finding F2) is not a successful
		// sync either; any other unexpected answer is a defect.
		if status < 500 || !w.r.shutdownRelated(stops) {
			w.t.Errorf("sync: %d %s", status, data)
		}
		w.shutdownErrs++
	}
}

func (w *fakeWorker) syncLoop() {
	defer w.wg.Done()
	for w.ctx.Err() == nil {
		w.sync()
	}
}

// alive is the job's guard before each step: not canceled, and inside the
// self-fence deadline. Past it the job is discarded (I6).
func (w *fakeWorker) alive(j *fakeJob) bool {
	if w.ctx.Err() != nil || j.stopped.Load() {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if time.Now().After(w.deadline) {
		w.fenced = true
		j.stopped.Store(true)
		return false
	}
	return true
}

func (w *fakeWorker) setState(j *fakeJob, s wire.LeaseState) {
	w.mu.Lock()
	j.state = s
	w.mu.Unlock()
}

func (w *fakeWorker) session0() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.session
}

// retry repeats a lease call until it answers (the hub may be restarting).
func (w *fakeWorker) retry(j *fakeJob, method, path string, body []byte) (int, []byte, bool) {
	for w.alive(j) {
		stops := w.r.stops.Load()
		status, data, err := w.call(method, path, w.session0(), body)
		if err == nil && (status < 500 || !w.r.shutdownRelated(stops)) {
			return status, data, true
		}
		w.sleep(50 * time.Millisecond) // the hub is away or stopping: call again
	}
	return 0, nil, false
}

func (w *fakeWorker) runJob(a wire.Assignment, j *fakeJob) {
	defer w.wg.Done()
	plan := w.plan(a)
	lease := "/v1/leases/" + a.LeaseID

	// Source: the incremental bundle against what the mirror already holds.
	have, err := gitx.HaveTips(w.ctx, w.mirror)
	if err != nil {
		w.t.Errorf("have tips: %v", err)
		return
	}
	q := url.Values{"have": have}
	status, data, ok := w.retry(j, "GET", lease+"/bundle?"+q.Encode(), nil)
	if !ok {
		return
	}
	if status != http.StatusOK {
		w.t.Errorf("bundle: %d %s", status, data)
		return
	}
	w.mu.Lock()
	w.bundleBytes[a.LeaseID] = int64(len(data))
	w.mu.Unlock()
	path := filepath.Join(w.t.TempDir(), "lease.bundle")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		w.t.Errorf("%v", err)
		return
	}
	if err := gitx.FetchBundle(w.ctx, w.mirror, path); err != nil {
		w.t.Errorf("fetch bundle: %v", err)
		return
	}
	observed, err := gitx.ResolveCommit(w.ctx, w.mirror, a.Commit)
	if err != nil || observed != a.Commit {
		w.t.Errorf("mirror lacks commit %s: %q %v", a.Commit, observed, err)
		return
	}
	w.setState(j, wire.LeaseRunning)
	started := time.Now()

	// Output: logs by raw offset; the artifacts go up before the final post.
	if !w.postLogs(j, a, plan, lease) {
		return
	}
	// postLogs only returns true after every artifact upload was accepted.
	res := wire.Result{V: wire.ResultVersion, Attempt: a.LeaseID, Job: a.Job.Name, ExpectedSHA: a.Commit, ObservedSHA: observed,
		Outcome: plan.Outcome, ExitCode: plan.ExitCode, StartedAt: started.Unix(), FinishedAt: time.Now().Unix(),
		Artifacts: wire.ArtifactsComplete}
	if res.Outcome == "" {
		res.Outcome = wire.OutcomePassed
	}
	body, _ := json.Marshal(res)
	if status, data, ok := w.retry(j, "POST", lease+"/result", body); ok && status != http.StatusOK {
		w.t.Errorf("result: %d %s", status, data)
	}
	w.mu.Lock()
	delete(w.jobs, a.LeaseID)
	w.mu.Unlock()
}

// postLogs posts the plan's log in chunks at the acknowledged offset: on a
// 409 wrong_offset it rewinds to the hub's offset; the last chunk carries
// complete=1 so the hub flushes its redactor tail. It reports false when the
// job was stopped.
func (w *fakeWorker) postLogs(j *fakeJob, a wire.Assignment, plan jobPlan, lease string) bool {
	spool, pos, posts, uploaded := plan.Log, 0, 0, false
	for w.alive(j) {
		end := min(pos+plan.Chunk, len(spool))
		final := end == len(spool)
		if final && !uploaded {
			if !w.upload(j, plan, lease) {
				return false
			}
			uploaded = true
		}
		path := fmt.Sprintf("%s/logs?offset=%d", lease, pos)
		if final {
			path += "&complete=1"
		}
		status, data, ok := w.retry(j, "POST", path, spool[pos:end])
		if !ok {
			return false
		}
		posts++
		if posts == plan.DropAck {
			continue // the reply is lost: the worker does not know the hub took the chunk
		}
		switch status {
		case http.StatusOK:
			var ack wire.LogAck
			_ = json.Unmarshal(data, &ack)
			pos = int(ack.RawOffset)
			j.pos.Store(ack.RawOffset)
			if final && pos == len(spool) {
				return true
			}
			if plan.AfterPost != nil {
				plan.AfterPost(posts)
			}
		case http.StatusConflict:
			var eb wire.ErrorBody
			_ = json.Unmarshal(data, &eb)
			if eb.Code != wire.CodeWrongOffset || eb.RawOffset == nil {
				w.t.Errorf("log post: 409 %s", data)
				return false
			}
			w.mu.Lock()
			w.wrongOffsets++
			w.mu.Unlock()
			pos = int(*eb.RawOffset) // rewind (or skip ahead) to the acknowledged offset
			j.pos.Store(*eb.RawOffset)
		default:
			w.t.Errorf("log post: %d %s", status, data)
			return false
		}
	}
	return false
}

// upload PUTs the plan's artifacts in path order.
func (w *fakeWorker) upload(j *fakeJob, plan jobPlan, lease string) bool {
	paths := make([]string, 0, len(plan.Artifacts))
	for p := range plan.Artifacts {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		status, data, ok := w.retry(j, "PUT", lease+"/artifacts/"+p, plan.Artifacts[p])
		if !ok {
			return false
		}
		if status != http.StatusNoContent {
			w.t.Errorf("artifact %s: %d %s", p, status, data)
			return false
		}
	}
	return true
}

func (w *fakeWorker) assignments() []wire.Assignment {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.assigned)
}

func (w *fakeWorker) bundleSize(lease string) int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.bundleBytes[lease]
}

func (w *fakeWorker) counters() (hellos, wrongOffsets int, fenced bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.hellos, w.wrongOffsets, w.fenced
}
