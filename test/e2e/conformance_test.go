//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/execjob"
	"github.com/SaadoGit/ciproxy/internal/fsstore"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/providertest"
	"github.com/SaadoGit/ciproxy/internal/provider/worker"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// TestE2E_WorkerConformance runs providertest.Run against the real `worker`
// adapter and server (a real SQLite file, real fsstore, real bare repository,
// over real HTTP) with the REAL `ciproxy worker` binary as the vendor. It is
// the same mapping as internal/provider/worker's own conformance test, with
// the protocol-level fake replaced by the daemon:
//
//   - The scheduler's claim, which commits before the hub calls Dispatch, is
//     folded into Dispatch, so a build exists only once Dispatch ran.
//   - DropNextDispatchReply and FailNextDownloads inject their fault around the
//     real Dispatch and FetchArtifacts, which are local and cannot lose a reply.
//   - Every job runs `hold`, a script that waits for a release file. Finish
//     writes that file (exit 0 for passed, 3 for failed) or, for canceled,
//     requests the cancel in the store once the job runs, and then waits until
//     the real worker has posted the result and the attempt is terminal.
//   - Advance sleeps a little real time: the adapter reads the real clock, so
//     nothing is advanced; the sleep only paces waitTerminal's polling.
//
// What it does not exercise is the hub's scheduler and attempt runner: the
// harness plays them, as in the unit-level conformance test.
func TestE2E_WorkerConformance(t *testing.T) {
	t.Parallel()
	home, workerHome, scratch := t.TempDir(), t.TempDir(), t.TempDir()
	src := newRepo(t, manifestYAML(jobDef{Name: "hold", Run: []string{"true"}}), nil)
	commit := src.git("rev-parse", "HEAD")

	db, err := store.Open(filepath.Join(home, "ciproxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	files, err := fsstore.Open(home, fsstore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	const token = "worker-token-e2e-conformance-000"
	srv := worker.NewServer(worker.Options{
		DB: db, Files: files, ReposDir: filepath.Join(home, "repos"),
		Tokens: map[string]string{token: "local"},
		Secret: func(string) (string, error) { return "", fmt.Errorf("no secrets in this suite") },
		Redact: []string{token},
		Retention: config.Retention{Logs: config.Duration(14 * 24 * time.Hour),
			Artifacts: config.Duration(7 * 24 * time.Hour), Cache: config.Duration(14 * 24 * time.Hour)},
		Hold: 500 * time.Millisecond, // a held sync must not keep the server from closing for long
	})
	httpSrv := httptest.NewServer(srv.Handler())

	// The hub's bare repository; each run gets its pin ref, as a hub would make it.
	bare := filepath.Join(home, "repos", "example-app.git")
	if err := os.MkdirAll(filepath.Dir(bare), 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, "", "init", "-q", "--bare", bare)

	// The real worker, dialing the server above.
	if err := os.MkdirAll(filepath.Join(workerHome, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workerHome, "secrets", "worker.token"), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf("worker:\n  {id: local, hub: %q, token: \"file:secrets/worker.token\", slots: 8}\n", httpSrv.URL)
	if err := os.WriteFile(filepath.Join(workerHome, "config.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	w := startProc(t, "worker", workerHome, append(baseEnv(), "CIPROXY_HOME="+workerHome), "worker")

	h := &confHarness{t: t, db: db, srv: srv, bare: bare, src: src.dir, commit: commit, scratch: scratch}
	t.Cleanup(func() { // last: after the subtests, before the temp directories go
		w.stop(20 * time.Second)
		httpSrv.Close()
		_ = files.Close()
		_ = db.Close()
		for _, d := range h.dirs {
			for _, pid := range pidFiles(d) {
				if processAlive(pid) {
					if p, err := os.FindProcess(pid); err == nil {
						_ = p.Kill()
					}
				}
			}
		}
		if t.Failed() {
			t.Logf("worker stderr:\n%s", tail(w.stderr.String(), 4000))
		}
	})

	providertest.Run(t, providertest.Harness{
		New:                   h.newProvider,
		Request:               h.request,
		DropNextDispatchReply: func() { h.dropReply = true },
		Finish:                h.finish,
		FailNextDownloads:     func(n int) { h.failDownloads = n },
		Builds:                h.builds,
		Advance:               func(time.Duration) { time.Sleep(250 * time.Millisecond) },
	})
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = baseEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

type confHarness struct {
	t       *testing.T
	db      *store.DB
	srv     *worker.Server
	bare    string
	src     string
	commit  string
	scratch string
	dirs    []string

	n             int
	req           provider.DispatchRequest
	holdDir       string
	dropReply     bool
	failDownloads int
}

func (h *confHarness) newProvider() provider.Provider {
	entry := config.Provider{ID: "local", Type: config.TypeWorker, Trust: manifest.TrustLocal, Priority: 100}
	return &confAdapter{Adapter: h.srv.Provider(entry), h: h}
}

// request makes a run with one queued leg whose job holds until released, and
// names the attempt the next Dispatch claims.
func (h *confHarness) request() provider.DispatchRequest {
	t := h.t
	h.n++
	runID := fmt.Sprintf("conf%d", h.n)
	d, err := os.MkdirTemp(h.scratch, "hold-")
	if err != nil {
		t.Fatal(err)
	}
	h.holdDir = d
	h.dirs = append(h.dirs, d)
	gitIn(t, h.bare, "fetch", "-q", h.src, "refs/heads/main:refs/ciproxy/runs/"+runID)

	dedupe := true
	job := manifest.Job{Name: "hold", Run: []string{toolLine("hold", d), toolLine("write", "out/app.txt", "built")},
		Artifacts: []string{"out/**"}, Retry: manifest.RetryInfra, Dedupe: &dedupe,
		Timeout: manifest.Duration(30 * time.Minute), Workspace: manifest.WorkspaceClean}
	now := time.Now()
	in := store.NewRun{ID: runID, SubmissionID: "sub-" + runID, Project: "example-app", Target: "hold", Branch: "feature",
		CommitSHA: h.commit, Now: now,
		Ready: &store.SourceReady{TreeSHA: "tree-" + runID, Now: now,
			Legs: []store.NewLeg{{ID: runID + "-hold", Job: job, InputHash: "hash-" + runID, Cacheable: true}}}}
	if _, created, err := h.db.SubmitRun(context.Background(), in); err != nil || !created {
		t.Fatalf("SubmitRun(%s): created=%v err=%v", runID, created, err)
	}
	h.req = provider.DispatchRequest{AttemptID: "a-" + runID, RunID: runID, Project: "example-app", Job: job,
		Platform: hostPlatform(), Commit: h.commit, CreatedAt: now, Timeout: 30 * time.Minute}
	return h.req
}

func (h *confHarness) builds() int {
	d, err := h.db.GetRun(context.Background(), h.req.RunID)
	if err != nil {
		h.t.Fatal(err)
	}
	return len(d.Attempts)
}

// finish ends the latest attempt in the phase and returns once the real
// worker's result has made it terminal at the hub.
func (h *confHarness) finish(phase provider.Phase) {
	t, ctx, id := h.t, context.Background(), h.req.AttemptID
	t.Helper()
	switch phase {
	case provider.PhasePassed:
		release(t, h.holdDir, 0)
	case provider.PhaseFailed:
		release(t, h.holdDir, 3)
	case provider.PhaseCanceled:
		// The cancel can only reach a job that is running.
		waitFor(t, 60*time.Second, "the job to start before it is canceled", func() bool {
			d, err := h.db.GetAttempt(ctx, id)
			return err == nil && !d.Attempt.StartedAt.IsZero()
		})
		if err := h.db.RequestAttemptCancel(ctx, id, time.Now()); err != nil {
			t.Fatal(err)
		}
		h.srv.Provider(config.Provider{ID: "local", Type: config.TypeWorker, Trust: manifest.TrustLocal}).Cancel(ctx, provider.Handle{ExternalID: id})
	default:
		t.Fatalf("harness cannot finish in phase %q", phase)
	}
	waitFor(t, 60*time.Second, "the real worker's result for "+id, func() bool {
		d, err := h.db.GetAttempt(ctx, id)
		return err == nil && d.Attempt.State != wire.AttemptDispatching && d.Attempt.State != wire.AttemptRunning
	})
}

// confAdapter is the real adapter with the claim folded into Dispatch and the
// two injected faults.
type confAdapter struct {
	*worker.Adapter
	h *confHarness
}

func (p *confAdapter) Dispatch(ctx context.Context, req provider.DispatchRequest) (provider.Handle, error) {
	now := time.Now()
	_, err := p.h.db.ClaimLeg(ctx, store.Claim{LegID: req.RunID + "-hold", AttemptID: req.AttemptID, ProviderID: "local",
		Platform: req.Platform.OS + "/" + req.Platform.Arch, Capacity: 100, LeaseExpiresAt: now.Add(wire.LeaseExpiry), Now: now})
	if err != nil {
		return provider.Handle{}, err
	}
	hd, err := p.Adapter.Dispatch(ctx, req)
	if p.h.dropReply {
		p.h.dropReply = false
		return provider.Handle{}, fmt.Errorf("conformance: the dispatch reply was lost")
	}
	if err == nil { // the attempt runner persists the handle
		err = p.h.db.MarkDispatched(ctx, req.AttemptID, store.Dispatched{ExternalID: hd.ExternalID}, now)
	}
	return hd, err
}

func (p *confAdapter) FetchArtifacts(ctx context.Context, hd provider.Handle, dir string) ([]provider.Artifact, error) {
	if p.h.failDownloads > 0 {
		p.h.failDownloads--
		return nil, fmt.Errorf("conformance: injected download failure")
	}
	return p.Adapter.FetchArtifacts(ctx, hd, dir)
}

// hostPlatform is the real worker's own platform: the router only ever
// assigns a worker a platform it offers, and one that is not the host's must
// run in a container (R6-9).
func hostPlatform() provider.Platform {
	osName, arch := execjob.HostPlatform()
	return provider.Platform{OS: osName, Arch: arch}
}
