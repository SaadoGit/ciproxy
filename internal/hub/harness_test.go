package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/fsstore"
	"github.com/SaadoGit/ciproxy/internal/gitx"
	"github.com/SaadoGit/ciproxy/internal/power"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/mock"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// The hub tests run the real hub over a real SQLite file, real git
// repositories in t.TempDir(), mock providers on a fake clock and the HTTP
// API through httptest. A restart is: stop the hub, open a new one over the
// same database file and config home, with the same mock vendors.

const (
	testToken  = "test-token-0"
	testClient = "laptop" // the hub.clients name of testToken
)

var linux = provider.Status{Platforms: []provider.Platform{{OS: "linux", Arch: "amd64"}}}

const fastManifest = `version: 1
project: example-app
jobs:
  fast:
    run: ["make test"]
`

// fakeClock is the test Clock: time moves only by Advance.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []fakeWaiter
}

type fakeWaiter struct {
	at     time.Time
	ch     chan time.Time
	parked bool // a hub task (attempt runner, source task) sleeping in Hub.sleep
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	parked := taskSleep()
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- c.now
		return ch
	}
	c.waiters = append(c.waiters, fakeWaiter{c.now.Add(d), ch, parked})
	return ch
}

// taskSleep reports whether After was called by Hub.sleep on behalf of a hub
// task: every pause of an attempt runner or a source task goes through
// Hub.sleep, so a task with a pending sleep is parked on the clock, and a
// task without one is doing real work. The janitor also sleeps there but is
// not a task.
func taskSleep() bool {
	var pcs [8]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs[:])])
	sleep := false
	for {
		f, more := frames.Next()
		switch {
		case strings.HasSuffix(f.Function, ".(*Hub).sleep"):
			sleep = true
		case strings.HasSuffix(f.Function, ".(*Hub).janitor"):
			return false
		}
		if !more {
			return sleep
		}
	}
}

// parked counts the pending sleeps of hub tasks.
func (c *fakeClock) parked() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, w := range c.waiters {
		if w.parked {
			n++
		}
	}
	return n
}

// dropParked forgets the sleeps of a stopped hub's tasks: they returned on
// the hub's context, and their waiters must not count for the next hub.
func (c *fakeClock) dropParked() {
	c.mu.Lock()
	defer c.mu.Unlock()
	kept := c.waiters[:0]
	for _, w := range c.waiters {
		if !w.parked {
			kept = append(kept, w)
		}
	}
	c.waiters = kept
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	kept := c.waiters[:0]
	for _, w := range c.waiters {
		if w.at.After(c.now) {
			kept = append(kept, w)
		} else {
			w.ch <- c.now
		}
	}
	c.waiters = kept
}

type harness struct {
	t      *testing.T
	home   string
	clock  *fakeClock
	cfg    *config.Config
	provs  []provider.Provider
	power  map[string]power.Controller
	worker http.Handler
	repo   string // the client's repository
	subs   int
	// clients are the hub.clients entries; the harness calls as the first.
	clients []Client
	redact  []string // Options.Redact: configured secrets

	db    *store.DB
	files *fsstore.Store
	hub   *Hub
	srv   *httptest.Server

	statusAPI string // the commit-status origin the hub posts to (a fake GitHub)
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	day := 24 * time.Hour
	h := &harness{t: t, home: t.TempDir(), clock: newFakeClock(), repo: newRepo(t),
		clients: []Client{{Name: testClient, Token: testToken}}, cfg: &config.Config{
			Routing: config.Routing{SpillThreshold: 0.85, SpillAfter: config.Duration(time.Minute),
				QueueTimeout: config.Duration(30 * time.Minute)},
			Retention: config.Retention{Logs: config.Duration(14 * day), Artifacts: config.Duration(7 * day),
				Runs: config.Duration(90 * day), Cache: config.Duration(14 * day)},
			Limits: config.Limits{BundleMaxMB: 64, ArtifactMaxMB: 64},
		}}
	t.Cleanup(h.stop)
	return h
}

// hosted adds a hosted-style mock provider (source from a remote, LogAfter)
// with its own vendor on the fake clock.
func (h *harness) hosted(id string, priority int, st provider.Status, edit ...func(*config.Provider)) *mock.Provider {
	p := mock.New(mock.Config{Info: provider.Info{ID: id, Type: "mock", Trust: provider.TrustHostedCI, Priority: priority,
		Ref: provider.RefReachable, Logs: provider.LogAfter}, Status: st, Vendor: mock.NewVendor(h.clock.Now)})
	h.add(p, edit...)
	return p
}

func (h *harness) add(p provider.Provider, edit ...func(*config.Provider)) {
	c := config.Provider{ID: p.Info().ID, Type: "mock", Priority: p.Info().Priority, MaxConcurrent: 2}
	for _, e := range edit {
		e(&c)
	}
	h.cfg.Providers = append(h.cfg.Providers, c)
	h.provs = append(h.provs, p)
}

func metered(limit, weight int, hardStop bool) func(*config.Provider) {
	return func(c *config.Provider) {
		c.Quota = &config.Quota{MonthlyMinutes: limit, ResetDay: 1, HardStop: hardStop, Weights: map[string]int{"linux": weight}}
	}
}

func maxConcurrent(n int) func(*config.Provider) {
	return func(c *config.Provider) { c.MaxConcurrent = n }
}

func (h *harness) start() {
	t := h.t
	t.Helper()
	db, err := store.Open(filepath.Join(h.home, "ciproxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	files, err := fsstore.Open(h.home, fsstore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	hb, err := New(Options{Config: h.cfg, Home: h.home, DB: db, Files: files, Clients: h.clients,
		Redact: h.redact, Providers: h.provs, Power: h.power, WorkerHandler: h.worker, Clock: h.clock, Logf: t.Logf, StatusAPI: h.testStatusAPI()})
	if err != nil {
		t.Fatal(err)
	}
	if err := hb.Start(); err != nil {
		t.Fatal(err)
	}
	h.db, h.files, h.hub = db, files, hb
	h.srv = httptest.NewUnstartedServer(hb.Handler())
	h.srv.Config.BaseContext = func(net.Listener) context.Context { return hb.ctx }
	h.srv.Start()
}

func (h *harness) stop() {
	if h.hub == nil {
		return
	}
	_ = h.hub.Close() // releases held requests too; returns once every task returned
	h.clock.dropParked()
	h.srv.Close()
	_ = h.files.Close()
	_ = h.db.Close()
	h.hub = nil
}

func (h *harness) restart() {
	h.stop()
	h.start()
}

// until advances the clock by step between checks of cond, at most 3000
// times (so a test's simulated time stays bounded), and gives the hub up to
// 30s of real time: on a loaded machine its goroutines run late, not wrong.
//
// It advances only while every hub task is parked on the clock (tasksParked):
// simulated time never passes while an attempt runner or a source task does
// real work, which takes no simulated time in production. Otherwise a slow
// machine lets leases, cooldowns, queue timeouts and vendor jobs end in the
// middle of a task's database commit or git command.
func (h *harness) until(what string, step time.Duration, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for advances := 0; time.Now().Before(deadline); {
		if cond() {
			return
		}
		if step > 0 && advances < 3000 && h.tasksParked() {
			h.clock.Advance(step)
			advances++
		}
		time.Sleep(2 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for %s", what)
}

// tasksParked reports whether every running hub task (h.hub.running) is
// asleep on the fake clock. attMu is taken before the clock's lock, the order
// the hub itself can only use (the clock calls nothing).
func (h *harness) tasksParked() bool {
	if h.hub == nil {
		return true
	}
	h.hub.attMu.Lock()
	defer h.hub.attMu.Unlock()
	return h.clock.parked() >= len(h.hub.running)
}

// settle gives the hub's goroutines a moment of real time with the clock still.
func settle() { time.Sleep(50 * time.Millisecond) }

func (h *harness) do(method, path string, body io.Reader) *http.Response {
	h.t.Helper()
	req, err := http.NewRequest(method, h.srv.URL+path, body)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	return resp
}

// call sends in as JSON (nil = no body) and decodes a 200 answer into out.
func (h *harness) call(method, path string, in, out any) int {
	h.t.Helper()
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	resp := h.do(method, path, body)
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK && out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			h.t.Fatal(err)
		}
	}
	return resp.StatusCode
}

func (h *harness) run(id string) wire.Run {
	h.t.Helper()
	var r wire.Run
	if s := h.call("GET", "/v1/runs/"+id, nil, &r); s != http.StatusOK {
		h.t.Fatalf("GET run %s: %d", id, s)
	}
	return r
}

func (h *harness) leg(runID, job string) wire.Leg {
	h.t.Helper()
	for _, l := range h.run(runID).Legs {
		if l.Job == job {
			return l
		}
	}
	h.t.Fatalf("run %s has no leg %s", runID, job)
	return wire.Leg{}
}

func (h *harness) finished(id string) wire.Run {
	h.t.Helper()
	var r wire.Run
	h.until("run "+id+" to finish", 5*time.Second, func() bool { r = h.run(id); return r.State != wire.RunActive })
	return r
}

func (h *harness) legState(runID, job string, want ...wire.LegState) func() bool {
	return func() bool {
		s := h.leg(runID, job).State
		for _, w := range want {
			if s == w {
				return true
			}
		}
		return false
	}
}

func (h *harness) submitOnly(commit, target, branch string, flags wire.RunFlags) wire.SubmitResponse {
	h.t.Helper()
	h.subs++
	var out wire.SubmitResponse
	in := wire.SubmitRequest{SubmissionID: fmt.Sprintf("sub-%d", h.subs), Project: "example-app", Commit: commit,
		Branch: branch, Target: target, Flags: flags}
	if s := h.call("POST", "/v1/runs", in, &out); s != http.StatusOK {
		h.t.Fatalf("submit: %d", s)
	}
	return out
}

// upload sends the commit as a bundle like `ciproxy run`, retrying once in
// full after 409 need_full, and returns the status.
func (h *harness) upload(runID, commit string, have []string) int {
	h.t.Helper()
	ctx := context.Background()
	b, err := gitx.CreateBundle(ctx, h.repo, commit, have, time.Now())
	if err != nil {
		h.t.Fatal(err)
	}
	defer b.Close()
	defer func() { _ = b.Confirm(ctx) }()
	put := func() (int, wire.ErrorBody) {
		f, err := os.Open(b.Path)
		if err != nil {
			h.t.Fatal(err)
		}
		defer f.Close()
		resp := h.do("PUT", "/v1/runs/"+runID+"/bundle", f)
		defer resp.Body.Close()
		var eb wire.ErrorBody
		_ = json.NewDecoder(resp.Body).Decode(&eb)
		return resp.StatusCode, eb
	}
	s, eb := put()
	if s == http.StatusConflict && eb.Code == wire.CodeNeedFull {
		if err := b.Full(ctx); err != nil {
			h.t.Fatal(err)
		}
		s, _ = put()
	}
	return s
}

func (h *harness) submit(commit, target, branch string) string {
	h.t.Helper()
	r := h.submitOnly(commit, target, branch, wire.RunFlags{})
	if r.Source == wire.SourcePending {
		if s := h.upload(r.RunID, commit, r.Have); s != http.StatusNoContent {
			h.t.Fatalf("upload: %d", s)
		}
	}
	return r.RunID
}

func (h *harness) log(runID, job, query string) (string, http.Header) {
	h.t.Helper()
	resp := h.do("GET", "/v1/runs/"+runID+"/legs/"+job+"/log?"+query, nil)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("log: %d %s", resp.StatusCode, b)
	}
	return string(b), resp.Header
}

func gitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=ciproxy test", "GIT_AUTHOR_EMAIL=dev@example.com",
		"GIT_COMMITTER_NAME=ciproxy test", "GIT_COMMITTER_EMAIL=dev@example.com",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func newRepo(t *testing.T) string {
	dir := t.TempDir()
	gitCmd(t, dir, "init", "-q", "-b", "main")
	return dir
}

// commit writes files into the client repository and commits them.
func (h *harness) commit(files map[string]string) string {
	h.t.Helper()
	for name, data := range files {
		p := filepath.Join(h.repo, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			h.t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			h.t.Fatal(err)
		}
	}
	gitCmd(h.t, h.repo, "add", "-A")
	gitCmd(h.t, h.repo, "commit", "-q", "--allow-empty", "-m", "change")
	return gitCmd(h.t, h.repo, "rev-parse", "HEAD")
}

// attempts returns a run's attempts in leg and seq order, from the store.
func (h *harness) attempts(runID string) []store.Attempt {
	h.t.Helper()
	d, err := h.db.GetRun(context.Background(), runID)
	if err != nil {
		h.t.Fatal(err)
	}
	return d.Attempts
}

func (h *harness) quotaRow(providerID string) store.ProviderQuota {
	h.t.Helper()
	c := h.hub.pcfg[providerID]
	q, err := h.db.QuotaRow(context.Background(), providerID, h.hub.quotaPeriod(c, h.clock.Now()).Start)
	if err != nil {
		h.t.Fatal(err)
	}
	return q
}

func (h *harness) health(providerID string) store.ProviderHealth {
	h.t.Helper()
	rows, err := h.db.ProviderHealthRows(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	for _, r := range rows {
		if r.ProviderID == providerID {
			return r
		}
	}
	return store.ProviderHealth{}
}

func expectLeg(t *testing.T, l wire.Leg, state wire.LegState, reason wire.LegReason) {
	t.Helper()
	if l.State != state || l.Reason != reason {
		t.Fatalf("leg %s: %s (%s), want %s (%s)", l.Job, l.State, l.Reason, state, reason)
	}
}

// testStatusAPI is the commit-status origin a test hub posts to: the fake
// GitHub when a test set one, else a closed local port. A hub test must never
// reach the real API (R7: no live network in tests).
func (h *harness) testStatusAPI() string {
	if h.statusAPI != "" {
		return h.statusAPI
	}
	return "http://127.0.0.1:1"
}
