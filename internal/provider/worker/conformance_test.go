package worker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/providertest"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// TestWorker_Conformance runs the providertest suite against the worker
// adapter. The "vendor" is SQLite plus a protocol-level fake worker that
// speaks HTTP to the Server.
//
// Two facts of the worker protocol need a mapping in this harness, both kept
// outside the adapter (DECISIONS in the U1.9 report):
//
//   - A worker build exists from the claim, which commits before the hub
//     calls Dispatch; the suite assumes Dispatch creates it. The harness
//     folds the scheduler's claim into Dispatch, so before it the attempt
//     does not exist (Reconcile finds nothing) and after it there is one.
//   - Dispatch and FetchArtifacts are local reads and writes that cannot
//     lose a reply or fail a download. DropNextDispatchReply and
//     FailNextDownloads inject those faults around the real calls, which
//     still run.
//
// Finish drives the fake worker through the real routes: the sync that
// delivers the lease, the sync that acknowledges it, a log, an artifact, and
// the result. Finish(canceled) is the hub's cancel reaching the worker in a
// sync reply and the worker posting the killed job's result.
func TestWorker_Conformance(t *testing.T) {
	e := newEnv(t, 2*time.Millisecond)
	w := e.worker(tokA, t0)
	w.hello()
	h := &harness{e: e, w: w}
	providertest.Run(t, providertest.Harness{
		New:                   h.newProvider,
		Request:               h.request,
		DropNextDispatchReply: func() { h.dropReply = true },
		Finish:                h.finish,
		FailNextDownloads:     func(n int) { h.failDownloads = n },
		Builds:                h.builds,
		Advance:               e.clk.Advance,
	})
}

type harness struct {
	e             *env
	w             *fakeWorker
	n             int
	req           provider.DispatchRequest
	dropReply     bool
	failDownloads int
}

func (h *harness) newProvider() provider.Provider {
	return &faultyAdapter{Adapter: h.e.adapter(provA), h: h}
}

// request submits a run with one queued leg and names the attempt the next
// Dispatch claims.
func (h *harness) request() provider.DispatchRequest {
	h.n++
	runID := fmt.Sprintf("conf%d", h.n)
	j := testJob()
	j.Artifacts = []string{"out/**"}
	h.e.submit(runID, j)
	h.req = provider.DispatchRequest{AttemptID: "a-" + runID, RunID: runID, Project: "example-app", Job: j,
		Platform: provider.Platform{OS: "linux", Arch: "arm64"}, Commit: commitSHA,
		CreatedAt: h.e.clk.Now(), Timeout: 30 * time.Minute}
	return h.req
}

// builds counts the attempts the leg of the latest request has.
func (h *harness) builds() int {
	d, err := h.e.db.GetRun(context.Background(), h.req.RunID)
	if err != nil {
		h.e.t.Fatal(err)
	}
	return len(d.Attempts)
}

func (h *harness) finish(phase provider.Phase) {
	t, w, id := h.e.t, h.w, h.req.AttemptID
	t.Helper()
	w.acquire(id)
	wantStatus(t, w.postLog(id, 0, "hello from the worker\n", true), http.StatusOK, "log")
	wantStatus(t, w.putArtifact(id, "out/app.txt", "built"), http.StatusNoContent, "artifact")
	res := result(id, wire.OutcomePassed, 0)
	switch phase {
	case provider.PhasePassed:
	case provider.PhaseFailed:
		res = result(id, wire.OutcomeFailed, 3)
	case provider.PhaseCanceled:
		ok(t, h.e.db.RequestAttemptCancel(context.Background(), id, h.e.clk.Now()))
		if rep := w.sync(running(id)...); len(rep.Cancel) != 1 || rep.Cancel[0] != id {
			t.Fatalf("cancel did not reach the worker: %+v", rep)
		}
		res = result(id, wire.OutcomeFailed, 137) // the worker killed the job's tree
	default:
		t.Fatalf("harness cannot finish in phase %q", phase)
	}
	wantStatus(t, w.postResult(id, res), http.StatusOK, "result")
}

// faultyAdapter is the real adapter with the scheduler's claim folded into
// Dispatch and the two injected faults.
type faultyAdapter struct {
	*Adapter
	h *harness
}

func (p *faultyAdapter) Dispatch(ctx context.Context, req provider.DispatchRequest) (provider.Handle, error) {
	e := p.h.e
	now := e.clk.Now()
	_, err := e.db.ClaimLeg(ctx, store.Claim{LegID: legOf(req.RunID), AttemptID: req.AttemptID, ProviderID: provA,
		Platform: "linux/arm64", Capacity: 100, LeaseExpiresAt: now.Add(wire.LeaseExpiry), Now: now})
	if err != nil {
		return provider.Handle{}, err
	}
	hd, err := p.Adapter.Dispatch(ctx, req)
	if p.h.dropReply {
		p.h.dropReply = false
		return provider.Handle{}, errors.New("conformance: the dispatch reply was lost")
	}
	if err == nil { // the attempt runner persists the handle
		err = e.db.MarkDispatched(ctx, req.AttemptID, store.Dispatched{ExternalID: hd.ExternalID}, now)
	}
	return hd, err
}

func (p *faultyAdapter) FetchArtifacts(ctx context.Context, h provider.Handle, dir string) ([]provider.Artifact, error) {
	if p.h.failDownloads > 0 {
		p.h.failDownloads--
		return nil, errors.New("conformance: injected download failure")
	}
	return p.Adapter.FetchArtifacts(ctx, h, dir)
}
