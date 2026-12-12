package hub

import (
	"net/http"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/mock"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

const shardManifest = `version: 1
project: example-app
jobs:
  test: {shards: 3, run: [test]}
  publish: {after: [test], run: [publish]}
`

// Each worker offers two slots. Ordinary priority would fill both on a first.
func shardWorkers(t *testing.T, ids ...string) (*harness, []*mock.Vendor) {
	t.Helper()
	h := newHarness(t)
	var vendors []*mock.Vendor
	for i, id := range ids {
		v := mock.NewVendor(h.clock.Now)
		v.SetDefault(mock.Script{Duration: 5 * time.Second})
		h.add(mock.New(mock.Config{Info: provider.Info{ID: id, Type: "mock", Trust: provider.TrustLocal, Priority: 100 - i, Ref: provider.RefNone, Logs: provider.LogPush}, Vendor: v}))
		vendors = append(vendors, v)
	}
	h.start()
	for _, id := range ids {
		syncWorker(t, h, id, h.clock.Now())
	}
	return h, vendors
}

func TestHubShardSpreadAndRestart(t *testing.T) {
	h, _ := shardWorkers(t, "a", "b", "c")
	commit := h.commit(map[string]string{".ciproxy.yaml": shardManifest})
	id := h.submit(commit, "publish", "one")
	h.until("all shards dispatched", 0, func() bool {
		a := h.attempts(id)
		return len(a) == 3 && a[0].ExternalID != "" && a[1].ExternalID != "" && a[2].ExternalID != ""
	})
	seen := map[string]bool{}
	for _, a := range h.attempts(id) {
		seen[a.ProviderID] = true
	}
	if len(seen) != 3 {
		t.Fatalf("worker assignments %v", seen)
	}
	if len(h.leg(id, "publish").Attempts) != 0 {
		t.Fatal("published before tests finished")
	}
	h.restart()
	if run := h.finished(id); run.State != wire.RunPassed || len(run.Legs) != 4 || len(h.attempts(id)) != 4 {
		t.Fatalf("run after restart: %+v", run)
	}
	cached := h.submit(commit, "publish", "two")
	if r := h.finished(cached); r.State != wire.RunPassed || len(h.attempts(cached)) != 0 {
		t.Fatalf("expected four cached results: %+v", r)
	}
}

func TestHubShardFailureBlocksDependent(t *testing.T) {
	h, vs := shardWorkers(t, "a", "b")
	for _, v := range vs {
		v.SetJob("test--2-of-3", mock.Script{Phase: provider.PhaseFailed, Duration: 5 * time.Second})
	}
	id := h.submit(h.commit(map[string]string{".ciproxy.yaml": shardManifest}), "publish", "one")
	if r := h.finished(id); r.State != wire.RunFailed || len(h.attempts(id)) != 3 || h.leg(id, "publish").State != wire.LegSkipped {
		t.Fatalf("unexpected results: %+v", r)
	}
}

func TestHubShardLostAndCancel(t *testing.T) {
	h, vs := shardWorkers(t, "a", "b")
	for _, v := range vs {
		v.SetDefault(mock.Script{Duration: time.Hour})
	}
	id := h.submit(h.commit(map[string]string{".ciproxy.yaml": shardManifest}), "test", "one")
	h.until("shards claimed", 0, func() bool { return len(h.attempts(id)) == 3 })
	h.clock.Advance(wire.LeaseExpiry)
	h.until("lost leases", 0, func() bool {
		for _, a := range h.attempts(id) {
			if a.State != wire.AttemptLost {
				return false
			}
		}
		return true
	})
	for _, name := range []string{"a", "b"} {
		syncWorker(t, h, name, h.clock.Now())
	}
	h.until("shards reassigned", 0, func() bool { return len(h.attempts(id)) == 6 })
	for _, l := range h.run(id).Legs {
		if len(l.Attempts) != 2 || l.Attempts[0].Provider == l.Attempts[1].Provider {
			t.Fatalf("failed to move lost shard: %+v", l)
		}
	}
	if code := h.call("POST", "/v1/runs/"+id+"/cancel", nil, nil); code != http.StatusOK {
		t.Fatalf("cancel: %d", code)
	}
	if r := h.run(id); r.State != wire.RunCanceled {
		t.Fatal(r.State)
	}
}
