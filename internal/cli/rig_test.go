package cli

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
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/fsstore"
	"github.com/SaadoGit/ciproxy/internal/hub"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/mock"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

const (
	testToken    = "client-token-cli"
	testManifest = `version: 1
project: example-app
jobs:
  fast:
    requires: {os: linux, arch: amd64}
    artifacts: ["out/**"]
    run: ["echo fast"]
  slow:
    requires: {os: linux, arch: amd64}
    run: ["echo slow"]
groups:
  both: [fast, slow]
`
)

func jsonDecode(s string, v any) error { return json.Unmarshal([]byte(s), v) }

// syncBuffer is a buffer a command writes while a test reads it.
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

// eventually polls cond until it holds, or fails the test.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// fastRetries shrinks the client's retry pacing for the test.
func fastRetries(t *testing.T) {
	t.Helper()
	w, f, m := retryWindow, retryFirst, retryMax
	retryWindow, retryFirst, retryMax = 300*time.Millisecond, 10*time.Millisecond, 40*time.Millisecond
	t.Cleanup(func() { retryWindow, retryFirst, retryMax = w, f, m })
}

// ---- git -----------------------------------------------------------------------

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

// newRepo makes a repository with one commit holding manifestYAML, and makes
// it the working directory of the test (the commands read the current repo).
func newRepo(t *testing.T, manifestYAML string) string {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	commitFiles(t, dir, map[string]string{manifestFile: manifestYAML})
	t.Chdir(dir)
	return dir
}

func commitFiles(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "change")
	return git(t, dir, "rev-parse", "HEAD")
}

// ---- a real hub, in process ------------------------------------------------------

// fastClock is the hub's clock with time compressed 100×: the attempt runner's
// 5s poll, the 25s hold of a long-poll and the like cost milliseconds.
type fastClock struct{}

func (fastClock) Now() time.Time                         { return time.Now() }
func (fastClock) After(d time.Duration) <-chan time.Time { return time.After(d / 100) }

// rig is a hub serving real HTTP on a loopback port, with one mock provider
// that accepts every job of testManifest. It points the client commands at
// itself through CIPROXY_HOME, CIPROXY_TOKEN and CIPROXY_HUB_URL.
type rig struct {
	t      *testing.T
	home   string
	url    string
	vendor *mock.Vendor
	client *hubClient
}

// newRig starts the rig; hubYAML lines are added to the config's hub block.
func newRig(t *testing.T, hubYAML ...string) *rig {
	t.Helper()
	home := t.TempDir()
	path := filepath.Join(home, "config.yaml")
	yaml := "hub:\n  clients: [{name: dev, token: \"env:CIPROXY_TOKEN\"}]\n"
	for _, l := range hubYAML {
		yaml += "  " + l + "\n"
	}
	yaml += "routing: {queue_timeout: 1s}\nlimits: {bundle_max_mb: 64, artifact_max_mb: 16}\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"CIPROXY_HOME": home, "CIPROXY_TOKEN": testToken}
	cfg, err := config.LoadWith(path, func(k string) string { return env[k] })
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
	vendor := mock.NewVendor(nil)
	prov := mock.New(mock.Config{
		Info: provider.Info{ID: "mock-1", Type: "mock", Trust: provider.TrustLocal, Priority: 50,
			Ref: provider.RefReachable, Logs: provider.LogAfter},
		Status: provider.Status{Platforms: []provider.Platform{{OS: "linux", Arch: "amd64"}}}, Vendor: vendor})
	h, err := hub.New(hub.Options{Config: cfg, Home: home, DB: db, Files: files, Clients: []hub.Client{{Name: "dev", Token: testToken}},
		Providers: []provider.Provider{prov}, Clock: fastClock{}, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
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
	r := &rig{t: t, home: home, url: "http://" + ln.Addr().String(), vendor: vendor}
	r.point(r.url)
	if r.client, err = newHubClient(r.url, testToken, ""); err != nil {
		t.Fatal(err)
	}
	return r
}

// point aims the client commands at url, as a user's environment would.
func (r *rig) point(url string) {
	r.t.Setenv("CIPROXY_HOME", r.home)
	r.t.Setenv("CIPROXY_TOKEN", testToken)
	r.t.Setenv("CIPROXY_HUB_URL", url)
}

// invoke runs one command and returns its exit code, stdout and stderr.
func invoke(fn func([]string, io.Writer, io.Writer) int, args ...string) (int, string, string) {
	var out, errOut syncBuffer
	code := fn(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

// run is `ciproxy run args…`, with a deadline in place of the interrupt.
func (r *rig) run(args ...string) (int, string, string) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var out, errOut syncBuffer
	code := runWith(ctx, args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func (r *rig) view(id string) wire.Run {
	r.t.Helper()
	run, err := r.client.run(context.Background(), id, -1)
	if err != nil {
		r.t.Fatal(err)
	}
	return run
}

// fakeHub serves h as the hub and points the client commands at it, with no
// config file: the environment alone configures the client.
func fakeHub(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer "+testToken {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		h(w, req)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CIPROXY_HOME", t.TempDir())
	t.Setenv("CIPROXY_TOKEN", testToken)
	t.Setenv("CIPROXY_HUB_URL", srv.URL)
}
