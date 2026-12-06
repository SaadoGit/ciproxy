//go:build e2e

package security

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// ---- small helpers ---------------------------------------------------------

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

// randHex is n random bytes as hex: every credential of this suite is one.
func randHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil { // WriteFile keeps an existing file's mode
		t.Fatal(err)
	}
}

func readToken(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// ---- child processes -------------------------------------------------------

type proc struct {
	name   string
	cmd    *exec.Cmd
	stdout syncBuf
	stderr syncBuf
	done   chan struct{}
	err    error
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

func (p *proc) exitCode() int {
	var ee *exec.ExitError
	if errors.As(p.err, &ee) {
		return ee.ExitCode()
	}
	if p.err != nil {
		return -1
	}
	return 0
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
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

// ---- the hub ----------------------------------------------------------------

// workerDef is one worker provider of the hub's config.
type workerDef struct {
	id, trust string
	priority  int
}

type hubOpts struct {
	workers   []workerDef       // default: one "local" worker provider, trust local
	providers string            // YAML list items appended to providers:
	hubExtra  string            // YAML lines appended inside the hub: block (two-space indent)
	extra     string            // YAML appended to config.yaml (top-level blocks)
	hubEnv    []string          // extra environment of the hub process only
	homeFiles map[string]string // path under the hub's home → content, written 0600 before it starts
}

type hub struct {
	t       *testing.T
	root    string // a temp root; home sits three levels below it
	home    string // the hub's CIPROXY_HOME, made by `ciproxy init --local`
	addr    string
	url     string
	proc    *proc
	client  string            // the client token
	tokens  map[string]string // worker provider ID → its token
	workers []*proc
	mu      sync.Mutex
}

// newHome runs `ciproxy init --local` in a fresh home three levels below a
// temp root, so a path that climbs out of artifacts/<attempt> with up to
// four ".." still lands inside the root, where the test can see it.
func newHome(t *testing.T) (root, home string) {
	t.Helper()
	root = t.TempDir()
	home = filepath.Join(root, "a", "b", "home")
	if err := os.MkdirAll(filepath.Dir(home), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(ciproxyBin, "init", "--local")
	cmd.Env = append(baseEnv(), "CIPROXY_HOME="+home)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ciproxy init --local: %v\n%s", err, out)
	}
	return root, home
}

// hubConfig is the config.yaml the rig writes over the one init made: the
// same file: refs to init's token files, plus the test's own blocks.
func hubConfig(listen string, o hubOpts) string {
	var b strings.Builder
	b.WriteString("client:\n  hub: http://127.0.0.1:7878\n  token: file:secrets/client.token\n")
	fmt.Fprintf(&b, "hub:\n  listen: %q\n  clients: [{name: local, token: \"file:secrets/client.token\"}]\n", listen)
	b.WriteString(o.hubExtra)
	b.WriteString("providers:\n")
	for _, w := range o.workers {
		fmt.Fprintf(&b, "  - {id: %s, type: worker, trust: %s, priority: %d, token: \"file:secrets/%s.token\"}\n",
			w.id, w.trust, w.priority, tokenFile(w.id))
	}
	b.WriteString(o.providers)
	b.WriteString("\n")
	b.WriteString(o.extra)
	b.WriteString("\n")
	return b.String()
}

// tokenFile is the token file name of a worker provider; init --local names
// the local worker's "worker.token".
func tokenFile(id string) string {
	if id == "local" {
		return "worker"
	}
	return id
}

func startHub(t *testing.T, o hubOpts) *hub {
	t.Helper()
	h := launchHub(t, o)
	h.addr = waitListening(t, h.proc)
	h.url = "http://" + h.addr
	return h
}

// launchHub writes the hub's home and starts `ciproxy hub` without waiting
// for it to listen, so a test can also watch a hub that refuses to start.
func launchHub(t *testing.T, o hubOpts) *hub {
	t.Helper()
	o = withDefaults(o)
	root, home := newHome(t)
	h := &hub{t: t, root: root, home: home, tokens: map[string]string{}}
	h.client = readToken(t, filepath.Join(home, "secrets", "client.token"))
	for _, w := range o.workers {
		p := filepath.Join(home, "secrets", tokenFile(w.id)+".token")
		if _, err := os.Stat(p); err != nil {
			writeFile(t, p, randHex(t, 16)+"\n", 0o600)
		}
		h.tokens[w.id] = readToken(t, p)
	}
	for rel, content := range o.homeFiles {
		writeFile(t, filepath.Join(home, rel), content, 0o600)
	}
	writeFile(t, filepath.Join(home, "config.yaml"), hubConfig("127.0.0.1:0", o), 0o600)
	t.Cleanup(h.cleanup)
	h.proc = startProc(t, "hub", home, append(append(baseEnv(), "CIPROXY_HOME="+home), o.hubEnv...), "hub")
	return h
}

func withDefaults(o hubOpts) hubOpts {
	if len(o.workers) == 0 {
		o.workers = []workerDef{{"local", "local", 100}}
	}
	return o
}

// waitListening waits for "listening on ADDR" and returns ADDR.
func waitListening(t *testing.T, p *proc) string {
	t.Helper()
	var addr string
	waitFor(t, 20*time.Second, p.name+" to print its address", func() bool {
		if p.exited() {
			t.Fatalf("%s exited at start: %v\nstderr: %s", p.name, p.err, p.stderr.String())
		}
		m := regexp.MustCompile(`listening on (\S+)`).FindStringSubmatch(p.stdout.String())
		if m != nil {
			addr = m[1]
		}
		return m != nil
	})
	return addr
}

func (h *hub) cleanup() {
	h.mu.Lock()
	workers := h.workers
	h.mu.Unlock()
	for _, w := range workers {
		w.stop(20 * time.Second)
	}
	h.proc.stop(20 * time.Second)
	if h.t.Failed() {
		h.t.Logf("hub stderr:\n%s", tail(h.proc.stderr.String(), 4000))
		for _, w := range workers {
			h.t.Logf("%s stdout:\n%s\nstderr:\n%s", w.name, tail(w.stdout.String(), 4000), tail(w.stderr.String(), 4000))
		}
	}
}

func tail(s string, n int) string {
	if len(s) > n {
		return "..." + s[len(s)-n:]
	}
	return s
}

// startWorker starts a real `ciproxy worker` for provider id in its own home,
// dialing hubURL (the hub, or a proxy in front of it).
func (h *hub) startWorker(id, hubURL string, env ...string) (*proc, string) {
	t := h.t
	t.Helper()
	home := filepath.Join(t.TempDir(), "worker-home")
	writeFile(t, filepath.Join(home, "secrets", "worker.token"), h.tokens[id]+"\n", 0o600)
	// The suite tests credentials, not backpressure: max_cpu and
	// min_free_mem_mb let a loaded or small host still accept the lease.
	cfg := fmt.Sprintf("worker:\n  {id: %s, hub: %q, token: \"file:secrets/worker.token\", slots: 1, max_cpu: 1.0, min_free_mem_mb: 1}\n", id, hubURL)
	writeFile(t, filepath.Join(home, "config.yaml"), cfg, 0o600)
	w := startProc(t, "worker "+id, home, append(append(baseEnv(), "CIPROXY_HOME="+home), env...), "worker")
	h.mu.Lock()
	h.workers = append(h.workers, w)
	h.mu.Unlock()
	waitFor(t, 20*time.Second, "the worker to start", func() bool {
		if w.exited() {
			t.Fatalf("worker exited at start: %v\nstderr: %s", w.err, w.stderr.String())
		}
		return strings.Contains(w.stdout.String(), "syncing with")
	})
	return w, home
}

// result is one finished CLI invocation.
type result struct {
	stdout, stderr string
	code           int
}

// cli runs `ciproxy args...` as a client of the hub, in dir.
func (h *hub) cli(dir string, args ...string) result {
	h.t.Helper()
	return runCLI(h.t, dir, append(baseEnv(), "CIPROXY_HOME="+h.home, "CIPROXY_HUB_URL="+h.url), 120*time.Second, args...)
}

func runCLI(t *testing.T, dir string, env []string, timeout time.Duration, args ...string) result {
	t.Helper()
	cmd := exec.Command(ciproxyBin, args...)
	cmd.Dir, cmd.Env = dir, env
	var out, errb syncBuf
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	trackProcess(cmd.Process)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("%v did not finish within %v\nstdout: %s\nstderr: %s", args, timeout, out.String(), errb.String())
	}
	untrackProcess(cmd.Process)
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		code = -1
	}
	return result{stdout: out.String(), stderr: errb.String(), code: code}
}

// submit runs `ciproxy run TARGET --detach` and returns the run ID.
func (h *hub) submit(g *repo, target string) string {
	h.t.Helper()
	res := h.cli(g.dir, "run", target, "--detach")
	m := regexp.MustCompile(`run ([A-Za-z0-9_-]+) submitted`).FindStringSubmatch(res.stderr)
	if res.code != 0 || m == nil {
		h.t.Fatalf("run %s --detach: exit %d\nstdout: %s\nstderr: %s", target, res.code, res.stdout, res.stderr)
	}
	return m[1]
}

// run is the run view, read with the client token.
func (h *hub) run(id string) wire.Run {
	h.t.Helper()
	st, body := call(h.t, "GET", h.url+"/v1/runs/"+id, h.client, "", nil)
	if st != http.StatusOK {
		h.t.Fatalf("GET run %s: %d %s", id, st, body)
	}
	var r wire.Run
	if err := json.Unmarshal(body, &r); err != nil {
		h.t.Fatal(err)
	}
	return r
}

// waitRun waits until the run is no longer active and returns it.
func (h *hub) waitRun(id string, timeout time.Duration) wire.Run {
	h.t.Helper()
	var r wire.Run
	waitFor(h.t, timeout, "run "+id+" to finish", func() bool {
		r = h.run(id)
		return r.State != wire.RunActive
	})
	return r
}

// ---- HTTP as a client or a worker -------------------------------------------

var httpc = &http.Client{
	Timeout:       40 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// call sends one request; token and session are sent when non-empty.
func call(t *testing.T, method, u, token, session string, body []byte) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, u, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if session != "" {
		req.Header.Set(wire.HeaderSession, session)
	}
	resp, err := httpc.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, u, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// raw sends one HTTP/1.1 request with target written byte for byte, so no
// client library cleans or re-encodes the path on the way.
func raw(t *testing.T, addr, method, target string, hdr map[string]string, body []byte) (int, []byte) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\nContent-Length: %d\r\n", method, target, addr, len(body))
	for k, v := range hdr {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	b.WriteString("\r\n")
	b.Write(body)
	if _, err := conn.Write(b.Bytes()); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("%s %s: reading the response: %v", method, target, err)
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, rb
}

func errCode(body []byte) wire.ErrorCode {
	var e wire.ErrorBody
	_ = json.Unmarshal(body, &e)
	return e.Code
}

// fakeWorker plays `ciproxy worker` over raw HTTP: the test decides every
// header and body it sends.
type fakeWorker struct {
	t      *testing.T
	url    string
	id     string
	token  string
	boot   string
	epoch  int64
	leases []wire.LeaseReport
}

func (h *hub) fakeWorker(id string) *fakeWorker {
	return &fakeWorker{t: h.t, url: h.url, id: id, token: h.tokens[id]}
}

var lastBoot struct {
	sync.Mutex
	id string
}

// newBootID is a time-sortable boot ID strictly greater than any this
// process made before.
func newBootID(t *testing.T) string {
	t.Helper()
	lastBoot.Lock()
	defer lastBoot.Unlock()
	for {
		id, err := wire.NewID(time.Now(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		if id > lastBoot.id {
			lastBoot.id = id
			return id
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (w *fakeWorker) request(session int64, boot string) []byte {
	b, _ := json.Marshal(wire.SyncRequest{Session: session, BootID: boot, Version: "0.1.0",
		Caps: wire.WorkerCaps{OS: runtime.GOOS, Arch: runtime.GOARCH, Slots: 1},
		Load: wire.WorkerLoad{CPU: 0.1, MemFreeMB: 8192, DiskFreeMB: 8192, Accepting: true}, Leases: w.leases})
	return b
}

// hello starts a new session with a new boot ID.
func (w *fakeWorker) hello() {
	w.t.Helper()
	w.boot = newBootID(w.t)
	w.leases = nil
	st, body := call(w.t, "POST", w.url+"/v1/worker/sync", w.token, "", w.request(0, w.boot))
	if st != http.StatusOK {
		w.t.Fatalf("hello as %s: %d %s", w.id, st, body)
	}
	var r wire.SyncResponse
	if err := json.Unmarshal(body, &r); err != nil || r.Session <= 0 {
		w.t.Fatalf("hello as %s: bad reply %s", w.id, body)
	}
	w.epoch = r.Session
}

func (w *fakeWorker) session() string { return strconv.FormatInt(w.epoch, 10) }

// waitAssign syncs until an assignment arrives, then lists it (acknowledged).
func (w *fakeWorker) waitAssign(timeout time.Duration) wire.Assignment {
	w.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st, body := call(w.t, "POST", w.url+"/v1/worker/sync", w.token, "", w.request(w.epoch, w.boot))
		if st != http.StatusOK {
			w.t.Fatalf("sync as %s: %d %s", w.id, st, body)
		}
		var r wire.SyncResponse
		if err := json.Unmarshal(body, &r); err != nil {
			w.t.Fatal(err)
		}
		if len(r.Assign) > 0 {
			a := r.Assign[0]
			w.leases = append(w.leases, wire.LeaseReport{ID: a.LeaseID, State: wire.LeaseRunning})
			w.syncOnce() // acknowledge, and mark it running
			return a
		}
	}
	w.t.Fatalf("no assignment for %s within %v", w.id, timeout)
	return wire.Assignment{}
}

// syncOnce sends one sync listing the held leases and returns its reply.
func (w *fakeWorker) syncOnce() wire.SyncResponse {
	w.t.Helper()
	st, body := call(w.t, "POST", w.url+"/v1/worker/sync", w.token, "", w.request(w.epoch, w.boot))
	if st != http.StatusOK {
		w.t.Fatalf("sync as %s: %d %s", w.id, st, body)
	}
	var r wire.SyncResponse
	if err := json.Unmarshal(body, &r); err != nil {
		w.t.Fatal(err)
	}
	return r
}

// ---- a git repository ----------------------------------------------------------

type repo struct {
	t   *testing.T
	dir string
}

func newRepo(t *testing.T, manifest string) *repo {
	t.Helper()
	g := &repo{t: t, dir: t.TempDir()}
	g.git("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(g.dir, ".ciproxy.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	g.git("add", "-A")
	g.git("commit", "-q", "-m", "initial")
	return g
}

func (g *repo) git(args ...string) string {
	g.t.Helper()
	full := append([]string{"-c", "user.name=security", "-c", "user.email=dev@example.com", "-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = g.dir
	cmd.Env = baseEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		g.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func quoteYAML(s string) string {
	b, _ := json.Marshal(s) // a JSON string is a valid YAML double-quoted scalar
	return string(b)
}

// ---- the recording proxy ------------------------------------------------------

// recorder forwards to the hub untouched and keeps the body of every log
// post a worker sends, in order.
type recorder struct {
	url string
	srv *http.Server

	mu    sync.Mutex
	posts [][]byte
}

func newRecorder(t *testing.T, hubAddr string) *recorder {
	t.Helper()
	target, _ := url.Parse("http://" + hubAddr)
	r := &recorder{}
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.FlushInterval = -1
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.url = "http://" + ln.Addr().String()
	r.srv = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost && strings.HasPrefix(req.URL.Path, "/v1/leases/") && strings.HasSuffix(req.URL.Path, "/logs") {
			b, _ := io.ReadAll(req.Body)
			req.Body = io.NopCloser(bytes.NewReader(b))
			if len(b) > 0 {
				r.mu.Lock()
				r.posts = append(r.posts, b)
				r.mu.Unlock()
			}
		}
		rp.ServeHTTP(w, req)
	})}
	go r.srv.Serve(ln)
	t.Cleanup(func() { _ = r.srv.Close() })
	return r
}

func (r *recorder) logPosts() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]byte(nil), r.posts...)
}

// ---- credential scanning -------------------------------------------------------

// forms are the encodings of a credential the scrubber is specified to
// catch (§6.3): raw, standard and URL-safe base64, URL-encoded.
func forms(v string) map[string]string {
	return map[string]string{
		"raw":    v,
		"base64": base64.StdEncoding.EncodeToString([]byte(v)),
		"b64url": base64.RawURLEncoding.EncodeToString([]byte(v)),
		"url":    url.QueryEscape(v),
	}
}

// assertAbsent fails for every credential form found in data.
func assertAbsent(t *testing.T, where string, data []byte, creds map[string]string) {
	t.Helper()
	for name, v := range creds {
		for form, f := range forms(v) {
			if bytes.Contains(data, []byte(f)) {
				t.Errorf("%s holds the %s (%s form)", where, name, form)
			}
		}
	}
}

// files returns every regular file under root, minus those skip names.
func files(t *testing.T, root string, skip func(rel string) bool) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) { // removed while we walked
				return nil
			}
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		if skip != nil && skip(filepath.ToSlash(rel)) {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		out[filepath.ToSlash(rel)] = b
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
