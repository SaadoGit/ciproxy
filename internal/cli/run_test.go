package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/mock"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

func intp(n int) *int { return &n }

func TestRun_ExitCodeMapping(t *testing.T) {
	leg := func(job string, st wire.LegState, reason wire.LegReason, exit *int) wire.Leg {
		return wire.Leg{Job: job, State: st, Reason: reason, ExitCode: exit}
	}
	run := func(state wire.RunState, target string, legs ...wire.Leg) wire.Run {
		return wire.Run{ID: "r", Target: target, State: state, Legs: legs}
	}
	table := []struct {
		name string
		run  wire.Run
		want int
	}{
		{"passed", run(wire.RunPassed, "fast", leg("fast", wire.LegPassed, "", intp(0))), 0},
		{"passed from the cache", run(wire.RunPassed, "fast", leg("fast", wire.LegPassed, wire.ReasonCached, nil)), 0},
		{"single job exit 3", run(wire.RunFailed, "fast", leg("fast", wire.LegFailed, "", intp(3))), 3},
		{"single job exit that collides with a ciproxy code", run(wire.RunFailed, "fast", leg("fast", wire.LegFailed, "", intp(70))), 70},
		{"single job without an exit code", run(wire.RunFailed, "fast", leg("fast", wire.LegFailed, wire.ReasonTimeout, nil)), 1},
		{"single job exit out of range", run(wire.RunFailed, "fast", leg("fast", wire.LegFailed, "", intp(3221225477))), 1},
		{"failed group", run(wire.RunFailed, "both",
			leg("fast", wire.LegFailed, "", intp(3)), leg("slow", wire.LegPassed, "", intp(0))), 1},
		{"job whose prerequisite failed", run(wire.RunFailed, "apps",
			leg("fast", wire.LegFailed, "", intp(3)), leg("apps", wire.LegSkipped, wire.ReasonDepFailed, nil)), 1},
		{"canceled by the user", func() wire.Run {
			r := run(wire.RunCanceled, "fast", leg("fast", wire.LegCanceled, wire.ReasonUser, nil))
			r.CancelReason = wire.CancelUser
			return r
		}(), 79},
		{"superseded", func() wire.Run {
			r := run(wire.RunCanceled, "fast", leg("fast", wire.LegCanceled, wire.ReasonSuperseded, nil))
			r.CancelReason, r.SupersededBy = wire.CancelSuperseded, "r2"
			return r
		}(), 79},
		{"canceled although a leg had failed", run(wire.RunCanceled, "both",
			leg("fast", wire.LegFailed, "", intp(2)), leg("slow", wire.LegCanceled, wire.ReasonUser, nil)), 79},
		{"no eligible provider", run(wire.RunErrored, "fast", leg("fast", wire.LegErrored, wire.ReasonNoProvider, nil)), 75},
		{"errored, retries exhausted", run(wire.RunErrored, "fast", leg("fast", wire.LegErrored, wire.ReasonRetriesExhausted, nil)), 70},
		{"errored, outcome unknown", run(wire.RunErrored, "fast", leg("fast", wire.LegErrored, wire.ReasonOutcomeUnknown, nil)), 70},
		{"errored, one leg without a provider and one lost", run(wire.RunErrored, "both",
			leg("fast", wire.LegErrored, wire.ReasonNoProvider, nil), leg("slow", wire.LegErrored, wire.ReasonOutcomeUnknown, nil)), 70},
		{"source timeout", func() wire.Run {
			r := run(wire.RunErrored, "fast")
			r.Error = wire.RunErrorSourceTimeout
			return r
		}(), 70},
		{"manifest the hub could not read", func() wire.Run {
			r := run(wire.RunErrored, "fast")
			r.Error = wire.RunErrorManifest + ": jobs.fast.run: required"
			return r
		}(), 64},
	}
	for _, tc := range table {
		t.Run(tc.name, func(t *testing.T) {
			if got := runExit(tc.run); got != tc.want {
				t.Errorf("runExit = %d, want %d", got, tc.want)
			}
		})
	}

	// The same codes, end to end against a real hub.
	t.Run("hub unreachable", func(t *testing.T) {
		fastRetries(t)
		newRepo(t, testManifest)
		t.Setenv("CIPROXY_HOME", t.TempDir()) // no config file: the environment alone
		t.Setenv("CIPROXY_TOKEN", testToken)
		t.Setenv("CIPROXY_HUB_URL", "http://127.0.0.1:1") // nothing listens on port 1
		code, _, stderr := invoke(Run, "fast")
		if code != 69 {
			t.Fatalf("exit %d, want 69; stderr: %s", code, stderr)
		}
	})
	t.Run("bad manifest, unknown target and a dirty tree are 64", func(t *testing.T) {
		r := newRig(t)
		repo := newRepo(t, "version: 1\nproject: example-app\njobs: {}\ngroups: {g: [nope]}\n")
		if code, _, stderr := r.run("g"); code != 64 || !strings.Contains(stderr, manifestFile) {
			t.Fatalf("bad manifest: exit %d, stderr %q", code, stderr)
		}
		commitFiles(t, repo, map[string]string{manifestFile: testManifest})
		if code, _, stderr := r.run("nope"); code != 64 || !strings.Contains(stderr, "unknown target") {
			t.Fatalf("unknown target: exit %d, stderr %q", code, stderr)
		}
		if err := os.WriteFile(filepath.Join(repo, "scratch.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if code, _, stderr := r.run("fast"); code != 64 || !strings.Contains(stderr, "--dirty") {
			t.Fatalf("dirty tree: exit %d, stderr %q", code, stderr)
		}
		if code, _, stderr := r.run("fast", "--bogus"); code != 64 {
			t.Fatalf("unknown flag: exit %d, stderr %q", code, stderr)
		}
	})
	t.Run("passed, then cached", func(t *testing.T) {
		r := newRig(t)
		newRepo(t, testManifest)
		if code, _, stderr := r.run("fast"); code != 0 {
			t.Fatalf("exit %d; stderr %s", code, stderr)
		}
		code, _, stderr := r.run("fast")
		if code != 0 || !strings.Contains(stderr, "cached") {
			t.Fatalf("second run: exit %d, want 0 from the cache; stderr %s", code, stderr)
		}
	})
	t.Run("single job exit 3, end to end", func(t *testing.T) {
		r := newRig(t)
		newRepo(t, testManifest)
		r.vendor.SetJob("fast", mock.Script{Phase: provider.PhaseFailed, ExitCode: 3, Log: []byte("boom\n")})
		code, stdout, _ := r.run("fast")
		if code != 3 || stdout != "boom\n" {
			t.Fatalf("exit %d, stdout %q; want 3 and the job's log", code, stdout)
		}
	})
	t.Run("failed group is 1", func(t *testing.T) {
		r := newRig(t)
		newRepo(t, testManifest)
		r.vendor.SetJob("fast", mock.Script{Phase: provider.PhaseFailed, ExitCode: 3})
		if code, _, stderr := r.run("both"); code != 1 {
			t.Fatalf("exit %d, want 1; stderr %s", code, stderr)
		}
	})
	t.Run("vendor canceled the build is errored, 70", func(t *testing.T) {
		r := newRig(t)
		newRepo(t, testManifest)
		r.vendor.SetJob("fast", mock.Script{VendorCancel: true, Duration: time.Hour})
		if code, _, stderr := r.run("fast"); code != 70 {
			t.Fatalf("exit %d, want 70; stderr %s", code, stderr)
		}
	})
	t.Run("no eligible provider is 75", func(t *testing.T) {
		r := newRig(t)
		windows := strings.ReplaceAll(testManifest, "{os: linux, arch: amd64}", "{os: windows}")
		newRepo(t, windows) // the rig's one provider builds linux/amd64 only; queue_timeout is 1s
		code, _, stderr := r.run("fast")
		if code != 75 {
			t.Fatalf("exit %d, want 75; stderr %s", code, stderr)
		}
	})
}

func TestRun_JSONContractAndStderrLogs(t *testing.T) {
	r := newRig(t)
	newRepo(t, testManifest)
	r.vendor.SetJob("fast", mock.Script{Log: []byte("line one\nline two\n"),
		Artifacts: []mock.File{{Name: "out/a.txt", Data: []byte("artifact a\n")}}})
	outDir := filepath.Join(t.TempDir(), "artifacts")

	code, stdout, stderr := r.run("fast", "--json", "--out", outDir)
	if code != 0 {
		t.Fatalf("exit %d; stderr %s", code, stderr)
	}
	if !strings.Contains(stderr, "line one\nline two\n") {
		t.Errorf("the log is not on stderr: %q", stderr)
	}
	if strings.Contains(stdout, "line one") || strings.Count(strings.TrimSpace(stdout), "\n") != 0 {
		t.Fatalf("stdout must hold exactly one JSON object and no log: %q", stdout)
	}

	// The shape of DESIGN §1: exactly these keys.
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(stdout), &top); err != nil {
		t.Fatal(err)
	}
	assertKeys(t, "run object", top, "run_id", "state", "exit_code", "legs")
	var legs []map[string]json.RawMessage
	if err := json.Unmarshal(top["legs"], &legs); err != nil || len(legs) != 1 {
		t.Fatalf("legs: %v %s", err, top["legs"])
	}
	assertKeys(t, "leg object", legs[0], "job", "state", "reason", "exit_code", "provider", "attempts", "external_url", "cached_from", "artifacts")

	var out runOutput
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatal(err)
	}
	l := out.Legs[0]
	if out.RunID == "" || out.State != "passed" || out.ExitCode != 0 ||
		l.Job != "fast" || l.State != "passed" || l.Provider != "mock-1" || l.Attempts != 1 ||
		!strings.HasPrefix(l.ExternalURL, "https://ci.example.internal/builds/") || l.CachedFrom != "" ||
		l.ExitCode == nil || *l.ExitCode != 0 {
		t.Errorf("unexpected object: %+v", out)
	}
	if len(l.Artifacts) != 1 || l.Artifacts[0] != (wire.Artifact{Path: "out/a.txt", Size: 11}) {
		t.Errorf("artifacts: %+v", l.Artifacts)
	}
	if data, err := os.ReadFile(filepath.Join(outDir, "fast", "out", "a.txt")); err != nil || string(data) != "artifact a\n" {
		t.Errorf("downloaded artifact: %q, %v", data, err)
	}

	// state disambiguates a job's exit code that equals a ciproxy code.
	r.vendor.SetJob("slow", mock.Script{Phase: provider.PhaseFailed, ExitCode: 70})
	code, stdout, _ = r.run("slow", "--json")
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatal(err)
	}
	if code != 70 || out.ExitCode != 70 || out.State != "failed" || out.Legs[0].State != "failed" {
		t.Errorf("exit %d, object %+v: want 70 with state failed", code, out)
	}

	// A cached leg says where it came from.
	code, stdout, _ = r.run("fast", "--json")
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatal(err)
	}
	if code != 0 || out.Legs[0].Reason != "cached" || out.Legs[0].CachedFrom == "" {
		t.Errorf("second run: exit %d, leg %+v: want cached with cached_from", code, out.Legs[0])
	}
}

func assertKeys(t *testing.T, what string, got map[string]json.RawMessage, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s has keys %v, want exactly %v", what, keysOf(got), want)
	}
	for _, k := range want {
		if _, ok := got[k]; !ok {
			t.Errorf("%s lacks %q (has %v)", what, k, keysOf(got))
		}
	}
}

func keysOf(m map[string]json.RawMessage) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

func TestRun_GroupLogPrefix(t *testing.T) {
	r := newRig(t)
	newRepo(t, testManifest)
	r.vendor.SetJob("fast", mock.Script{Log: []byte("alpha one\nalpha two\npartial")})
	r.vendor.SetJob("slow", mock.Script{Log: []byte("beta one\n")})

	code, stdout, stderr := r.run("both")
	if code != 0 {
		t.Fatalf("exit %d; stderr %s", code, stderr)
	}
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	got := map[string]bool{}
	for _, l := range lines {
		got[l] = true
		if !strings.HasPrefix(l, "[fast] ") && !strings.HasPrefix(l, "[slow] ") {
			t.Errorf("a log line without its job prefix: %q", l)
		}
	}
	for _, want := range []string{"[fast] alpha one", "[fast] alpha two", "[fast] partial", "[slow] beta one"} {
		if !got[want] {
			t.Errorf("missing line %q in %q", want, stdout)
		}
	}

	// A single job is not prefixed.
	code, stdout, _ = r.run("slow", "--no-cache")
	if code != 0 || stdout != "beta one\n" {
		t.Errorf("single job: exit %d, stdout %q", code, stdout)
	}
}

// ---- interrupts and --attach -------------------------------------------------------

// submitDetached submits fast with a build that stays running, and waits for it to run.
func submitDetached(t *testing.T, r *rig) (runID, attemptID string) {
	t.Helper()
	r.vendor.SetJob("fast", mock.Script{Duration: time.Hour, Log: []byte("hello from the build\n")})
	code, stdout, stderr := r.run("fast", "--detach")
	runID = strings.TrimSpace(stdout)
	if code != 0 || len(runID) != wire.IDLen {
		t.Fatalf("--detach: exit %d, stdout %q, stderr %s", code, stdout, stderr)
	}
	eventually(t, "the attempt to run", func() bool {
		l := r.view(runID).Legs
		if len(l) == 1 && len(l[0].Attempts) == 1 && l[0].Attempts[0].State == wire.AttemptRunning {
			attemptID = l[0].Attempts[0].ID
			return true
		}
		return false
	})
	return runID, attemptID
}

func TestRun_AttachNeverCancels(t *testing.T) {
	r := newRig(t)
	newRepo(t, testManifest)
	runID, attemptID := submitDetached(t, r)

	ctx, interrupt := context.WithCancel(context.Background())
	defer interrupt()
	var out, errOut syncBuffer
	done := make(chan int, 1)
	go func() { done <- runWith(ctx, []string{"--attach", runID}, &out, &errOut) }()
	eventually(t, "the attach to start", func() bool { return strings.Contains(errOut.String(), "attached to run "+runID) })

	interrupt()
	if code := <-done; code != 130 {
		t.Fatalf("interrupted --attach exited %d, want 130; stderr %s", code, errOut.String())
	}
	run := r.view(runID)
	if run.State != wire.RunActive || run.Legs[0].Attempts[0].CancelRequestedAt != 0 {
		t.Fatalf("an interrupted --attach canceled the run: state %s, attempt %+v", run.State, run.Legs[0].Attempts[0])
	}

	// The run is still there to attach to, and a new attach reads its log to the end.
	r.vendor.Finish(attemptID, provider.PhasePassed)
	code, stdout, stderr := r.run("--attach", runID)
	if code != 0 || stdout != "hello from the build\n" {
		t.Fatalf("second attach: exit %d, stdout %q, stderr %s", code, stdout, stderr)
	}

	// --attach takes no job and no submission flag.
	for _, args := range [][]string{{"--attach", runID, "fast"}, {"--attach", runID, "--dirty"}, {"--attach", runID, "--detach"}, {"--attach", "../x"}} {
		if code, _, _ := r.run(args...); code != 64 {
			t.Errorf("run %v: exit %d, want 64", args, code)
		}
	}
}

func TestRun_InterruptCancelsOwnRun(t *testing.T) {
	r := newRig(t)
	newRepo(t, testManifest)
	r.vendor.SetJob("fast", mock.Script{Duration: time.Hour})

	ctx, interrupt := context.WithCancel(context.Background())
	defer interrupt()
	var out, errOut syncBuffer
	done := make(chan int, 1)
	go func() { done <- runWith(ctx, []string{"fast", "--json"}, &out, &errOut) }()
	var runID string
	eventually(t, "the run to be submitted and running", func() bool {
		runs, err := r.client.status(context.Background())
		if err != nil || len(runs.Runs) != 1 {
			return false
		}
		runID = runs.Runs[0].ID
		l := r.view(runID).Legs
		return len(l) == 1 && len(l[0].Attempts) == 1 && l[0].Attempts[0].State == wire.AttemptRunning
	})

	interrupt()
	if code := <-done; code != 130 {
		t.Fatalf("exit %d, want 130; stderr %s", code, errOut.String())
	}
	run := r.view(runID)
	if run.State != wire.RunCanceled || run.CancelReason != wire.CancelUser {
		t.Fatalf("the interrupted run is %s (%s), want canceled by the user", run.State, run.CancelReason)
	}
	var obj runOutput
	if err := json.Unmarshal(out.b.Bytes(), &obj); err != nil || obj.RunID != runID || obj.ExitCode != 130 {
		t.Fatalf("--json after an interrupt: %v, %+v", err, obj)
	}
}

func TestCancel_CancelsRun(t *testing.T) {
	r := newRig(t)
	newRepo(t, testManifest)
	runID, _ := submitDetached(t, r)

	code, stdout, stderr := invoke(Cancel, runID)
	if code != 0 || !strings.Contains(stdout, "canceled") {
		t.Fatalf("cancel: exit %d, stdout %q, stderr %s", code, stdout, stderr)
	}
	run := r.view(runID)
	if run.State != wire.RunCanceled || run.CancelReason != wire.CancelUser || run.Legs[0].State != wire.LegCanceled {
		t.Fatalf("after cancel: run %s (%s), leg %s", run.State, run.CancelReason, run.Legs[0].State)
	}
	// run on the canceled run exits 79.
	if code, _, _ := r.run("--attach", runID); code != 79 {
		t.Errorf("run --attach on a canceled run: exit %d, want 79", code)
	}
	// Canceling again is not an error; an unknown run and a missing argument are usage errors.
	if code, stdout, _ := invoke(Cancel, runID); code != 0 || !strings.Contains(stdout, "already canceled") {
		t.Errorf("second cancel: exit %d, stdout %q", code, stdout)
	}
	if code, _, _ := invoke(Cancel, "01unknownrunid"); code != 64 {
		t.Errorf("cancel of an unknown run: exit %d, want 64", code)
	}
	if code, _, _ := invoke(Cancel); code != 64 {
		t.Errorf("cancel without a run: exit %d, want 64", code)
	}
}

// ---- upload and log loop against a scripted hub ------------------------------------

func writeJSONResp(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func TestRun_UploadSendsFullBundleOnNeedFull(t *testing.T) {
	repo := newRepo(t, testManifest)
	first := git(t, repo, "rev-parse", "HEAD")
	head := commitFiles(t, repo, map[string]string{"a.txt": strings.Repeat("some content\n", 2000)})
	var puts atomic.Int32
	var sizes [2]int
	var submitted wire.SubmitRequest
	fakeHub(t, func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == "POST" && req.URL.Path == "/v1/runs":
			_ = json.NewDecoder(req.Body).Decode(&submitted)
			writeJSONResp(w, 200, wire.SubmitResponse{RunID: "run1", Source: wire.SourcePending, Have: []string{first}})
		case req.Method == "PUT" && req.URL.Path == "/v1/runs/run1/bundle":
			n := int(puts.Add(1))
			body := new(bytes.Buffer)
			_, _ = body.ReadFrom(req.Body)
			if n <= 2 {
				sizes[n-1] = body.Len()
			}
			if n == 1 {
				writeJSONResp(w, 409, wire.ErrorBody{Code: wire.CodeNeedFull})
				return
			}
			w.WriteHeader(204)
		case req.Method == "GET" && req.URL.Path == "/v1/runs/run1":
			writeJSONResp(w, 200, wire.Run{ID: "run1", State: wire.RunPassed, Version: 3})
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL)
			w.WriteHeader(404)
		}
	})
	code, _, stderr := invoke(Run, "fast")
	if code != 0 {
		t.Fatalf("exit %d; stderr %s", code, stderr)
	}
	if puts.Load() != 2 || sizes[1] <= sizes[0] {
		t.Fatalf("uploads: %d, sizes %v: want an incremental bundle, then a larger full one", puts.Load(), sizes)
	}
	if submitted.Commit != head || submitted.Project != "example-app" || submitted.Branch != "main" || submitted.Target != "fast" || len(submitted.SubmissionID) != wire.IDLen {
		t.Errorf("submission: %+v", submitted)
	}
	// The transfer ref is gone once the hub pinned the commit.
	if refs := git(t, repo, "for-each-ref", "refs/ciproxy/tx/"); refs != "" {
		t.Errorf("tx refs left behind: %s", refs)
	}
}

func TestRun_StaleUploadIsSuperseded(t *testing.T) {
	newRepo(t, testManifest)
	fakeHub(t, func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == "POST" && req.URL.Path == "/v1/runs":
			writeJSONResp(w, 200, wire.SubmitResponse{RunID: "run1", Source: wire.SourcePending})
		case req.Method == "PUT":
			writeJSONResp(w, 409, wire.ErrorBody{Code: wire.CodeStale, Message: "run is not pending"})
		case req.Method == "GET" && req.URL.Path == "/v1/runs/run1":
			writeJSONResp(w, 200, wire.Run{ID: "run1", State: wire.RunCanceled, CancelReason: wire.CancelSuperseded, SupersededBy: "run2"})
		}
	})
	code, stdout, stderr := invoke(Run, "fast", "--json")
	if code != 79 {
		t.Fatalf("exit %d, want 79; stderr %s", code, stderr)
	}
	var obj runOutput
	if err := json.Unmarshal([]byte(stdout), &obj); err != nil || obj.State != "canceled" || obj.ExitCode != 79 || obj.RunID != "run1" {
		t.Fatalf("--json: %v, %+v", err, obj)
	}
	if !strings.Contains(stderr, "superseded") {
		t.Errorf("stderr should say the run was superseded: %q", stderr)
	}
}

func TestRun_LogLoopSeparatesRetry(t *testing.T) {
	newRepo(t, testManifest)
	attempts := []wire.Attempt{{ID: "att1", Seq: 1, Provider: "mock-1", State: wire.AttemptInfraError}, {ID: "att2", Seq: 2, Provider: "mock-2", State: wire.AttemptFailed}}
	var runReads atomic.Int32
	fakeHub(t, func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == "POST" && req.URL.Path == "/v1/runs":
			writeJSONResp(w, 200, wire.SubmitResponse{RunID: "run1", Source: wire.SourceReady})
		case req.URL.Path == "/v1/runs/run1":
			state, legState := wire.RunActive, wire.LegRunning
			if runReads.Add(1) > 1 { // the second read is the long-poll: the run ended
				state, legState = wire.RunFailed, wire.LegFailed
			}
			writeJSONResp(w, 200, wire.Run{ID: "run1", Target: "fast", State: state, Version: int64(runReads.Load()),
				Legs: []wire.Leg{{Job: "fast", State: legState, ExitCode: intp(7), Attempts: attempts}}})
		case req.URL.Path == "/v1/runs/run1/legs/fast/log":
			id := req.URL.Query().Get("attempt")
			off, _ := strconv.Atoi(req.URL.Query().Get("offset"))
			data := map[string]string{"": "first attempt\n", "att1": "first attempt\n", "att2": "second attempt\n"}[id]
			if off > 0 {
				data = ""
			}
			if id == "" {
				id = "att1"
			}
			h := w.Header()
			h.Set(wire.HeaderAttempt, id)
			h.Set(wire.HeaderNextOffset, strconv.Itoa(off+len(data)))
			h.Set(wire.HeaderComplete, "true")
			h.Set(wire.HeaderLatestAttempt, "att2")
			_, _ = w.Write([]byte(data))
		case strings.HasSuffix(req.URL.Path, "/artifacts"):
			writeJSONResp(w, 200, wire.ArtifactList{})
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL)
			w.WriteHeader(404)
		}
	})
	code, stdout, stderr := invoke(Run, "fast")
	if code != 7 {
		t.Fatalf("exit %d, want 7; stderr %s", code, stderr)
	}
	want := "first attempt\n--- retry: attempt 2 on mock-2 ---\nsecond attempt\n"
	if stdout != want {
		t.Fatalf("log output %q, want %q (stderr %q)", stdout, want, stderr)
	}
}

func TestRun_IncompleteArtifactsExit70(t *testing.T) {
	newRepo(t, testManifest)
	fakeHub(t, func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == "POST" && req.URL.Path == "/v1/runs":
			writeJSONResp(w, 200, wire.SubmitResponse{RunID: "run1", Source: wire.SourceReady})
		case req.URL.Path == "/v1/runs/run1":
			writeJSONResp(w, 200, wire.Run{ID: "run1", Target: "fast", State: wire.RunPassed, Version: 2, Legs: []wire.Leg{{
				Job: "fast", State: wire.LegPassed, ResultAttemptID: "att1", ExitCode: intp(0),
				Attempts: []wire.Attempt{{ID: "att1", Seq: 1, State: wire.AttemptPassed, ArtifactsState: wire.ArtifactsIncomplete, LogComplete: true}}}}})
		case strings.HasSuffix(req.URL.Path, "/log"):
			w.Header().Set(wire.HeaderAttempt, "att1")
			w.Header().Set(wire.HeaderNextOffset, "0")
			w.Header().Set(wire.HeaderComplete, "true")
			w.Header().Set(wire.HeaderLatestAttempt, "att1")
		case strings.HasSuffix(req.URL.Path, "/artifacts"):
			writeJSONResp(w, 200, wire.ArtifactList{Attempt: "att1"})
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL)
			w.WriteHeader(404)
		}
	})
	out := t.TempDir()
	if code, _, stderr := invoke(Run, "fast", "--out", out); code != 70 || !strings.Contains(stderr, "incomplete") {
		t.Fatalf("with --out: exit %d, stderr %q; want 70", code, stderr)
	}
	if code, _, stderr := invoke(Run, "fast"); code != 0 {
		t.Fatalf("without --out: exit %d, stderr %q; want 0", code, stderr)
	}
}

func TestRun_DirtySnapshot(t *testing.T) {
	r := newRig(t)
	repo := newRepo(t, testManifest)
	if err := os.WriteFile(filepath.Join(repo, "scratch.txt"), []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head := git(t, repo, "rev-parse", "HEAD")
	code, _, stderr := r.run("fast", "--dirty", "--detach")
	if code != 0 {
		t.Fatalf("exit %d; stderr %s", code, stderr)
	}
	runs, err := r.client.status(context.Background())
	if err != nil || len(runs.Runs) != 1 {
		t.Fatalf("status: %v %+v", err, runs)
	}
	if got := runs.Runs[0].Commit; got == head || len(got) != 40 {
		t.Errorf("submitted commit %s: want a snapshot, not HEAD %s", got, head)
	}
	if git(t, repo, "rev-parse", "HEAD") != head || git(t, repo, "branch", "--show-current") != "main" {
		t.Error("--dirty moved HEAD or the branch")
	}
	if runs.Runs[0].Branch != "main" {
		t.Errorf("branch %q, want main", runs.Runs[0].Branch)
	}
}
