package workerd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/SaadoGit/ciproxy/internal/contain"
	"github.com/SaadoGit/ciproxy/internal/execjob"
	"github.com/SaadoGit/ciproxy/internal/gitx"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/wire"
	"github.com/SaadoGit/ciproxy/internal/workspace"
)

const (
	maxChunk = 256 << 10 // bytes per log post
	// exitCanceled is the exit code reported for a job the hub canceled: the
	// shell's 128+SIGTERM. The hub maps a failed result of a canceled attempt
	// to canceled (§3.2).
	exitCanceled = 143
)

// job is one lease this worker holds. runCtx stops the job (cause
// execjob.ErrFenced for a fence, errHubCancel, errShutdown); netCtx bounds
// everything it sends and ends only when the job is discarded.
type job struct {
	a       wire.Assignment // carries the job's secrets: memory only (I8)
	session int64           // the session that delivered the lease
	started time.Time

	runCtx  context.Context
	stopRun context.CancelCauseFunc
	netCtx  context.Context
	stopNet context.CancelFunc
	fenced  chan struct{} // closed by fence: execjob.Spec.Fence, so a graceful stop is cut short

	running atomic.Bool  // the first process exists: reported as `running`
	acked   atomic.Bool  // a sync that listed the lease got a successful reply: the hub stops re-sending it
	dead    atomic.Bool  // fenced: nothing of this job is posted any more
	pos     atomic.Int64 // raw log offset the hub acknowledged
}

// fence discards the job at once: its tree is killed with no grace (I6) and
// nothing more is sent for it. It is idempotent.
func (j *job) fence() {
	if j.dead.Swap(true) {
		return
	}
	j.stopRun(execjob.ErrFenced)
	j.stopNet()
	close(j.fenced)
}

// launch starts the goroutine of a lease. The caller holds w.mu.
func (w *worker) launch(a wire.Assignment) {
	j := &job{a: a, session: w.session, started: time.Now(), fenced: make(chan struct{})}
	j.runCtx, j.stopRun = context.WithCancelCause(context.Background())
	j.netCtx, j.stopNet = context.WithCancel(context.Background())
	w.jobs[a.LeaseID] = j
	w.wg.Add(1)
	go w.runJob(j)
}

func (w *worker) runJob(j *job) {
	defer w.wg.Done()
	id := j.a.LeaseID
	spoolPath, outDir := filepath.Join(w.logs, id+".log"), filepath.Join(w.out, id)
	defer w.finish(j, spoolPath, outDir) // runs last: the spool handles below are closed by then
	w.logf("lease %s: job %s of %s received", id, j.a.Job.Name, j.a.Project)

	spool, err := os.OpenFile(spoolPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		w.logf("lease %s: spool: %v", id, err)
		return
	}
	defer spool.Close()
	rf, err := os.Open(spoolPath)
	if err != nil {
		w.logf("lease %s: spool: %v", id, err)
		return
	}
	defer rf.Close()
	p := &pusher{w: w, j: j, rf: rf, posted: -1}

	pctx, stopPoster := context.WithCancel(j.netCtx)
	posted := make(chan struct{})
	go func() {
		defer close(posted)
		t := time.NewTicker(logEvery)
		defer t.Stop()
		for {
			select {
			case <-pctx.Done():
				return
			case <-t.C:
				p.push(pctx, false)
			}
		}
	}()
	res, err := w.execute(j, spool, outDir)
	stopPoster()
	<-posted
	w.settle(j, p, spool, outDir, res, err)
}

// finish releases what the lease held. execjob.Run has returned (or never
// started), so no process of the lease is left: its journal entry goes. A lease
// the hub has not acknowledged yet is remembered as `gone`, to be listed once:
// the hub re-sends an assignment until a sync lists it, and the worker never
// runs a lease twice in a session.
func (w *worker) finish(j *job, spoolPath, outDir string) {
	id := j.a.LeaseID
	if err := w.jr.remove(id); err != nil {
		w.logf("lease %s: journal: %v", id, err)
	}
	_ = os.RemoveAll(outDir)
	_ = os.Remove(spoolPath)
	_ = os.Remove(filepath.Join(w.tmp, id+".bundle"))
	j.stopNet()
	j.stopRun(nil)
	w.triggerSweep()
	w.mu.Lock()
	delete(w.jobs, id)
	if !j.acked.Load() {
		w.gone[id] = true
	}
	w.mu.Unlock()
}

// execute fetches the source, takes a workspace and runs the job. The job's
// output goes to the spool; its secrets go from the assignment to execjob and
// nowhere else.
func (w *worker) execute(j *job, log io.Writer, outDir string) (execjob.Result, error) {
	a := j.a
	hasDocker := w.hasDocker()
	osName, arch := execjob.HostPlatform()
	// A leg routed to the Docker daemon's platform (R6-9) runs in its
	// container or not at all: the host cannot run it natively.
	foreign := a.Platform != "" && a.Platform != osName+"/"+arch
	if foreign {
		if a.Job.Container == nil || !hasDocker {
			return execjob.Result{}, fmt.Errorf("the job needs %s, which this %s/%s worker offers only through a running Docker daemon", a.Platform, osName, arch)
		}
		osName, arch, _ = strings.Cut(a.Platform, "/")
	}
	ws, err := w.checkout(j)
	if err != nil {
		return execjob.Result{}, err
	}
	defer ws.Release()
	var mounts []contain.Mount
	// A docker_only worker never falls back to native host execution even if
	// Docker drops after assignment (R6-7).
	noDocker := !hasDocker && !w.opt.DockerOnly && !foreign
	inContainer := a.Job.Container != nil && !(a.Job.Container.Fallback == manifest.ContainerFallbackNative && noDocker)
	if inContainer {
		mounts, err = ws.CacheMounts(j.runCtx, func(c manifest.CacheDir) (string, error) {
			key, _, _, err := execjob.Plan(manifest.Job{Name: a.Job.Name, Cache: []manifest.CacheDir{c}}, osName, arch, ws.Dir())
			return key, err
		}, func(keys []string) {
			fmt.Fprintf(log, "ciproxy worker: waiting for cache %s, in use by another job on this worker\n", strings.Join(keys, ", "))
		})
		if err != nil {
			return execjob.Result{}, err
		}
	}
	return execjob.Run(j.runCtx, execjob.Spec{Job: a.Job, Project: a.Project, Attempt: a.LeaseID, ExpectedSHA: a.Commit,
		Dir: ws.Dir(), OutDir: outDir, Secrets: a.Secrets, Timeout: time.Duration(a.TimeoutS) * time.Second,
		Log: log, WorkerID: w.opt.ID, CacheMounts: mounts, NoDocker: noDocker, Fence: j.fenced,
		Journal: func(e contain.Entry) error {
			if e.PGID != 0 {
				j.running.Store(true)
			}
			return w.jr.upsert(e)
		}})
}

// checkout is §5.3 step 6: the bundle against what the mirror holds (once more
// with no `have` when its prerequisites are missing), then the worktree.
func (w *worker) checkout(j *job) (*workspace.Workspace, error) {
	a := j.a
	have, err := w.ws.Have(j.runCtx, a.Project)
	if err != nil {
		return nil, err
	}
	err = w.fetchBundle(j, have)
	if errors.Is(err, gitx.ErrNeedFull) && len(have) > 0 {
		err = w.fetchBundle(j, nil)
	}
	if err != nil {
		return nil, err
	}
	return w.ws.Acquire(j.runCtx, a.Project, a.Job.Name, a.Commit, a.Job)
}

func (w *worker) fetchBundle(j *job, have []string) error {
	dst := filepath.Join(w.tmp, j.a.LeaseID+".bundle")
	defer os.Remove(dst)
	var status int
	switch retry(j.runCtx, func() verdict {
		var err error
		if status, err = w.download(j, have, dst); err != nil {
			return vRetry
		}
		return classify(status, nil)
	}) {
	case vOK:
	case vStale:
		j.fence()
		return errors.New("the hub does not hold the lease for this session")
	case vAborted:
		return context.Cause(j.runCtx)
	default:
		return fmt.Errorf("the hub refused the bundle (%d)", status)
	}
	return w.ws.Fetch(j.runCtx, j.a.Project, dst)
}

// download saves the lease's bundle to dst; a non-200 answer is returned as its status.
func (w *worker) download(j *job, have []string, dst string) (int, error) {
	resp, err := w.open(j.runCtx, http.MethodGet, []string{"v1", "leases", j.a.LeaseID, "bundle"},
		url.Values{"have": have}, j.session, nil, "")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, nil
	}
	f, err := os.Create(dst)
	if err != nil {
		return 0, err
	}
	_, err = io.Copy(f, resp.Body) // a cut body is an error: the download is repeated
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return resp.StatusCode, err
}

// settle ships what the end of the job calls for (§5.5, §5.6, §3.2):
//
//   - fenced: nothing, the result is discarded (I6);
//   - a result: the final log post, the artifacts, the result;
//   - canceled by the hub: the final log post, then a failed result the hub
//     maps to canceled;
//   - the worker is stopping: the logs so far, no result: the lease expires
//     and the hub retries it;
//   - the job could not run (infrastructure): the reason in the log and no
//     result, so the lease expires and the retry rule of §4.2 applies.
func (w *worker) settle(j *job, p *pusher, spool io.Writer, outDir string, res execjob.Result, err error) {
	id := j.a.LeaseID
	if j.dead.Load() {
		w.logf("lease %s: fenced, nothing is posted", id)
		return
	}
	cause := context.Cause(j.runCtx)
	switch {
	case err == nil:
		w.deliver(j, p, res, outDir)
	case errors.Is(cause, errHubCancel):
		p.push(j.netCtx, true)
		if j.netCtx.Err() == nil {
			w.postResult(j, wire.Result{V: wire.ResultVersion, Attempt: id, Job: j.a.Job.Name, ExpectedSHA: j.a.Commit,
				Outcome: wire.OutcomeFailed, ExitCode: exitCanceled, StartedAt: j.started.Unix(), FinishedAt: time.Now().Unix()})
		}
	case errors.Is(cause, errShutdown):
		p.push(j.netCtx, false)
	default:
		w.logf("lease %s: the job could not be run: %v", id, err)
		fmt.Fprintf(spool, "\nciproxy worker: the job could not be run: %v\n", err)
		p.push(j.netCtx, true)
	}
}

// deliver posts a finished job: the final log post, the artifacts, the result.
// Any refused artifact makes the result say `incomplete`.
func (w *worker) deliver(j *job, p *pusher, res execjob.Result, outDir string) {
	p.push(j.netCtx, true)
	state := wire.ArtifactsComplete
	if len(res.Artifacts) > 0 {
		root, err := os.OpenRoot(outDir)
		if err != nil {
			state = wire.ArtifactsIncomplete
		} else {
			defer root.Close()
			for _, a := range res.Artifacts {
				switch w.upload(j, root, a.Path) {
				case vOK:
				case vRefused:
					w.logf("lease %s: artifact %s was refused", j.a.LeaseID, a.Path)
					state = wire.ArtifactsIncomplete
				default: // stale (the job is fenced now) or aborted
					return
				}
			}
		}
	}
	if j.netCtx.Err() != nil {
		return
	}
	res.Wire.Artifacts = state
	w.postResult(j, res.Wire)
}

// upload PUTs one collected file; it reopens the file for every attempt.
func (w *worker) upload(j *job, root *os.Root, rel string) verdict {
	if !fs.ValidPath(rel) {
		return vRefused
	}
	return retry(j.netCtx, func() verdict {
		f, err := root.Open(rel)
		if err != nil {
			return vRefused
		}
		defer f.Close()
		status, _, err := w.do(j.netCtx, http.MethodPut, []string{"v1", "leases", j.a.LeaseID, "artifacts", rel}, nil,
			j.session, f, "application/octet-stream", 0)
		return classify(status, err)
	})
}

func (w *worker) postResult(j *job, r wire.Result) {
	body, err := json.Marshal(r)
	if err != nil {
		w.logf("lease %s: %v", j.a.LeaseID, err)
		return
	}
	switch retry(j.netCtx, func() verdict {
		status, _, err := w.do(j.netCtx, http.MethodPost, []string{"v1", "leases", j.a.LeaseID, "result"}, nil,
			j.session, bytes.NewReader(body), "application/json", callTimeout)
		return classify(status, err)
	}) {
	case vOK:
		w.logf("lease %s: %s (exit %d), result accepted", j.a.LeaseID, r.Outcome, r.ExitCode)
	case vStale:
		w.logf("lease %s: the hub fenced the result", j.a.LeaseID)
		j.fence()
	case vRefused:
		w.logf("lease %s: the hub refused the result", j.a.LeaseID)
	}
}

// pusher posts a job's spool to the hub at raw offsets (§5.5).
type pusher struct {
	w      *worker
	j      *job
	rf     *os.File
	posted int64 // spool size when the last pass ended: no new bytes, no post
}

// push sends the spool from the acknowledged offset. A tick (final=false)
// makes one pass and leaves a failure to the next tick. The final push
// retries until the hub takes the last chunk with complete=1 (or the job is
// discarded): it re-sends the bytes the hub's redactor held back. A 409
// wrong_offset rewinds to the offset the hub names; any other 409 means the
// hub no longer holds the lease, and the job is fenced.
func (p *pusher) push(ctx context.Context, final bool) {
	j, w := p.j, p.w
	rewinds, fails := 0, 0
	for ctx.Err() == nil {
		fi, err := p.rf.Stat()
		if err != nil {
			return
		}
		size, off := fi.Size(), j.pos.Load()
		if !final && (size == p.posted || size == 0) {
			return
		}
		end := max(min(size, off+maxChunk), off)
		buf := make([]byte, end-off)
		if n, err := p.rf.ReadAt(buf, off); n < len(buf) && err != nil {
			return
		}
		last := final && end >= size
		q := url.Values{"offset": {strconv.FormatInt(off, 10)}}
		if last {
			q.Set("complete", "1")
		}
		status, data, err := w.do(ctx, http.MethodPost, []string{"v1", "leases", j.a.LeaseID, "logs"}, q, j.session,
			bytes.NewReader(buf), "application/octet-stream", callTimeout)
		var ack wire.LogAck
		switch v := classify(status, err); {
		case v == vOK && json.Unmarshal(data, &ack) == nil:
			j.pos.Store(ack.RawOffset)
			if last || end >= size {
				p.posted = size
				return
			}
			if ack.RawOffset <= off { // more to send, but the hub took nothing
				return
			}
			continue // more chunks
		case v == vStale:
			var eb wire.ErrorBody
			wrong := json.Unmarshal(data, &eb) == nil && eb.Code == wire.CodeWrongOffset && eb.RawOffset != nil
			switch {
			case !wrong:
				w.logf("lease %s: the hub no longer holds the lease (log post), job fenced", j.a.LeaseID)
				j.fence()
				return
			case rewinds >= 5:
				return
			}
			rewinds++
			j.pos.Store(*eb.RawOffset)
			p.posted = -1
			continue
		case v == vRefused && final:
			return // the log is lost; the result still goes
		}
		if !final {
			return
		}
		fails++
		if !sleep(ctx, backoff(fails)) {
			return
		}
	}
}
