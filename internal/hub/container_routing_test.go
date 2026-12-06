package hub

import (
	"context"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/power"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/mock"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// R6-7 routing: docker_only workers take only container jobs, and a
// container job with fallback: native also runs on a worker without Docker.

const (
	nativeJobManifest = "version: 1\nproject: example-app\njobs:\n  fast:\n    run: [\"make test\"]\n"
	strictContainer   = "version: 1\nproject: example-app\njobs:\n  fast:\n    container: {image: example/build:1}\n    run: [\"make test\"]\n"
	fallbackContainer = "version: 1\nproject: example-app\njobs:\n  fast:\n    container: {image: example/build:1, fallback: native}\n    run: [\"make test\"]\n"
)

// ctrWorker adds a worker provider; hello makes it a candidate once started.
func ctrWorker(h *harness, id string, priority int) {
	h.add(mock.New(mock.Config{Info: provider.Info{ID: id, Type: "mock", Trust: provider.TrustLocal, Priority: priority,
		Ref: provider.RefNone, Logs: provider.LogPush}, Vendor: mock.NewVendor(h.clock.Now)}))
}

func ctrHello(t *testing.T, h *harness, id string, caps wire.WorkerCaps, accepting bool) {
	t.Helper()
	caps.OS, caps.Arch, caps.Slots = "linux", "amd64", 1
	if _, err := h.db.WorkerHello(context.Background(), store.Hello{ProviderID: id, BootID: "boot-1",
		Caps: caps, Load: wire.WorkerLoad{Accepting: accepting}, Now: h.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	h.hub.Changed()
}

// ctrPair starts a hub with a preferred docker_only worker and a lower-priority
// worker without Docker.
func ctrPair(t *testing.T, dockerAccepting bool) *harness {
	h := newHarness(t)
	ctrWorker(h, "docker-1", 200)
	ctrWorker(h, "native-1", 100)
	h.start()
	ctrHello(t, h, "docker-1", wire.WorkerCaps{Docker: true, DockerOnly: true}, dockerAccepting)
	ctrHello(t, h, "native-1", wire.WorkerCaps{}, true)
	return h
}

func ctrRunOn(t *testing.T, h *harness, manifestYAML string) string {
	t.Helper()
	runID := h.submit(h.commit(map[string]string{".ciproxy.yaml": manifestYAML}), "fast", "main")
	h.until("run passed", time.Second, func() bool { return h.run(runID).State == wire.RunPassed })
	return h.run(runID).Legs[0].Attempts[0].Provider
}

func TestContainerRouting_NativeJobNeverReachesDockerOnly(t *testing.T) {
	h := ctrPair(t, true)
	if got := ctrRunOn(t, h, nativeJobManifest); got != "native-1" {
		t.Fatalf("native job ran on %q, want native-1 (docker-1 has priority 200 but is docker_only)", got)
	}
}

func TestContainerRouting_NativeJobStaysQueuedWithOnlyDockerOnly(t *testing.T) {
	h := newHarness(t)
	ctrWorker(h, "docker-1", 200)
	h.start()
	ctrHello(t, h, "docker-1", wire.WorkerCaps{Docker: true, DockerOnly: true}, true)
	runID := h.submit(h.commit(map[string]string{".ciproxy.yaml": nativeJobManifest}), "fast", "main")
	settle()
	if l := h.leg(runID, "fast"); l.State != wire.LegQueued || len(l.Attempts) != 0 {
		t.Fatalf("leg = %s with %d attempts, want queued with none", l.State, len(l.Attempts))
	}
}

func TestContainerRouting_FallbackNativePrefersDockerWorker(t *testing.T) {
	h := ctrPair(t, true)
	if got := ctrRunOn(t, h, fallbackContainer); got != "docker-1" {
		t.Fatalf("fallback: native container job ran on %q, want docker-1", got)
	}
}

func TestContainerRouting_FallbackNativeFallsBackWhenDockerWorkerUnavailable(t *testing.T) {
	h := ctrPair(t, false) // docker-1 is not accepting work
	if got := ctrRunOn(t, h, fallbackContainer); got != "native-1" {
		t.Fatalf("fallback: native container job ran on %q, want native-1", got)
	}
}

func TestContainerRouting_StrictContainerNeverReachesNonDockerWorker(t *testing.T) {
	// Docker worker present and free: the strict job goes there.
	h := ctrPair(t, true)
	if got := ctrRunOn(t, h, strictContainer); got != "docker-1" {
		t.Fatalf("strict container job ran on %q, want docker-1", got)
	}

	// Docker worker unavailable: the strict job waits, it does not run on native-1.
	h = ctrPair(t, false)
	runID := h.submit(h.commit(map[string]string{".ciproxy.yaml": strictContainer}), "fast", "main")
	settle()
	if l := h.leg(runID, "fast"); l.State != wire.LegQueued || len(l.Attempts) != 0 {
		t.Fatalf("leg = %s with %d attempts, want queued with none (native-1 has no docker)", l.State, len(l.Attempts))
	}
}

func TestContainerRouting_SleepingDockerOnlyWorkerWakesOnlyForContainerJobs(t *testing.T) {
	h := newHarness(t)
	ctrl := newFakePower(power.StateStopped)
	addWorkerWithPower(h, "vm-1", 110, ctrl, config.Power{
		Driver:      config.PowerDriverOCI,
		InstanceID:  "ocid1.instance.oc1.example.aaaa",
		IdleTimeout: config.Duration(5 * time.Minute),
		WakeTimeout: config.Duration(2 * time.Minute),
		Platforms:   []string{"linux/arm64"},
		Docker:      true, // config.Load implies it from docker_only
		DockerOnly:  true,
	})
	h.start()
	h.until("initial stopped state", 0, func() bool { return h.hub.powerState("vm-1") == power.StateStopped })

	// A native job must not wake the docker_only worker.
	nativeRun := h.submit(h.commit(map[string]string{".ciproxy.yaml": "version: 1\nproject: example-app\njobs:\n  fast:\n    requires: {os: linux, arch: arm64}\n    run: [\"make test\"]\n"}), "fast", "main")
	settle()
	select {
	case <-ctrl.onWakeHit:
		t.Fatal("docker_only worker was woken for a native-only job")
	default:
	}
	if w, _ := ctrl.counts(); w != 0 {
		t.Fatalf("wakes after native job = %d, want 0", w)
	}
	if l := h.leg(nativeRun, "fast"); l.State != wire.LegQueued || len(l.Attempts) != 0 {
		t.Fatalf("native leg = %s with %d attempts, want queued with none", l.State, len(l.Attempts))
	}

	// A container job wakes it.
	containerManifest := "version: 1\nproject: example-app\njobs:\n  fast:\n    requires: {os: linux, arch: arm64}\n    container: {image: example/build:1}\n    run: [\"make test\"]\n"
	h.submit(h.commit(map[string]string{".ciproxy.yaml": containerManifest}), "fast", "main")
	select {
	case <-ctrl.onWakeHit:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Wake for a container job")
	}
	if w, _ := ctrl.counts(); w != 1 {
		t.Fatalf("wakes after container job = %d, want 1", w)
	}
}

// R6-9: a Windows worker with a Linux Docker daemon runs linux/amd64
// container legs on that platform, and native linux legs never reach it.
func TestContainerRouting_DaemonPlatformOfWindowsWorker(t *testing.T) {
	hello := func(t *testing.T, h *harness) {
		t.Helper()
		caps := wire.WorkerCaps{OS: "windows", Arch: "amd64", Docker: true, ContainerPlatform: "linux/amd64", Slots: 1}
		if _, err := h.db.WorkerHello(context.Background(), store.Hello{ProviderID: "win-1", BootID: "boot-1",
			Caps: caps, Load: wire.WorkerLoad{Accepting: true}, Now: h.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		h.hub.Changed()
	}
	linuxContainer := "version: 1\nproject: example-app\njobs:\n  fast:\n    requires: {os: linux, arch: amd64}\n    container: {image: example/build:1}\n    run: [\"make test\"]\n"
	linuxNative := "version: 1\nproject: example-app\njobs:\n  fast:\n    requires: {os: linux, arch: amd64}\n    run: [\"make test\"]\n"

	h := newHarness(t)
	ctrWorker(h, "win-1", 50)
	h.start()
	hello(t, h)
	runID := h.submit(h.commit(map[string]string{".ciproxy.yaml": linuxContainer}), "fast", "main")
	h.until("run passed", time.Second, func() bool { return h.run(runID).State == wire.RunPassed })
	a := h.run(runID).Legs[0].Attempts[0]
	if a.Provider != "win-1" || a.Platform != "linux/amd64" {
		t.Fatalf("attempt on %s as %s, want win-1 as linux/amd64", a.Provider, a.Platform)
	}
	var st wire.Status
	if code := h.call("GET", "/v1/status", nil, &st); code != 200 {
		t.Fatalf("GET status: %d", code)
	}
	var shown []string
	for _, p := range st.Providers {
		if p.ID == "win-1" {
			shown = p.Platforms
		}
	}
	if len(shown) != 2 || shown[0] != "windows/amd64" || shown[1] != "linux/amd64" {
		t.Fatalf("status platforms = %v, want [windows/amd64 linux/amd64]", shown)
	}

	h = newHarness(t)
	ctrWorker(h, "win-1", 50)
	h.start()
	hello(t, h)
	runID = h.submit(h.commit(map[string]string{".ciproxy.yaml": linuxNative}), "fast", "main")
	settle()
	if l := h.leg(runID, "fast"); l.State != wire.LegQueued || len(l.Attempts) != 0 {
		t.Fatalf("native linux leg = %s with %d attempts, want queued with none", l.State, len(l.Attempts))
	}
}
