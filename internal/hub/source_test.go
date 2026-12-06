package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/gitx"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/mock"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

const pathsManifest = `version: 1
project: example-app
jobs:
  fast:
    paths: ["src/**"]
    run: ["make test"]
`

// The hub computes the cache key from the commit it pinned and the manifest
// it read from that commit; a client cannot send either (I4).
func TestSubmit_HashComputedFromPinnedCommitOnly(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux)
	h.start()
	c1 := h.commit(map[string]string{".ciproxy.yaml": pathsManifest, "src/main.go": "package main"})

	body := `{"submission_id":"s","project":"example-app","commit":"` + c1 + `","branch":"main","target":"fast","input_hash":"00"}`
	if resp := h.do("POST", "/v1/runs", strings.NewReader(body)); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a submit carrying a hash: %d, want 400", resp.StatusCode)
	}

	r1 := h.submit(c1, "fast", "main")
	h.finished(r1)
	m, err := manifest.Parse([]byte(pathsManifest))
	if err != nil {
		t.Fatal(err)
	}
	jobs, _ := m.Expand("fast")
	scoped, err := gitx.TreeHash(context.Background(), h.repo, c1, jobs[0].Paths, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := manifest.InputHash("example-app", "fast", manifest.JobHash(jobs[0]), scoped)
	d, _ := h.db.GetRun(context.Background(), r1)
	if d.Legs[0].InputHash != want || d.Run.TreeSHA == "" {
		t.Fatalf("input hash %s, want %s", d.Legs[0].InputHash, want)
	}

	// A docs-only commit outside `paths` hits the first green.
	c2 := h.commit(map[string]string{"README.md": "docs"})
	r2 := h.submit(c2, "fast", "main")
	expectLeg(t, h.leg(r2, "fast"), wire.LegPassed, wire.ReasonCached)
	// A change the manifest's paths cover runs again.
	r3 := h.submit(h.commit(map[string]string{"src/main.go": "package main // v2"}), "fast", "main")
	if run := h.finished(r3); run.Legs[0].Reason == wire.ReasonCached || gha.Vendor().Builds() != 2 {
		t.Fatalf("run 3 %s, builds %d", run.Legs[0].Reason, gha.Vendor().Builds())
	}
}

func TestSource_NoLegBeforeReady(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux)
	h.start()
	c := h.commit(map[string]string{".ciproxy.yaml": fastManifest})
	s := h.submitOnly(c, "fast", "main", wire.RunFlags{})
	if s.Source != wire.SourcePending {
		t.Fatalf("source %s for a commit the hub has never seen", s.Source)
	}
	h.clock.Advance(5 * time.Minute)
	settle()
	var st wire.Status
	h.call("GET", "/v1/status", nil, &st)
	if run := h.run(s.RunID); len(run.Legs) != 0 || len(st.Queue) != 0 || gha.Vendor().Builds() != 0 {
		t.Fatalf("before the bundle: legs %d, queue %d, builds %d", len(run.Legs), len(st.Queue), gha.Vendor().Builds())
	}

	// A bundle of another commit is refused and changes nothing.
	other := h.commit(map[string]string{"n": "other"})
	if code := h.upload(s.RunID, other, nil); code != http.StatusUnprocessableEntity {
		t.Fatalf("wrong commit: %d, want 422", code)
	}
	if run := h.run(s.RunID); run.SourceState != wire.SourcePending {
		t.Fatalf("after a wrong bundle: %s", run.SourceState)
	}
	if code := h.upload(s.RunID, c, s.Have); code != http.StatusNoContent {
		t.Fatalf("upload: %d", code)
	}
	if code := h.upload(s.RunID, c, s.Have); code != http.StatusNoContent {
		t.Fatalf("repeated upload: %d, want 204", code)
	}
	if run := h.finished(s.RunID); run.State != wire.RunPassed || len(run.Legs) != 1 {
		t.Fatalf("run %s with %d legs", run.State, len(run.Legs))
	}
}

// A crash after the bundle was fetched and pinned, before MarkSourceReady,
// loses nothing: the next start finds the commit and makes the run ready.
func TestSource_CrashAfterFetchBeforeReady_Recovers(t *testing.T) {
	h := newHarness(t)
	h.hosted("gha", 50, linux)
	h.start()
	c := h.commit(map[string]string{".ciproxy.yaml": fastManifest})
	s := h.submitOnly(c, "fast", "main", wire.RunFlags{})
	h.stop()
	ctx := context.Background()
	b, err := gitx.CreateBundle(ctx, h.repo, c, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := gitx.VerifyAndPin(ctx, filepath.Join(h.home, "repos", "example-app.git"), b.Path, s.RunID, c); err != nil {
		t.Fatal(err)
	}
	h.start()
	if run := h.run(s.RunID); run.SourceState != wire.SourceReady || len(run.Legs) != 1 {
		t.Fatalf("after restart: %s with %d legs", run.SourceState, len(run.Legs))
	}
	if run := h.finished(s.RunID); run.State != wire.RunPassed {
		t.Fatalf("run: %s", run.State)
	}
}

func TestSource_AbandonedUploadExpires(t *testing.T) {
	h := newHarness(t)
	h.hosted("gha", 50, linux)
	h.start()
	c := h.commit(map[string]string{".ciproxy.yaml": fastManifest})
	s := h.submitOnly(c, "fast", "main", wire.RunFlags{})
	settle()
	h.clock.Advance(9*time.Minute + 59*time.Second)
	settle()
	if run := h.run(s.RunID); run.State != wire.RunActive {
		t.Fatalf("before 10 minutes: %s", run.State)
	}
	h.clock.Advance(time.Second)
	h.until("source timeout", 0, func() bool { return h.run(s.RunID).State == wire.RunErrored })
	if run := h.run(s.RunID); run.SourceState != wire.SourceFailed || run.Error != wire.RunErrorSourceTimeout {
		t.Fatalf("run: %s / %q", run.SourceState, run.Error)
	}
	if code := h.upload(s.RunID, c, s.Have); code != http.StatusConflict {
		t.Fatalf("late upload: %d, want 409", code)
	}
	// A manifest error read from the commit errors the run (§5.3 step 3).
	bad := h.commit(map[string]string{".ciproxy.yaml": "version: 1\nproject: example-app\njobs: {fast: {run: [x], bogus: 1}}\n"})
	r := h.submit(bad, "fast", "main")
	if run := h.run(r); run.State != wire.RunErrored || !strings.HasPrefix(run.Error, wire.RunErrorManifest) {
		t.Fatalf("bad manifest: %s %q", run.State, run.Error)
	}
}

// A cache entry expires with the shortest retention of what it serves: a job
// with artifacts misses once its artifacts would be gone.
func TestCache_MissWhenArtifactsExpired(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux)
	gha.Vendor().SetDefault(mock.Script{Artifacts: []mock.File{{Name: "out/x", Data: []byte("x")}}})
	h.start()
	m := strings.Replace(fastManifest, "    run:", "    artifacts: [\"out/**\"]\n    run:", 1)
	c := h.commit(map[string]string{".ciproxy.yaml": m})
	r1 := h.submit(c, "fast", "main")
	h.finished(r1)
	r2 := h.submit(c, "fast", "main")
	expectLeg(t, h.leg(r2, "fast"), wire.LegPassed, wire.ReasonCached)

	h.clock.Advance(7*24*time.Hour + time.Minute) // retention.artifacts = 7d < cache 14d
	r3 := h.submit(c, "fast", "main")
	if run := h.finished(r3); run.Legs[0].Reason == wire.ReasonCached || gha.Vendor().Builds() != 2 {
		t.Fatalf("after 7 days: %s, builds %d", run.Legs[0].Reason, gha.Vendor().Builds())
	}
}

// A mapped provider's green certifies the remote workflow, not the manifest
// job: it is cached only with `equivalent: true` (§4.5).
func TestCache_MappedResultNotStoredUnlessEquivalent(t *testing.T) {
	m := `version: 1
project: example-app
jobs:
  ios:
    requires: {os: macos, arch: arm64}
    run: ["xcodebuild"]
`
	for _, equivalent := range []bool{false, true} {
		t.Run("equivalent="+strconv.FormatBool(equivalent), func(t *testing.T) {
			h := newHarness(t)
			st := provider.Status{Platforms: []provider.Platform{{OS: "macos", Arch: "arm64"}}, Jobs: []string{"example-app/ios"}}
			xcc := h.hosted("xcc", 50, st, func(c *config.Provider) {
				c.Workflows = map[string]config.XcodeCloudFlow{"example-app/ios": {ID: "wf-1", Equivalent: equivalent}}
			})
			h.start()
			c := h.commit(map[string]string{".ciproxy.yaml": m})
			h.finished(h.submit(c, "ios", "main"))
			r2 := h.submit(c, "ios", "main")
			if run := h.finished(r2); (run.Legs[0].Reason == wire.ReasonCached) != equivalent {
				t.Fatalf("second run: %s (%s)", run.State, run.Legs[0].Reason)
			}
			if want := map[bool]int{false: 2, true: 1}[equivalent]; xcc.Vendor().Builds() != want {
				t.Fatalf("builds %d, want %d", xcc.Vendor().Builds(), want)
			}
		})
	}
}

// A follow read with no bytes is held at most 25s (fake clock), answers with
// none, and the client resumes at the same offset until the log arrives.
func TestLog_FollowCapsAt25sAndResumes(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux)
	gha.Vendor().SetDefault(mock.Script{Duration: 40 * time.Second, Log: []byte("line 1\nline 2\n")})
	h.start()
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
	h.until("running", 0, h.legState(r, "fast", wire.LegRunning))

	type answer struct {
		body string
		hd   http.Header
	}
	offset, empties := 0, 0
	for {
		start := h.clock.Now()
		done := make(chan answer, 1)
		go func() {
			resp := h.do("GET", "/v1/runs/"+r+"/legs/fast/log?follow=1&offset="+strconv.Itoa(offset), nil)
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			done <- answer{string(b), resp.Header}
		}()
		var a answer
		h.until("a log answer", time.Second, func() bool {
			select {
			case a = <-done:
				return true
			default:
				return false
			}
		})
		held := h.clock.Now().Sub(start)
		if next, _ := strconv.Atoi(a.hd.Get(wire.HeaderNextOffset)); a.body == "" {
			if held < wire.MaxHold || held > wire.MaxHold+3*time.Second || next != offset || a.hd.Get(wire.HeaderComplete) != "false" {
				t.Fatalf("empty answer after %v: next %d complete %s", held, next, a.hd.Get(wire.HeaderComplete))
			}
			empties++
			continue
		} else if a.body != "line 1\nline 2\n" || next != len(a.body) || a.hd.Get(wire.HeaderComplete) != "true" ||
			a.hd.Get(wire.HeaderAttempt) != a.hd.Get(wire.HeaderLatestAttempt) || held > wire.MaxHold+3*time.Second {
			t.Fatalf("log answer %q after %v, headers %v", a.body, held, a.hd)
		}
		break
	}
	if empties == 0 {
		t.Fatal("no follow read was ever held: the test proved nothing")
	}
	// Bytes already there are answered at once.
	if body, hd := h.log(r, "fast", "follow=1&offset=7"); body != "line 2\n" || hd.Get(wire.HeaderComplete) != "true" {
		t.Fatalf("resume at 7: %q", body)
	}
}

// resultFiles adds a ciproxy-result.json to the artifacts, as a stub would.
type resultFiles struct {
	*mock.Provider
	result func(attempt string) *wire.Result
}

func (p *resultFiles) FetchArtifacts(ctx context.Context, hd provider.Handle, dir string) ([]provider.Artifact, error) {
	arts, err := p.Provider.FetchArtifacts(ctx, hd, dir)
	if err != nil {
		return nil, err
	}
	var d struct {
		AttemptID string `json:"attempt_id"`
	}
	_ = json.Unmarshal(hd.Data, &d)
	if res := p.result(d.AttemptID); res != nil {
		b, _ := json.Marshal(res)
		if err := os.WriteFile(filepath.Join(dir, wire.ResultFile), b, 0o600); err != nil {
			return nil, err
		}
	}
	return arts, nil
}

// For stub-based providers the result file refines the vendor phase (§3.2);
// a vendor building another commit is canceled, then source_mismatch (§3.1).
func TestHub_ResultFileRefinesOutcome(t *testing.T) {
	type tc struct {
		name    string
		script  mock.Script
		result  func(h *harness, commit, attempt string) *wire.Result
		state   wire.AttemptState
		class   wire.ErrClass
		exit    int
		listed  int
		attempt int // attempts of the leg: a non-transient retry excludes the only provider
	}
	ok := func(h *harness, commit, attempt string) *wire.Result {
		return &wire.Result{V: 1, Attempt: attempt, Job: "fast", ExpectedSHA: commit, ObservedSHA: commit, Outcome: wire.OutcomePassed}
	}
	cases := []tc{
		{name: "passed with its file", script: mock.Script{Artifacts: []mock.File{{Name: "a", Data: []byte("a")}}}, result: ok,
			state: wire.AttemptPassed, listed: 1, attempt: 1},
		{name: "script exits 86", script: mock.Script{Phase: provider.PhaseFailed, ExitCode: 86},
			result: func(h *harness, c, a string) *wire.Result {
				r := ok(h, c, a)
				r.Outcome, r.ExitCode = wire.OutcomeFailed, 86
				return r
			}, state: wire.AttemptFailed, exit: 86, attempt: 1},
		{name: "failed with no file", script: mock.Script{Phase: provider.PhaseFailed},
			result: func(*harness, string, string) *wire.Result { return nil }, state: wire.AttemptInfraError, class: wire.ErrClassSetup, attempt: 1},
		{name: "file names another attempt", result: func(h *harness, c, a string) *wire.Result { return ok(h, c, "someone-else") },
			state: wire.AttemptInfraError, class: wire.ErrClassSourceMismatch, attempt: 1},
		{name: "vendor green, file failed", result: func(h *harness, c, a string) *wire.Result {
			r := ok(h, c, a)
			r.Outcome, r.ExitCode = wire.OutcomeFailed, 3
			return r
		}, state: wire.AttemptFailed, exit: 3, attempt: 1},
		{name: "vendor green, file timeout", result: func(h *harness, c, a string) *wire.Result {
			r := ok(h, c, a)
			r.Outcome, r.ExitCode = wire.OutcomeTimeout, 124
			return r
		}, state: wire.AttemptFailed, exit: 124, attempt: 1},
		{name: "vendor green, file sha_mismatch", result: func(h *harness, c, a string) *wire.Result {
			r := ok(h, c, a)
			r.Outcome, r.ExitCode = wire.OutcomeSHAMismatch, 86
			return r
		}, state: wire.AttemptInfraError, class: wire.ErrClassSourceMismatch, attempt: 1},
		{name: "vendor builds another commit", script: mock.Script{Duration: time.Hour, ObservedCommit: strings.Repeat("e", 40)},
			result: ok, state: wire.AttemptInfraError, class: wire.ErrClassSourceMismatch, attempt: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			gha := h.hosted("gha", 50, linux)
			var commit string
			h.provs[0] = &resultFiles{Provider: mock.New(mock.Config{Info: provider.Info{ID: "gha", Type: "mock",
				Trust: provider.TrustHostedCI, Priority: 50, Ref: provider.RefReachable, Logs: provider.LogAfter, ResultFile: true},
				Status: linux, Vendor: gha.Vendor()}), result: func(a string) *wire.Result { return c.result(h, commit, a) }}
			gha.Vendor().SetDefault(c.script)
			h.start()
			commit = h.commit(map[string]string{".ciproxy.yaml": fastManifest})
			r := h.submit(commit, "fast", "main")
			h.finished(r)
			at := h.attempts(r)
			if len(at) != c.attempt || at[0].State != c.state || at[0].ErrClass != c.class {
				t.Fatalf("attempts %+v", at)
			}
			if c.exit != 0 && (at[0].ExitCode == nil || *at[0].ExitCode != c.exit) {
				t.Fatalf("exit code %v, want %d", at[0].ExitCode, c.exit)
			}
			d, _ := h.db.GetRun(context.Background(), r)
			if _, hit, _ := h.db.LookupCache(context.Background(), "example-app", "fast", d.Legs[0].InputHash, h.clock.Now()); hit != (c.state == wire.AttemptPassed) {
				t.Fatalf("cache entry %v for a %s attempt", hit, c.state)
			}
			var arts wire.ArtifactList
			h.call("GET", "/v1/runs/"+r+"/legs/fast/artifacts", nil, &arts)
			if len(arts.Artifacts) != c.listed {
				t.Fatalf("listed %+v: the result file is not a user artifact", arts.Artifacts)
			}
			resp := h.do("GET", "/v1/runs/"+r+"/legs/fast/artifacts/"+wire.ResultFile, nil)
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("result file download: %d", resp.StatusCode)
			}
		})
	}
}

// Client routes need a client token, compared in constant time; /healthz
// needs none; worker routes reach the worker handler, which authenticates
// itself, and 404 without one.
func TestAPI_AuthAndRoutes(t *testing.T) {
	h := newHarness(t)
	var hits atomic.Int32
	h.worker = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); w.WriteHeader(http.StatusTeapot) })
	h.hosted("gha", 50, linux, metered(100, 1, true))
	h.start()
	get := func(path, token string) int {
		req, _ := http.NewRequest("GET", h.srv.URL+path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if s := get("/healthz", ""); s != http.StatusOK {
		t.Fatalf("healthz: %d", s)
	}
	for _, tok := range []string{"", "test-token-1", testToken + "x"} {
		if s := get("/v1/status", tok); s != http.StatusUnauthorized {
			t.Fatalf("status with token %q: %d", tok, s)
		}
	}
	if s := get("/v1/status", testToken); s != http.StatusOK {
		t.Fatalf("status: %d", s)
	}
	resp, _ := http.Post(h.srv.URL+"/v1/worker/sync", "application/json", bytes.NewReader([]byte("{}")))
	resp.Body.Close()
	if resp.StatusCode != http.StatusTeapot || hits.Load() != 1 {
		t.Fatalf("worker sync: %d, handler hits %d", resp.StatusCode, hits.Load())
	}
	if s := get("/v1/leases/a1/bundle", ""); s != http.StatusTeapot || hits.Load() != 2 {
		t.Fatalf("lease route: %d", s)
	}

	var ps wire.ProviderStatus
	if s := h.call("POST", "/v1/providers/gha/usage", wire.UsageAdjust{UsedMin: 42}, &ps); s != http.StatusOK ||
		ps.Quota == nil || ps.Quota.UsedMin != 42 || ps.Quota.LimitMin != 100 {
		t.Fatalf("usage: %d %+v", s, ps.Quota)
	}
	if s := h.call("POST", "/v1/providers/gha/probe", nil, &ps); s != http.StatusOK || ps.LastProbeAt == 0 || len(ps.Platforms) != 1 {
		t.Fatalf("probe: %d %+v", s, ps)
	}
	if s := h.call("POST", "/v1/providers/nope/probe", nil, nil); s != http.StatusNotFound {
		t.Fatalf("unknown provider: %d", s)
	}

	h.stop()
	h.worker = nil
	h.start()
	if s := get("/v1/leases/a1/bundle", ""); s != http.StatusNotFound {
		t.Fatalf("lease route with no worker handler: %d", s)
	}
}

// IDs are strictly increasing within the process, also inside one
// millisecond, and after a seed from the database.
func TestIDs_StrictlyIncreasing(t *testing.T) {
	var g idGen
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	prev := ""
	for i := 0; i < 2000; i++ {
		id := g.next(now)
		if len(id) != wire.IDLen || id <= prev {
			t.Fatalf("id %d %q after %q", i, id, prev)
		}
		prev = id
	}
	high := "7" + strings.Repeat("z", 24) + "y"
	g.seed(high)
	if id := g.next(now); id != "7"+strings.Repeat("z", 25) {
		t.Fatalf("after seed: %q", id)
	}
	if bump("0z") != "10" {
		t.Fatalf("carry: %q", bump("0z"))
	}
}

// A job naming a secret the hub config does not define is a manifest error,
// not a job routed somewhere.
func TestSource_UndefinedSecretIsManifestError(t *testing.T) {
	h := newHarness(t)
	h.hosted("gha", 50, linux)
	h.start()
	m := strings.Replace(fastManifest, "    run:", "    secrets: [NUGET_KEY]\n    run:", 1)
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": m}), "fast", "main")
	if run := h.run(r); run.State != wire.RunErrored || !strings.HasPrefix(run.Error, wire.RunErrorManifest) ||
		!strings.Contains(run.Error, "NUGET_KEY") || len(run.Legs) != 0 {
		t.Fatalf("run %s %q with %d legs", run.State, run.Error, len(run.Legs))
	}
}

// The janitor removes files by retention age only: a retried leg's first
// attempt keeps its log while young; an old file goes, unless a live cache
// entry serves its attempt; files of attempts with no row go when old.
func TestJanitor_SweepsByRetentionOnly(t *testing.T) {
	h := newHarness(t)
	a := h.hosted("a", 100, linux)
	h.hosted("b", 50, linux)
	a.Vendor().SetDefault(mock.Script{Phase: provider.PhaseInfraError, Log: []byte("first try\n")})
	h.start()
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
	h.finished(r)
	at := h.attempts(r)
	if len(at) != 2 {
		t.Fatalf("attempts %+v", at)
	}
	first, second := at[0].ID, at[1].ID // second passed and is cached
	logs, arts := filepath.Join(h.home, "logs"), filepath.Join(h.home, "artifacts")
	for _, id := range []string{"gone-attempt"} {
		if err := os.WriteFile(filepath.Join(logs, id+".log"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(arts, id), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	age := func(path string, d time.Duration) {
		if err := os.Chtimes(path, h.clock.Now().Add(-d), h.clock.Now().Add(-d)); err != nil {
			t.Fatal(err)
		}
	}
	exists := func(path string) bool { _, err := os.Stat(path); return err == nil }
	now := func(d time.Duration) { age(filepath.Join(logs, first+".log"), d) }

	now(2 * time.Hour)                                       // young, unreferenced by the leg (a retry replaced it)
	age(filepath.Join(logs, second+".log"), 20*24*time.Hour) // old, but the live cache entry serves it
	age(filepath.Join(logs, "gone-attempt.log"), 20*24*time.Hour)
	age(filepath.Join(arts, "gone-attempt"), 20*24*time.Hour)
	h.hub.sweep(context.Background())
	if !exists(filepath.Join(logs, first+".log")) || !exists(filepath.Join(logs, second+".log")) {
		t.Fatal("a young log, or one a live cache entry serves, was swept")
	}
	if exists(filepath.Join(logs, "gone-attempt.log")) || exists(filepath.Join(arts, "gone-attempt")) {
		t.Fatal("old files of an attempt with no row were kept")
	}
	now(15 * 24 * time.Hour) // past retention.logs
	h.hub.sweep(context.Background())
	if exists(filepath.Join(logs, first+".log")) {
		t.Fatal("a log past retention.logs was kept")
	}
}

// A client long-poll cut short because the hub stops (or the client left)
// answers 503 unavailable, never an empty 200 a client would read as an answer.
func TestAPI_CanceledLongPollAnswers503(t *testing.T) {
	h := newHarness(t)
	h.start()
	sub := h.submitOnly(strings.Repeat("a", 40), "fast", "main", wire.RunFlags{})
	v := h.run(sub.RunID).Version
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequestWithContext(ctx, "GET", fmt.Sprintf("/v1/runs/%s?wait=%d", sub.RunID, v), nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { h.hub.Handler().ServeHTTP(rec, req); close(done) }()
	time.Sleep(50 * time.Millisecond) // let the request reach its hold
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the long-poll did not end with its context")
	}
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), string(wire.CodeUnavailable)) {
		t.Fatalf("canceled long-poll = %d %q, want 503 unavailable", rec.Code, rec.Body.String())
	}
}

// A client that opened a connection but never sent a request (an interrupted
// `ciproxy run` can leave one) must not make the hub's stop fail: Go waits up
// to 5s for such a connection, then Serve closes it and returns cleanly.
func TestAPI_StopWithAnUnusedConnectionIsClean(t *testing.T) {
	old := shutdownGrace
	shutdownGrace = 200 * time.Millisecond
	t.Cleanup(func() { shutdownGrace = old })
	h := newHarness(t)
	h.start()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- h.hub.Serve(ctx, ln) }()
	conn, err := net.Dial("tcp", ln.Addr().String()) // never sends a request
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	time.Sleep(50 * time.Millisecond) // let the server accept it
	cancel()
	select {
	case err := <-served:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("Serve on stop = %v, want a clean return", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after the shutdown grace")
	}
}
