package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

func TestHubClient_RetriesWhileStoppingAndKeepsTokenOutOfTheURL(t *testing.T) {
	fastRetries(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer "+testToken || strings.Contains(req.URL.String(), testToken) {
			t.Errorf("token must travel in the Authorization header only: %q %s", req.Header.Get("Authorization"), req.URL)
		}
		if calls.Add(1) <= 2 { // the hub is stopping
			writeJSONResp(w, http.StatusServiceUnavailable, wire.ErrorBody{Code: wire.CodeUnavailable, Message: "hub stopping"})
			return
		}
		writeJSONResp(w, 200, wire.Status{})
	}))
	defer srv.Close()
	c, err := newHubClient(srv.URL, testToken, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.status(context.Background()); err != nil {
		t.Fatalf("status after two 503s: %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("%d calls, want 3 (two 503, one success)", calls.Load())
	}

	// A hub that never recovers is unreachable, not a generic failure.
	calls.Store(-1000)
	if _, err := c.status(context.Background()); codeFor(err) != exitUnreachable {
		t.Fatalf("a hub that keeps answering 503: %v (exit %d), want 69", err, codeFor(err))
	}
}

func TestHubClient_DoesNotRetryAnswers(t *testing.T) {
	fastRetries(t)
	cases := []struct {
		status int
		code   wire.ErrorCode
		exit   int
	}{
		{401, wire.CodeUnauthorized, 64},
		{404, wire.CodeNotFound, 64},
		{500, wire.CodeInternal, 70},
		{409, wire.CodeStale, 70},
	}
	for _, tc := range cases {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			writeJSONResp(w, tc.status, wire.ErrorBody{Code: tc.code, Message: "no"})
		}))
		c, _ := newHubClient(srv.URL, testToken, "")
		_, err := c.status(context.Background())
		srv.Close()
		if calls.Load() != 1 || codeFor(err) != tc.exit {
			t.Errorf("status %d: %d calls, exit %d (%v); want 1 call and exit %d", tc.status, calls.Load(), codeFor(err), err, tc.exit)
		}
	}
}

func TestHubClient_ConfigAndEnvironment(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CIPROXY_HOME", home)
	t.Setenv("CIPROXY_TOKEN", "")
	t.Setenv("CIPROXY_HUB_URL", "")

	// No config file and no token: a usage error that says what to do.
	if _, err := loadClient(); codeFor(err) != exitUsage || !strings.Contains(err.Error(), "CIPROXY_TOKEN") {
		t.Fatalf("no config, no token: %v", err)
	}
	// The environment alone is enough.
	t.Setenv("CIPROXY_TOKEN", "token-from-env")
	if c, err := loadClient(); err != nil || c.token != "token-from-env" || c.base.String() != defaultHubURL {
		t.Fatalf("environment only: %+v, %v", c, err)
	}
	// The client block is used, and the environment overrides it.
	tokenFile := filepath.Join(home, "client.token")
	if err := os.WriteFile(tokenFile, []byte("token-from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := "client: {hub: \"http://hub.example.internal:9000\", token: \"file:client.token\"}\n"
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CIPROXY_TOKEN", "")
	if c, err := loadClient(); err != nil || c.token != "token-from-file" || c.base.String() != "http://hub.example.internal:9000" {
		t.Fatalf("config file: %+v, %v", c, err)
	}
	t.Setenv("CIPROXY_TOKEN", "token-from-env")
	t.Setenv("CIPROXY_HUB_URL", "http://127.0.0.1:1234")
	if c, err := loadClient(); err != nil || c.token != "token-from-env" || c.base.String() != "http://127.0.0.1:1234" {
		t.Fatalf("env override: %+v, %v", c, err)
	}
	// A CA file that holds no certificate is refused before any request.
	ca := filepath.Join(home, "ca.pem")
	if err := os.WriteFile(ca, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := newHubClient("https://hub.example.internal", "token-from-env", ca); codeFor(err) != exitUsage {
		t.Fatalf("bad CA: %v", err)
	}
}

func TestStatusAndProviders_AgainstARealHub(t *testing.T) {
	r := newRig(t)
	newRepo(t, testManifest)
	if code, _, stderr := r.run("fast"); code != 0 {
		t.Fatalf("run: exit %d, stderr %s", code, stderr)
	}

	code, stdout, stderr := invoke(Status, "--json")
	if code != 0 {
		t.Fatalf("status --json: exit %d, stderr %s", code, stderr)
	}
	var st wire.Status
	if err := jsonDecode(stdout, &st); err != nil || len(st.Runs) != 1 || st.Runs[0].State != wire.RunPassed || len(st.Providers) != 1 {
		t.Fatalf("status --json: %v, %+v", err, st)
	}
	runID := st.Runs[0].ID
	if code, stdout, _ := invoke(Status); code != 0 || !strings.Contains(stdout, runID) || !strings.Contains(stdout, "mock-1") {
		t.Errorf("status: exit %d, stdout %q", code, stdout)
	}
	if code, stdout, _ := invoke(Status, runID, "--watch"); code != 0 || !strings.Contains(stdout, "passed") || !strings.Contains(stdout, "#1") {
		t.Errorf("status RUN --watch on a finished run: exit %d, stdout %q", code, stdout)
	}
	var run wire.Run
	if code, stdout, _ := invoke(Status, "--json", runID); code != 0 || jsonDecode(stdout, &run) != nil || len(run.Legs) != 1 {
		t.Errorf("status --json RUN: exit %d, stdout %q", code, stdout)
	}

	var ps []wire.ProviderStatus
	if code, stdout, _ := invoke(Providers, "--json"); code != 0 || jsonDecode(stdout, &ps) != nil || len(ps) != 1 || ps[0].ID != "mock-1" {
		t.Errorf("providers --json: exit %d, stdout %q", code, stdout)
	}
	if code, stdout, _ := invoke(Providers, "--probe", "mock-1"); code != 0 || !strings.Contains(stdout, "mock-1") {
		t.Errorf("providers --probe: exit %d, stdout %q", code, stdout)
	}
	// The mock provider is unmetered: the hub refuses to adjust a ledger it does not have.
	if code, _, _ := invoke(Providers, "--set-used", "mock-1=5"); code != 70 {
		t.Errorf("providers --set-used on an unmetered provider: exit %d, want 70", code)
	}
	if code, _, _ := invoke(Providers, "--probe", "nope"); code != 64 {
		t.Errorf("providers --probe of an unknown provider: exit %d, want 64", code)
	}
	for _, bad := range []string{"mock-1", "mock-1=x", "=5", "mock-1=-1"} {
		if code, _, _ := invoke(Providers, "--set-used", bad); code != 64 {
			t.Errorf("providers --set-used %q: exit %d, want 64", bad, code)
		}
	}
}
