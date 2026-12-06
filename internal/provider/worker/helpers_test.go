package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/fsstore"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// Shared fixtures: a real SQLite file and a real fsstore in t.TempDir(), the
// Server behind an httptest.Server, a fake clock the Server reads, and a
// protocol-level fake worker that speaks HTTP to it. No test sleeps; waits
// are channels with a deadline.

var t0 = time.Unix(1_800_000_000, 0).UTC()

const (
	provA = "mac-1"
	tokA  = "worker-token-mac-1-000000"
	provB = "linux-1"
	tokB  = "worker-token-linux-1-0000"

	secretName  = "DEPLOY_KEY"
	secretValue = "s3cr3t-deploy-value-42"  // a job secret: must appear only in sync reply bodies
	hubCred     = "hub-held-credential-xyz" // a hub token: redacted from every log

	commitSHA = "0123456789abcdef0123456789abcdef01234567"
	jobName   = "build"
	waitLimit = 5 * time.Second // a channel wait, never a sleep
)

// clock is the fake hub clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type env struct {
	t      *testing.T
	home   string
	dbPath string
	db     *store.DB
	files  *fsstore.Store
	clk    *clock
	hold   time.Duration
	srv    *Server
	http   *httptest.Server
	// secretErr makes the resolver fail for that name.
	secretErr map[string]bool
	mu        sync.Mutex
	// changes counts Options.Changed calls; logs captures Options.Log.
	changes  atomic.Int64
	onChange atomic.Pointer[func()] // optional: runs inside each Changed call
	logs     syncBuffer
}

// syncBuffer is a bytes.Buffer the server's logger and the test share.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newEnv(t *testing.T, hold time.Duration) *env {
	t.Helper()
	home := t.TempDir()
	e := &env{t: t, home: home, dbPath: filepath.Join(home, "ciproxy.db"), clk: &clock{t: t0}, hold: hold,
		secretErr: map[string]bool{}}
	var err error
	if e.db, err = store.Open(e.dbPath); err != nil {
		t.Fatal(err)
	}
	if e.files, err = fsstore.Open(home, fsstore.Options{}); err != nil {
		t.Fatal(err)
	}
	e.start()
	t.Cleanup(func() {
		e.http.Close()
		_ = e.files.Close()
		_ = e.db.Close()
	})
	return e
}

func (e *env) options() Options {
	return Options{
		DB:       e.db,
		Files:    e.files,
		ReposDir: filepath.Join(e.home, "repos"),
		Tokens:   map[string]string{tokA: provA, tokB: provB},
		Secret:   e.resolve,
		Redact:   []string{hubCred, tokA, tokB},
		Retention: config.Retention{Logs: config.Duration(14 * 24 * time.Hour),
			Artifacts: config.Duration(7 * 24 * time.Hour), Cache: config.Duration(14 * 24 * time.Hour)},
		Clock: e.clk.Now,
		Hold:  e.hold,
		Changed: func() {
			e.changes.Add(1)
			if f := e.onChange.Load(); f != nil {
				(*f)()
			}
		},
		Log: slog.New(slog.NewTextHandler(&e.logs, nil)),
	}
}

func (e *env) resolve(name string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if name != secretName || e.secretErr[name] {
		return "", errors.New("secret unavailable")
	}
	return secretValue, nil
}

func (e *env) start() {
	e.srv = NewServer(e.options())
	e.http = httptest.NewServer(e.srv.Handler())
}

// restart simulates a hub restart: the HTTP server and the database handle
// go away, the file is reopened, live leases are extended (§5.2 Hub
// restart), and a new Server comes up. Nothing in memory survives.
func (e *env) restart() {
	e.t.Helper()
	e.http.Close()
	if err := e.db.Close(); err != nil {
		e.t.Fatal(err)
	}
	var err error
	if e.db, err = store.Open(e.dbPath); err != nil {
		e.t.Fatal(err)
	}
	if err := e.db.ExtendLiveLeases(context.Background(), e.clk.Now().Add(wire.LeaseExpiry)); err != nil {
		e.t.Fatal(err)
	}
	e.start()
}

func (e *env) adapter(id string) *Adapter {
	return e.srv.Provider(config.Provider{ID: id, Type: config.TypeWorker, Trust: manifest.TrustLocal, Priority: 100})
}

func testJob() manifest.Job {
	dedupe := true
	return manifest.Job{Name: jobName, Run: []string{"make test"}, Retry: manifest.RetryInfra, Dedupe: &dedupe,
		Timeout: manifest.Duration(30 * time.Minute), Secrets: []string{secretName}, Workspace: manifest.WorkspaceClean}
}

func legOf(runID string) string { return runID + "-" + jobName }

// submit inserts a ready run with one leg, queued.
func (e *env) submit(runID string, j manifest.Job) { e.submitCommit(runID, commitSHA, j) }

func (e *env) submitCommit(runID, commit string, j manifest.Job) {
	e.t.Helper()
	in := store.NewRun{ID: runID, SubmissionID: "sub-" + runID, Project: "example-app", Target: jobName,
		Branch: "feature", CommitSHA: commit, Now: e.clk.Now(),
		Ready: &store.SourceReady{TreeSHA: "tree-" + runID, Now: e.clk.Now(),
			Legs: []store.NewLeg{{ID: legOf(runID), Job: j, InputHash: "hash-" + runID, Cacheable: true}}}}
	if _, created, err := e.db.SubmitRun(context.Background(), in); err != nil || !created {
		e.t.Fatalf("SubmitRun(%s): created=%v err=%v", runID, created, err)
	}
}

// claim is the scheduler's ClaimLeg for a worker: lease armed at claim + 60s.
func (e *env) claim(runID, attemptID, providerID string) {
	e.t.Helper()
	now := e.clk.Now()
	_, err := e.db.ClaimLeg(context.Background(), store.Claim{LegID: legOf(runID), AttemptID: attemptID,
		ProviderID: providerID, Platform: "linux/arm64", Capacity: 100, LeaseExpiresAt: now.Add(wire.LeaseExpiry), Now: now})
	if err != nil {
		e.t.Fatalf("ClaimLeg(%s): %v", attemptID, err)
	}
}

// lease submits a run, claims it for the provider and marks it dispatched,
// as the scheduler and the attempt runner would. The attempt ID is "a-"+runID.
func (e *env) lease(runID, providerID string) string {
	e.t.Helper()
	id := "a-" + runID
	e.submit(runID, testJob())
	e.claim(runID, id, providerID)
	if err := e.db.MarkDispatched(context.Background(), id, store.Dispatched{ExternalID: id}, e.clk.Now()); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) attempt(id string) store.AttemptDetail {
	e.t.Helper()
	d, err := e.db.GetAttempt(context.Background(), id)
	if err != nil {
		e.t.Fatalf("GetAttempt(%s): %v", id, err)
	}
	return d
}

func (e *env) logFile(id string) string {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.home, "logs", id+".log"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		e.t.Fatal(err)
	}
	return string(b)
}

// heldWaiter returns the provider's held sync, waiting up to waitLimit for one
// other than not to be registered.
func (e *env) heldWaiter(providerID string, not *waiter) *waiter {
	e.t.Helper()
	deadline := time.Now().Add(waitLimit)
	for time.Now().Before(deadline) {
		e.srv.mu.Lock()
		w := e.srv.held[providerID]
		e.srv.mu.Unlock()
		if w != nil && w != not {
			return w
		}
		time.Sleep(time.Millisecond)
	}
	e.t.Fatalf("no held sync for %s", providerID)
	return nil
}

// state renders everything a fenced call must leave unchanged: the run with
// its legs and attempts, the attempt's log file and its artifacts.
func (e *env) state(runID, attemptID string) string {
	e.t.Helper()
	d, err := e.db.GetRun(context.Background(), runID)
	if err != nil {
		e.t.Fatal(err)
	}
	d.Run.Version = 0 // a read never bumps it; zeroed so a caller can compare
	arts, err := e.files.ListArtifacts(attemptID)
	if err != nil {
		e.t.Fatal(err)
	}
	b, err := json.Marshal(struct {
		D    store.RunDetail
		Log  string
		Arts []fsstore.ArtifactInfo
	}{d, e.logFile(attemptID), arts})
	if err != nil {
		e.t.Fatal(err)
	}
	return string(b)
}

// ---- fake worker -----------------------------------------------------------

type fakeWorker struct {
	e       *env
	token   string
	boot    string
	session int64
}

func (e *env) worker(token string, bootAt time.Time) *fakeWorker {
	e.t.Helper()
	boot, err := wire.NewID(bootAt, rand.Reader)
	if err != nil {
		e.t.Fatal(err)
	}
	return &fakeWorker{e: e, token: token, boot: boot}
}

type reply struct {
	status int
	body   []byte
}

func (r reply) errBody(t *testing.T) wire.ErrorBody {
	t.Helper()
	var b wire.ErrorBody
	if err := json.Unmarshal(r.body, &b); err != nil {
		t.Fatalf("error body %q: %v", r.body, err)
	}
	return b
}

func (w *fakeWorker) do(method, path string, body []byte, session int64) reply {
	w.e.t.Helper()
	return doRequest(w.e.t, method, w.e.http.URL+path, body, w.token, session)
}

// doRequest sends one request without following redirects. An empty token
// sends no Authorization header; a session of 0 sends no session header.
func doRequest(t *testing.T, method, url string, body []byte, token string, session int64) reply {
	t.Helper()
	r, err := tryRequest(method, url, body, token, session)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// tryRequest is doRequest for a goroutine that is not the test's own.
func tryRequest(method, url string, body []byte, token string, session int64) (reply, error) {
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		return reply{}, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if session != 0 {
		req.Header.Set(wire.HeaderSession, strconv.FormatInt(session, 10))
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return reply{}, err
	}
	return reply{status: resp.StatusCode, body: b}, nil
}

func (w *fakeWorker) syncReq(session int64, leases []wire.LeaseReport) wire.SyncRequest {
	return wire.SyncRequest{Session: session, BootID: w.boot, Version: "0.1.0",
		Caps: wire.WorkerCaps{OS: "linux", Arch: "arm64", Docker: true, Tags: []string{"rust"}, Slots: 2},
		Load: wire.WorkerLoad{CPU: 0.25, MemFreeMB: 9000, DiskFreeMB: 80000, Accepting: true}, Leases: leases}
}

// rawSync posts one sync and returns the raw answer.
func (w *fakeWorker) rawSync(session int64, leases ...wire.LeaseReport) reply {
	w.e.t.Helper()
	b, err := json.Marshal(w.syncReq(session, leases))
	if err != nil {
		w.e.t.Fatal(err)
	}
	return doRequest(w.e.t, http.MethodPost, w.e.http.URL+"/v1/worker/sync", b, w.token, 0)
}

// syncAsync posts a sync from another goroutine; the test awaits the answer.
func (w *fakeWorker) syncAsync(session int64, leases ...wire.LeaseReport) <-chan reply {
	b, err := json.Marshal(w.syncReq(session, leases))
	if err != nil {
		w.e.t.Fatal(err)
	}
	url := w.e.http.URL + "/v1/worker/sync"
	return async(func() reply {
		r, err := tryRequest(http.MethodPost, url, b, w.token, 0)
		if err != nil {
			return reply{status: -1, body: []byte(err.Error())}
		}
		return r
	})
}

func decodeSync(t *testing.T, r reply) wire.SyncResponse {
	t.Helper()
	if r.status != http.StatusOK {
		t.Fatalf("sync answered %d: %s", r.status, r.body)
	}
	var out wire.SyncResponse
	if err := json.Unmarshal(r.body, &out); err != nil {
		t.Fatalf("sync body %q: %v", r.body, err)
	}
	return out
}

// hello starts a session and remembers its epoch.
func (w *fakeWorker) hello() wire.SyncResponse {
	w.e.t.Helper()
	out := decodeSync(w.e.t, w.rawSync(0))
	w.session = out.Session
	return out
}

// sync is a normal sync of the worker's session that must succeed.
func (w *fakeWorker) sync(leases ...wire.LeaseReport) wire.SyncResponse {
	w.e.t.Helper()
	return decodeSync(w.e.t, w.rawSync(w.session, leases...))
}

func running(ids ...string) []wire.LeaseReport {
	var out []wire.LeaseReport
	for _, id := range ids {
		out = append(out, wire.LeaseReport{ID: id, State: wire.LeaseRunning})
	}
	return out
}

func (w *fakeWorker) postLog(lease string, at int64, data string, complete bool) reply {
	w.e.t.Helper()
	path := fmt.Sprintf("/v1/leases/%s/logs?offset=%d", lease, at)
	if complete {
		path += "&complete=1"
	}
	return w.do(http.MethodPost, path, []byte(data), w.session)
}

func (w *fakeWorker) putArtifact(lease, rel, data string) reply {
	w.e.t.Helper()
	return w.do(http.MethodPut, "/v1/leases/"+lease+"/artifacts/"+rel, []byte(data), w.session)
}

func (w *fakeWorker) postResult(lease string, res wire.Result) reply {
	w.e.t.Helper()
	b, err := json.Marshal(res)
	if err != nil {
		w.e.t.Fatal(err)
	}
	return w.do(http.MethodPost, "/v1/leases/"+lease+"/result", b, w.session)
}

func result(lease string, o wire.Outcome, exit int) wire.Result {
	return wire.Result{V: wire.ResultVersion, Attempt: lease, Job: jobName, ExpectedSHA: commitSHA,
		ObservedSHA: commitSHA, Outcome: o, ExitCode: exit, StartedAt: t0.Unix(), FinishedAt: t0.Unix(),
		Artifacts: wire.ArtifactsComplete}
}

// acquire delivers the lease to the worker and acknowledges it, as a
// well-behaved worker does: one sync receives it, the next lists it running.
func (w *fakeWorker) acquire(lease string) wire.Assignment {
	w.e.t.Helper()
	rep := w.sync()
	for _, a := range rep.Assign {
		if a.LeaseID == lease {
			w.sync(running(lease)...)
			return a
		}
	}
	w.e.t.Fatalf("lease %s not assigned: %+v", lease, rep)
	return wire.Assignment{}
}

// async runs f in a goroutine and returns its result on a channel.
func async[T any](f func() T) <-chan T {
	ch := make(chan T, 1)
	go func() { ch <- f() }()
	return ch
}

func await[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(waitLimit):
		t.Fatalf("%s did not answer within %v", what, waitLimit)
	}
	var zero T
	return zero
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func wantStatus(t *testing.T, r reply, status int, what string) {
	t.Helper()
	if r.status != status {
		t.Fatalf("%s: status %d, want %d (body %s)", what, r.status, status, strings.TrimSpace(string(r.body)))
	}
}
