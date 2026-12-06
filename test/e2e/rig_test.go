//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// ---- small helpers ---------------------------------------------------------

// syncBuf is a bytes.Buffer shared by a writer goroutine and the test.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// waitFor polls cond every 50ms until it holds or the timeout ends the test.
// No wait here sleeps longer than 50ms at a time.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// randHex is a random token for test data ("s3cr3t-"+randHex is a secret).
func randHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// ---- child processes -------------------------------------------------------

// proc is a long-running child: a hub or a worker.
type proc struct {
	name   string
	cmd    *exec.Cmd
	stdout syncBuf
	stderr syncBuf
	done   chan struct{}
	err    error // cmd.Wait's result, valid once done is closed
}

func startProc(t *testing.T, name, dir string, env []string, args ...string) *proc {
	t.Helper()
	p := &proc{name: name, done: make(chan struct{})}
	p.cmd = exec.Command(ciproxyBin, args...)
	p.cmd.Dir = dir
	p.cmd.Env = env
	p.cmd.Stdout = &p.stdout
	p.cmd.Stderr = &p.stderr
	if err := p.cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", name, err)
	}
	trackProcess(p.cmd.Process)
	go func() {
		p.err = p.cmd.Wait()
		untrackProcess(p.cmd.Process)
		close(p.done)
	}()
	return p
}

func (p *proc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *proc) pid() int { return p.cmd.Process.Pid }

// kill ends the process at once (SIGKILL) and waits for it.
func (p *proc) kill() {
	_ = p.cmd.Process.Kill()
	<-p.done
}

// stop asks the process to exit and kills it when it does not within grace.
func (p *proc) stop(grace time.Duration) {
	if p.exited() {
		return
	}
	_ = terminate(p.cmd.Process)
	select {
	case <-p.done:
	case <-time.After(grace):
		p.kill()
	}
}

// ---- the rig: one hub, one config home, optionally a proxy and workers ------

type rigOpts struct {
	extraConfig string   // YAML appended to the hub's config.yaml
	hubEnv      []string // extra environment of the hub process only
	proxy       bool     // put an observing proxy between clients/workers and the hub
	spare       bool     // configure a second worker provider, "spare", of lower priority
}

type rig struct {
	t          *testing.T
	home       string // the hub's CIPROXY_HOME, written by `ciproxy init --local`
	workerHome string // the worker's own CIPROXY_HOME
	spareHome  string // the spare worker's CIPROXY_HOME (rigOpts.spare)
	scratch    string // job coordination files (pid files, release files)
	hubAddr    string
	hubURL     string // what clients and workers dial
	hub        *proc
	px         *proxy

	mu      sync.Mutex
	workers []*proc
	clients []*client
	dirs    []string // hold directories, for the leftover-process sweep
}

func newRig(t *testing.T, o rigOpts) *rig {
	t.Helper()
	// Every directory is made before the cleanup is registered: cleanups run
	// last-in first-out, and the processes must stop before their files go.
	r := &rig{t: t, home: t.TempDir(), workerHome: t.TempDir(), spareHome: t.TempDir(), scratch: t.TempDir()}
	t.Cleanup(r.cleanup)

	env := append(baseEnv(), "CIPROXY_HOME="+r.home)
	cmd := exec.Command(ciproxyBin, "init", "--local")
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ciproxy init --local: %v\n%s", err, out)
	}
	cfgPath := filepath.Join(r.home, "config.yaml")
	cfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	const fixed = "listen: 127.0.0.1:7878"
	if !bytes.Contains(cfg, []byte(fixed)) {
		t.Fatalf("init --local no longer writes %q: the rig must be updated\n%s", fixed, cfg)
	}
	cfg = bytes.Replace(cfg, []byte(fixed), []byte("listen: 127.0.0.1:0"), 1)
	if o.spare {
		const local = `priority: 100, token: "file:secrets/worker.token"}`
		if !bytes.Contains(cfg, []byte(local)) {
			t.Fatalf("init --local no longer writes the provider line the rig extends\n%s", cfg)
		}
		spare := "\n  - {id: spare, type: worker, trust: local, priority: 50, token: \"file:secrets/spare.token\"}"
		cfg = bytes.Replace(cfg, []byte(local), []byte(local+spare), 1)
		if err := os.WriteFile(filepath.Join(r.home, "secrets", "spare.token"), []byte(randHex(t, 16)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg = append(cfg, []byte("\n"+o.extraConfig+"\n")...)
	if err := os.WriteFile(cfgPath, cfg, 0o600); err != nil {
		t.Fatal(err)
	}

	r.hub = startProc(t, "hub", r.home, append(env, o.hubEnv...), "hub")
	waitFor(t, 20*time.Second, "the hub to print its address", func() bool {
		if r.hub.exited() {
			t.Fatalf("hub exited at start: %v\nstderr: %s", r.hub.err, r.hub.stderr.String())
		}
		m := regexp.MustCompile(`listening on (\S+)`).FindStringSubmatch(r.hub.stdout.String())
		if m == nil {
			return false
		}
		r.hubAddr = m[1]
		return true
	})
	r.hubURL = "http://" + r.hubAddr
	waitFor(t, 20*time.Second, "the hub's /healthz", func() bool {
		resp, err := http.Get(r.hubURL + "/healthz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	if o.proxy {
		r.px = newProxy(t, r.hubAddr)
		r.hubURL = r.px.url
	}
	return r
}

func (r *rig) cleanup() {
	t := r.t
	r.mu.Lock()
	clients, workers, dirs := r.clients, r.workers, r.dirs
	r.mu.Unlock()
	for _, c := range clients {
		c.kill()
	}
	for _, w := range workers {
		w.stop(20 * time.Second)
	}
	r.hub.stop(20 * time.Second)
	if r.px != nil {
		r.px.close()
	}
	// A job a killed worker left behind is not part of any test's claim.
	for _, d := range dirs {
		for _, pid := range pidFiles(d) {
			if processAlive(pid) {
				if p, err := os.FindProcess(pid); err == nil {
					_ = p.Kill()
				}
			}
		}
	}
	if t.Failed() {
		t.Logf("hub stderr:\n%s", tail(r.hub.stderr.String(), 4000))
		for i, w := range workers {
			t.Logf("worker %d stderr:\n%s", i+1, tail(w.stderr.String(), 4000))
		}
	}
}

func tail(s string, n int) string {
	if len(s) > n {
		return "..." + s[len(s)-n:]
	}
	return s
}

// startWorker starts a `ciproxy worker` process in the rig's worker home. A
// second call with the first worker dead is a restart: same home, same work
// directory, same journal.
func (r *rig) startWorker() *proc { return r.startWorkerAs("local", r.workerHome, "worker.token") }

// startSpare starts the worker of the "spare" provider (rigOpts.spare).
func (r *rig) startSpare() *proc { return r.startWorkerAs("spare", r.spareHome, "spare.token") }

func (r *rig) startWorkerAs(id, home, tokenFile string) *proc {
	t := r.t
	t.Helper()
	token, err := os.ReadFile(filepath.Join(r.home, "secrets", tokenFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "secrets", "worker.token"), token, 0o600); err != nil {
		t.Fatal(err)
	}
	// The suite tests scheduling, logs and recovery, not backpressure: max_cpu
	// and min_free_mem_mb let a loaded host (a CI runner also running the
	// security suite) still accept the lease. Linux measures CPU as the busy
	// fraction since the last sample, which a busy runner keeps above 0.85.
	cfg := fmt.Sprintf("worker:\n  {id: %s, hub: %q, token: \"file:secrets/worker.token\", slots: 1, max_cpu: 1.0, min_free_mem_mb: 1}\n", id, r.hubURL)
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	w := startProc(t, "worker "+id, home, append(baseEnv(), "CIPROXY_HOME="+home), "worker")
	r.mu.Lock()
	r.workers = append(r.workers, w)
	r.mu.Unlock()
	waitFor(t, 20*time.Second, "the worker to start", func() bool {
		if w.exited() {
			t.Fatalf("worker exited at start: %v\nstderr: %s", w.err, w.stderr.String())
		}
		return strings.Contains(w.stdout.String(), "syncing with")
	})
	return w
}

// holdDir is a fresh directory for one job's pid and release files.
func (r *rig) holdDir() string {
	d, err := os.MkdirTemp(r.scratch, "hold-")
	if err != nil {
		r.t.Fatal(err)
	}
	r.mu.Lock()
	r.dirs = append(r.dirs, d)
	r.mu.Unlock()
	return d
}

// pidFiles returns the pids recorded by `hold` in dir, in no particular order.
func pidFiles(dir string) []int {
	entries, _ := os.ReadDir(dir)
	var pids []int
	for _, e := range entries {
		if s, ok := strings.CutPrefix(e.Name(), "pid-"); ok {
			if pid, err := strconv.Atoi(s); err == nil {
				pids = append(pids, pid)
			}
		}
	}
	return pids
}

// release lets every hold in dir finish with the exit code.
func release(t *testing.T, dir string, code int) {
	t.Helper()
	tmp := filepath.Join(dir, "release.tmp")
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(code)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, "release")); err != nil {
		t.Fatal(err)
	}
}

// waitHeld waits until a job announced itself in dir and returns its pid.
func waitHeld(t *testing.T, dir string) int {
	t.Helper()
	var pid int
	waitFor(t, 60*time.Second, "the job to start on the worker", func() bool {
		pids := pidFiles(dir)
		if len(pids) == 0 {
			return false
		}
		pid = pids[0]
		return true
	})
	return pid
}

// ---- the client: `ciproxy run ...` and friends as subprocesses --------------

type result struct {
	stdout, stderr string
	code           int
}

type client struct {
	cmd    *exec.Cmd
	stdout syncBuf
	stderr syncBuf
	done   chan struct{}
	code   int
	exitAt time.Time
}

func (c *client) kill() {
	select {
	case <-c.done:
	default:
		_ = c.cmd.Process.Kill()
		<-c.done
	}
}

func (c *client) exited() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func (c *client) wait(t *testing.T, timeout time.Duration) result {
	t.Helper()
	select {
	case <-c.done:
	case <-time.After(timeout):
		c.kill()
		t.Fatalf("%v did not finish within %v\nstdout: %s\nstderr: %s", c.cmd.Args, timeout, c.stdout.String(), c.stderr.String())
	}
	return result{stdout: c.stdout.String(), stderr: c.stderr.String(), code: c.code}
}

// start runs ciproxy with args in the repository. onLine, when set, is called
// with each stdout line and the time it was read.
func (r *rig) start(g *repo, onLine func(line string, at time.Time), args ...string) *client {
	t := r.t
	t.Helper()
	c := &client{done: make(chan struct{})}
	c.cmd = exec.Command(ciproxyBin, args...)
	c.cmd.Dir = g.dir
	c.cmd.Env = append(baseEnv(), "CIPROXY_HOME="+r.home, "CIPROXY_HUB_URL="+r.hubURL)
	c.cmd.Stderr = &c.stderr
	out, err := c.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.cmd.Start(); err != nil {
		t.Fatalf("start %v: %v", args, err)
	}
	trackProcess(c.cmd.Process)
	r.mu.Lock()
	r.clients = append(r.clients, c)
	r.mu.Unlock()
	go func() {
		br := bufio.NewReader(out)
		for {
			line, err := br.ReadString('\n')
			if line != "" {
				at := time.Now()
				c.stdout.Write([]byte(line))
				if onLine != nil {
					onLine(strings.TrimRight(line, "\r\n"), at)
				}
			}
			if err != nil {
				break
			}
		}
		werr := c.cmd.Wait()
		c.exitAt = time.Now()
		var ee *exec.ExitError
		switch {
		case werr == nil:
		case errors.As(werr, &ee):
			c.code = ee.ExitCode()
		default:
			c.code = -1
		}
		untrackProcess(c.cmd.Process)
		close(c.done)
	}()
	return c
}

// run is start and wait, with a generous bound on one invocation.
func (r *rig) run(g *repo, args ...string) result {
	r.t.Helper()
	return r.start(g, nil, args...).wait(r.t, 120*time.Second)
}

// status returns the run view `ciproxy status <id> --json` prints.
func (r *rig) status(g *repo, runID string) wire.Run {
	r.t.Helper()
	res := r.run(g, "status", runID, "--json")
	if res.code != 0 {
		r.t.Fatalf("status %s: exit %d\n%s", runID, res.code, res.stderr)
	}
	var run wire.Run
	if err := json.Unmarshal([]byte(res.stdout), &run); err != nil {
		r.t.Fatalf("status --json: %v\n%s", err, res.stdout)
	}
	return run
}

// runJSON is the final object of `run --json` (DESIGN §1).
type runJSON struct {
	RunID    string `json:"run_id"`
	State    string `json:"state"`
	ExitCode int    `json:"exit_code"`
	Legs     []struct {
		Job        string          `json:"job"`
		State      string          `json:"state"`
		Reason     string          `json:"reason"`
		ExitCode   *int            `json:"exit_code"`
		Provider   string          `json:"provider"`
		Attempts   int             `json:"attempts"`
		CachedFrom string          `json:"cached_from"`
		Artifacts  []wire.Artifact `json:"artifacts"`
	} `json:"legs"`
}

func parseRunJSON(t *testing.T, res result) runJSON {
	t.Helper()
	var out runJSON
	if err := json.Unmarshal([]byte(res.stdout), &out); err != nil {
		t.Fatalf("run --json stdout is not one JSON object: %v\nstdout: %q\nstderr: %s", err, res.stdout, res.stderr)
	}
	return out
}

// runIDFromStderr reads the run ID from "ciproxy: run <id> submitted ...".
func runIDFromStderr(s string) string {
	m := regexp.MustCompile(`run ([A-Za-z0-9_-]+) submitted`).FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	return m[1]
}

// ---- a git repository and its manifest -------------------------------------

type repo struct {
	t   *testing.T
	dir string
}

// newRepo makes a repository with .ciproxy.yaml (and files) in one commit on
// main. It is never pushed anywhere.
func newRepo(t *testing.T, manifest string, files map[string]string) *repo {
	t.Helper()
	g := &repo{t: t, dir: t.TempDir()}
	g.git("init", "-q", "-b", "main")
	g.write(".ciproxy.yaml", manifest)
	for name, content := range files {
		g.write(name, content)
	}
	g.commit("initial")
	return g
}

func (g *repo) git(args ...string) string {
	g.t.Helper()
	full := append([]string{"-c", "user.name=e2e", "-c", "user.email=dev@example.com", "-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = g.dir
	cmd.Env = baseEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		g.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (g *repo) write(rel, content string) {
	g.t.Helper()
	p := filepath.Join(g.dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		g.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		g.t.Fatal(err)
	}
}

// commit stages everything and commits it, returning the new commit.
func (g *repo) commit(msg string) string {
	g.t.Helper()
	g.git("add", "-A")
	g.git("commit", "-q", "-m", msg)
	return g.git("rev-parse", "HEAD")
}

// jobDef is one job of a generated manifest.
type jobDef struct {
	Name       string
	Run        []string // shell lines; use toolLine for anything platform-specific
	Artifacts  []string
	Secrets    []string
	CacheKey   string
	CachePaths []string
}

func quoteYAML(s string) string {
	b, _ := json.Marshal(s) // a JSON string is a valid YAML double-quoted scalar
	return string(b)
}

func quoteList(items []string) string {
	q := make([]string, len(items))
	for i, s := range items {
		q[i] = quoteYAML(s)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

// manifestYAML renders a manifest for project example-app.
func manifestYAML(jobs ...jobDef) string {
	var b strings.Builder
	b.WriteString("version: 1\nproject: example-app\njobs:\n")
	for _, j := range jobs {
		fmt.Fprintf(&b, "  %s:\n", j.Name)
		if len(j.Secrets) > 0 {
			fmt.Fprintf(&b, "    secrets: %s\n", quoteList(j.Secrets))
		}
		if len(j.Artifacts) > 0 {
			fmt.Fprintf(&b, "    artifacts: %s\n", quoteList(j.Artifacts))
		}
		if j.CacheKey != "" {
			fmt.Fprintf(&b, "    cache:\n      - key: %s\n        paths: %s\n", quoteYAML(j.CacheKey), quoteList(j.CachePaths))
		}
		b.WriteString("    run:\n")
		for _, line := range j.Run {
			fmt.Fprintf(&b, "      - %s\n", quoteYAML(line))
		}
	}
	return b.String()
}

// ---- the observing proxy ----------------------------------------------------

// proxy sits between the clients and the worker on one side and the hub on the
// other. It forwards untouched and records two kinds of moment, so the latency
// test can time the hub's side of an assignment from outside the hub:
//
//   - ready: a POST /v1/runs the hub answered "ready" (the commit was already
//     pinned, so the run was ready in that call). The time is when the request
//     arrived at the proxy, so it includes the hub's handling of the request.
//   - lease: the first sync reply that carried a given lease to the worker,
//     timed when the proxy had read the reply body, a loopback hop before the
//     worker could.
type proxy struct {
	url string
	srv *http.Server

	mu     sync.Mutex
	ready  []time.Time
	pend   int // submissions answered "pending" (the source still had to upload)
	leases []time.Time
	seen   map[string]bool
}

type arrivalKey struct{}

func newProxy(t *testing.T, hubAddr string) *proxy {
	t.Helper()
	target, err := url.Parse("http://" + hubAddr)
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{seen: map[string]bool{}}
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.FlushInterval = -1
	rp.ModifyResponse = p.observe
	rp.ErrorLog = nil
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p.url = "http://" + ln.Addr().String()
	p.srv = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rp.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), arrivalKey{}, time.Now())))
	})}
	go p.srv.Serve(ln)
	return p
}

func (p *proxy) close() { _ = p.srv.Close() }

func (p *proxy) observe(resp *http.Response) error {
	req := resp.Request
	switch {
	case req.Method == http.MethodPost && req.URL.Path == "/v1/runs":
		body, err := readBack(resp)
		if err != nil {
			return nil
		}
		var sr wire.SubmitResponse
		if json.Unmarshal(body, &sr) != nil {
			return nil
		}
		at, _ := req.Context().Value(arrivalKey{}).(time.Time)
		p.mu.Lock()
		defer p.mu.Unlock()
		if sr.Source == wire.SourceReady {
			p.ready = append(p.ready, at)
		} else {
			p.pend++
		}
	case req.Method == http.MethodPost && req.URL.Path == "/v1/worker/sync":
		body, err := readBack(resp)
		if err != nil {
			return nil
		}
		now := time.Now()
		var sr struct {
			Assign []struct {
				LeaseID string `json:"lease_id"`
			} `json:"assign"`
		}
		if json.Unmarshal(body, &sr) != nil {
			return nil
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, a := range sr.Assign {
			if !p.seen[a.LeaseID] {
				p.seen[a.LeaseID] = true
				p.leases = append(p.leases, now)
			}
		}
	}
	return nil
}

// readBack reads the whole response body and puts it back for the caller.
func readBack(resp *http.Response) ([]byte, error) {
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(b))
	return b, nil
}

// take returns what the proxy saw since the last call and forgets it.
func (p *proxy) take() (ready, leases []time.Time, pending int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ready, leases, pending = p.ready, p.leases, p.pend
	p.ready, p.leases, p.pend = nil, nil, 0
	return
}
