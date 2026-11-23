package slice

import (
	"bytes"
	"context"
	"crypto/rand"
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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ciproxy/ciproxy/internal/config"
	"github.com/ciproxy/ciproxy/internal/fsstore"
	"github.com/ciproxy/ciproxy/internal/gitx"
	"github.com/ciproxy/ciproxy/internal/hub"
	"github.com/ciproxy/ciproxy/internal/provider"
	"github.com/ciproxy/ciproxy/internal/provider/worker"
	"github.com/ciproxy/ciproxy/internal/store"
	"github.com/ciproxy/ciproxy/internal/wire"
)

const (
	project     = "example-app"
	clientToken = "client-token-slice"
	workerToken = "worker-token-mac1"
	workerID    = "mac-1"
	waitLimit   = 30 * time.Second // a deadline for polling loops, never a sleep
)

const hubConfig = `hub:
  clients: [{name: dev, token: "env:CIPROXY_TOKEN"}]
limits: {bundle_max_mb: 64, artifact_max_mb: 16}
providers:
  - {id: mac-1, type: worker, trust: local, priority: 100, token: "env:CIPROXY_WORKER_MAC1"}
`

// rig is the hub of the slice: store, fsstore and providers built the way
// internal/cli/hub.go builds them, served on a loopback port. restart closes
// everything and opens it again over the same files on a new port.
type rig struct {
	t     *testing.T
	home  string
	cfg   *config.Config
	extra func() []provider.Provider // test providers, built afresh at every start

	mu  sync.Mutex
	url string

	db        *store.DB
	files     *fsstore.Store
	hub       *hub.Hub
	stopServe context.CancelFunc
	served    chan error

	stops    atomic.Int64 // how many times the hub began to stop
	stopping atomic.Bool  // between the start of a stop and the next start
}

// shutdownRelated reports whether a failure seen by a caller that read stops
// before its request can belong to a hub stop: one began meanwhile, or is on.
// A 5xx outside such a window is a real defect.
func (r *rig) shutdownRelated(stopsBefore int64) bool {
	return r.stopping.Load() || r.stops.Load() != stopsBefore
}

// newRig loads a real config from CIPROXY_HOME (home) and starts the hub.
func newRig(t *testing.T, extra func() []provider.Provider) *rig {
	t.Helper()
	home := t.TempDir()
	path := filepath.Join(home, "config.yaml")
	if err := os.WriteFile(path, []byte(hubConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"CIPROXY_HOME": home, "CIPROXY_TOKEN": clientToken, "CIPROXY_WORKER_MAC1": workerToken}
	cfg, err := config.LoadWith(path, func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, home: home, cfg: cfg, extra: extra}
	r.start()
	t.Cleanup(r.stop)
	return r
}

// testLog sends log lines to the test's log.
type testLog struct{ t *testing.T }

func (l testLog) Write(p []byte) (int, error) {
	l.t.Logf("%s", strings.TrimSpace(string(p)))
	return len(p), nil
}

func (r *rig) URL() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.url
}

func (r *rig) start() {
	t := r.t
	t.Helper()
	var err error
	if r.db, err = store.Open(filepath.Join(r.home, "ciproxy.db")); err != nil {
		t.Fatal(err)
	}
	if r.files, err = fsstore.Open(r.home, fsstore.Options{ArtifactMaxBytes: int64(r.cfg.Limits.ArtifactMaxMB) << 20}); err != nil {
		t.Fatal(err)
	}
	var self atomic.Pointer[hub.Hub]
	changed := func() {
		if h := self.Load(); h != nil {
			h.Changed()
		}
	}
	// registry.Build with a short Hold: an idle sync is held 200ms, not 10s.
	srv := worker.NewServer(worker.Options{DB: r.db, Files: r.files, ReposDir: filepath.Join(r.home, "repos"),
		Tokens:    map[string]string{workerToken: workerID},
		Secret:    func(name string) (string, error) { return "", fmt.Errorf("secret %s: the slice defines none", name) },
		Redact:    []string{clientToken, workerToken},
		Retention: r.cfg.Retention, Changed: changed, Hold: 200 * time.Millisecond,
		Log: slog.New(slog.NewTextHandler(testLog{t}, nil))}) // one line per 5xx the worker routes answer
	var providers []provider.Provider
	for _, e := range r.cfg.Providers {
		providers = append(providers, srv.Provider(e))
	}
	if r.extra != nil {
		providers = append(providers, r.extra()...)
	}
	h, err := hub.New(hub.Options{Config: r.cfg, Home: r.home, DB: r.db, Files: r.files,
		ClientTokens: []string{clientToken}, Redact: []string{clientToken}, Providers: providers,
		WorkerHandler: srv.Handler(), Logf: t.Logf})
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
	r.hub, r.stopServe, r.served = h, cancel, make(chan error, 1)
	go func() { r.served <- h.Serve(ctx, ln) }()
	r.mu.Lock()
	r.url = "http://" + ln.Addr().String()
	r.mu.Unlock()
	r.stopping.Store(false)
}

// stop shuts the hub down gracefully and closes the files; idempotent.
func (r *rig) stop() {
	if r.hub == nil {
		return
	}
	r.stops.Add(1)
	r.stopping.Store(true)
	r.stopServe()
	if err := <-r.served; err != nil && !errors.Is(err, http.ErrServerClosed) {
		r.t.Errorf("serve: %v", err)
	}
	_ = r.hub.Close()
	_ = r.files.Close()
	_ = r.db.Close()
	r.hub = nil
}

func (r *rig) restart() {
	r.t.Helper()
	r.stop()
	r.start()
}

// reopen stops the hub and returns a fresh handle on the database file, for
// assertions on the durable final state. The caller closes it.
func (r *rig) reopen() *store.DB {
	r.t.Helper()
	r.stop()
	db, err := store.Open(filepath.Join(r.home, "ciproxy.db"))
	if err != nil {
		r.t.Fatal(err)
	}
	return db
}

func (r *rig) hubRepo() string { return filepath.Join(r.home, "repos", project+".git") }

// ---- git ------------------------------------------------------------------

func git(t *testing.T, dir string, args ...string) string {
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

// gitOK runs git and reports only whether it succeeded.
func gitOK(dir string, args ...string) bool {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	return cmd.Run() == nil
}

// manifestFor is the committed .ciproxy.yaml: one job that needs the fake
// worker's platform. The run line differs per commit, so the job a lease
// carries shows which commit's manifest the hub read.
func manifestFor(script string) string {
	return fmt.Sprintf(`version: 1
project: example-app
jobs:
  fast:
    requires: {os: linux, arch: amd64}
    artifacts: ["out/**"]
    run: [%q]
`, script)
}

// commit writes files into the client repository and commits them.
func commit(t *testing.T, repo string, files map[string][]byte) string {
	t.Helper()
	for name, data := range files {
		p := filepath.Join(repo, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "change")
	return git(t, repo, "rev-parse", "HEAD")
}

// newRepo is the client's repository: no remote, so every commit is unpushed.
func newRepo(t *testing.T) string {
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	return dir
}

// ---- the fake client --------------------------------------------------------

// client is `ciproxy run` at the protocol level (DESIGN §5.3 steps 1–2): it
// submits with a fresh submission_id, bundles with --not have, uploads, and
// follows the run. Its methods are safe for concurrent use.
type client struct {
	t    *testing.T
	r    *rig
	repo string
	http *http.Client

	needFull   atomic.Int64 // 409 need_full answers seen
	lastUpload atomic.Int64 // bytes of the last bundle sent
}

func newClient(t *testing.T, r *rig, repo string) *client {
	return &client{t: t, r: r, repo: repo,
		http: &http.Client{Timeout: 40 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}}
}

func newSubmissionID() string {
	id, err := wire.NewID(time.Now(), rand.Reader)
	if err != nil {
		panic(err)
	}
	return id
}

func (c *client) do(method, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequest(method, c.r.URL()+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+clientToken)
	return c.http.Do(req)
}

// getJSON GETs path into out, retrying transport errors (a hub restarting)
// until the deadline. A non-200 answer is an error.
func (c *client) getJSON(path string, out any) error {
	deadline := time.Now().Add(waitLimit)
	for {
		resp, err := c.do("GET", path, nil)
		if err == nil {
			data, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("GET %s: %d %s", path, resp.StatusCode, data)
			}
			return json.Unmarshal(data, out)
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// submit is POST /v1/runs with the given submission_id.
func (c *client) submit(subID, commit, branch, target string) (wire.SubmitResponse, error) {
	var out wire.SubmitResponse
	body, _ := json.Marshal(wire.SubmitRequest{SubmissionID: subID, Project: project, Commit: commit, Branch: branch, Target: target})
	resp, err := c.do("POST", "/v1/runs", body)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("submit: %d %s", resp.StatusCode, data)
	}
	return out, json.Unmarshal(data, &out)
}

// upload bundles commit excluding have, PUTs it, and on 409 need_full retries
// once with a full bundle (§5.3 step 2). It returns the final HTTP status.
func (c *client) upload(runID, commit string, have []string) (int, error) {
	ctx := context.Background()
	b, err := gitx.CreateBundle(ctx, c.repo, commit, have, time.Now())
	if err != nil {
		return 0, err
	}
	defer b.Close()
	defer func() { _ = b.Confirm(ctx) }() // the hub answered (or we gave up): release the tx ref
	put := func() (int, wire.ErrorBody, error) {
		data, err := os.ReadFile(b.Path)
		if err != nil {
			return 0, wire.ErrorBody{}, err
		}
		c.lastUpload.Store(int64(len(data)))
		resp, err := c.do("PUT", "/v1/runs/"+runID+"/bundle", data)
		if err != nil {
			return 0, wire.ErrorBody{}, err
		}
		defer resp.Body.Close()
		var eb wire.ErrorBody
		_ = json.NewDecoder(resp.Body).Decode(&eb)
		return resp.StatusCode, eb, nil
	}
	status, eb, err := put()
	if err == nil && status == http.StatusConflict && eb.Code == wire.CodeNeedFull {
		c.needFull.Add(1)
		if err = b.Full(ctx); err == nil {
			status, _, err = put()
		}
	}
	return status, err
}

// run submits commit and, when the hub is missing it, uploads a bundle. A
// nil forceHave bundles against the hub's own `have`.
func (c *client) run(commit, branch string, forceHave []string) (wire.SubmitResponse, int) {
	c.t.Helper()
	resp, err := c.submit(newSubmissionID(), commit, branch, "fast")
	if err != nil {
		c.t.Fatal(err)
	}
	if resp.Source != wire.SourcePending {
		return resp, 0
	}
	have := resp.Have
	if forceHave != nil {
		have = forceHave
	}
	status, err := c.upload(resp.RunID, commit, have)
	if err != nil {
		c.t.Fatal(err)
	}
	return resp, status
}

func (c *client) view(runID string) wire.Run {
	c.t.Helper()
	var run wire.Run
	if err := c.getJSON("/v1/runs/"+runID, &run); err != nil {
		c.t.Fatal(err)
	}
	return run
}

// follow long-polls the run (?wait=VERSION) until done holds.
func (c *client) follow(runID string, what string, done func(wire.Run) bool) wire.Run {
	c.t.Helper()
	deadline, version := time.Now().Add(waitLimit), int64(-1)
	for time.Now().Before(deadline) {
		path := "/v1/runs/" + runID
		if version >= 0 {
			path += "?wait=" + strconv.FormatInt(version, 10)
		}
		var run wire.Run
		if err := c.getJSON(path, &run); err != nil {
			c.t.Fatal(err)
		}
		if done(run) {
			return run
		}
		version = run.Version
	}
	c.t.Fatalf("timed out waiting for %s (run %s)", what, runID)
	return wire.Run{}
}

func terminal(r wire.Run) bool { return r.State != wire.RunActive }

// readLog reads a leg's log through the client route by offset until the hub
// says it is complete.
func (c *client) readLog(runID, job string) string {
	c.t.Helper()
	var buf []byte
	deadline := time.Now().Add(waitLimit)
	for time.Now().Before(deadline) {
		resp, err := c.do("GET", fmt.Sprintf("/v1/runs/%s/legs/%s/log?offset=%d&follow=1", runID, job, len(buf)), nil)
		if err != nil {
			c.t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			c.t.Fatalf("log: %d %s", resp.StatusCode, data)
		}
		next, _ := strconv.ParseInt(resp.Header.Get(wire.HeaderNextOffset), 10, 64)
		buf = append(buf, data...)
		if next != int64(len(buf)) {
			c.t.Fatalf("log: next offset %d after %d bytes", next, len(buf))
		}
		if resp.Header.Get(wire.HeaderComplete) == "true" {
			return string(buf)
		}
	}
	c.t.Fatalf("log of %s/%s never completed", runID, job)
	return ""
}

type artifactEntry struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// artifacts lists a leg's artifacts and downloads each one.
func (c *client) artifacts(runID, job string) map[string]string {
	c.t.Helper()
	var list struct {
		Attempt   string          `json:"attempt"`
		Artifacts []artifactEntry `json:"artifacts"`
	}
	if err := c.getJSON(fmt.Sprintf("/v1/runs/%s/legs/%s/artifacts", runID, job), &list); err != nil {
		c.t.Fatal(err)
	}
	out := map[string]string{}
	for _, a := range list.Artifacts {
		resp, err := c.do("GET", fmt.Sprintf("/v1/runs/%s/legs/%s/artifacts/%s", runID, job, a.Path), nil)
		if err != nil {
			c.t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if int64(len(data)) != a.Size {
			c.t.Fatalf("artifact %s: listed %d bytes, downloaded %d", a.Path, a.Size, len(data))
		}
		out[a.Path] = string(data)
	}
	return out
}

func (c *client) leg(run wire.Run, job string) wire.Leg {
	c.t.Helper()
	for _, l := range run.Legs {
		if l.Job == job {
			return l
		}
	}
	c.t.Fatalf("run %s has no leg %s", run.ID, job)
	return wire.Leg{}
}

// runs lists the runs of GET /v1/status.
func (c *client) runs() []wire.Run {
	c.t.Helper()
	var st wire.Status
	if err := c.getJSON("/v1/status", &st); err != nil {
		c.t.Fatal(err)
	}
	return st.Runs
}

// workerEpoch is the session epoch the hub holds for mac-1.
func (c *client) workerEpoch() int64 {
	c.t.Helper()
	var st wire.Status
	if err := c.getJSON("/v1/status", &st); err != nil {
		c.t.Fatal(err)
	}
	for _, p := range st.Providers {
		if p.ID == workerID && p.Worker != nil {
			return p.Worker.SessionEpoch
		}
	}
	return 0
}
