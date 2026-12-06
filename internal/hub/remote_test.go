package hub

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/gitx"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/mock"
	"github.com/SaadoGit/ciproxy/internal/router"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// §5.4 end to end: the SCM remote is a local bare repository, git is real,
// SQLite is a real file and the providers are mocks with the RefNeed under
// test. Fixtures that look like secrets are built by concatenation.

// pushToken is the publication token; never in argv, URLs, config or SQLite.
var pushToken = "push-" + "token-" + "5f0c1d2e3a4b"

func privateKeyText() string {
	return "-----BEGIN " + "RSA " + "PRIVATE KEY-----\nMIIB" + strings.Repeat("q", 40) + "\n"
}

type remoteHarness struct {
	*harness
	remote string // the SCM remote (bare)
}

func newRemoteHarness(t *testing.T, ephemeral bool) *remoteHarness {
	t.Helper()
	h := &remoteHarness{harness: newHarness(t), remote: filepath.Join(t.TempDir(), "remote.git")}
	gitCmd(t, t.TempDir(), "init", "-q", "--bare", h.remote)
	gitCmd(t, h.repo, "remote", "add", "origin", h.remote)
	t.Setenv("CIPROXY_TEST_PUSH_TOKEN", pushToken)
	h.cfg.Projects = map[string]config.Project{"example-app": {Remote: config.Remote{
		URL: h.remote, Token: "env:CIPROXY_TEST_PUSH_TOKEN", EphemeralRefs: ephemeral}}}
	return h
}

// needing adds a hosted mock provider with the given RefNeed.
func (h *remoteHarness) needing(id string, priority int, need provider.RefNeed) *mock.Provider {
	p := mock.New(mock.Config{Info: provider.Info{ID: id, Type: "mock", Trust: provider.TrustHostedCI, Priority: priority,
		Ref: need, Logs: provider.LogAfter}, Status: linux, Vendor: mock.NewVendor(h.clock.Now)})
	h.add(p)
	return p
}

// workerProvider adds a bundle provider; hello makes it a candidate after start.
func (h *remoteHarness) workerProvider(id string, priority int) {
	h.add(mock.New(mock.Config{Info: provider.Info{ID: id, Type: "mock", Trust: provider.TrustLocal, Priority: priority,
		Ref: provider.RefNone, Logs: provider.LogPush}, Vendor: mock.NewVendor(h.clock.Now)}))
}

func (h *remoteHarness) hello(id string) {
	h.t.Helper()
	if _, err := h.db.WorkerHello(context.Background(), store.Hello{ProviderID: id, BootID: "boot-1",
		Caps: wire.WorkerCaps{OS: "linux", Arch: "amd64", Slots: 1}, Load: wire.WorkerLoad{Accepting: true}, Now: h.clock.Now()}); err != nil {
		h.t.Fatal(err)
	}
}

// publish pushes the client's HEAD (or rev) to a branch of the remote.
func (h *remoteHarness) publish(rev, branch string) {
	gitCmd(h.t, h.repo, "push", "-q", "-f", "origin", rev+":refs/heads/"+branch)
}

// owned lists the remote's refs under the hub-owned namespace.
func (h *remoteHarness) owned() string {
	return gitCmd(h.t, h.remote, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/_ciproxy/")
}

func (h *remoteHarness) submitWith(commit string, flags wire.RunFlags) string {
	h.t.Helper()
	r := h.submitOnly(commit, "fast", "main", flags)
	if r.Source == wire.SourcePending {
		if s := h.upload(r.RunID, commit, r.Have); s != 204 {
			h.t.Fatalf("upload: %d", s)
		}
	}
	return r.RunID
}

func (h *remoteHarness) facts(runID string) store.RemoteFacts {
	h.t.Helper()
	d, err := h.db.GetRun(context.Background(), runID)
	if err != nil {
		h.t.Fatal(err)
	}
	return store.RemoteFactsOf(d.Run)
}

func (h *remoteHarness) row(runID string) (store.RemoteRef, bool) {
	h.t.Helper()
	r, err := h.db.RemoteRef(context.Background(), runID)
	if errors.Is(err, store.ErrNotFound) {
		return r, false
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return r, true
}

func (h *remoteHarness) rowState(runID string, want store.RemoteRefState) func() bool {
	return func() bool { r, ok := h.row(runID); return ok && r.State == want }
}

// task runs the source task inline, as ensureSource would on its goroutine.
func (h *remoteHarness) task(runID string, need provider.RefNeed) {
	h.t.Helper()
	if err := h.hub.sourceTask(context.Background(), runID, need); err != nil {
		h.t.Fatalf("source task: %v", err)
	}
}

func manifestFiles(extra map[string]string) map[string]string {
	files := map[string]string{".ciproxy.yaml": fastManifest}
	for k, v := range extra {
		files[k] = v
	}
	return files
}

// passedOn waits for the run to pass and checks which provider ran its leg.
func (h *remoteHarness) passedOn(runID, providerID string) {
	h.t.Helper()
	if run := h.finished(runID); run.State != wire.RunPassed {
		h.t.Fatalf("run %s: %s", runID, run.State)
	}
	at := h.attempts(runID)
	if p := at[len(at)-1].ProviderID; p != providerID {
		h.t.Fatalf("run %s ran on %s, want %s", runID, p, providerID)
	}
}

// ---- remote refs (I7) -----------------------------------------------------

func TestRef_ReachableNeedsNoPush(t *testing.T) {
	h := newRemoteHarness(t, false) // no opt-in: nothing may be pushed, and nothing needs to be
	h.needing("gha", 50, provider.RefReachable)
	h.start()
	c := h.commit(manifestFiles(nil))
	h.publish("HEAD", "main")
	r := h.submit(c, "fast", "main")
	h.passedOn(r, "gha")
	if f := h.facts(r); !f.Reachable || f.Owned != "" || f.PushBlock != "" {
		t.Fatalf("facts %+v", f)
	}
	if _, ok := h.row(r); ok || h.owned() != "" {
		t.Fatalf("a push happened: row %v, remote %q", ok, h.owned())
	}
}

func TestRef_TipReuseOnlyForGuardedProviders(t *testing.T) {
	h := newRemoteHarness(t, true)
	h.needing("cm", 50, provider.RefTip)
	h.needing("xcc", 50, provider.RefOwnedTip)
	h.start()
	c := h.commit(manifestFiles(nil))
	h.publish("HEAD", "feature") // a user branch whose tip is the commit

	r1 := h.submitWith(c, wire.RunFlags{Provider: "cm"})
	h.passedOn(r1, "cm")
	run1, _ := h.db.GetRun(context.Background(), r1)
	f1 := h.facts(r1)
	if ref := dispatchRef(provider.RefTip, f1); ref != "feature" || f1.Owned != "" {
		t.Fatalf("RefTip dispatches %q with facts %+v, want the user branch", ref, f1)
	}
	if s := sourceState(provider.RefOwnedTip, run1.Run); s != router.Satisfiable {
		t.Fatalf("a user tip serves RefOwnedTip: %v", s)
	}
	if _, ok := h.row(r1); ok {
		t.Fatal("RefTip pushed although a user tip exists")
	}

	r2 := h.submitWith(c, wire.RunFlags{Provider: "xcc", NoCache: true})
	h.passedOn(r2, "xcc")
	f2 := h.facts(r2)
	if ref := dispatchRef(provider.RefOwnedTip, f2); ref != "_ciproxy/"+r2 || f2.Tip != "feature" {
		t.Fatalf("RefOwnedTip dispatches %q with facts %+v, want the hub-owned branch", ref, f2)
	}
	if got := h.owned(); got != "refs/heads/_ciproxy/"+r2+" "+c {
		t.Fatalf("remote owned refs %q", got)
	}
}

func TestRef_PushCreateOnlyNeverOverwrites(t *testing.T) {
	// TestRef_PushIsCreateOnly (gitx) proves the leased create; this proves the
	// hub leaves a foreign ref at its run's name alone and routes elsewhere.
	h := newRemoteHarness(t, true)
	h.start()
	base := h.commit(manifestFiles(nil))
	h.publish("HEAD", "main")
	c := h.commit(map[string]string{"a.txt": "1\n"})
	r := h.submitWith(c, wire.RunFlags{})
	h.publish(base, "_ciproxy/"+r) // someone else's commit under this run's name
	h.task(r, provider.RefOwnedTip)
	if row, _ := h.row(r); row.State != store.RefMoved {
		t.Fatalf("row %+v", row)
	}
	if f := h.facts(r); f.PushBlock != blockMoved {
		t.Fatalf("facts %+v", f)
	}
	if got := h.owned(); got != "refs/heads/_ciproxy/"+r+" "+base {
		t.Fatalf("foreign ref overwritten: %q", got)
	}
}

func TestRef_LostPushReplyReconciles(t *testing.T) {
	h := newRemoteHarness(t, true)
	h.start() // no hosted provider: the test runs the source task itself
	ctx := context.Background()
	base := h.commit(manifestFiles(nil))
	h.publish("HEAD", "main")
	intent := func(content string) (string, string) {
		c := h.commit(map[string]string{"a.txt": content})
		r := h.submitWith(c, wire.RunFlags{})
		if err := h.db.InsertRefIntent(ctx, r, gitx.OwnedPrefix+r, c, h.clock.Now()); err != nil {
			t.Fatal(err)
		}
		return r, c
	}

	// The push landed but its reply was lost: the remote holds the commit.
	landed, c1 := intent("1\n")
	h.publish(c1, "_ciproxy/"+landed)
	h.task(landed, provider.RefOwnedTip)
	if row, _ := h.row(landed); row.State != store.RefPushed || h.facts(landed).Owned != "_ciproxy/"+landed {
		t.Fatalf("landed: row %+v facts %+v", row, h.facts(landed))
	}

	// The push never arrived: absent, so it is pushed again.
	lost, c2 := intent("2\n")
	h.task(lost, provider.RefOwnedTip)
	if row, _ := h.row(lost); row.State != store.RefPushed {
		t.Fatalf("lost: row %+v", row)
	}
	if tip := gitCmd(t, h.remote, "rev-parse", "refs/heads/_ciproxy/"+lost); tip != c2 {
		t.Fatalf("lost: remote at %s", tip)
	}

	// Something else holds the name: moved, never overwritten.
	other, _ := intent("3\n")
	h.publish(base, "_ciproxy/"+other)
	h.task(other, provider.RefOwnedTip)
	if row, _ := h.row(other); row.State != store.RefMoved || h.facts(other).PushBlock != blockMoved {
		t.Fatalf("moved: row %+v facts %+v", row, h.facts(other))
	}
	if tip := gitCmd(t, h.remote, "rev-parse", "refs/heads/_ciproxy/"+other); tip != base {
		t.Fatalf("moved ref rewritten to %s", tip)
	}
}

const waveManifest = `version: 1
project: example-app
jobs:
  build:
    run: ["make"]
  test:
    after: [build]
    run: ["make test"]
`

func TestRef_NotDeletedUntilRunTerminal(t *testing.T) {
	h := newRemoteHarness(t, true)
	xa := h.needing("xa", 100, provider.RefOwnedTip)
	h.needing("xb", 50, provider.RefOwnedTip)
	xa.Vendor().SetJob("build", mock.Script{Phase: provider.PhaseInfraError, Duration: time.Minute}) // retried on xb
	h.start()
	c := h.commit(map[string]string{".ciproxy.yaml": waveManifest})
	r := h.submitOnly(c, "test", "main", wire.RunFlags{}).RunID
	if s := h.upload(r, c, nil); s != 204 {
		t.Fatalf("upload: %d", s)
	}
	ref := "refs/heads/_ciproxy/" + r
	sweeps := 0 // janitor sweeps that met a pushed ref of the active run
	h.until("run "+r+" to finish", 5*time.Second, func() bool {
		h.hub.sweepRemoteRefs(context.Background()) // the janitor, at every step of both waves and the retry
		if h.run(r).State != wire.RunActive {
			return true
		}
		if h.rowState(r, store.RefPushed)() {
			sweeps++
		}
		// intent while the source task pushes, then pushed; never further.
		if row, ok := h.row(r); ok && row.State != store.RefIntent && (row.State != store.RefPushed || h.owned() != ref+" "+c) {
			t.Fatalf("while the run is active: row %+v, remote %q", row, h.owned())
		}
		return false
	})
	at := h.attempts(r)
	if h.run(r).State != wire.RunPassed || len(at) != 3 || at[0].State != wire.AttemptInfraError || sweeps < 3 {
		t.Fatalf("run %s attempts %+v after %d sweeps", h.run(r).State, at, sweeps)
	}
	h.hub.sweepRemoteRefs(context.Background())
	if row, _ := h.row(r); row.State != store.RefDeleted || row.DeletedAt.IsZero() || h.owned() != "" {
		t.Fatalf("after the run: row %+v remote %q", row, h.owned())
	}
}

func TestRef_MovedRefNotDeleted(t *testing.T) {
	h := newRemoteHarness(t, true)
	h.needing("xcc", 50, provider.RefOwnedTip)
	h.start()
	base := h.commit(manifestFiles(nil))
	h.publish("HEAD", "main")
	r := h.submit(h.commit(map[string]string{"a.txt": "1\n"}), "fast", "main")
	h.passedOn(r, "xcc")
	h.publish(base, "_ciproxy/"+r) // someone moved the hub's ref
	for i := 0; i < 2; i++ {
		h.hub.sweepRemoteRefs(context.Background())
	}
	if row, _ := h.row(r); row.State != store.RefMoved {
		t.Fatalf("row %+v", row)
	}
	if got := h.owned(); got != "refs/heads/_ciproxy/"+r+" "+base {
		t.Fatalf("moved ref touched: %q", got)
	}
}

func TestRef_RestartDuringCleanupCompletes(t *testing.T) {
	h := newRemoteHarness(t, true)
	h.needing("xcc", 50, provider.RefOwnedTip)
	h.start()
	ctx := context.Background()
	h.commit(manifestFiles(nil))
	h.publish("HEAD", "main")

	// Crash after BeginRefDelete, before the delete push.
	r1 := h.submit(h.commit(map[string]string{"a.txt": "1\n"}), "fast", "main")
	h.passedOn(r1, "xcc")
	if err := h.db.BeginRefDelete(ctx, r1, h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	// Crash after the delete push landed, before MarkRefDeleted.
	r2 := h.submit(h.commit(map[string]string{"a.txt": "2\n"}), "fast", "main")
	h.passedOn(r2, "xcc")
	if err := h.db.BeginRefDelete(ctx, r2, h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, h.remote, "update-ref", "-d", "refs/heads/_ciproxy/"+r2)

	h.restart() // the janitor runs at start
	h.until("cleanup resumed", 0, func() bool { return h.rowState(r1, store.RefDeleted)() && h.rowState(r2, store.RefDeleted)() })
	if got := h.owned(); got != "" {
		t.Fatalf("remote owned refs %q", got)
	}
}

func TestRef_JanitorIgnoresUnownedRefs(t *testing.T) {
	h := newRemoteHarness(t, true)
	h.needing("xcc", 50, provider.RefOwnedTip)
	h.start()
	base := h.commit(manifestFiles(nil))
	h.publish("HEAD", "main")
	h.publish(base, "feature")
	h.publish(base, "_ciproxy/another-hubs-run")
	r := h.submit(h.commit(map[string]string{"a.txt": "1\n"}), "fast", "main")
	h.passedOn(r, "xcc")
	h.hub.sweepRemoteRefs(context.Background())
	if row, _ := h.row(r); row.State != store.RefDeleted {
		t.Fatalf("row %+v", row)
	}
	got := gitCmd(t, h.remote, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/")
	want := "refs/heads/_ciproxy/another-hubs-run " + base + "\nrefs/heads/feature " + base + "\nrefs/heads/main " + base
	if got != want {
		t.Fatalf("remote refs:\n%s\nwant:\n%s", got, want)
	}
}

func TestRef_RejectedPushFallsBackToWorkers(t *testing.T) {
	h := newRemoteHarness(t, true)
	h.needing("xcc", 100, provider.RefOwnedTip)
	h.workerProvider("mac-1", 50)
	hook := filepath.Join(h.remote, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho 'ruleset: _ciproxy/** is protected' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.hello("mac-1")
	r := h.submit(h.commit(manifestFiles(nil)), "fast", "main")
	h.until("claimed", 0, func() bool { return len(h.attempts(r)) == 1 })
	h.passedOn(r, "mac-1")
	if f := h.facts(r); !strings.HasPrefix(f.PushBlock, blockRejected+": ") || f.Owned != "" {
		t.Fatalf("facts %+v", f)
	}
	if row, _ := h.row(r); row.State != store.RefMoved || h.owned() != "" {
		t.Fatalf("row %+v remote %q", row, h.owned())
	}
}

func TestRef_TokenNeverInArgvOrURL(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the argv recorder is a POSIX shell script")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin, logs := t.TempDir(), t.TempDir()
	wrapper := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + logs + "/argv'\n" +
		"env | grep '^GIT_CONFIG_' >> '" + logs + "/env'\nexec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	h := newRemoteHarness(t, true)
	h.needing("xcc", 50, provider.RefOwnedTip)
	h.start()
	h.commit(manifestFiles(nil))
	h.publish("HEAD", "main")
	r := h.submit(h.commit(map[string]string{"a.txt": "1\n"}), "fast", "main") // fetch, push
	h.passedOn(r, "xcc")
	h.hub.sweepRemoteRefs(context.Background()) // delete
	if row, _ := h.row(r); row.State != store.RefDeleted {
		t.Fatalf("row %+v", row)
	}
	// ls-remote: a resumed intent row of a run no hosted provider serves.
	c := h.commit(map[string]string{"a.txt": "2\n"})
	r2 := h.submitWith(c, wire.RunFlags{Provider: "nobody"})
	if err := h.db.InsertRefIntent(context.Background(), r2, gitx.OwnedPrefix+r2, c, h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	h.task(r2, provider.RefOwnedTip)
	h.stop()

	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + pushToken))
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	argv := read(filepath.Join(logs, "argv"))
	for _, sub := range []string{"fetch", "push", "ls-remote"} {
		if !strings.Contains(argv, sub+" ") {
			t.Fatalf("git %s was not recorded:\n%s", sub, argv)
		}
	}
	if strings.Contains(argv, pushToken) || strings.Contains(argv, basic) {
		t.Fatal("the publication token is in git's argv")
	}
	if env := read(filepath.Join(logs, "env")); !strings.Contains(env, "Authorization: Basic "+basic) ||
		!strings.Contains(env, ".extraHeader") {
		t.Fatal("the credential did not travel through GIT_CONFIG_* env")
	}
	for _, repo := range []string{h.remote, filepath.Join(h.home, "repos", "example-app.git")} {
		cfg := read(filepath.Join(repo, "config"))
		if strings.Contains(cfg, pushToken) || strings.Contains(cfg, basic) || strings.Contains(strings.ToLower(cfg), "extraheader") {
			t.Fatalf("%s config holds the credential", repo)
		}
	}
	entries, _ := os.ReadDir(h.home)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "ciproxy.db") {
			b := []byte(read(filepath.Join(h.home, e.Name())))
			if bytes.Contains(b, []byte(pushToken)) || bytes.Contains(b, []byte(basic)) {
				t.Fatalf("%s holds the credential", e.Name())
			}
		}
	}
}

func TestRouter_NoOptInExcludesPushNeedingProviders(t *testing.T) {
	h := newRemoteHarness(t, false)
	h.needing("gha", 100, provider.RefReachable)
	h.needing("xcc", 90, provider.RefOwnedTip)
	h.workerProvider("mac-1", 50)
	h.start()
	h.hello("mac-1")
	r := h.submit(h.commit(manifestFiles(nil)), "fast", "main") // never published
	h.until("claimed", 0, func() bool { return len(h.attempts(r)) == 1 })
	h.passedOn(r, "mac-1")
	run, _ := h.db.GetRun(context.Background(), r)
	if f := h.facts(r); f.PushBlock != blockNoOptIn || f.Reachable {
		t.Fatalf("facts %+v", f)
	}
	for _, need := range []provider.RefNeed{provider.RefReachable, provider.RefTip, provider.RefOwnedTip} {
		if s := sourceState(need, run.Run); s != router.Blocked {
			t.Fatalf("need %d: %v, want Blocked", need, s)
		}
	}
	if _, ok := h.row(r); ok || h.owned() != "" {
		t.Fatal("pushed without ephemeral_refs")
	}
}

// ---- preflight ------------------------------------------------------------

func TestScan_FetchesRemoteHeadsFirst(t *testing.T) {
	h := newRemoteHarness(t, true)
	h.start()
	ctx := context.Background()
	c0 := h.commit(manifestFiles(nil))
	h.publish("HEAD", "main")
	h.submitWith(c0, wire.RunFlags{})
	repo := filepath.Join(h.home, "repos", "example-app.git")
	if err := gitx.FetchHeads(ctx, repo, h.remote, ""); err != nil { // the hub's view: main at c0
		t.Fatal(err)
	}
	h.commit(map[string]string{"deploy/key.txt": privateKeyText()})
	h.publish("HEAD", "main") // the remote moves ahead: someone else published the key already
	c2 := h.commit(map[string]string{"a.txt": "1\n"})
	r := h.submitWith(c2, wire.RunFlags{})
	h.task(r, provider.RefOwnedTip)
	if f := h.facts(r); f.PushBlock != "" || f.Owned != "_ciproxy/"+r {
		t.Fatalf("facts %+v: the scan must start from the remote's current heads", f)
	}
}

func TestScan_BlocksConfiguredSecretValue(t *testing.T) {
	h := newRemoteHarness(t, true)
	secret := "nuget-" + "api-" + "8d2f6a0b9c"
	t.Setenv("CIPROXY_TEST_NUGET", secret)
	h.cfg.Secrets = map[string]config.Secret{"NUGET_KEY": {Source: "env:CIPROXY_TEST_NUGET"}}
	h.start()
	h.commit(manifestFiles(nil))
	h.publish("HEAD", "main")
	r := h.submitWith(h.commit(map[string]string{"nuget.config": "<add key=\"" + secret + "\"/>\n"}), wire.RunFlags{})
	h.task(r, provider.RefOwnedTip)
	f := h.facts(r)
	if f.PushBlock != blockPreflight+": configured-secret:secrets.NUGET_KEY in nuget.config" {
		t.Fatalf("push_block %q", f.PushBlock)
	}
	if _, ok := h.row(r); ok || h.owned() != "" {
		t.Fatal("pushed after a preflight hit")
	}
	d, _ := h.db.GetRun(context.Background(), r)
	if strings.Contains(string(d.Run.RemoteJSON), secret) {
		t.Fatal("the value reached SQLite")
	}
}

func TestScan_BlocksPrivateKeyAndDenylistedFile(t *testing.T) {
	h := newRemoteHarness(t, true)
	h.start()
	h.commit(manifestFiles(nil))
	h.publish("HEAD", "main")
	r := h.submitWith(h.commit(map[string]string{"deploy/notes.txt": privateKeyText(), "app/.env": "MODE=dev\n"}), wire.RunFlags{})
	h.task(r, provider.RefOwnedTip)
	f := h.facts(r)
	if !strings.HasPrefix(f.PushBlock, blockPreflight+": ") || !strings.Contains(f.PushBlock, "denylisted-file in app/.env") ||
		!strings.Contains(f.PushBlock, "private-key in deploy/notes.txt") || strings.Contains(f.PushBlock, "PRIVATE KEY") {
		t.Fatalf("push_block %q", f.PushBlock)
	}
	if h.owned() != "" {
		t.Fatal("pushed after a preflight hit")
	}
}

func TestScan_CoversMergeAndBinaryBlobs(t *testing.T) {
	h := newRemoteHarness(t, true)
	h.start()
	h.commit(manifestFiles(nil))
	h.publish("HEAD", "main")
	gitCmd(t, h.repo, "checkout", "-q", "-b", "side")
	h.commit(map[string]string{"lib/tool.bin": "\x7fELF\x00\x00" + "AK" + "IA" + strings.Repeat("Z9", 8) + "\x00\xff"})
	gitCmd(t, h.repo, "checkout", "-q", "main")
	h.commit(map[string]string{"main.txt": "main\n"})
	gitCmd(t, h.repo, "merge", "-q", "--no-ff", "--no-commit", "side")
	merge := h.commit(map[string]string{"resolved.txt": "token: " + "gh" + "p_" + strings.Repeat("a1", 18) + "\n"}) // only in the merge
	if parents := strings.Fields(gitCmd(t, h.repo, "rev-list", "--parents", "-n1", merge)); len(parents) != 3 {
		t.Fatalf("not a merge: %v", parents)
	}
	r := h.submitWith(merge, wire.RunFlags{})
	h.task(r, provider.RefOwnedTip)
	f := h.facts(r)
	if !strings.Contains(f.PushBlock, "aws-access-key in lib/tool.bin") || !strings.Contains(f.PushBlock, "github-token in resolved.txt") {
		t.Fatalf("push_block %q", f.PushBlock)
	}
}

func TestScan_IgnoresAlreadyPublishedCommits(t *testing.T) {
	h := newRemoteHarness(t, true)
	h.start()
	h.commit(manifestFiles(map[string]string{"app/.env": "MODE=dev\n", "deploy/notes.txt": privateKeyText()}))
	h.publish("HEAD", "main") // already public: a push of a descendant reveals nothing new
	r := h.submitWith(h.commit(map[string]string{"a.txt": "1\n"}), wire.RunFlags{})
	h.task(r, provider.RefOwnedTip)
	if f := h.facts(r); f.PushBlock != "" || f.Owned != "_ciproxy/"+r {
		t.Fatalf("facts %+v", f)
	}
}

func TestScan_SkipPreflightPushes(t *testing.T) {
	h := newRemoteHarness(t, true)
	h.start()
	h.commit(manifestFiles(nil))
	h.publish("HEAD", "main")
	r := h.submitWith(h.commit(map[string]string{"app/.env": "MODE=dev\n"}), wire.RunFlags{SkipPreflight: true})
	h.task(r, provider.RefOwnedTip)
	if f := h.facts(r); f.PushBlock != "" || f.Owned != "_ciproxy/"+r {
		t.Fatalf("facts %+v", f)
	}
}

func TestScan_HitKeepsWorkersEligible(t *testing.T) {
	h := newRemoteHarness(t, true)
	h.needing("xcc", 100, provider.RefOwnedTip)
	h.workerProvider("mac-1", 50)
	h.start()
	h.hello("mac-1")
	h.commit(manifestFiles(nil))
	h.publish("HEAD", "main")
	r := h.submit(h.commit(map[string]string{"deploy/notes.txt": privateKeyText()}), "fast", "main")
	h.until("claimed", 0, func() bool { return len(h.attempts(r)) == 1 })
	h.passedOn(r, "mac-1")
	if f := h.facts(r); !strings.HasPrefix(f.PushBlock, blockPreflight+": private-key") {
		t.Fatalf("facts %+v", f)
	}
	if _, ok := h.row(r); ok || h.owned() != "" {
		t.Fatal("pushed after a preflight hit")
	}
}

// A project without a remote keeps M1's behaviour for RefReachable (the
// provider checks out by SHA) and blocks the providers that need a branch.
func TestRef_NoRemoteBlocksBranchNeeds(t *testing.T) {
	h := newHarness(t)
	h.start()
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
	d, _ := h.db.GetRun(context.Background(), r)
	run, decided := h.hub.ensureSource(d.Run, "")
	if !decided || h.hub.sourceBusy(r) {
		t.Fatal("a run without a remote needs no source task")
	}
	for need, want := range map[provider.RefNeed]router.Source{provider.RefReachable: router.Satisfied,
		provider.RefTip: router.Blocked, provider.RefOwnedTip: router.Blocked, provider.RefNone: router.Satisfied} {
		if s := sourceState(need, run); s != want {
			t.Fatalf("need %d: %v, want %v", need, s, want)
		}
	}
}

// refRecorder is a mock provider that records the Ref of every dispatch.
type refRecorder struct {
	*mock.Provider
	mu   sync.Mutex
	refs []string
}

func (p *refRecorder) Dispatch(ctx context.Context, req provider.DispatchRequest) (provider.Handle, error) {
	p.mu.Lock()
	p.refs = append(p.refs, req.Ref)
	p.mu.Unlock()
	return p.Provider.Dispatch(ctx, req)
}

func (p *refRecorder) dispatched() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.refs...)
}

func (h *remoteHarness) recording(id string, priority int, trust provider.Trust, need provider.RefNeed) *refRecorder {
	logs := provider.LogAfter
	if need == provider.RefNone {
		logs = provider.LogPush
	}
	p := &refRecorder{Provider: mock.New(mock.Config{Info: provider.Info{ID: id, Type: "mock", Trust: trust, Priority: priority,
		Ref: need, Logs: logs}, Status: linux, Vendor: mock.NewVendor(h.clock.Now)})}
	h.add(p)
	return p
}

// End to end through the scheduler and the runner: each provider is
// dispatched the branch its RefNeed asks for (§3 DispatchRequest.Ref).
func TestRef_DispatchCarriesRef(t *testing.T) {
	h := newRemoteHarness(t, true)
	tip := h.recording("cm", 50, provider.TrustHostedCI, provider.RefTip)
	owned := h.recording("xcc", 50, provider.TrustHostedCI, provider.RefOwnedTip)
	reach := h.recording("gha", 50, provider.TrustHostedCI, provider.RefReachable)
	bundle := h.recording("mac-1", 50, provider.TrustLocal, provider.RefNone)
	h.start()
	c := h.commit(manifestFiles(nil))
	h.publish("HEAD", "feature") // a user branch whose tip is the commit

	h.hello("mac-1")
	rw := h.submitWith(c, wire.RunFlags{Provider: "mac-1"})
	h.until("claimed", 0, func() bool { return len(h.attempts(rw)) == 1 }) // before the worker goes stale
	h.passedOn(rw, "mac-1")
	var ro string
	for _, id := range []string{"cm", "xcc", "gha"} {
		r := h.submitWith(c, wire.RunFlags{Provider: id, NoCache: true})
		h.passedOn(r, id)
		if id == "xcc" {
			ro = r
		}
	}
	for _, c := range []struct {
		p    *refRecorder
		want string
	}{{tip, "feature"}, {owned, "_ciproxy/" + ro}, {reach, ""}, {bundle, ""}} {
		if got := c.p.dispatched(); len(got) != 1 || got[0] != c.want {
			t.Errorf("%s dispatched Ref %q, want %q", c.p.Info().ID, got, c.want)
		}
	}
}

// ---- a remote that cannot be used ends in push_block (§5.4 Blocked) -------

func TestRef_UnresolvableTokenFallsBackToWorkers(t *testing.T) {
	h := newRemoteHarness(t, true)
	t.Setenv("CIPROXY_TEST_MISSING_TOKEN", "")
	p := h.cfg.Projects["example-app"]
	p.Remote.Token = "env:CIPROXY_TEST_MISSING_TOKEN"
	h.cfg.Projects["example-app"] = p
	h.needing("xcc", 100, provider.RefOwnedTip)
	h.needing("cm", 90, provider.RefTip)
	h.workerProvider("mac-1", 50)
	h.start()
	h.hello("mac-1")
	r := h.submit(h.commit(manifestFiles(nil)), "fast", "main")
	h.until("claimed", 0, func() bool { return len(h.attempts(r)) == 1 }) // a definite error blocks at once
	h.passedOn(r, "mac-1")
	f := h.facts(r)
	if f.PushBlock != blockRemoteError+": projects.example-app.remote.token: environment variable CIPROXY_TEST_MISSING_TOKEN is unset or empty" {
		t.Fatalf("push_block %q", f.PushBlock)
	}
	if _, ok := h.row(r); ok || h.owned() != "" {
		t.Fatal("pushed without a token")
	}
}

func TestRef_TransientRemoteFailuresEndInBlock(t *testing.T) {
	h := newRemoteHarness(t, true)
	p := h.cfg.Projects["example-app"]
	p.Remote.URL = filepath.Join(t.TempDir(), "gone.git") // fetch fails, as a network error would
	h.cfg.Projects["example-app"] = p
	h.needing("xcc", 100, provider.RefOwnedTip)
	h.start()
	r := h.submit(h.commit(manifestFiles(nil)), "fast", "main")
	settle()
	if f := h.facts(r); f.PushBlock != "" {
		t.Fatalf("blocked after one transient failure: %+v", f)
	}
	h.until("remote_error", sourceRetryPause, func() bool { return strings.HasPrefix(h.facts(r).PushBlock, blockRemoteError+": ") })
	run, _ := h.db.GetRun(context.Background(), r)
	if s := sourceState(provider.RefOwnedTip, run.Run); s != router.Blocked || run.Run.State != wire.RunActive {
		t.Fatalf("source %v, run %s", s, run.Run.State)
	}
}

// A remote that accepts and never answers: every remote command has a
// deadline, so the fetch gives up and the project lock it holds is released.
func TestRef_StalledRemoteTimesOutAndReleasesLock(t *testing.T) {
	defer func(d time.Duration) { gitx.RemoteTimeout = d }(gitx.RemoteTimeout)
	gitx.RemoteTimeout = time.Second
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan net.Conn, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()
	var held []net.Conn
	t.Cleanup(func() {
		ln.Close()
		for _, c := range held {
			c.Close()
		}
	})

	h := newRemoteHarness(t, true)
	p := h.cfg.Projects["example-app"]
	p.Remote.URL = "http://" + ln.Addr().String() + "/example-org/example-app.git"
	h.cfg.Projects["example-app"] = p
	h.needing("xcc", 100, provider.RefOwnedTip)
	h.start()
	r := h.submit(h.commit(manifestFiles(nil)), "fast", "main")
	select {
	case c := <-accepted: // the source task's fetch holds the project lock and stalls
		held = append(held, c)
	case <-time.After(15 * time.Second):
		t.Fatal("the fetch never connected")
	}
	start := time.Now()
	done := make(chan string, 1)
	c2 := h.commit(map[string]string{"a.txt": "1\n"})
	go func() { done <- h.submitOnly(c2, "fast", "other", wire.RunFlags{}).RunID }()
	select {
	case id := <-done:
		if id == "" || time.Since(start) > 15*time.Second {
			t.Fatalf("submit %q after %s", id, time.Since(start))
		}
	case <-time.After(15 * time.Second):
		t.Fatal("a submit for the project waited on the stalled fetch")
	}
	if f := h.facts(r); f.PushBlock != "" {
		t.Fatalf("one timeout blocked the run: %+v", f) // a timeout is transient: retried first
	}
}

// ---- preflight additions --------------------------------------------------

func TestScan_BlocksSecretInCommitMessage(t *testing.T) {
	h := newRemoteHarness(t, true)
	h.start()
	h.commit(manifestFiles(nil))
	h.publish("HEAD", "main")
	token := "gh" + "p_" + strings.Repeat("b2", 18)
	if err := os.WriteFile(filepath.Join(h.repo, "a.txt"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, h.repo, "add", "-A")
	gitCmd(t, h.repo, "commit", "-q", "-m", "deploy with "+token)
	c := gitCmd(t, h.repo, "rev-parse", "HEAD")
	r := h.submitWith(c, wire.RunFlags{})
	h.task(r, provider.RefOwnedTip)
	f := h.facts(r)
	if f.PushBlock != blockPreflight+": commit-message:github-token in commit "+c[:12] || strings.Contains(f.PushBlock, token) {
		t.Fatalf("push_block %q", f.PushBlock)
	}
	if h.owned() != "" {
		t.Fatal("pushed after a preflight hit")
	}
}

func TestScan_CommitCapBlocks(t *testing.T) {
	h := newRemoteHarness(t, true)
	h.start()
	h.commit(manifestFiles(nil))
	h.publish("HEAD", "main")
	var stream strings.Builder // 201 commits in one fast-import
	for i := 1; i <= preflightMaxCommits+1; i++ {
		msg, body := fmt.Sprintf("c%d\n", i), fmt.Sprintf("%d\n", i)
		fmt.Fprintf(&stream, "commit refs/heads/main\ncommitter ciproxy test <dev@example.com> %d +0000\ndata %d\n%s", 1700000000+i, len(msg), msg)
		if i == 1 {
			stream.WriteString("from refs/heads/main^0\n")
		}
		fmt.Fprintf(&stream, "M 100644 inline n.txt\ndata %d\n%s\n", len(body), body)
	}
	cmd := exec.Command("git", "fast-import", "--quiet")
	cmd.Dir, cmd.Stdin = h.repo, strings.NewReader(stream.String())
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fast-import: %v\n%s", err, out)
	}
	r := h.submitWith(gitCmd(t, h.repo, "rev-parse", "main"), wire.RunFlags{})
	h.task(r, provider.RefOwnedTip)
	if f := h.facts(r); f.PushBlock != fmt.Sprintf("%s: %d unpublished commits (more than %d)", blockPreflight, preflightMaxCommits+1, preflightMaxCommits) {
		t.Fatalf("push_block %q", f.PushBlock)
	}
}
