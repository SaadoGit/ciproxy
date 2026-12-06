package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/fsstore"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/power"
	"github.com/SaadoGit/ciproxy/internal/provider/mock"
	"github.com/SaadoGit/ciproxy/internal/provider/worker"
	"github.com/SaadoGit/ciproxy/internal/router"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// startWithWorkerServer boots a harness wired with a real worker.Server and an
// optional PowerFactory so POST/DELETE /v1/providers and /v1/worker-binary can
// be exercised end-to-end.
func startWithWorkerServer(t *testing.T, h *harness, powerFactory func(id string, pw config.Power) (power.Controller, error)) *worker.Server {
	t.Helper()
	db, err := store.Open(filepath.Join(h.home, "ciproxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	files, err := fsstore.Open(h.home, fsstore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var self atomic.Pointer[Hub]
	ws := worker.NewServer(worker.Options{
		DB:        db,
		Files:     files,
		ReposDir:  filepath.Join(h.home, "repos"),
		Tokens:    map[string]string{},
		Secret:    func(string) (string, error) { return "", errors.New("no secrets") },
		Retention: h.cfg.Retention,
		Clock:     h.clock.Now,
		Hold:      50 * time.Millisecond,
		Changed: func() {
			if hb := self.Load(); hb != nil {
				hb.Changed()
			}
		},
	})
	hb, err := New(Options{
		Config:       h.cfg,
		Home:         h.home,
		DB:           db,
		Files:        files,
		Clients:      h.clients,
		Redact:       h.redact,
		Providers:    h.provs,
		Power:        h.power,
		PowerFactory: powerFactory,
		WorkerServer: ws,
		Clock:        h.clock,
		Logf:         t.Logf,
		StatusAPI:    h.testStatusAPI(),
	})
	if err != nil {
		t.Fatal(err)
	}
	self.Store(hb)
	if err := hb.Start(); err != nil {
		t.Fatal(err)
	}
	h.db, h.files, h.hub = db, files, hb
	h.srv = httptest.NewUnstartedServer(hb.Handler())
	h.srv.Config.BaseContext = func(net.Listener) context.Context { return hb.ctx }
	h.srv.Start()
	return ws
}

func doBearer(t *testing.T, method, url, token string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, data
}

func TestDynamicProviderLiveRegisterRunRestartAndDelete(t *testing.T) {
	h := newHarness(t)
	h.hosted("static-1", 50, linux)
	startWithWorkerServer(t, h, nil)

	// Invalid ID and invalid trust are rejected 400.
	resp, _ := doBearer(t, http.MethodPost, h.srv.URL+"/v1/providers", testToken,
		wire.CreateProviderRequest{ID: "Bad_ID!"}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad id status = %d, want 400", resp.StatusCode)
	}
	resp, _ = doBearer(t, http.MethodPost, h.srv.URL+"/v1/providers", testToken,
		wire.CreateProviderRequest{ID: "dyn-bad-trust", Trust: manifest.TrustHostedCI}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("hosted-ci trust status = %d, want 400", resp.StatusCode)
	}

	// Register a dynamic worker live without restarting the hub.
	resp, data := doBearer(t, http.MethodPost, h.srv.URL+"/v1/providers", testToken,
		wire.CreateProviderRequest{ID: "dyn-arm-1", Trust: manifest.TrustPrivateVM, Priority: 120}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/providers = %d: %s", resp.StatusCode, data)
	}
	var created wire.CreateProviderResponse
	if err := json.Unmarshal(data, &created); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(created.Token, "cpw_") || len(created.Token) < 60 {
		t.Fatalf("unexpected token format: len=%d", len(created.Token))
	}
	if created.Provider.ID != "dyn-arm-1" || !created.Provider.Dynamic || created.Provider.Priority != 120 {
		t.Fatalf("unexpected created provider: %+v", created.Provider)
	}

	// Duplicate ID (both dynamic and static) rejected 409.
	resp, _ = doBearer(t, http.MethodPost, h.srv.URL+"/v1/providers", testToken,
		wire.CreateProviderRequest{ID: "dyn-arm-1"}, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate dynamic ID = %d, want 409", resp.StatusCode)
	}
	resp, _ = doBearer(t, http.MethodPost, h.srv.URL+"/v1/providers", testToken,
		wire.CreateProviderRequest{ID: "static-1"}, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate static ID = %d, want 409", resp.StatusCode)
	}

	// Static provider DELETE rejected 400; unknown provider DELETE rejected 404.
	resp, _ = doBearer(t, http.MethodDelete, h.srv.URL+"/v1/providers/static-1", testToken, nil, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("DELETE static = %d, want 400", resp.StatusCode)
	}
	resp, _ = doBearer(t, http.MethodDelete, h.srv.URL+"/v1/providers/does-not-exist", testToken, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("DELETE unknown = %d, want 404", resp.StatusCode)
	}

	// Real worker hello + sync using returned token works immediately.
	syncReq := wire.SyncRequest{
		Session: 0,
		BootID:  "boot-dyn-1",
		Version: "0.2.0",
		Caps:    wire.WorkerCaps{OS: "linux", Arch: "arm64", Docker: true, Slots: 2},
		Load:    wire.WorkerLoad{CPU: 0.1, MemFreeMB: 8192, DiskFreeMB: 50000, Accepting: true},
	}
	resp, data = doBearer(t, http.MethodPost, h.srv.URL+"/v1/worker/sync", created.Token, syncReq, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("worker hello = %d: %s", resp.StatusCode, data)
	}
	var hello wire.SyncResponse
	if err := json.Unmarshal(data, &hello); err != nil || hello.Session <= 0 {
		t.Fatalf("hello response: %v %+v", err, hello)
	}

	// Submit a linux/arm64 job (only dyn-arm-1 can run it).
	sha := h.commit(map[string]string{".ciproxy.yaml": armManifest})
	runID := h.submit(sha, "fast", "main")

	// Wait for scheduler to claim on dyn-arm-1, then worker sync receives assignment.
	var assign wire.Assignment
	h.until("assignment delivered to dyn-arm-1", 0, func() bool {
		syncReq.Session = hello.Session
		resp, data := doBearer(t, http.MethodPost, h.srv.URL+"/v1/worker/sync", created.Token, syncReq, nil)
		if resp.StatusCode != http.StatusOK {
			return false
		}
		var rep wire.SyncResponse
		if json.Unmarshal(data, &rep) == nil && len(rep.Assign) > 0 {
			assign = rep.Assign[0]
			return true
		}
		return false
	})

	// While attempt is live, DELETE /v1/providers/dyn-arm-1 must return 409 stale.
	resp, _ = doBearer(t, http.MethodDelete, h.srv.URL+"/v1/providers/dyn-arm-1", testToken, nil, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("DELETE while live attempt running = %d, want 409", resp.StatusCode)
	}

	// Worker posts passed result -> run finishes passed!
	resBody := wire.Result{
		V:           wire.ResultVersion,
		Attempt:     assign.LeaseID,
		Job:         "fast",
		ExpectedSHA: sha,
		ObservedSHA: sha,
		Outcome:     wire.OutcomePassed,
		ExitCode:    0,
		StartedAt:   h.clock.Now().Unix(),
		FinishedAt:  h.clock.Now().Unix(),
		Artifacts:   wire.ArtifactsComplete,
	}
	resp, data = doBearer(t, http.MethodPost, h.srv.URL+"/v1/leases/"+assign.LeaseID+"/result", created.Token, resBody,
		map[string]string{wire.HeaderSession: strconv.FormatInt(hello.Session, 10)})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST result = %d: %s", resp.StatusCode, data)
	}
	if r := h.finished(runID); r.State != wire.RunPassed {
		t.Fatalf("run state = %s, want passed", r.State)
	}

	// Restart hub completely from disk (SQLite only): dynamic provider and its
	// token must be restored automatically.
	h.stop()
	startWithWorkerServer(t, h, nil)

	var st wire.Status
	if code := h.call(http.MethodGet, "/v1/status", nil, &st); code != http.StatusOK {
		t.Fatalf("status after restart = %d", code)
	}
	found := false
	for _, p := range st.Providers {
		if p.ID == "dyn-arm-1" && p.Dynamic {
			found = true
		}
	}
	if !found {
		t.Fatalf("dyn-arm-1 not reloaded after restart: %+v", st.Providers)
	}

	// Worker token still authenticates after restart.
	syncReq.Session = 0
	syncReq.BootID = "boot-dyn-2"
	resp, data = doBearer(t, http.MethodPost, h.srv.URL+"/v1/worker/sync", created.Token, syncReq, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("worker hello after restart = %d: %s", resp.StatusCode, data)
	}

	// Now idle: DELETE succeeds 204 and revokes token (401).
	resp, _ = doBearer(t, http.MethodDelete, h.srv.URL+"/v1/providers/dyn-arm-1", testToken, nil, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE idle dynamic provider = %d, want 204", resp.StatusCode)
	}
	resp, _ = doBearer(t, http.MethodPost, h.srv.URL+"/v1/worker/sync", created.Token, syncReq, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("worker sync after DELETE = %d, want 401", resp.StatusCode)
	}
}

func TestDynamicProviderEphemeralSecretFileAndSleepOnDelete(t *testing.T) {
	h := newHarness(t)
	h.cfg.Client.Hub = "http://hub.example.internal:7878"

	var mu sync.Mutex
	var gotPower config.Power
	fakeCtrl := newFakePower(power.StateStopped)
	fakeCtrl.driver = config.PowerDriverHetzner
	failFactory := false

	factory := func(id string, pw config.Power) (power.Controller, error) {
		mu.Lock()
		defer mu.Unlock()
		if failFactory {
			return nil, errors.New("simulated factory error")
		}
		gotPower = pw
		return fakeCtrl, nil
	}
	startWithWorkerServer(t, h, factory)

	powerBody, err := json.Marshal(config.Power{
		Driver:           config.PowerDriverHetzner,
		Mode:             config.PowerModeEphemeral,
		APIToken:         "env:HETZNER_TOKEN",
		TailscaleAuthKey: "env:TS_AUTHKEY",
		ServerType:       "cax21",
		Location:         "fsn1",
		Platforms:        []string{"linux/arm64"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// If PowerFactory fails, the secret file must be rolled back and DB untouched.
	mu.Lock()
	failFactory = true
	mu.Unlock()
	resp, _ := doBearer(t, http.MethodPost, h.srv.URL+"/v1/providers", testToken,
		wire.CreateProviderRequest{ID: "eph-fail", Power: powerBody}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST with failing PowerFactory = %d, want 400", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(h.home, "secrets", "dyn-eph-fail.token")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("secret file not rolled back on factory failure: err=%v", err)
	}

	// Succeeds when PowerFactory succeeds.
	mu.Lock()
	failFactory = false
	mu.Unlock()
	resp, data := doBearer(t, http.MethodPost, h.srv.URL+"/v1/providers", testToken,
		wire.CreateProviderRequest{ID: "eph-hz-1", Power: powerBody}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST ephemeral provider = %d: %s", resp.StatusCode, data)
	}
	var created wire.CreateProviderResponse
	if err := json.Unmarshal(data, &created); err != nil {
		t.Fatal(err)
	}
	if created.Provider.Power == nil || created.Provider.Power.Mode != config.PowerModeEphemeral {
		t.Fatalf("power status = %+v, want ephemeral mode", created.Provider.Power)
	}

	// Verify 0600 secret file exists and contains the generated token.
	secretPath := filepath.Join(h.home, "secrets", "dyn-eph-hz-1.token")
	fi, err := os.Stat(secretPath)
	if err != nil {
		t.Fatalf("stat secret file: %v", err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("secret file mode = %04o, want 0600", fi.Mode().Perm())
	}
	b, err := os.ReadFile(secretPath)
	if err != nil || strings.TrimSpace(string(b)) != created.Token {
		t.Fatalf("secret file content mismatch: err=%v", err)
	}

	// Verify PowerFactory got WorkerTokenRef, left omitted HubURL empty so
	// standby failover supplies its own hub URL, and SQLite persisted
	// power_json without plaintext token or baked-in hub_url.
	mu.Lock()
	pwSeen := gotPower
	mu.Unlock()
	if pwSeen.WorkerTokenRef != "file:secrets/dyn-eph-hz-1.token" || pwSeen.HubURL != "" {
		t.Fatalf("PowerFactory saw %+v", pwSeen)
	}
	row, err := h.db.GetDynamicProvider(context.Background(), "eph-hz-1")
	if err != nil {
		t.Fatalf("GetDynamicProvider: %v", err)
	}
	if len(row.PowerJSON) == 0 || strings.Contains(string(row.PowerJSON), created.Token) || strings.Contains(string(row.PowerJSON), "hub_url") {
		t.Fatalf("power_json missing, leaked token, or persisted omitted hub_url: %s", string(row.PowerJSON))
	}

	// Verify Hub.resolveSecret resolves the relative file: ref cleanly even when
	// Config was not loaded via config.LoadWith.
	resolved, err := h.hub.resolveSecret(pwSeen.WorkerTokenRef)
	if err != nil || resolved != created.Token {
		t.Fatalf("resolveSecret = (%q, %v), want token", resolved, err)
	}

	// Wait for initial async State() probe.
	h.until("initial stopped state", 0, func() bool {
		return h.hub.powerState("eph-hz-1") == power.StateStopped
	})

	// DELETE removes provider, deletes secret file, and invokes Sleep() on controller.
	resp, _ = doBearer(t, http.MethodDelete, h.srv.URL+"/v1/providers/eph-hz-1", testToken, nil, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE ephemeral provider = %d, want 204", resp.StatusCode)
	}
	if _, sleeps := fakeCtrl.counts(); sleeps != 1 {
		t.Fatalf("ephemeral controller sleeps = %d, want 1", sleeps)
	}
	if _, err := os.Stat(secretPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("secret file still exists after DELETE: err=%v", err)
	}
}

func TestWorkerBinaryEndpoint(t *testing.T) {
	h := newHarness(t)
	startWithWorkerServer(t, h, nil)

	// Register a dynamic worker so we can test worker-token auth too.
	resp, data := doBearer(t, http.MethodPost, h.srv.URL+"/v1/providers", testToken,
		wire.CreateProviderRequest{ID: "bin-worker"}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create provider = %d: %s", resp.StatusCode, data)
	}
	var created wire.CreateProviderResponse
	_ = json.Unmarshal(data, &created)

	// Unauthenticated -> 401.
	resp, _ = doBearer(t, http.MethodGet, h.srv.URL+"/v1/worker-binary/linux/amd64", "", nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", resp.StatusCode)
	}

	// Bad OS / arch -> 400.
	for _, path := range []string{"/v1/worker-binary/freebsd/amd64", "/v1/worker-binary/linux/mips64"} {
		resp, _ = doBearer(t, http.MethodGet, h.srv.URL+path, testToken, nil, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400", path, resp.StatusCode)
		}
	}

	// Non-host platform without staged file -> 404.
	nonHostOS, nonHostArch := "windows", "arm64"
	if runtime.GOOS == "windows" && runtime.GOARCH == "arm64" {
		nonHostOS, nonHostArch = "darwin", "amd64"
	}
	resp, _ = doBearer(t, http.MethodGet, h.srv.URL+"/v1/worker-binary/"+nonHostOS+"/"+nonHostArch, testToken, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing staged binary status = %d, want 404", resp.StatusCode)
	}

	// Host fallback when not staged -> 200 serving os.Executable().
	exePath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exeStat, err := os.Stat(exePath)
	if err != nil {
		t.Fatal(err)
	}
	resp, body := doBearer(t, http.MethodGet, h.srv.URL+"/v1/worker-binary/"+runtime.GOOS+"/"+runtime.GOARCH, created.Token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("host fallback status = %d, want 200", resp.StatusCode)
	}
	if int64(len(body)) != exeStat.Size() {
		t.Fatalf("host fallback size = %d, want %d", len(body), exeStat.Size())
	}

	// Staged binary takes precedence and works with both client and worker token.
	binDir := filepath.Join(h.home, "binaries")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wantPayload := []byte("staged-ciproxy-linux-arm64-binary")
	if err := os.WriteFile(filepath.Join(binDir, "ciproxy-linux-arm64"), wantPayload, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{testToken, created.Token} {
		resp, body = doBearer(t, http.MethodGet, h.srv.URL+"/v1/worker-binary/linux/arm64", tok, nil, nil)
		if resp.StatusCode != http.StatusOK || !bytes.Equal(body, wantPayload) {
			t.Fatalf("staged binary = (%d, %q), want (200, %q)", resp.StatusCode, body, wantPayload)
		}
		if resp.Header.Get("Content-Length") != strconv.Itoa(len(wantPayload)) {
			t.Fatalf("Content-Length = %q, want %d", resp.Header.Get("Content-Length"), len(wantPayload))
		}
	}

	// Symlink escape inside <home>/binaries/ pointing outside must be refused 404.
	if runtime.GOOS != "windows" {
		secretOutside := filepath.Join(h.home, "outside-secret.txt")
		if err := os.WriteFile(secretOutside, []byte("top-secret-do-not-serve"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(secretOutside, filepath.Join(binDir, "ciproxy-linux-amd64")); err != nil {
			t.Fatal(err)
		}
		resp, body = doBearer(t, http.MethodGet, h.srv.URL+"/v1/worker-binary/linux/amd64", created.Token, nil, nil)
		if resp.StatusCode != http.StatusNotFound || strings.Contains(string(body), "top-secret") {
			t.Fatalf("symlink escape = (%d, %q), want 404 without secret", resp.StatusCode, body)
		}
	}
}

func TestEphemeralMaxUptimeDrainsAndSleeps(t *testing.T) {
	h := newHarness(t)
	ctrl := newFakePower(power.StateRunning)
	ctrl.driver = config.PowerDriverHetzner
	p := addWorkerWithPower(h, "eph-1", 110, ctrl, config.Power{
		Driver:      config.PowerDriverHetzner,
		Mode:        config.PowerModeEphemeral,
		IdleTimeout: config.Duration(30 * time.Minute),
		WakeTimeout: config.Duration(5 * time.Minute),
		MaxUptime:   config.Duration(2 * time.Minute),
		Platforms:   []string{"linux/arm64"},
	})
	// Job 1 runs for 3m (longer than max_uptime=2m); eph-1 has 2 slots so only
	// max_uptime draining stops job 2 from claiming the spare slot.
	p.Vendor().SetDefault(mock.Script{Duration: 3 * time.Minute})
	h.start()

	// Worker boots once at t=0; subsequent heartbeats use RecordWorkerSync (not
	// WorkerHello) + ExtendLiveLeases so the running attempt stays live.
	ctx := context.Background()
	wk, err := h.db.WorkerHello(ctx, store.Hello{
		ProviderID: "eph-1",
		BootID:     "boot-eph-1",
		Version:    "v0.2.0",
		Caps:       wire.WorkerCaps{OS: "linux", Arch: "arm64", Docker: true, Slots: 2},
		Load:       wire.WorkerLoad{CPU: 0.1, MemFreeMB: 8192, DiskFreeMB: 40000, Accepting: true},
		Now:        h.clock.Now(),
	})
	if err != nil {
		t.Fatalf("WorkerHello: %v", err)
	}
	heartbeat := func(at time.Time) {
		t.Helper()
		if err := h.db.RecordWorkerSync(ctx, store.WorkerSync{
			ProviderID: "eph-1",
			Epoch:      wk.SessionEpoch,
			Version:    "v0.2.0",
			Caps:       wire.WorkerCaps{OS: "linux", Arch: "arm64", Docker: true, Slots: 2},
			Load:       wire.WorkerLoad{CPU: 0.1, MemFreeMB: 8192, DiskFreeMB: 40000, Accepting: true},
			Now:        at,
		}); err != nil {
			t.Fatalf("RecordWorkerSync: %v", err)
		}
		if err := h.db.ExtendLiveLeases(ctx, at.Add(wire.LeaseExpiry)); err != nil {
			t.Fatalf("ExtendLiveLeases: %v", err)
		}
		h.hub.Changed()
	}
	heartbeat(h.clock.Now())
	h.until("eph-1 running with runningSince set", 0, func() bool {
		return h.hub.powerState("eph-1") == power.StateRunning
	})

	// Submit job 1 before max_uptime -> claimed on eph-1 and running.
	sha1 := h.commit(map[string]string{".ciproxy.yaml": armManifest, "a.txt": "1"})
	run1 := h.submit(sha1, "fast", "main")
	h.until("run1 running on eph-1", time.Second, func() bool {
		return len(h.attempts(run1)) == 1 && h.attempts(run1)[0].State == wire.AttemptRunning
	})

	// Advance past max_uptime (2m) while keeping worker heartbeats and lease fresh;
	// idle_timeout is 30m and job 1 still has ~45s remaining.
	for range 9 {
		h.clock.Advance(15 * time.Second)
		heartbeat(h.clock.Now())
		settle()
	}
	if !h.hub.powerPastMaxUptime("eph-1", h.clock.Now()) {
		t.Fatal("expected eph-1 to be past max_uptime")
	}
	if got := h.run(run1).State; got != wire.RunActive {
		t.Fatalf("run1 state = %s, want still active at 2m15s", got)
	}

	// Submit job 2 on another branch (so it does not supersede run1) past
	// max_uptime -> MUST NOT claim eph-1's spare slot (draining!), and eph-1
	// MUST NOT sleep yet while job 1 is still live.
	sha2 := h.commit(map[string]string{".ciproxy.yaml": armManifest, "a.txt": "2"})
	run2 := h.submit(sha2, "fast", "feature-2")
	settle()
	if got := h.run(run2).Legs[0].State; got != wire.LegQueued {
		t.Fatalf("run2 leg state past max_uptime = %s, want queued (draining)", got)
	}
	if _, sleeps := ctrl.counts(); sleeps != 0 {
		t.Fatalf("sleeps while live > 0 = %d, want 0", sleeps)
	}

	// Advance until job 1 finishes (while keeping worker heartbeats fresh):
	// live drops to 0 -> eph-1 MUST sleep immediately even though run2 is
	// queued and idle_timeout is 30m.
	for range 12 {
		h.clock.Advance(15 * time.Second)
		heartbeat(h.clock.Now())
		settle()
		if _, sleeps := ctrl.counts(); sleeps >= 1 && h.run(run1).State == wire.RunPassed {
			break
		}
	}
	if got := h.run(run1).State; got != wire.RunPassed {
		t.Fatalf("run1 state = %s, want passed", got)
	}
	if _, sleeps := ctrl.counts(); sleeps < 1 {
		t.Fatalf("sleeps after drain past max_uptime = %d, want >= 1", sleeps)
	}
}

func TestEphemeralWakeTimeoutTriggersSleep(t *testing.T) {
	h := newHarness(t)
	ctrl := newFakePower(power.StateStopped)
	ctrl.driver = config.PowerDriverHetzner
	addWorkerWithPower(h, "eph-stuck", 110, ctrl, config.Power{
		Driver:      config.PowerDriverHetzner,
		Mode:        config.PowerModeEphemeral,
		IdleTimeout: config.Duration(30 * time.Minute),
		WakeTimeout: config.Duration(2 * time.Minute),
		Platforms:   []string{"linux/arm64"},
	})
	h.start()

	// Manually trigger wake; worker never connects, so wake_timeout expires.
	var wakeResp map[string]any
	if code := h.call(http.MethodPost, "/v1/providers/eph-stuck/power", map[string]string{"action": "wake"}, &wakeResp); code != http.StatusOK {
		t.Fatalf("POST power wake = %d", code)
	}
	select {
	case <-ctrl.onWakeHit:
	case <-time.After(2 * time.Second):
		t.Fatal("Wake was not called")
	}

	// Advance past wake_timeout -> reconcilePower must call Sleep() to tear down
	// the broken ephemeral VM rather than leaving it billed in the cloud.
	h.clock.Advance(3 * time.Minute)
	h.hub.Changed()
	h.until("ephemeral wake_timeout triggers Sleep", 0, func() bool {
		_, sleeps := ctrl.counts()
		return sleeps >= 1
	})
}

func TestEphemeralStaleDisconnectTriggersSleep(t *testing.T) {
	h := newHarness(t)
	ctrl := newFakePower(power.StateRunning)
	ctrl.driver = config.PowerDriverHetzner
	addWorkerWithPower(h, "eph-drop", 110, ctrl, config.Power{
		Driver:      config.PowerDriverHetzner,
		Mode:        config.PowerModeEphemeral,
		IdleTimeout: config.Duration(30 * time.Minute),
		WakeTimeout: config.Duration(5 * time.Minute),
		Platforms:   []string{"linux/arm64"},
	})
	h.start()

	ctx := context.Background()
	if _, err := h.db.WorkerHello(ctx, store.Hello{
		ProviderID: "eph-drop",
		BootID:     "boot-drop-1",
		Version:    "v0.2.0",
		Caps:       wire.WorkerCaps{OS: "linux", Arch: "arm64", Docker: true, Slots: 2},
		Load:       wire.WorkerLoad{CPU: 0.1, MemFreeMB: 8192, DiskFreeMB: 40000, Accepting: true},
		Now:        h.clock.Now(),
	}); err != nil {
		t.Fatalf("WorkerHello: %v", err)
	}
	h.hub.Changed()
	h.until("eph-drop running", 0, func() bool {
		return h.hub.powerState("eph-drop") == power.StateRunning
	})

	// Worker heartbeat goes stale (> router.WorkerFreshness) while idle -> ephemeral
	// reconciler must call Sleep() instead of silently flipping to StateStopped.
	h.clock.Advance(router.WorkerFreshness + 15*time.Second)
	h.hub.Changed()
	h.until("stale ephemeral worker triggers Sleep", 0, func() bool {
		_, sleeps := ctrl.counts()
		return sleeps >= 1
	})
}

func TestDynamicProviderDeleteRefusedWhileWakeInFlight(t *testing.T) {
	h := newHarness(t)
	h.cfg.Client.Hub = "http://hub.example.internal:7878"

	ctrl := newFakePower(power.StateStopped)
	ctrl.driver = config.PowerDriverHetzner
	ctrl.blockWake = make(chan struct{})
	defer func() {
		select {
		case <-ctrl.blockWake:
		default:
			close(ctrl.blockWake)
		}
	}()

	factory := func(id string, pw config.Power) (power.Controller, error) {
		return ctrl, nil
	}
	startWithWorkerServer(t, h, factory)

	powerBody, err := json.Marshal(config.Power{
		Driver:           config.PowerDriverHetzner,
		Mode:             config.PowerModeEphemeral,
		APIToken:         "env:HETZNER_TOKEN",
		TailscaleAuthKey: "env:TS_AUTHKEY",
		ServerType:       "cax21",
		Location:         "fsn1",
		Platforms:        []string{"linux/arm64"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, data := doBearer(t, http.MethodPost, h.srv.URL+"/v1/providers", testToken,
		wire.CreateProviderRequest{ID: "eph-busy", Power: powerBody}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST ephemeral provider = %d: %s", resp.StatusCode, data)
	}
	h.until("initial stopped state", 0, func() bool {
		return h.hub.powerState("eph-busy") == power.StateStopped
	})

	// Trigger wake and wait until Wake() is executing in flight.
	resp, data = doBearer(t, http.MethodPost, h.srv.URL+"/v1/providers/eph-busy/power", testToken,
		map[string]string{"action": "wake"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST wake = %d: %s", resp.StatusCode, data)
	}
	select {
	case <-ctrl.onWakeHit:
	case <-time.After(2 * time.Second):
		t.Fatal("Wake did not start")
	}

	// DELETE while Wake is in flight MUST be rejected with 409 Conflict.
	resp, _ = doBearer(t, http.MethodDelete, h.srv.URL+"/v1/providers/eph-busy", testToken, nil, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("DELETE while wake in flight = %d, want 409", resp.StatusCode)
	}

	// Unblock Wake and wait for inFlight to clear -> DELETE now succeeds 204 and calls Sleep().
	close(ctrl.blockWake)
	h.until("wake finishes", 0, func() bool {
		h.hub.powerMu.Lock()
		defer h.hub.powerMu.Unlock()
		return h.hub.power["eph-busy"] != nil && !h.hub.power["eph-busy"].inFlight
	})
	resp, _ = doBearer(t, http.MethodDelete, h.srv.URL+"/v1/providers/eph-busy", testToken, nil, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE after wake finished = %d, want 204", resp.StatusCode)
	}
	if _, sleeps := ctrl.counts(); sleeps < 1 {
		t.Fatalf("expected Sleep on DELETE after wake finished, got %d", sleeps)
	}
}
