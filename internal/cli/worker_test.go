package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/execjob"
	"github.com/SaadoGit/ciproxy/internal/fsstore"
	"github.com/SaadoGit/ciproxy/internal/hub"
	"github.com/SaadoGit/ciproxy/internal/provider/registry"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
	"github.com/SaadoGit/ciproxy/internal/workerd"
)

const workerTestToken = "worker-token-e2e"

// offsetClock is the hub's clock with a hand-advanced offset (so a lease's 60s
// expiry can be crossed at once) and its timers compressed 100×.
type offsetClock struct{ off atomic.Int64 }

func (c *offsetClock) Now() time.Time                         { return time.Now().Add(time.Duration(c.off.Load())) }
func (c *offsetClock) After(d time.Duration) <-chan time.Time { return time.After(d / 100) }
func (c *offsetClock) Advance(d time.Duration)                { c.off.Add(int64(d)) }

// startRealHub assembles the hub the way `ciproxy hub` does (registry.Build and
// hub.New over a real store, real HTTP on a loopback port) with one worker
// provider, mac-1, and points the client commands at it. It returns the hub's URL
// and its clock.
func startRealHub(t *testing.T) (string, *offsetClock) {
	t.Helper()
	home := t.TempDir()
	path := filepath.Join(home, "config.yaml")
	const yaml = `hub:
  clients: [{name: dev, token: "env:CIPROXY_TOKEN"}]
limits: {bundle_max_mb: 64, artifact_max_mb: 16}
providers:
  - {id: mac-1, type: worker, trust: local, priority: 100, token: "env:CIPROXY_WORKER_TOKEN"}
`
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CIPROXY_HOME", home)
	t.Setenv("CIPROXY_TOKEN", testToken)
	t.Setenv("CIPROXY_WORKER_TOKEN", workerTestToken)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(home, "ciproxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	files, err := fsstore.Open(home, fsstore.Options{ArtifactMaxBytes: 16 << 20})
	if err != nil {
		t.Fatal(err)
	}
	var self atomic.Pointer[hub.Hub]
	changed := func() {
		if h := self.Load(); h != nil {
			h.Changed()
		}
	}
	tokens := []string{testToken}
	clock := &offsetClock{}
	providers, workerServer, err := registry.BuildServer(registry.Deps{Config: cfg, Home: home, DB: db, Files: files,
		Redact: tokens, Changed: changed, Clock: clock.Now, Log: slog.New(slog.NewTextHandler(testLogWriter{t}, nil))})
	if err != nil {
		t.Fatal(err)
	}
	h, err := hub.New(hub.Options{Config: cfg, Home: home, DB: db, Files: files, Clients: []hub.Client{{Name: "dev", Token: testToken}}, Redact: tokens,
		Providers: providers, WorkerServer: workerServer, Clock: clock, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	self.Store(h)
	if err := h.Start(); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- h.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve: %v", err)
		}
		_ = h.Close()
		_ = files.Close()
		_ = db.Close()
	})
	url := "http://" + ln.Addr().String()
	t.Setenv("CIPROXY_HUB_URL", url)
	return url, clock
}

type testLogWriter struct{ t *testing.T }

func (l testLogWriter) Write(p []byte) (int, error) {
	l.t.Logf("%s", strings.TrimSpace(string(p)))
	return len(p), nil
}

// startWorkerCmd runs `ciproxy worker --config` on a worker-only config file
// that points at hubURL, until the test ends; at the end the worker must stop
// by itself with exit 0.
func startWorkerCmd(t *testing.T, hubURL string) {
	t.Helper()
	cfgHome := t.TempDir()
	// The test runs a job end to end, not backpressure: max_cpu and
	// min_free_mem_mb are set so a loaded or small host (a 3 GB Linux VM has
	// less than the 2048 MB default free) still accepts the lease.
	cfg := fmt.Sprintf("worker:\n  id: mac-1\n  hub: %q\n  token: \"env:CIPROXY_WORKER_TOKEN\"\n  slots: 1\n  work_dir: %q\n  max_cpu: 1.0\n  min_free_mem_mb: 1\n",
		hubURL, filepath.Join(cfgHome, "work"))
	path := filepath.Join(cfgHome, "config.yaml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var out, errOut syncBuffer
	exit := make(chan int, 1)
	go func() { exit <- workerWith(ctx, []string{"--config", path}, &out, &errOut) }()
	t.Cleanup(func() {
		cancel()
		select {
		case code := <-exit:
			if code != 0 {
				t.Errorf("worker exited %d: %s", code, errOut.String())
			}
		case <-time.After(30 * time.Second):
			t.Error("the worker did not stop on cancel")
		}
		if strings.Contains(out.String()+errOut.String(), workerTestToken) {
			t.Error("the worker printed its token")
		}
	})
}

// e2eManifest is a two-step job (the second writes an artifact) for the host.
func e2eManifest() string {
	osName, arch := execjob.HostPlatform()
	steps := `["echo step-one", "mkdir -p out && echo report-body > out/report.txt"]`
	if runtime.GOOS == "windows" {
		steps = `["Write-Output step-one", "New-Item -ItemType Directory -Force out | Out-Null; Set-Content out/report.txt report-body"]`
	}
	return fmt.Sprintf("version: 1\nproject: example-app\njobs:\n  build:\n    requires: {os: %s, arch: %s}\n    artifacts: [\"out/**\"]\n    run: %s\n",
		osName, arch, steps)
}

func TestWorkerCmd_RealHubRunsTwoStepJob(t *testing.T) {
	shell := map[bool]string{true: "pwsh", false: "bash"}[runtime.GOOS == "windows"]
	if _, err := exec.LookPath(shell); err != nil {
		t.Skipf("the default job shell %s of %s is not installed", shell, runtime.GOOS)
	}
	fastRetries(t)
	url, _ := startRealHub(t)
	startWorkerCmd(t, url)

	// A repository whose only commit was never pushed anywhere: the hub gets it as a bundle.
	repo := newRepo(t, e2eManifest())
	commit := git(t, repo, "rev-parse", "HEAD")
	dl := t.TempDir()
	code, out, errOut := invoke(func(a []string, o, e io.Writer) int {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		return runWith(ctx, a, o, e)
	}, "build", "--out", dl)
	if code != 0 {
		t.Fatalf("run exited %d\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
	if !strings.Contains(out, "step-one") {
		t.Errorf("the job's log did not reach the client: %q", out)
	}

	// The client routes serve the run, its log and its artifact.
	c, err := loadClient()
	if err != nil {
		t.Fatal(err)
	}
	st, err := c.status(context.Background())
	if err != nil || len(st.Runs) != 1 {
		t.Fatalf("status: %v %+v", err, st)
	}
	run := st.Runs[0]
	if run.State != wire.RunPassed || run.Commit != commit {
		t.Fatalf("run = %s at %s, want passed at %s", run.State, run.Commit, commit)
	}
	view, err := c.run(context.Background(), run.ID, -1)
	if err != nil || len(view.Legs) != 1 || view.Legs[0].State != wire.LegPassed {
		t.Fatalf("run view: %v %+v", err, view)
	}
	leg := view.Legs[0]
	attempt := resultAttempt(leg)
	if attempt == nil || attempt.Provider != "mac-1" || attempt.State != wire.AttemptPassed ||
		attempt.ArtifactsState != wire.ArtifactsComplete || !attempt.LogComplete {
		t.Fatalf("attempt = %+v", attempt)
	}
	var log []byte
	for off := int64(0); ; {
		ch, err := c.log(context.Background(), run.ID, "build", "", off, false)
		if err != nil {
			t.Fatal(err)
		}
		log, off = append(log, ch.Data...), ch.Next
		if ch.Complete {
			break
		}
	}
	if !strings.Contains(string(log), "step-one") {
		t.Errorf("log through the client route = %q", log)
	}
	list, err := c.artifacts(context.Background(), run.ID, "build")
	if err != nil || len(list.Artifacts) != 1 || list.Artifacts[0].Path != "out/report.txt" {
		t.Fatalf("artifacts: %v %+v", err, list)
	}
	var body bytes.Buffer
	if err := c.artifact(context.Background(), run.ID, "build", "out/report.txt", &body); err != nil ||
		strings.TrimSpace(body.String()) != "report-body" {
		t.Fatalf("artifact body %q: %v", body.String(), err)
	}
	if b, err := os.ReadFile(filepath.Join(dl, "build", "out", "report.txt")); err != nil || strings.TrimSpace(string(b)) != "report-body" {
		t.Errorf("downloaded artifact: %q %v", b, err)
	}
}

func TestWorkerCmd_Usage(t *testing.T) {
	t.Setenv("CIPROXY_HOME", t.TempDir())
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("hub:\n  clients: [{name: dev, token: \"env:CIPROXY_TOKEN\"}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CIPROXY_TOKEN", testToken)
	for name, args := range map[string][]string{
		"bad flag":         {"--nope"},
		"stray argument":   {"--config", cfg, "extra"},
		"missing config":   {"--config", filepath.Join(t.TempDir(), "none.yaml")},
		"no worker: block": {"--config", cfg},
	} {
		code, _, errOut := invoke(Worker, args...)
		if code != exitUsage {
			t.Errorf("%s: exit %d (stderr %q), want %d", name, code, errOut, exitUsage)
		}
	}
}

// spyTransport records the worker's syncs and answers the bundle route with a
// refusal, so that a job ends before any sync could list its lease.
type spyTransport struct {
	mu    sync.Mutex
	syncs []spySync
}

type spySync struct {
	lists    []string // lease IDs the request listed
	assigned []string // lease IDs the reply sent
}

func (s *spyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/bundle") {
		return &http.Response{StatusCode: http.StatusNotFound, Status: "404 Not Found", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: http.Header{"Content-Type": {"application/json"}}, Request: r,
			Body: io.NopCloser(strings.NewReader(`{"code":"not_found"}`))}, nil
	}
	if r.URL.Path != "/v1/worker/sync" {
		return http.DefaultTransport.RoundTrip(r)
	}
	var req wire.SyncRequest
	body, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(body, &req)
	r.Body = io.NopCloser(bytes.NewReader(body))
	var seen spySync
	for _, l := range req.Leases {
		seen.lists = append(seen.lists, l.ID)
	}
	s.mu.Lock()
	s.syncs = append(s.syncs, seen)
	i := len(s.syncs) - 1
	s.mu.Unlock()
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err != nil || resp.StatusCode != http.StatusOK {
		return resp, err
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var reply wire.SyncResponse
	_ = json.Unmarshal(data, &reply)
	s.mu.Lock()
	for _, a := range reply.Assign {
		s.syncs[i].assigned = append(s.syncs[i].assigned, a.LeaseID)
	}
	s.mu.Unlock()
	resp.Body = io.NopCloser(bytes.NewReader(data))
	return resp, nil
}

func (s *spyTransport) snapshot() []spySync {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.syncs)
}

// A job that ends before any sync listed its lease leaves the lease
// unacknowledged, and a real hub re-sends it at once, again and again, moving
// its expiry each time. The worker lists it once, the hub stops, and the
// attempt ends lost at expiry (§5.2 Reply, Lease).
func TestWorkerCmd_UnlistedLeaseIsAckedOnceThenExpiresIntoLost(t *testing.T) {
	url, clock := startRealHub(t)
	spy := &spyTransport{}
	ctx, cancel := context.WithCancel(context.Background())
	exited := make(chan error, 1)
	go func() {
		// The test is about the lease, not backpressure: MaxCPU 1 turns the CPU
		// check off, so a host loaded by a parallel test run still takes the job.
		exited <- workerd.Run(ctx, workerd.Options{Hub: url, Token: workerTestToken, ID: "mac-1", Slots: 1,
			WorkDir: t.TempDir(), MaxCPU: 1, MinFreeMemMB: 1, Version: "test", Logf: t.Logf,
			HTTP: &http.Client{Transport: spy}})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-exited; err != nil {
			t.Errorf("worker: %v", err)
		}
	})

	newRepo(t, e2eManifest())
	if code, out, errOut := invoke(func(a []string, o, e io.Writer) int { return runWith(context.Background(), a, o, e) }, "--detach", "build"); code != 0 {
		t.Fatalf("run --detach exited %d: %s %s", code, out, errOut)
	}
	var lease string
	listedAt := -1
	eventually(t, "the worker to list the lease the hub sent", func() bool {
		for i, s := range spy.snapshot() {
			if lease == "" && len(s.assigned) > 0 {
				lease = s.assigned[0]
			}
			if lease != "" && listedAt < 0 && slices.Contains(s.lists, lease) {
				listedAt = i
			}
		}
		return listedAt >= 0
	})
	// Held syncs make the later sync rate almost nil; the bug was ~9 syncs a second,
	// each answering the lease again.
	time.Sleep(1500 * time.Millisecond)
	syncs := spy.snapshot()
	listings := 0
	for i, s := range syncs {
		if slices.Contains(s.lists, lease) {
			listings++
		}
		if i > listedAt && slices.Contains(s.assigned, lease) {
			t.Errorf("sync %d: the hub sent the lease again after it was listed in sync %d", i, listedAt)
		}
	}
	if listings > 2 {
		t.Errorf("the lease was listed %d times, want once", listings)
	}
	if after := len(syncs) - 1 - listedAt; after > 3 {
		t.Errorf("%d syncs in 1.5s after the lease was acknowledged: the sync rate did not return to normal", after)
	}

	// 60s later the hub expires the lease: lost, with the retry rule of §4.2 to follow.
	clock.Advance(61 * time.Second)
	c, err := loadClient()
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the attempt to end lost", func() bool {
		st, err := c.status(context.Background())
		if err != nil || len(st.Runs) != 1 {
			return false
		}
		view, err := c.run(context.Background(), st.Runs[0].ID, -1)
		if err != nil || len(view.Legs) != 1 {
			return false
		}
		for _, a := range view.Legs[0].Attempts {
			if a.ID == lease {
				return a.State == wire.AttemptLost
			}
		}
		return false
	})
}
