package hub

import (
	"net/http"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/power"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/mock"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

func addPlainWorker(h *harness, id string, prio int) *mock.Provider {
	p := mock.New(mock.Config{
		Info: provider.Info{
			ID: id, Type: config.TypeWorker, Trust: provider.TrustPrivateVM,
			Priority: prio, Ref: provider.RefNone, Logs: provider.LogPush,
		},
		Status: provider.Status{Platforms: []provider.Platform{{OS: "linux", Arch: "arm64"}}},
		Vendor: mock.NewVendor(h.clock.Now),
	})
	h.cfg.Providers = append(h.cfg.Providers, config.Provider{
		ID: id, Type: config.TypeWorker, Trust: manifest.TrustPrivateVM, Priority: prio,
	})
	h.provs = append(h.provs, p)
	return p
}

func TestProviderDisableRoutesAroundAndReenablesLive(t *testing.T) {
	h := newHarness(t)
	addPlainWorker(h, "w1", 100)
	addPlainWorker(h, "w2", 50)
	h.start()
	syncWorker(t, h, "w1", h.clock.Now())
	syncWorker(t, h, "w2", h.clock.Now())

	// Unknown provider -> 404.
	if code := h.call(http.MethodPost, "/v1/providers/missing/disabled", wire.ProviderDisabledRequest{Disabled: true}, nil); code != http.StatusNotFound {
		t.Fatalf("unknown provider status = %d, want 404", code)
	}

	// Disable w1: stays registered & healthy, but new runs route to w2.
	var ps wire.ProviderStatus
	if code := h.call(http.MethodPost, "/v1/providers/w1/disabled", wire.ProviderDisabledRequest{Disabled: true}, &ps); code != http.StatusOK || !ps.Disabled || !ps.Healthy {
		t.Fatalf("disable w1 = (%d, %+v), want 200 disabled+healthy", code, ps)
	}

	sha := h.commit(map[string]string{".ciproxy.yaml": armManifest})
	run1 := h.submit(sha, "fast", "main")
	h.until("run1 passed on w2", time.Second, func() bool {
		return h.run(run1).State == wire.RunPassed
	})
	if got := h.run(run1).Legs[0].Attempts[0].Provider; got != "w2" {
		t.Fatalf("run1 provider = %q, want w2 while w1 is disabled", got)
	}

	// Disable w2 as well, submit run2 (stays queued), then re-enable w1 -> run2 claims on w1 immediately.
	if code := h.call(http.MethodPost, "/v1/providers/w2/disabled", wire.ProviderDisabledRequest{Disabled: true}, &ps); code != http.StatusOK || !ps.Disabled {
		t.Fatalf("disable w2 = (%d, %+v), want 200 disabled", code, ps)
	}
	sha2 := h.commit(map[string]string{".ciproxy.yaml": armManifest, "trigger.txt": "2"})
	run2 := h.submit(sha2, "fast", "main")
	h.until("run2 queued while both disabled", 0, func() bool {
		r := h.run(run2)
		return len(r.Legs) == 1 && r.Legs[0].State == wire.LegQueued
	})

	// Re-enable w1 -> scheduler wakes and runs run2 on w1.
	ps = wire.ProviderStatus{}
	if code := h.call(http.MethodPost, "/v1/providers/w1/disabled", wire.ProviderDisabledRequest{Disabled: false}, &ps); code != http.StatusOK || ps.Disabled {
		t.Fatalf("enable w1 = (%d, %+v), want 200 enabled", code, ps)
	}
	h.until("run2 passed on w1 after re-enable", time.Second, func() bool {
		return h.run(run2).State == wire.RunPassed
	})
	if got := h.run(run2).Legs[0].Attempts[0].Provider; got != "w1" {
		t.Fatalf("run2 provider = %q, want w1 after re-enable", got)
	}
}

func TestProviderDisableDoesNotWakeSleepingPowerWorker(t *testing.T) {
	h := newHarness(t)
	ctrl := newFakePower(power.StateStopped)
	addWorkerWithPower(h, "vm-1", 110, ctrl, config.Power{
		Driver:      config.PowerDriverOCI,
		InstanceID:  "ocid1.instance.oc1.example.bbbb",
		IdleTimeout: config.Duration(15 * time.Minute),
		WakeTimeout: config.Duration(2 * time.Minute),
		Platforms:   []string{"linux/arm64"},
	})
	addPlainWorker(h, "fallback", 50)
	h.start()
	syncWorker(t, h, "fallback", h.clock.Now())
	h.until("vm-1 stopped", 0, func() bool {
		return h.hub.powerState("vm-1") == power.StateStopped
	})

	var ps wire.ProviderStatus
	if code := h.call(http.MethodPost, "/v1/providers/vm-1/disabled", wire.ProviderDisabledRequest{Disabled: true}, &ps); code != http.StatusOK || !ps.Disabled {
		t.Fatalf("disable vm-1 = (%d, %+v), want 200 disabled", code, ps)
	}

	sha := h.commit(map[string]string{".ciproxy.yaml": armManifest})
	runID := h.submit(sha, "fast", "main")
	h.until("run passed on fallback without waking vm-1", time.Second, func() bool {
		return h.run(runID).State == wire.RunPassed
	})
	if got := h.run(runID).Legs[0].Attempts[0].Provider; got != "fallback" {
		t.Fatalf("provider = %q, want fallback", got)
	}
	if wakes, _ := ctrl.counts(); wakes != 0 {
		t.Fatalf("disabled sleeping worker woke %d times, want 0", wakes)
	}
}
