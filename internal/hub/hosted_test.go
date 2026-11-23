package hub

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"net"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ciproxy/ciproxy/internal/config"
	"github.com/ciproxy/ciproxy/internal/fsstore"
	"github.com/ciproxy/ciproxy/internal/manifest"
	"github.com/ciproxy/ciproxy/internal/provider/githubactions"
	"github.com/ciproxy/ciproxy/internal/provider/mock"
	"github.com/ciproxy/ciproxy/internal/provider/registry"
	"github.com/ciproxy/ciproxy/internal/provider/xcodecloud"
	"github.com/ciproxy/ciproxy/internal/store"
	"github.com/ciproxy/ciproxy/internal/wire"
)

// U3.7: the hub driving the real github-actions and xcode-cloud adapters over
// fake vendors, a real SQLite file, real git and a local bare repository as
// the SCM remote. Nothing here names a provider type: the hub learns what a
// provider needs from Info alone.

// neverManifest ends a leg in `errored` on an infrastructure failure instead of
// queueing a retry the single provider is excluded from.
const neverManifest = `version: 1
project: example-app
jobs:
  fast:
    retry: never
    run: ["make test"]
`

const macManifest = `version: 1
project: example-app
jobs:
  fast:
    requires: {os: macos, arch: arm64}
    retry: never
    run: ["make test"]
`

type hostedHarness struct {
	*remoteHarness
	gh  *fakeGitHub
	asc *fakeASC
}

// newHostedHarness is a remote harness (a bare SCM remote, ephemeral refs on)
// with a fake GitHub that also receives the commit statuses.
func newHostedHarness(t *testing.T) *hostedHarness {
	t.Helper()
	h := &hostedHarness{remoteHarness: newRemoteHarness(t, true)}
	h.gh = newFakeGitHub(t, h.clock.Now)
	t.Setenv("CIPROXY_TEST_GHA_TOKEN", ghToken)
	old := statusAPI
	statusAPI = h.gh.api.URL
	// Runs before the harness's own cleanup, which would stop the hub too late
	// for the next test to read statusAPI.
	t.Cleanup(func() { h.stop(); statusAPI = old })
	return h
}

// addGitHub builds the real githubactions adapter over the fake and adds it.
func (h *hostedHarness) addGitHub(id string, priority int, edit ...func(*config.Provider)) {
	h.t.Helper()
	e := config.Provider{ID: id, Type: config.TypeGitHubActions, Trust: manifest.TrustHostedCI, Priority: priority,
		Token: "env:CIPROXY_TEST_GHA_TOKEN", MaxConcurrent: 2,
		Projects: map[string]config.ProviderProject{"example-app": {Repo: ghRepo, Workflow: ghWorkflow, DefaultBranch: "main"}},
		Runners:  map[string]string{"linux/amd64": "ubuntu-latest"}}
	for _, f := range edit {
		f(&e)
	}
	a, err := githubactions.New(e, githubactions.Options{BaseURL: h.gh.api.URL, Resolve: h.cfg.Resolve, Clock: h.clock.Now})
	if err != nil {
		h.t.Fatal(err)
	}
	h.cfg.Providers = append(h.cfg.Providers, e)
	h.provs = append(h.provs, a)
}

// addXcode builds the real xcodecloud adapter over a fake App Store Connect
// that indexes the harness's bare remote.
func (h *hostedHarness) addXcode(id string, priority int) {
	h.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader) // generated per run: no key literal in the repo
	if err != nil {
		h.t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Setenv("CIPROXY_TEST_ASC_KEY_ID", "EXAMPLEKID1")
	h.t.Setenv("CIPROXY_TEST_ASC_ISSUER", "00000000-0000-0000-0000-000000000000")
	h.t.Setenv("CIPROXY_TEST_ASC_KEY", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})))
	e := config.Provider{ID: id, Type: config.TypeXcodeCloud, Trust: manifest.TrustHostedCI, Priority: priority,
		KeyID: "env:CIPROXY_TEST_ASC_KEY_ID", IssuerID: "env:CIPROXY_TEST_ASC_ISSUER", PrivateKey: "env:CIPROXY_TEST_ASC_KEY",
		Workflows: map[string]config.XcodeCloudFlow{"example-app/fast": {ID: ascWorkflow}}, RefSyncTimeout: config.Duration(30 * time.Second)}
	h.asc = newFakeASC(h.t, h.remote, h.clock.Now)
	a, err := xcodecloud.New(e, xcodecloud.Options{BaseURL: h.asc.srv.URL, Resolve: h.cfg.Resolve, Clock: h.clock.Now})
	if err != nil {
		h.t.Fatal(err)
	}
	h.cfg.Providers = append(h.cfg.Providers, e)
	h.provs = append(h.provs, a)
}

// reportVia makes statuses a project fact: its commit_status provider is id.
func (h *hostedHarness) reportVia(id string) {
	p := h.cfg.Projects["example-app"]
	p.CommitStatus = config.CommitStatus{Provider: id}
	h.cfg.Projects["example-app"] = p
}

// start is harness.start with what the hub binary passes: every credential the
// hub holds, redacted from stored error text and hosted logs (§6.3).
func (h *hostedHarness) start() {
	t := h.t
	t.Helper()
	redact, err := registry.Credentials(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(h.home, "ciproxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	files, err := fsstore.Open(h.home, fsstore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	hb, err := New(Options{Config: h.cfg, Home: h.home, DB: db, Files: files, ClientTokens: []string{testToken},
		Redact: redact, Providers: h.provs, Clock: h.clock, Logf: t.Logf})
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

// published commits files and publishes the commit as main, so a RefReachable
// provider can build it with no push.
func (h *hostedHarness) published(manifestYAML string, extra map[string]string) string {
	h.t.Helper()
	files := map[string]string{".ciproxy.yaml": manifestYAML}
	for k, v := range extra {
		files[k] = v
	}
	c := h.commit(files)
	h.publish("HEAD", "main")
	return c
}

// ---- hosted end to end ----------------------------------------------------

func TestHub_HostedSpillover_WorkerBusyToHosted(t *testing.T) {
	h := newHostedHarness(t)
	h.addGitHub("gha", 50, metered(1000, 1, false))
	// The home: an unmetered provider of higher priority with one slot, which
	// the first run keeps busy for an hour. A worker session would need a
	// heartbeat as the clock advances; the worker adapter has its own tests.
	home := h.hosted("home", 100, linux, maxConcurrent(1))
	home.Vendor().SetDefault(mock.Script{Duration: time.Hour})
	h.start()
	settle() // the startup probes

	r1 := h.submit(h.published(fastManifest, nil), "fast", "b1")
	h.until("the home is busy", 0, h.legState(r1, "fast", wire.LegRunning))
	r2 := h.submit(h.published(fastManifest, map[string]string{"n": "2"}), "fast", "b2")
	settle()
	h.clock.Advance(59 * time.Second)
	settle()
	if l := h.leg(r2, "fast"); l.State != wire.LegQueued || h.gh.dispatchCount() != 0 {
		t.Fatalf("leg %s, dispatches %d before spill_after", l.State, h.gh.dispatchCount())
	}
	h.clock.Advance(time.Second)
	if run := h.finished(r2); run.State != wire.RunPassed {
		t.Fatalf("run: %s", run.State)
	}
	at := h.attempts(r2)
	if len(at) != 1 || at[0].ProviderID != "gha" || at[0].State != wire.AttemptPassed || at[0].ArtifactsState != wire.ArtifactsComplete {
		t.Fatalf("attempts %+v", at)
	}
	// The result file, not the vendor's green alone, decided the outcome.
	l := h.leg(r2, "fast")
	if l.ExitCode == nil || *l.ExitCode != 0 || h.gh.runCount() != 1 || h.gh.dispatchCount() != 1 {
		t.Fatalf("leg %+v, runs %d, dispatches %d", l, h.gh.runCount(), h.gh.dispatchCount())
	}
	if f, err := h.files.OpenArtifact(at[0].ID, wire.ResultFile); err != nil {
		t.Fatalf("the result file was not fetched: %v", err)
	} else {
		f.Close()
	}
	if lg, _ := h.log(r2, "fast", ""); !strings.Contains(lg, "log of job") {
		t.Fatalf("hosted log %q", lg)
	}
	if at[0].BilledMin != 2 || h.quotaRow("gha").UsedMin != 2 { // a 90 s job bills two minutes at weight 1
		t.Fatalf("billed %v, ledger used %v", at[0].BilledMin, h.quotaRow("gha").UsedMin)
	}
	if l1 := h.leg(r1, "fast"); l1.State != wire.LegRunning {
		t.Fatalf("the busy home's leg: %s (%s), want running", l1.State, l1.Reason)
	}
}

func TestHub_HostedLostDispatchReply_ExactlyOneBuild(t *testing.T) {
	h := newHostedHarness(t)
	h.addGitHub("gha", 50)
	h.gh.set(func(g *fakeGitHub) { g.dropReply = 1 }) // GitHub creates the run, the reply never arrives
	h.start()
	settle()
	r := h.submit(h.published(fastManifest, nil), "fast", "main")
	if run := h.finished(r); run.State != wire.RunPassed {
		t.Fatalf("run: %s", run.State)
	}
	at := h.attempts(r)
	if len(at) != 1 || at[0].State != wire.AttemptPassed || at[0].ExternalID != "9001" {
		t.Fatalf("attempts %+v: the reconciled run is the one that was built", at)
	}
	if h.gh.dropped != 1 || h.gh.runCount() != 1 || h.gh.dispatchCount() != 1 {
		t.Fatalf("dropped %d replies; the vendor saw %d runs from %d dispatches, want exactly one", h.gh.dropped, h.gh.runCount(), h.gh.dispatchCount())
	}
}

func TestHub_HostedSourceMismatchKeepsPollingThenInfra(t *testing.T) {
	h := newHostedHarness(t)
	h.addXcode("xcc", 50)
	h.start()
	settle()
	foreign := "_ciproxy/other-hub-run" // another hub's ref in the shared remote
	base := h.commit(map[string]string{".ciproxy.yaml": macManifest})
	h.publish("HEAD", "main")
	h.publish(base, foreign)

	c := h.commit(map[string]string{"a.txt": "1\n"})
	other := strings.Repeat("ab", 20)
	h.asc.setScript(ascScript{observed: other, runningFor: 3}) // builds the wrong commit, then finishes "green"
	r := h.submit(c, "fast", "feature")
	run := h.finished(r)
	if run.State != wire.RunErrored {
		t.Fatalf("run: %s", run.State)
	}
	at := h.attempts(r)
	if len(at) != 1 || at[0].State != wire.AttemptInfraError || at[0].ErrClass != wire.ErrClassSourceMismatch || at[0].ProviderID != "xcc" {
		t.Fatalf("attempts %+v", at)
	}
	if h.asc.buildCount() != 1 || h.asc.pollsOf(0) < 4 {
		t.Fatalf("builds %d, polls %d: the hub must poll to the vendor's terminal state, not stop at the mismatch",
			h.asc.buildCount(), h.asc.pollsOf(0))
	}
	if leg := h.leg(r, "fast"); leg.State != wire.LegErrored || leg.ExitCode != nil {
		t.Fatalf("leg %+v", leg)
	}

	// The hub-owned ref is deleted once the run and its attempt are over; the
	// other hub's ref is not touched (I7).
	h.until("the owned ref is deleted", 0, func() bool {
		h.hub.sweepRemoteRefs(context.Background())
		row, ok := h.row(r)
		return ok && row.State == store.RefDeleted
	})
	if got := h.owned(); got != "refs/heads/"+foreign+" "+base {
		t.Fatalf("remote owned refs %q, want only the foreign one", got)
	}
}

func TestHub_HostedArtifactFailureNeverReruns(t *testing.T) {
	h := newHostedHarness(t)
	h.addGitHub("gha", 50)
	h.gh.set(func(g *fakeGitHub) { g.zipFail = -1 }) // every artifact download fails
	h.start()
	settle()
	r := h.submit(h.published(fastManifest, nil), "fast", "main")
	if run := h.finished(r); run.State != wire.RunPassed {
		t.Fatalf("run: %s", run.State)
	}
	at := h.attempts(r)
	if len(at) != 1 || at[0].State != wire.AttemptPassed || at[0].ArtifactsState != wire.ArtifactsIncomplete {
		t.Fatalf("attempts %+v: the attempt keeps its outcome, incomplete", at)
	}
	if h.gh.zipFailed != fetchTries || h.gh.dispatchCount() != 1 || h.gh.runCount() != 1 {
		t.Fatalf("download failures %d (want %d tries), dispatches %d, runs %d: a failed download must never re-run the job",
			h.gh.zipFailed, fetchTries, h.gh.dispatchCount(), h.gh.runCount())
	}
	d, _ := h.db.GetRun(context.Background(), r)
	if _, ok, _ := h.db.LookupCache(context.Background(), "example-app", "fast", d.Legs[0].InputHash, h.clock.Now()); ok {
		t.Fatal("an incomplete attempt was cached")
	}
}

// ---- typed result (§3.2), through a ResultFile provider ------------------

// resolved runs one job on the github-actions adapter under script and returns
// its only attempt and leg.
func resolved(t *testing.T, script ghScript) (store.Attempt, wire.Leg) {
	t.Helper()
	h := newHostedHarness(t)
	h.addGitHub("gha", 50)
	h.gh.setScript(script)
	h.start()
	settle()
	r := h.submit(h.published(neverManifest, nil), "fast", "main")
	h.finished(r)
	at := h.attempts(r)
	if len(at) != 1 || h.gh.dispatchCount() != 1 {
		t.Fatalf("attempts %+v, dispatches %d", at, h.gh.dispatchCount())
	}
	return at[0], h.leg(r, "fast")
}

func TestResult_Script86IsFailed(t *testing.T) {
	// A job script that exits 86 is an ordinary failure: the result file says
	// failed with the script's code, so it is not read as a SHA mismatch.
	at, leg := resolved(t, ghScript{conclusion: "failure", outcome: wire.OutcomeFailed, exit: 86})
	if at.State != wire.AttemptFailed || at.ErrClass != "" {
		t.Fatalf("attempt %s (%q)", at.State, at.ErrClass)
	}
	if leg.State != wire.LegFailed || leg.ExitCode == nil || *leg.ExitCode != 86 {
		t.Fatalf("leg %+v, want failed with exit 86", leg)
	}
	// A stub that swallowed exec's exit under a green vendor run is a failure too.
	at, leg = resolved(t, ghScript{outcome: wire.OutcomeFailed, exit: 3})
	if at.State != wire.AttemptFailed || leg.State != wire.LegFailed || leg.ExitCode == nil || *leg.ExitCode != 3 {
		t.Fatalf("green vendor, failed result: attempt %s, leg %+v", at.State, leg)
	}
}

func TestResult_SHAMismatchIsInfra(t *testing.T) {
	other := strings.Repeat("cd", 20)
	for name, s := range map[string]ghScript{
		"exec reported it":      {conclusion: "failure", outcome: wire.OutcomeSHAMismatch, exit: 86},
		"green but another sha": {observed: other},
	} {
		at, leg := resolved(t, s)
		if at.State != wire.AttemptInfraError || at.ErrClass != wire.ErrClassSourceMismatch || leg.State != wire.LegErrored {
			t.Fatalf("%s: attempt %s (%q), leg %s", name, at.State, at.ErrClass, leg.State)
		}
	}
}

func TestResult_MissingFileIsSetupInfra(t *testing.T) {
	at, leg := resolved(t, ghScript{conclusion: "failure", noResult: true})
	if at.State != wire.AttemptInfraError || at.ErrClass != wire.ErrClassSetup || leg.State != wire.LegErrored {
		t.Fatalf("attempt %s (%q), leg %s", at.State, at.ErrClass, leg.State)
	}
}
