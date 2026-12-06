package slice

import (
	"context"
	"encoding/json"
	"math/rand"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/mock"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// ---- shared assertions ------------------------------------------------------

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(waitLimit); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// refValue is what ref points to in dir, "" when it does not exist.
func refValue(dir, ref string) string {
	cmd := exec.Command("git", "rev-parse", "--verify", "--quiet", ref)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// wantManifestJob checks that the lease carries the job of the manifest
// committed at commit: the hub read the pinned commit itself (I4), and a run
// line unique to each commit shows it was this commit's manifest.
func wantManifestJob(t *testing.T, repo string, a wire.Assignment, commit, script string) {
	t.Helper()
	if a.Commit != commit || a.Project != project || a.Job.Name != "fast" {
		t.Fatalf("assignment %+v: want commit %s, project %s, job fast", a, commit, project)
	}
	m, err := manifest.Parse([]byte(git(t, repo, "show", commit+":.ciproxy.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := m.Expand("fast")
	if err != nil || len(jobs) != 1 {
		t.Fatalf("expand: %v %v", jobs, err)
	}
	want, _ := json.Marshal(jobs[0])
	got, _ := json.Marshal(a.Job)
	if string(got) != string(want) || len(a.Job.Run) != 1 || a.Job.Run[0] != script {
		t.Fatalf("lease job %s\n want the committed job %s (run %q)", got, want, script)
	}
}

// wantPassedOnWorker checks a run that passed on the fake worker: one
// attempt, the whole log once (no gap, no duplicate), the artifact.
func wantPassedOnWorker(t *testing.T, c *client, run wire.Run, plan jobPlan) wire.Attempt {
	t.Helper()
	if run.State != wire.RunPassed || run.SourceState != wire.SourceReady {
		t.Fatalf("run %s: %s / source %s (error %q)", run.ID, run.State, run.SourceState, run.Error)
	}
	leg := c.leg(run, "fast")
	if leg.State != wire.LegPassed || leg.Reason != "" || len(leg.Attempts) != 1 {
		t.Fatalf("leg: %+v", leg)
	}
	at := leg.Attempts[0]
	if at.State != wire.AttemptPassed || at.Provider != workerID || at.Platform != "linux/amd64" || at.Seq != 1 ||
		at.ExitCode == nil || *at.ExitCode != 0 || !at.LogComplete || at.ArtifactsState != wire.ArtifactsComplete ||
		at.LogBytes != int64(len(plan.Log)) || leg.ResultAttemptID != at.ID {
		t.Fatalf("attempt: %+v (leg result attempt %s)", at, leg.ResultAttemptID)
	}
	if got := c.readLog(run.ID, "fast"); got != string(plan.Log) {
		t.Fatalf("log read back is %d bytes, want the %d scripted bytes exactly", len(got), len(plan.Log))
	}
	arts := c.artifacts(run.ID, "fast")
	if len(arts) != len(plan.Artifacts) || arts["out/report.txt"] != string(plan.Artifacts["out/report.txt"]) {
		t.Fatalf("artifacts %v", arts)
	}
	return at
}

// ---- 1. submit → bundle → lease → result --------------------------------------

func TestSlice_SubmitBundleLeaseResult(t *testing.T) {
	r := newRig(t, nil)
	repo := newRepo(t)
	c := newClient(t, r, repo)
	plan := defaultPlan()
	w := startWorker(t, r, func(wire.Assignment) jobPlan { return plan })

	// An unpushed history. c0 carries a large incompressible blob, so a bundle
	// that leaves it out is visibly smaller than one that carries it.
	big := make([]byte, 200<<10)
	rand.New(rand.NewSource(1)).Read(big)
	c0 := commit(t, repo, map[string][]byte{"big.bin": big, ".ciproxy.yaml": []byte(manifestFor("echo c0"))})
	c1 := commit(t, repo, map[string][]byte{"src/a.txt": []byte("one\n"), ".ciproxy.yaml": []byte(manifestFor("echo c1"))})
	c2 := commit(t, repo, map[string][]byte{"src/a.txt": []byte("two\n"), ".ciproxy.yaml": []byte(manifestFor("echo c2"))})
	if remotes := git(t, repo, "remote"); remotes != "" {
		t.Fatalf("the client repository has remotes %q: the commits must be unpushed", remotes)
	}

	// c1: the client bundles --not c0, which the hub does not hold: 409 need_full,
	// then one full retry (§5.3 step 2).
	s1, status := c.run(c1, "feature/slice", []string{c0})
	if s1.Source != wire.SourcePending || len(s1.Have) != 0 || status != http.StatusNoContent {
		t.Fatalf("submit %+v, upload %d: want pending, nothing held, 204", s1, status)
	}
	if n := c.needFull.Load(); n != 1 {
		t.Fatalf("need_full seen %d times, want exactly once", n)
	}
	fullUpload := c.lastUpload.Load()
	if fullUpload < int64(len(big)) {
		t.Fatalf("full upload is %d bytes, smaller than the %d-byte blob it must carry", fullUpload, len(big))
	}
	if run := c.view(s1.RunID); run.SourceState != wire.SourceReady || len(run.Legs) != 1 {
		t.Fatalf("after the upload: source %s, %d legs: the hub must have pinned and read the commit", run.SourceState, len(run.Legs))
	}
	if got := refValue(r.hubRepo(), "refs/ciproxy/runs/"+s1.RunID); got != c1 {
		t.Fatalf("hub pin of run 1 is %q, want %s", got, c1)
	}
	run1 := c.follow(s1.RunID, "run 1 to finish", terminal)
	wantPassedOnWorker(t, c, run1, plan)
	if as := w.assignments(); len(as) != 1 {
		t.Fatalf("worker got %d assignments, want 1", len(as))
	} else {
		wantManifestJob(t, repo, as[0], c1, "echo c1")
	}
	if !gitOK(w.mirror, "cat-file", "-e", c1+"^{commit}") {
		t.Fatalf("the worker's mirror lacks %s", c1)
	}

	// c2: the hub offers its tips, the client uploads only the difference, and
	// the worker fetches only the difference too.
	s2, status := c.run(c2, "feature/slice", nil)
	if s2.Source != wire.SourcePending || !slices.Equal(s2.Have, []string{c1}) || status != http.StatusNoContent {
		t.Fatalf("submit %+v, upload %d: want pending, have [%s], 204", s2, status, c1)
	}
	if up := c.lastUpload.Load(); up*4 > fullUpload {
		t.Fatalf("incremental upload %d bytes vs full %d: --not have did not shrink it", up, fullUpload)
	}
	run2 := c.follow(s2.RunID, "run 2 to finish", terminal)
	at2 := wantPassedOnWorker(t, c, run2, plan)
	as := w.assignments()
	if len(as) != 2 {
		t.Fatalf("worker got %d assignments, want 2", len(as))
	}
	wantManifestJob(t, repo, as[1], c2, "echo c2")
	if as[1].LeaseID != at2.ID {
		t.Fatalf("lease %s is not attempt %s", as[1].LeaseID, at2.ID)
	}
	if inc, full := w.bundleSize(as[1].LeaseID), w.bundleSize(as[0].LeaseID); inc*4 > full {
		t.Fatalf("lease bundle %d bytes vs first %d: the worker did not fetch incrementally", inc, full)
	}
	if !gitOK(w.mirror, "cat-file", "-e", c2+"^{commit}") {
		t.Fatalf("the worker's mirror lacks %s", c2)
	}

	// The same commit again: a result-cache hit. No new attempt, no lease.
	s3, status := c.run(c2, "feature/slice", nil)
	if s3.Source != wire.SourceReady || status != 0 {
		t.Fatalf("resubmit %+v, upload %d: the hub holds the commit, no bundle is needed", s3, status)
	}
	run3 := c.follow(s3.RunID, "run 3 to finish", terminal)
	leg3 := c.leg(run3, "fast")
	if run3.State != wire.RunPassed || leg3.State != wire.LegPassed || leg3.Reason != wire.ReasonCached ||
		leg3.ResultAttemptID != at2.ID || len(leg3.Attempts) != 0 {
		t.Fatalf("cached run: run %s, leg %+v; want passed (cached) serving attempt %s with no attempt of its own", run3.State, leg3, at2.ID)
	}
	if got := c.readLog(run3.ID, "fast"); got != string(plan.Log) {
		t.Fatalf("the cached leg serves a %d-byte log, want the original %d bytes", len(got), len(plan.Log))
	}
	if arts := c.artifacts(run3.ID, "fast"); arts["out/report.txt"] != string(plan.Artifacts["out/report.txt"]) {
		t.Fatalf("the cached leg serves artifacts %v", arts)
	}
	if n := len(w.assignments()); n != 2 {
		t.Fatalf("worker got %d assignments after the cache hit, want still 2", n)
	}
	if hellos, _, fenced := w.counters(); hellos != 1 || fenced {
		t.Fatalf("worker hellos %d, fenced %t", hellos, fenced)
	}

	// Hygiene on both sides: no landing ref at the hub, no tx anchor at the client.
	if out := git(t, r.hubRepo(), "for-each-ref", "refs/ciproxy/incoming"); out != "" {
		t.Fatalf("hub left landing refs: %s", out)
	}
	if out := git(t, repo, "for-each-ref", "refs/ciproxy/tx"); out != "" {
		t.Fatalf("client left tx refs: %s", out)
	}

	// The durable state after reopening the file: 2 attempts in all, 3 passed runs.
	db := r.reopen()
	defer db.Close()
	attempts := 0
	for _, id := range []string{s1.RunID, s2.RunID, s3.RunID} {
		d, err := db.GetRun(context.Background(), id)
		if err != nil || d.Run.State != wire.RunPassed {
			t.Fatalf("reopened run %s: %v %+v", id, err, d.Run)
		}
		attempts += len(d.Attempts)
	}
	if attempts != 2 {
		t.Fatalf("store holds %d attempts, want 2", attempts)
	}
}

// ---- 2. a lost dispatch reply across a hub restart ------------------------------

// stuckReconcile is a hub that dies before the vendor answers its first
// Reconcile: the call hangs until the hub stops.
type stuckReconcile struct{ *mock.Provider }

func (stuckReconcile) Reconcile(ctx context.Context, _ provider.DispatchRequest) ([]provider.Handle, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// The plan's "fake vendor" is the in-process mock.Vendor in M1: there is no
// HTTP vendor adapter until M3. It accepts the dispatch, creates the build, and
// drops the reply (Script.DropReplies); the Vendor outlives the restart.
func TestSlice_LostDispatchReplyRestart_ExactlyOneBuild(t *testing.T) {
	vendor := mock.NewVendor(nil)
	vendor.SetDefault(mock.Script{DropReplies: 1, Log: []byte("vendor log line 1\nvendor log line 2\n"),
		Artifacts: []mock.File{{Name: "out/vendor.txt", Data: []byte("built by the vendor\n")}}})
	var stuck atomic.Bool
	stuck.Store(true)
	r := newRig(t, func() []provider.Provider {
		p := mock.New(mock.Config{
			Info: provider.Info{ID: "vendor-1", Type: "mock", Trust: provider.TrustHostedCI, Priority: 50,
				Ref: provider.RefReachable, Logs: provider.LogAfter},
			Status: provider.Status{Platforms: []provider.Platform{{OS: "linux", Arch: "amd64"}}}, Vendor: vendor})
		if stuck.Load() {
			return []provider.Provider{stuckReconcile{p}}
		}
		return []provider.Provider{p}
	})
	repo := newRepo(t)
	c := newClient(t, r, repo)
	c1 := commit(t, repo, map[string][]byte{".ciproxy.yaml": []byte(manifestFor("echo hosted"))})
	sub, status := c.run(c1, "feature/hosted", nil)
	if status != http.StatusNoContent {
		t.Fatalf("upload: %d", status)
	}

	// The attempt is committed dispatching, the vendor built once, and the reply
	// was lost: the hub holds no handle.
	run := c.follow(sub.RunID, "a dispatching attempt", func(run wire.Run) bool {
		return len(run.Legs) == 1 && len(run.Legs[0].Attempts) == 1
	})
	if at := run.Legs[0].Attempts[0]; at.State != wire.AttemptDispatching || at.ExternalID != "" || at.Provider != "vendor-1" {
		t.Fatalf("attempt before the restart: %+v", at)
	}
	eventually(t, "the vendor to have built", func() bool { return vendor.Builds() == 1 })

	stuck.Store(false)
	r.restart()

	run = c.follow(sub.RunID, "the run to finish after the restart", terminal)
	leg := c.leg(run, "fast")
	if run.State != wire.RunPassed || leg.State != wire.LegPassed || len(leg.Attempts) != 1 {
		t.Fatalf("run %s, leg %+v: want passed with one attempt", run.State, leg)
	}
	at := leg.Attempts[0]
	if at.State != wire.AttemptPassed || at.ExternalID != "mock-1" || at.Seq != 1 {
		t.Fatalf("attempt after the restart: %+v: want the first build adopted", at)
	}
	if got := c.readLog(run.ID, "fast"); got != "vendor log line 1\nvendor log line 2\n" {
		t.Fatalf("log %q", got)
	}
	if arts := c.artifacts(run.ID, "fast"); len(arts) != 1 || arts["out/vendor.txt"] != "built by the vendor\n" {
		t.Fatalf("artifacts %v", arts)
	}
	time.Sleep(300 * time.Millisecond) // a redispatch, if any, would land by now
	if n := vendor.Builds(); n != 1 {
		t.Fatalf("the vendor saw %d builds, want exactly 1", n)
	}
	db := r.reopen()
	defer db.Close()
	d, err := db.GetRun(context.Background(), sub.RunID)
	if err != nil || len(d.Attempts) != 1 || d.Attempts[0].State != wire.AttemptPassed {
		t.Fatalf("reopened store: %v attempts %+v", err, d.Attempts)
	}
}

// ---- 3. a hub restart in the middle of a lease ----------------------------------

func TestSlice_HubRestartMidLease(t *testing.T) {
	r := newRig(t, nil)
	repo := newRepo(t)
	c := newClient(t, r, repo)

	plan := defaultPlan()
	plan.Chunk = 150
	plan.DropAck = 5 // after the restart: the hub takes chunk 5, the worker never hears
	paused, resume, quit := make(chan struct{}), make(chan struct{}), make(chan struct{})
	plan.AfterPost = func(n int) {
		if n == 3 {
			close(paused)
			select {
			case <-resume:
			case <-quit:
			}
		}
	}
	w := startWorker(t, r, func(wire.Assignment) jobPlan { return plan })
	t.Cleanup(func() { close(quit) }) // runs before the worker's own cleanup

	c1 := commit(t, repo, map[string][]byte{".ciproxy.yaml": []byte(manifestFor("echo mid-lease"))})
	sub, status := c.run(c1, "feature/restart", nil)
	if status != http.StatusNoContent {
		t.Fatalf("upload: %d", status)
	}
	select {
	case <-paused:
	case <-time.After(waitLimit):
		t.Fatal("the worker never posted three chunks")
	}

	// Part of the log is committed and the leg is running when the hub goes down.
	run := c.follow(sub.RunID, "a running leg with part of its log", func(run wire.Run) bool {
		l := run.Legs[0]
		return l.State == wire.LegRunning && len(l.Attempts) == 1 && l.Attempts[0].LogBytes > 0
	})
	before := run.Legs[0].Attempts[0]
	if before.LogComplete || before.LogBytes >= int64(len(plan.Log)) {
		t.Fatalf("the attempt is already done before the restart: %+v", before)
	}
	epoch := c.workerEpoch()
	if epoch == 0 {
		t.Fatal("the hub holds no session for the worker")
	}

	began := time.Now()
	r.restart()
	if gap := time.Since(began); gap > 10*time.Second {
		t.Fatalf("restart took %s: the test must stay far inside the 45s fence", gap)
	}
	close(resume)

	run = c.follow(sub.RunID, "the run to finish after the restart", terminal)
	after := wantPassedOnWorker(t, c, run, plan) // one attempt, the log byte for byte
	if after.ID != before.ID {
		t.Fatalf("attempt %s after the restart, %s before", after.ID, before.ID)
	}
	if e := c.workerEpoch(); e != epoch {
		t.Fatalf("session epoch %d after the restart, %d before: epochs must be durable", e, epoch)
	}
	hellos, wrongOffsets, fenced := w.counters()
	if hellos != 1 || fenced {
		t.Fatalf("worker hellos %d, fenced %t: it must keep its session through a short restart", hellos, fenced)
	}
	if wrongOffsets == 0 {
		t.Fatal("the lost log acknowledgement never produced a 409 wrong_offset: the rewind path was not exercised")
	}
	if n := len(w.assignments()); n != 1 {
		t.Fatalf("worker got %d assignments, want 1: an acknowledged lease is never re-sent", n)
	}

	db := r.reopen()
	defer db.Close()
	d, err := db.GetRun(context.Background(), sub.RunID)
	if err != nil || len(d.Attempts) != 1 || d.Attempts[0].SessionEpoch != epoch || d.Attempts[0].State != wire.AttemptPassed {
		t.Fatalf("reopened store: %v attempts %+v", err, d.Attempts)
	}
}

// ---- 4. concurrent submissions of one commit -------------------------------------

func TestSlice_ConcurrentSubmissionsOfOneCommit(t *testing.T) {
	const n = 6
	r := newRig(t, nil)
	repo := newRepo(t)
	c := newClient(t, r, repo)
	big := make([]byte, 100<<10)
	rand.New(rand.NewSource(2)).Read(big)
	c0 := commit(t, repo, map[string][]byte{"big.bin": big, ".ciproxy.yaml": []byte(manifestFor("echo concurrent"))})
	const branch = "feature/concurrent"

	// The worker stays away until every submission has settled, so no run can
	// finish (and so escape supersede) while the others are still arriving.
	type outcome struct {
		sub    string
		resp   wire.SubmitResponse
		status int // upload status; 0 when the hub already held the commit
		err    error
	}
	out := make([]outcome, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			o := outcome{sub: newSubmissionID()}
			if o.resp, o.err = c.submit(o.sub, c0, branch, "fast"); o.err == nil && o.resp.Source == wire.SourcePending {
				o.status, o.err = c.upload(o.resp.RunID, c0, o.resp.Have)
			}
			out[i] = o
		}()
	}
	close(start)
	wg.Wait()

	var ids []string
	mix := map[string]int{}
	for _, o := range out {
		if o.err != nil {
			t.Fatalf("a client failed: %v", o.err)
		}
		mix[string(o.resp.Source)+"/"+http.StatusText(o.status)]++
		// 204 pinned; 409 stale: a newer run superseded this one before its bundle landed.
		if o.status != 0 && o.status != http.StatusNoContent && o.status != http.StatusConflict {
			t.Fatalf("upload answered %d, want 204 or 409 (never a 5xx)", o.status)
		}
		ids = append(ids, o.resp.RunID)
	}
	t.Logf("submit source / upload status: %v", mix)
	slices.Sort(ids)
	for i := 1; i < len(ids); i++ {
		if ids[i] == ids[i-1] {
			t.Fatalf("two submissions got run %s", ids[i])
		}
	}
	newest := ids[n-1]

	// Supersede by ID order: the newest run is the one active run, the others
	// are canceled (superseded) by a newer run, and nothing was leased.
	if got := len(c.runs()); got != n {
		t.Fatalf("hub lists %d runs, want %d", got, n)
	}
	for _, id := range ids {
		run := c.view(id)
		if id == newest {
			if run.State != wire.RunActive || run.SourceState != wire.SourceReady || len(run.Legs) != 1 ||
				run.Legs[0].State != wire.LegQueued || len(run.Legs[0].Attempts) != 0 {
				t.Fatalf("newest run %s: %+v: want active, ready, its leg queued", id, run)
			}
			continue
		}
		if run.State != wire.RunCanceled || run.CancelReason != wire.CancelSuperseded || run.SupersededBy <= id {
			t.Fatalf("run %s: state %s reason %q superseded_by %q: want canceled by a newer run", id, run.State, run.CancelReason, run.SupersededBy)
		}
		for _, l := range run.Legs {
			if l.State != wire.LegCanceled || l.Reason != wire.ReasonSuperseded || len(l.Attempts) != 0 {
				t.Fatalf("leg of superseded run %s: %+v", id, l)
			}
		}
	}

	// Now the worker comes: it must be offered exactly the newest run's lease.
	plan := defaultPlan()
	w := startWorker(t, r, func(wire.Assignment) jobPlan { return plan })
	final := c.follow(newest, "the newest run to finish", terminal)
	at := wantPassedOnWorker(t, c, final, plan)
	as := w.assignments()
	if len(as) != 1 || as[0].LeaseID != at.ID || as[0].Commit != c0 {
		t.Fatalf("worker assignments %+v: want exactly the newest run's lease %s", as, at.ID)
	}

	// Replaying a submission_id returns the original run and creates nothing.
	replay := out[n/2]
	again, err := c.submit(replay.sub, c0, branch, "fast")
	if err != nil || again.RunID != replay.resp.RunID {
		t.Fatalf("replay of %s: %+v %v, want the original run %s", replay.sub, again, err, replay.resp.RunID)
	}
	if got := len(c.runs()); got != n {
		t.Fatalf("hub lists %d runs after the replay, want %d", got, n)
	}
	if run := c.view(newest); run.State != wire.RunPassed {
		t.Fatalf("newest run after the replay: %s", run.State)
	}

	// The bare repository and the file agree, after reopening.
	db := r.reopen()
	defer db.Close()
	if out := git(t, r.hubRepo(), "fsck", "--strict", "--no-dangling"); strings.Contains(out, "error") {
		t.Fatalf("hub repository is inconsistent: %s", out)
	}
	if out := git(t, r.hubRepo(), "for-each-ref", "refs/ciproxy/incoming"); out != "" {
		t.Fatalf("hub left landing refs: %s", out)
	}
	pinned := 0
	for _, id := range ids {
		d, err := db.GetRun(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		// A run canceled while still pending never gets a bundle (409 stale), so
		// it has no pin; every pin there is points at the one commit.
		if ref := refValue(r.hubRepo(), "refs/ciproxy/runs/"+id); ref != "" {
			pinned++
			if ref != c0 {
				t.Fatalf("pin of run %s is %s, want %s", id, ref, c0)
			}
		} else if id == newest {
			t.Fatal("the newest run is not pinned")
		}
		if id != newest && (d.Run.State != wire.RunCanceled || len(d.Attempts) != 0) {
			t.Fatalf("reopened superseded run %s: %s with %d attempts", id, d.Run.State, len(d.Attempts))
		}
	}
	t.Logf("%d of %d runs hold a pin; the others were superseded before their bundle landed", pinned, n)
}
