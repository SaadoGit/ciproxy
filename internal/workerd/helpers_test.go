package workerd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/sysload"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

const (
	testToken   = "worker-token-test"
	testProject = "example-app"
	testJob     = "fast"
	testLease   = "lease-1"
)

func init() {
	// Tests run many short loops: shrink the pacing (they never run in parallel).
	logEvery, retryFirst, retryMax, minSyncGap = 30*time.Millisecond, 10*time.Millisecond, 40*time.Millisecond, 5*time.Millisecond
	fencePoll, shutdownGrace, staleWait = 20*time.Millisecond, 20*time.Second, 10*time.Second
	dockerProbe = func() (string, bool) { return "", false }
}

// scriptFor picks the entry written in the default job shell of this OS.
func scriptFor(unix, windows string) string {
	if runtime.GOOS == "windows" {
		return windows
	}
	return unix
}

func needShell(t *testing.T) {
	t.Helper()
	shell := scriptFor("bash", "pwsh")
	if _, err := exec.LookPath(shell); err != nil {
		t.Skipf("the default job shell %s of %s is not installed", shell, runtime.GOOS)
	}
}

// Jobs the tests run. heartbeat writes started.txt, then appends to beat.txt
// every 100ms until it is killed.
var (
	heartbeat = scriptFor(
		"echo started > started.txt; while true; do echo x >> beat.txt; sleep 0.1; done",
		"Set-Content started.txt started; while ($true) { Add-Content beat.txt x; Start-Sleep -Milliseconds 100 }")
	threeLines = scriptFor(
		"echo line-one; sleep 0.3; echo line-two; sleep 0.3; echo line-three",
		"Write-Output line-one; Start-Sleep -Milliseconds 300; Write-Output line-two; Start-Sleep -Milliseconds 300; Write-Output line-three")
)

// ---- git -------------------------------------------------------------------------

// testBundle makes a repository with one commit and returns the commit and a
// bundle of it, the way the hub serves one (a pinned ref).
func testBundle(t *testing.T) (commit string, bundle []byte) {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) string {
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
	git("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-q", "-m", "first")
	commit = git("rev-parse", "HEAD")
	git("update-ref", "refs/ciproxy/runs/r1", commit)
	out := filepath.Join(t.TempDir(), "run.bundle")
	git("bundle", "create", out, "refs/ciproxy/runs/r1")
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return commit, b
}

// ---- the clock --------------------------------------------------------------------

// testClock is the real clock plus an offset the test advances: the monotonic
// reading survives Add, so deadline arithmetic is the production arithmetic.
type testClock struct{ offset atomic.Int64 }

func (c *testClock) Now() time.Time          { return time.Now().Add(time.Duration(c.offset.Load())) }
func (c *testClock) Advance(d time.Duration) { c.offset.Add(int64(d)) }

// ---- a protocol-level hub ----------------------------------------------------------

// fakeHub is a hub that speaks §5.2 over real HTTP and does only what a test
// asks of it. An assignment is repeated until a sync lists the lease, like the
// real hub does.
type fakeHub struct {
	t      *testing.T
	srv    *httptest.Server
	commit string
	bundle []byte

	mu       sync.Mutex
	ttl      int
	assign   []wire.Assignment // not yet listed by a sync
	cancel   []string
	unknown  []string
	syncs    []syncSeen
	mode     string // "" answers; "block" never answers a non-hello sync; "503" answers 503
	boot     string
	session  int64
	staleOne bool // answer the next non-hello sync with 409
	release  chan struct{}
	// bundleStatus, when set, is what the bundle route answers (a refusal).
	bundleStatus int
	// sentCount is how many replies carried each lease as an assignment.
	sentCount map[string]int

	logBuf   []byte
	logDone  bool
	wrongOff func(offset int64, have int) (int64, bool) // returns an offset to 409 with
	results  []wire.Result
	arts     map[string][]byte
	bundles  int
	haves    [][]string
}

type syncSeen struct {
	req wire.SyncRequest
	at  time.Time
}

func newFakeHub(t *testing.T) *fakeHub {
	t.Helper()
	h := &fakeHub{t: t, ttl: 45, arts: map[string][]byte{}, release: make(chan struct{}), sentCount: map[string]int{}}
	h.commit, h.bundle = testBundle(t)
	h.srv = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.srv.Close)
	return h
}

// give queues an assignment of script (one run entry) for the lease.
func (h *fakeHub) give(lease, script string, artifacts ...string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.assign = append(h.assign, wire.Assignment{LeaseID: lease, Project: testProject, Commit: h.commit, TimeoutS: 60,
		Job: manifest.Job{Name: testJob, Run: []string{script}, Artifacts: artifacts, Timeout: manifest.Duration(time.Minute)}})
}

func (h *fakeHub) set(f func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f()
}

func (h *fakeHub) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.URL.Path == "/v1/worker/sync" {
		h.sync(w, r)
		return
	}
	h.mu.Lock()
	ok := r.Header.Get(wire.HeaderSession) == strconv.FormatInt(h.session, 10) && h.session != 0
	h.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusConflict, wire.ErrorBody{Code: wire.CodeStale})
		return
	}
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/v1/leases/"), "/", 3)
	switch {
	case len(parts) >= 2 && parts[1] == "bundle":
		h.mu.Lock()
		h.bundles++
		h.haves = append(h.haves, r.URL.Query()["have"])
		refuse := h.bundleStatus
		h.mu.Unlock()
		if refuse != 0 {
			writeJSON(w, refuse, wire.ErrorBody{Code: wire.CodeNotFound})
			return
		}
		_, _ = w.Write(h.bundle)
	case len(parts) >= 2 && parts[1] == "logs":
		h.logs(w, r)
	case len(parts) == 3 && parts[1] == "artifacts":
		b := readAll(r)
		h.mu.Lock()
		h.arts[parts[2]] = b
		h.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case len(parts) >= 2 && parts[1] == "result":
		var res wire.Result
		_ = json.Unmarshal(readAll(r), &res)
		h.mu.Lock()
		h.results = append(h.results, res)
		h.mu.Unlock()
		writeJSON(w, http.StatusOK, struct{}{})
	default:
		http.NotFound(w, r)
	}
}

func (h *fakeHub) sync(w http.ResponseWriter, r *http.Request) {
	var req wire.SyncRequest
	if err := json.Unmarshal(readAll(r), &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	h.mu.Lock()
	h.syncs = append(h.syncs, syncSeen{req, time.Now()})
	mode, ttl := h.mode, h.ttl
	if req.Session != 0 && (mode == "503" || h.staleOne) {
		stale, boot := h.staleOne, h.boot
		h.staleOne = false
		h.mu.Unlock()
		if stale {
			writeJSON(w, http.StatusConflict, wire.ErrorBody{Code: wire.CodeStale, BootID: boot})
		} else {
			writeJSON(w, http.StatusServiceUnavailable, wire.ErrorBody{Code: wire.CodeUnavailable})
		}
		return
	}
	if req.Session != 0 && mode == "block" { // the hub does not answer until release is closed
		h.mu.Unlock()
		select {
		case <-r.Context().Done():
			return
		case <-h.release:
		}
		h.mu.Lock()
	}
	if req.Session == 0 {
		h.session++
		h.boot = req.BootID
	}
	listed := map[string]bool{}
	for _, l := range req.Leases {
		listed[l.ID] = true
	}
	var keep []wire.Assignment
	for _, a := range h.assign {
		if !listed[a.LeaseID] {
			keep = append(keep, a)
		}
	}
	h.assign = keep
	for _, a := range keep {
		h.sentCount[a.LeaseID]++
	}
	resp := wire.SyncResponse{Session: h.session, LeaseTTLS: ttl, Assign: append([]wire.Assignment{}, keep...),
		Cancel: append([]string{}, h.cancel...), Unknown: append([]string{}, h.unknown...)}
	h.mu.Unlock()
	if len(resp.Assign)+len(resp.Cancel)+len(resp.Unknown) == 0 && req.Session != 0 {
		select { // a held sync
		case <-time.After(20 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *fakeHub) logs(w http.ResponseWriter, r *http.Request) {
	off, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	chunk := readAll(r)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.wrongOff != nil {
		if to, bad := h.wrongOff(off, len(h.logBuf)); bad {
			h.logBuf = h.logBuf[:to]
			writeJSON(w, http.StatusConflict, wire.ErrorBody{Code: wire.CodeWrongOffset, RawOffset: &to})
			return
		}
	}
	if off != int64(len(h.logBuf)) {
		at := int64(len(h.logBuf))
		writeJSON(w, http.StatusConflict, wire.ErrorBody{Code: wire.CodeWrongOffset, RawOffset: &at})
		return
	}
	h.logBuf = append(h.logBuf, chunk...)
	if r.URL.Query().Get("complete") == "1" {
		h.logDone = true
	}
	writeJSON(w, http.StatusOK, wire.LogAck{RawOffset: int64(len(h.logBuf))})
}

func (h *fakeHub) snapshot() (syncs []syncSeen, results []wire.Result, log string, done bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]syncSeen{}, h.syncs...), append([]wire.Result{}, h.results...), string(h.logBuf), h.logDone
}

func (h *fakeHub) resultCount() int {
	_, res, _, _ := h.snapshot()
	return len(res)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func readAll(r *http.Request) []byte {
	var b strings.Builder
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			return []byte(b.String())
		}
	}
}

// ---- running a worker ---------------------------------------------------------------

// workerRun is a worker running against a hub.
type workerRun struct {
	t      *testing.T
	dir    string
	cancel context.CancelFunc
	done   chan error
}

func (h *fakeHub) opts(t *testing.T, dir string) Options {
	return Options{Hub: h.srv.URL, Token: testToken, ID: "mac-1", Slots: 2, Tags: []string{"rust"}, WorkDir: dir,
		MaxCPU: 0.85, MinFreeMemMB: 2048, Version: "0.0.0-test", Logf: t.Logf,
		Load: func(string) (sysload.Sample, error) {
			return sysload.Sample{CPU: 0.1, MemFreeMB: 8192, DiskFreeMB: 80000}, nil
		}}
}

// startWorker runs opt until the test ends (or stop is called).
func startWorker(t *testing.T, opt Options) *workerRun {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &workerRun{t: t, dir: opt.WorkDir, cancel: cancel, done: make(chan error, 1)}
	go func() { r.done <- Run(ctx, opt) }()
	t.Cleanup(func() { r.stop() })
	return r
}

// stop shuts the worker down and fails the test if it does not return.
func (r *workerRun) stop() {
	r.cancel()
	select {
	case err := <-r.done:
		if err != nil {
			r.t.Errorf("Run: %v", err)
		}
		r.done <- nil
	case <-time.After(30 * time.Second):
		r.t.Fatal("the worker did not stop")
	}
}

// jobDir is the workspace of the first slot of the test job.
func (r *workerRun) jobDir() string {
	return filepath.Join(r.dir, "ws", testProject, testJob, "0")
}

// eventually polls cond until it holds, or fails the test.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func fileSize(p string) int64 {
	fi, err := os.Stat(p)
	if err != nil {
		return -1
	}
	return fi.Size()
}

// stopsGrowing waits until the file has not grown for quiet, and returns when
// it last grew. It fails the test if that takes longer than limit.
func stopsGrowing(t *testing.T, p string, quiet, limit time.Duration) time.Time {
	t.Helper()
	size, last, end := fileSize(p), time.Now(), time.Now().Add(limit)
	for time.Now().Before(end) {
		time.Sleep(10 * time.Millisecond)
		if s := fileSize(p); s != size {
			size, last = s, time.Now()
		} else if time.Since(last) >= quiet {
			return last
		}
	}
	t.Fatalf("%s kept growing: the job's tree was not killed", p)
	return last
}

// listings is how many syncs listed the lease, and how many of them as running.
func (h *fakeHub) listings(lease string) (all, running int) {
	syncs, _, _, _ := h.snapshot()
	for _, s := range syncs {
		for _, l := range s.req.Leases {
			if l.ID == lease {
				all++
				if l.State == wire.LeaseRunning {
					running++
				}
			}
		}
	}
	return all, running
}
