package hub

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/power"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/mock"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

type fakePowerCtrl struct {
	mu         sync.Mutex
	driver     string
	state      power.State
	wakes      int
	sleeps     int
	wakeErr    error
	sleepErr   error
	blockWake  chan struct{} // when non-nil, Wake blocks until closed
	blockSleep chan struct{} // when non-nil, Sleep blocks until closed
	onSleepHit chan struct{} // closed on first Sleep entry when non-nil
	onWakeHit  chan struct{} // signaled on Wake
}

func newFakePower(state power.State) *fakePowerCtrl {
	return &fakePowerCtrl{driver: "oci", state: state, onWakeHit: make(chan struct{}, 8)}
}

func (f *fakePowerCtrl) Driver() string { return f.driver }

func (f *fakePowerCtrl) Wake(ctx context.Context) error {
	f.mu.Lock()
	f.wakes++
	blk := f.blockWake
	f.mu.Unlock()
	select {
	case f.onWakeHit <- struct{}{}:
	default:
	}
	if blk != nil {
		select {
		case <-blk:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	err := f.wakeErr
	if err == nil {
		f.state = power.StateRunning
	}
	return err
}

func (f *fakePowerCtrl) Sleep(ctx context.Context) error {
	f.mu.Lock()
	f.sleeps++
	blk := f.blockSleep
	hit := f.onSleepHit
	f.onSleepHit = nil
	f.mu.Unlock()
	if hit != nil {
		close(hit)
	}
	if blk != nil {
		select {
		case <-blk:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sleepErr != nil {
		return f.sleepErr
	}
	f.state = power.StateStopped
	return nil
}

func (f *fakePowerCtrl) State(ctx context.Context) (power.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state, nil
}

func (f *fakePowerCtrl) counts() (wakes, sleeps int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.wakes, f.sleeps
}

func addWorkerWithPower(h *harness, id string, prio int, ctrl *fakePowerCtrl, pw config.Power) *mock.Provider {
	p := mock.New(mock.Config{
		Info: provider.Info{
			ID: id, Type: config.TypeWorker, Trust: provider.TrustPrivateVM,
			Priority: prio, Ref: provider.RefNone, Logs: provider.LogPush,
		},
		Status: provider.Status{Platforms: []provider.Platform{{OS: "linux", Arch: "arm64"}}},
		Vendor: mock.NewVendor(h.clock.Now),
	})
	h.cfg.Providers = append(h.cfg.Providers, config.Provider{
		ID: id, Type: config.TypeWorker, Trust: manifest.TrustPrivateVM, Priority: prio, Power: &pw,
	})
	h.provs = append(h.provs, p)
	if h.power == nil {
		h.power = map[string]power.Controller{}
	}
	h.power[id] = ctrl
	return p
}

func syncWorker(t *testing.T, h *harness, id string, at time.Time) {
	t.Helper()
	ctx := context.Background()
	w, err := h.db.WorkerHello(ctx, store.Hello{
		ProviderID: id,
		BootID:     "boot-1",
		Version:    "v0.2.0",
		Caps:       wire.WorkerCaps{OS: "linux", Arch: "arm64", Slots: 2},
		Load:       wire.WorkerLoad{CPU: 0.1, MemFreeMB: 8192, DiskFreeMB: 40000, Accepting: true},
		Now:        at,
	})
	if err != nil {
		t.Fatalf("WorkerHello(%s): %v", id, err)
	}
	if err := h.db.RecordWorkerSync(ctx, store.WorkerSync{
		ProviderID: id,
		Epoch:      w.SessionEpoch,
		Version:    "v0.2.0",
		Caps:       wire.WorkerCaps{OS: "linux", Arch: "arm64", Slots: 2},
		Load:       wire.WorkerLoad{CPU: 0.1, MemFreeMB: 8192, DiskFreeMB: 40000, Accepting: true},
		Now:        at,
	}); err != nil {
		t.Fatalf("RecordWorkerSync(%s): %v", id, err)
	}
	h.hub.Changed()
}

const armManifest = "version: 1\nproject: example-app\njobs:\n  fast:\n    requires: {os: linux, arch: arm64}\n    run: [\"make test\"]\n"

func TestPowerWakeSyncClaimAndIdleSleep(t *testing.T) {
	h := newHarness(t)
	ctrl := newFakePower(power.StateStopped)
	addWorkerWithPower(h, "vm-1", 110, ctrl, config.Power{
		Driver:      config.PowerDriverOCI,
		InstanceID:  "ocid1.instance.oc1.example.aaaa",
		IdleTimeout: config.Duration(5 * time.Minute),
		WakeTimeout: config.Duration(2 * time.Minute),
		Platforms:   []string{"linux/arm64"},
	})
	h.start()

	// Wait for initial State() check to report stopped.
	h.until("initial stopped state", 0, func() bool {
		return h.hub.powerState("vm-1") == power.StateStopped
	})

	// Submit a job requiring linux/arm64 while vm-1 is stopped.
	sha := h.commit(map[string]string{".ciproxy.yaml": armManifest})
	runID := h.submit(sha, "fast", "main")

	// Hub should call Wake automatically without claiming yet.
	select {
	case <-ctrl.onWakeHit:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Wake")
	}
	if w, s := ctrl.counts(); w != 1 || s != 0 {
		t.Fatalf("counts after submit = (%d wakes, %d sleeps), want (1, 0)", w, s)
	}
	if r := h.run(runID); r.Legs[0].State != wire.LegQueued {
		t.Fatalf("leg state before worker sync = %s, want queued", r.Legs[0].State)
	}

	// Simulate the booted VM's worker syncing with the hub.
	h.clock.Advance(15 * time.Second)
	syncWorker(t, h, "vm-1", h.clock.Now())

	// Leg should now be claimed on vm-1 and pass (mock worker completes immediately).
	h.until("run passed on vm-1", time.Second, func() bool {
		return h.run(runID).State == wire.RunPassed
	})
	if got := h.run(runID).Legs[0].Attempts[0].Provider; got != "vm-1" {
		t.Fatalf("provider = %q, want vm-1", got)
	}

	// Keep the worker heartbeating while idle until idle_timeout (5m) elapses -> hub sleeps it.
	for i := 0; i < 20; i++ {
		h.clock.Advance(20 * time.Second)
		syncWorker(t, h, "vm-1", h.clock.Now())
		settle()
		if _, s := ctrl.counts(); s > 0 {
			break
		}
	}
	if w, s := ctrl.counts(); s != 1 {
		h.hub.powerMu.Lock()
		rt := *h.hub.power["vm-1"]
		h.hub.powerMu.Unlock()
		counts, _ := h.db.LiveAttemptCounts(context.Background())
		t.Fatalf("after idle loop: wakes=%d sleeps=%d state=%s inFlight=%v idleSince=%v now=%v live=%d",
			w, s, rt.state, rt.inFlight, rt.idleSince, h.clock.Now(), counts["vm-1"])
	}
	h.until("vm-1 auto-sleep after idle_timeout", 0, func() bool {
		_, s := ctrl.counts()
		return s == 1 && h.hub.powerState("vm-1") == power.StateStopped
	})
}

func TestPowerWakeTimeoutFallsBack(t *testing.T) {
	h := newHarness(t)
	ctrl := newFakePower(power.StateStopped)
	addWorkerWithPower(h, "vm-1", 110, ctrl, config.Power{
		Driver:      config.PowerDriverOCI,
		InstanceID:  "ocid1.instance.oc1.example.aaaa",
		IdleTimeout: config.Duration(10 * time.Minute),
		WakeTimeout: config.Duration(1 * time.Minute),
		Platforms:   []string{"linux/arm64"},
	})
	// Backup awake worker with lower priority (no remote push needed).
	backup := mock.New(mock.Config{
		Info: provider.Info{
			ID: "backup", Type: config.TypeWorker, Trust: provider.TrustPrivateVM,
			Priority: 50, Ref: provider.RefNone, Logs: provider.LogPush,
		},
		Status: provider.Status{Platforms: []provider.Platform{{OS: "linux", Arch: "arm64"}}},
		Vendor: mock.NewVendor(h.clock.Now),
	})
	h.cfg.Providers = append(h.cfg.Providers, config.Provider{
		ID: "backup", Type: config.TypeWorker, Trust: manifest.TrustPrivateVM, Priority: 50,
	})
	h.provs = append(h.provs, backup)
	h.start()
	syncWorker(t, h, "backup", h.clock.Now())

	sha := h.commit(map[string]string{".ciproxy.yaml": armManifest})
	runID := h.submit(sha, "fast", "main")

	select {
	case <-ctrl.onWakeHit:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Wake")
	}

	// Worker vm-1 never syncs; keep backup fresh while advancing past wake_timeout -> vm-1 cools down and leg falls back to backup.
	for i := 0; i < 6; i++ {
		h.clock.Advance(15 * time.Second)
		syncWorker(t, h, "backup", h.clock.Now())
		if h.run(runID).State == wire.RunPassed {
			break
		}
		settle()
	}
	h.until("fallback run passed on backup", time.Second, func() bool {
		return h.run(runID).State == wire.RunPassed
	})
	if got := h.run(runID).Legs[0].Attempts[0].Provider; got != "backup" {
		t.Fatalf("fallback provider = %q, want backup", got)
	}
}

func TestPowerWakeDuringSleepQueuesAndManualAPI(t *testing.T) {
	h := newHarness(t)
	ctrl := newFakePower(power.StateRunning)
	blockSleep := make(chan struct{})
	sleepHit := make(chan struct{})
	ctrl.blockSleep = blockSleep
	ctrl.onSleepHit = sleepHit
	addWorkerWithPower(h, "vm-1", 110, ctrl, config.Power{
		Driver:      config.PowerDriverOCI,
		InstanceID:  "ocid1.instance.oc1.example.aaaa",
		IdleTimeout: config.Duration(15 * time.Minute),
		WakeTimeout: config.Duration(2 * time.Minute),
		Platforms:   []string{"linux/arm64"},
	})
	h.start()
	syncWorker(t, h, "vm-1", h.clock.Now())
	h.until("vm-1 running", 0, func() bool {
		return h.hub.powerState("vm-1") == power.StateRunning
	})

	// Manual sleep via HTTP API.
	var ps wire.ProviderStatus
	status := h.call(http.MethodPost, "/v1/providers/vm-1/power", wire.PowerRequest{Action: "sleep"}, &ps)
	if status != http.StatusOK || ps.Power == nil || ps.Power.State != string(power.StateStopping) {
		t.Fatalf("sleep API = (%d, %+v), want 200 stopping", status, ps.Power)
	}
	<-sleepHit

	// Submit a job while Sleep is in flight: must NOT claim vm-1 while stopping, must queue wakePending.
	sha := h.commit(map[string]string{".ciproxy.yaml": armManifest})
	runID := h.submit(sha, "fast", "main")

	h.until("wakePending queued while stopping", 0, func() bool {
		h.hub.powerMu.Lock()
		defer h.hub.powerMu.Unlock()
		return h.hub.power["vm-1"].wakePending
	})
	if r := h.run(runID); r.Legs[0].State != wire.LegQueued {
		t.Fatalf("leg claimed while stopping: %s", r.Legs[0].State)
	}

	// Unblock Sleep -> Wake must fire automatically right after.
	close(blockSleep)
	select {
	case <-ctrl.onWakeHit:
	case <-time.After(3 * time.Second):
		t.Fatal("wakePending did not fire after Sleep finished")
	}

	// Worker syncs after wake -> leg claims and passes.
	h.clock.Advance(10 * time.Second)
	syncWorker(t, h, "vm-1", h.clock.Now())
	h.until("run passed after wake-after-sleep", time.Second, func() bool {
		return h.run(runID).State == wire.RunPassed
	})
}
