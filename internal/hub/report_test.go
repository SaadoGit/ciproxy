package hub

import (
	"context"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// §7.2: commit statuses are reported "when --report or commit_status is set".
// A project's commit_status makes report a stored fact of each run it submits,
// so the outbox sees the run without reading config.
func TestSubmit_CommitStatusProjectStoresReport(t *testing.T) {
	h := newHarness(t)
	h.hosted("gha", 50, linux)
	h.cfg.Projects = map[string]config.Project{"example-app": {CommitStatus: config.CommitStatus{Provider: "gha"}}}
	h.start()
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main") // no --report
	if run := h.finished(r); run.State != wire.RunPassed {
		t.Fatalf("run: %s", run.State)
	}
	ctx := context.Background()
	d, err := h.db.GetRun(ctx, r)
	if err != nil || !d.Run.Flags.Report {
		t.Fatalf("run flags %+v, %v: report not stored", d.Run.Flags, err)
	}
	ps, err := h.db.PendingStatuses(ctx)
	if err != nil || len(ps) != 1 || ps[0].Leg.ID != d.Legs[0].ID || ps[0].Status != store.StatusSuccess {
		t.Fatalf("pending statuses %+v, %v", ps, err)
	}
}
