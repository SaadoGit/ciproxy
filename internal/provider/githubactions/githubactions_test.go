package githubactions_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/githubactions"
	"github.com/SaadoGit/ciproxy/internal/provider/providertest"
)

const testSHA = "0123456789abcdef0123456789abcdef01234567"

// rig is a fake vendor with the adapter's configuration over it.
type rig struct {
	t       *testing.T
	v       *vendor
	entry   config.Provider
	n       int
	attempt string
}

func newRig(t *testing.T) *rig {
	return &rig{t: t, v: newVendor(t), entry: config.Provider{
		ID: "gha-1", Type: config.TypeGitHubActions, Priority: 2, Token: "env:EXAMPLE_TOKEN", MaxConcurrent: 2,
		Projects: map[string]config.ProviderProject{"example-app": {Repo: testRepo, Workflow: testWorkflow, DefaultBranch: "main"}},
		Runners:  map[string]string{"linux/amd64": "ubuntu-latest", "macos/arm64": "macos-latest", "windows/amd64": "windows-latest"},
		Quota:    &config.Quota{MonthlyMinutes: 2000, ResetDay: 1, Weights: map[string]int{"macos": 10, "windows": 2}},
	}}
}

// adapter returns a new adapter over the same vendor: a restarted hub.
func (r *rig) adapter() *githubactions.Adapter {
	a, err := githubactions.New(r.entry, githubactions.Options{
		BaseURL: r.v.api.URL, Clock: r.v.clock,
		Resolve: func(ref string) (string, error) {
			if ref != "env:EXAMPLE_TOKEN" {
				return "", errors.New("unexpected ref")
			}
			return testToken, nil
		},
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return a
}

func (r *rig) reqFor(attempt string) provider.DispatchRequest {
	r.attempt = attempt
	return provider.DispatchRequest{AttemptID: attempt, RunID: "run-1", Project: "example-app", Job: manifest.Job{Name: "fast"},
		Platform: provider.Platform{OS: "linux", Arch: "amd64"}, Commit: testSHA, CreatedAt: r.v.clock(), Timeout: 30 * time.Minute}
}

func (r *rig) req() provider.DispatchRequest {
	r.n++
	return r.reqFor(fmt.Sprintf("attempt-%d", r.n))
}

func (r *rig) dispatch(a *githubactions.Adapter) (provider.DispatchRequest, provider.Handle) {
	r.t.Helper()
	req := r.req()
	hd, err := a.Dispatch(r.t.Context(), req)
	if err != nil {
		r.t.Fatalf("Dispatch: %v", err)
	}
	return req, hd
}

func asError(t *testing.T, err error) *provider.Error {
	t.Helper()
	var pe *provider.Error
	if !errors.As(err, &pe) {
		t.Fatalf("error %v is not a *provider.Error", err)
	}
	return pe
}

func TestGHA_Conformance(t *testing.T) {
	r := newRig(t)
	providertest.Run(t, providertest.Harness{
		New:                   func() provider.Provider { return r.adapter() },
		Request:               r.req,
		DropNextDispatchReply: func() { r.v.dropReply(r.attempt) },
		Finish:                func(ph provider.Phase) { r.v.finish(r.attempt, ph) },
		FailNextDownloads:     func(n int) { r.v.failDownloads(r.attempt, n) },
		Builds:                func() int { return r.v.builds(r.attempt) },
		Advance:               r.v.advance,
	})
}

func TestGHA_ReturnRunDetailsPrimary_204FallsBackToRunName(t *testing.T) {
	r := newRig(t)
	a := r.adapter()

	// Primary: a 200 carries the run id, and nothing is listed.
	req := r.reqFor("01hzx3k9m2n4p5q6r7s8t9v0w1")
	hd, err := a.Dispatch(t.Context(), req)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	run := r.v.runFor(req.AttemptID)
	if hd.ExternalID != strconv.FormatInt(run.id, 10) || !strings.HasSuffix(hd.URL, "/actions/runs/"+hd.ExternalID) {
		t.Errorf("handle = %+v, want the run %d of the 200 reply", hd, run.id)
	}
	var got, want any
	r.v.set(func(v *vendor) {
		if len(v.dispatches) != 1 || len(v.listQuery) != 0 {
			t.Fatalf("a 200 dispatch made %d dispatches and %d run listings, want 1 and 0", len(v.dispatches), len(v.listQuery))
		}
		json.Unmarshal(v.dispatches[0], &got)
	})
	json.Unmarshal(fixture(t, "dispatch_request.json"), &want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("dispatch body = %v, want the fixture %v", got, want)
	}

	// Fallback: a 204 is ambiguous, and Reconcile finds the run by its name.
	r.v.set(func(v *vendor) { v.no200 = true })
	req = r.req()
	_, err = a.Dispatch(t.Context(), req)
	if pe := asError(t, err); pe.Definite {
		t.Errorf("204 reported as Definite: %v", err)
	}
	hs, err := a.Reconcile(t.Context(), req)
	if err != nil || len(hs) != 1 || hs[0].ExternalID != strconv.FormatInt(r.v.runFor(req.AttemptID).id, 10) {
		t.Fatalf("Reconcile = %+v, %v, want the one run of the attempt", hs, err)
	}
	if n := r.v.builds(req.AttemptID); n != 1 {
		t.Errorf("builds = %d, want 1", n)
	}
}

func TestGHA_ReconcileFindsByRunName(t *testing.T) {
	r := newRig(t)
	a := r.adapter()
	r.v.advance(time.Hour)
	req := r.reqFor("attempt-x")
	r.v.seed("", "Release 1.2.0", 0)                                // foreign title
	r.v.seed("attempt-y", "ciproxy attempt-y", 0)                   // another attempt's run
	r.v.seed("attempt-x", "ciproxy attempt-x", time.Hour)           // this attempt's name but before the window: not ours
	want := r.v.seed("attempt-x", "ciproxy attempt-x", time.Minute) // the attempt's run, older than CreatedAt but inside the 2m slack
	for range 120 {                                                 // push it onto the second page
		r.v.seed("", "other", 0)
	}
	hs, err := a.Reconcile(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != 1 || hs[0].ExternalID != strconv.FormatInt(want.id, 10) {
		t.Fatalf("Reconcile = %+v, want only run %d", hs, want.id)
	}
	r.v.set(func(v *vendor) {
		if len(v.listQuery) != 2 {
			t.Errorf("run listings = %d, want 2 pages", len(v.listQuery))
		}
		wantCreated := ">=" + req.CreatedAt.Add(-2*time.Minute).Format(time.RFC3339)
		if q := v.listQuery[0]; q.Get("created") != wantCreated || q.Get("event") != "workflow_dispatch" {
			t.Errorf("listing filter = %v, want created %q and event workflow_dispatch", q, wantCreated)
		}
	})
	if hs, err := a.Reconcile(t.Context(), r.reqFor("never-dispatched")); err != nil || len(hs) != 0 {
		t.Errorf("Reconcile of an unknown attempt = %v, %v, want none", hs, err)
	}
}

func TestGHA_RateLimitHeadersSetCooldown(t *testing.T) {
	for _, tc := range []struct {
		fixture string
		wait    time.Duration
	}{{"rate_limit_primary_403.json", 90 * time.Second}, {"rate_limit_secondary_403.json", 60 * time.Second}} {
		t.Run(tc.fixture, func(t *testing.T) {
			r := newRig(t)
			a := r.adapter()
			_, hd := r.dispatch(a)
			var fx struct {
				Status  int               `json:"status"`
				Headers map[string]string `json:"headers"`
				Body    any               `json:"body"`
			}
			if err := json.Unmarshal(fixture(t, tc.fixture), &fx); err != nil {
				t.Fatal(err)
			}
			if _, ok := fx.Headers["x-ratelimit-reset"]; ok {
				fx.Headers["x-ratelimit-reset"] = strconv.FormatInt(r.v.clock().Add(tc.wait).Unix(), 10)
			}
			r.v.set(func(v *vendor) {
				v.override = func(w http.ResponseWriter, _ *http.Request) bool {
					for k, val := range fx.Headers {
						w.Header().Set(k, val)
					}
					writeJSON(w, fx.Status, fx.Body)
					return true
				}
			})
			_, err := a.Poll(t.Context(), hd)
			if pe := asError(t, err); pe.Class != provider.ClassRateLimit || pe.RetryAfter != tc.wait {
				t.Fatalf("Poll error = class %q, retry after %v; want rate_limit, %v (%v)", pe.Class, pe.RetryAfter, tc.wait, err)
			}
		})
	}
	// A healthy answer reports the headers for `providers --probe`.
	r := newRig(t)
	st, err := r.adapter().Probe(t.Context())
	if err != nil || !strings.Contains(strings.Join(st.Detail, "\n"), "rate limit: 4999 of 5000") {
		t.Errorf("Probe = %+v, %v; want the rate-limit line in Detail", st, err)
	}
}

func TestGHA_ProbeReportsPlatformsAndMissingWorkflow(t *testing.T) {
	r := newRig(t)
	st, err := r.adapter().Probe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := []provider.Platform{{OS: "linux", Arch: "amd64"}, {OS: "macos", Arch: "arm64"}, {OS: "windows", Arch: "amd64"}}
	if !reflect.DeepEqual(st.Platforms, want) || st.SlotsTotal != 2 {
		t.Errorf("Status = %+v, want platforms %v and 2 slots", st, want)
	}
	r.entry.Projects = map[string]config.ProviderProject{"example-app": {Repo: testRepo, Workflow: "missing.yml", DefaultBranch: "main"}}
	_, err = r.adapter().Probe(t.Context())
	if pe := asError(t, err); pe.Class != provider.ClassInvalid {
		t.Errorf("Probe of a missing workflow = %v, want class invalid", err)
	}
}

func TestGHA_ArtifactZipSlipRejected(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []file
	}{
		{"dotdot", []file{{"ok.txt", "ok"}, {"../escape.txt", "x"}}},
		{"absolute", []file{{"/abs-escape.txt", "x"}}},
		{"symlink", []file{{"link->", "/etc/passwd"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			a := r.adapter()
			req, hd := r.dispatch(a)
			r.v.set(func(v *vendor) { v.runFor(req.AttemptID).zip = makeZip(t, tc.files...) })
			r.v.finish(req.AttemptID, provider.PhasePassed)
			parent := t.TempDir()
			dir := filepath.Join(parent, "attempt")
			_, err := a.FetchArtifacts(t.Context(), hd, dir)
			if err == nil {
				t.Fatal("FetchArtifacts accepted a hostile zip")
			}
			if errors.Is(err, provider.ErrNotFound) || asErrorOrNil(err) != nil {
				t.Fatalf("the zip was refused for the wrong reason (it was never downloaded): %v", err)
			}
			entries, _ := os.ReadDir(parent)
			for _, e := range entries {
				if e.Name() != "attempt" {
					t.Errorf("%s was written next to the attempt directory", e.Name())
				}
			}
			if left, _ := os.ReadDir(dir); len(left) != 0 {
				t.Errorf("%d entries left in the attempt directory after a refused zip", len(left))
			}
		})
	}
}

func TestGHA_FetchArtifactsExtractsResultFile(t *testing.T) {
	r := newRig(t)
	a := r.adapter()
	req, hd := r.dispatch(a)
	if _, err := a.FetchArtifacts(t.Context(), hd, t.TempDir()); !errors.Is(err, provider.ErrNotFound) {
		t.Errorf("FetchArtifacts before the artifact exists = %v, want ErrNotFound", err)
	}
	r.v.finish(req.AttemptID, provider.PhasePassed)
	dir := t.TempDir()
	arts, err := a.FetchArtifacts(t.Context(), hd, dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, art := range arts {
		got[art.Name] = art.Size
	}
	if !reflect.DeepEqual(got, map[string]int64{"ciproxy-result.json": 26, "out/report.txt": 6}) {
		t.Errorf("artifacts = %v", got)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "ciproxy-result.json")); !bytes.Contains(b, []byte(`"outcome"`)) {
		t.Errorf("result file content = %q", b)
	}
}

func TestGHA_BilledMinutesWeighted(t *testing.T) {
	r := newRig(t)
	a := r.adapter()
	req, hd := r.dispatch(a)
	if pr, err := a.Poll(t.Context(), hd); err != nil || pr.Phase != provider.PhaseRunning || pr.BilledMinutes != nil {
		t.Fatalf("running Poll = %+v, %v, want running with no billed minutes", pr, err)
	}
	var fx struct {
		Jobs []struct {
			Start  time.Time `json:"started_at"`
			End    time.Time `json:"completed_at"`
			Labels []string  `json:"labels"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(fixture(t, "jobs.json"), &fx); err != nil {
		t.Fatal(err)
	}
	j := fx.Jobs[0] // 4m13s on macos-latest
	at := func(s int) time.Time { return j.Start.Add(time.Duration(s) * time.Second) }
	r.v.set(func(v *vendor) {
		run := v.runFor(req.AttemptID)
		run.jobs = []*fakeJob{
			{id: 1, name: "mac", labels: j.Labels, start: j.Start, end: j.End},                  // ceil(4m13s) = 5 × 10
			{id: 2, name: "lin", labels: []string{"ubuntu-latest"}, start: at(0), end: at(61)},  // 2 × 1
			{id: 3, name: "win", labels: []string{"windows-latest"}, start: at(0), end: at(30)}, // 1 × 2
			{id: 4, name: "own", labels: []string{"self-hosted"}, start: at(0), end: at(90)},    // 2 × 1: no runners entry
			{id: 5, name: "skipped", labels: []string{"macos-latest"}},                          // never started
		}
	})
	r.v.finish(req.AttemptID, provider.PhasePassed)
	pr, err := a.Poll(t.Context(), hd)
	if err != nil || pr.BilledMinutes == nil {
		t.Fatalf("Poll = %+v, %v", pr, err)
	}
	if *pr.BilledMinutes != 56 {
		t.Errorf("BilledMinutes = %v, want 5×10 + 2×1 + 1×2 + 2×1 = 56", *pr.BilledMinutes)
	}
}

func TestGHA_PollMapsRunStatus(t *testing.T) {
	var table []struct {
		Status     string  `json:"status"`
		Conclusion *string `json:"conclusion"`
		Expect     string  `json:"expect"`
	}
	if err := json.Unmarshal(fixture(t, "run_status_mapping.json"), &table); err != nil {
		t.Fatal(err)
	}
	for _, tc := range table {
		concl := ""
		if tc.Conclusion != nil {
			concl = *tc.Conclusion
		}
		t.Run(tc.Status+"/"+concl, func(t *testing.T) {
			r := newRig(t)
			a := r.adapter()
			req, hd := r.dispatch(a)
			r.v.set(func(v *vendor) { run := v.runFor(req.AttemptID); run.status, run.conclusion = tc.Status, concl })
			pr, err := a.Poll(t.Context(), hd)
			if tc.Expect == "error:invalid" {
				if pe := asError(t, err); pe.Class != provider.ClassInvalid {
					t.Fatalf("Poll error = %v, want class invalid", err)
				}
				return
			}
			if err != nil || string(pr.Phase) != tc.Expect {
				t.Fatalf("Poll = %q, %v, want %q", pr.Phase, err, tc.Expect)
			}
			if concl == "timed_out" && pr.Detail != "timeout" {
				t.Errorf("Detail = %q, want timeout", pr.Detail)
			}
			if pr.ObservedCommit != "" {
				t.Errorf("ObservedCommit = %q: the run's head_sha is the stub's commit, not the one under test", pr.ObservedCommit)
			}
		})
	}
}

func TestGHA_PollSendsETagAndSurvivesLosingIt(t *testing.T) {
	r := newRig(t)
	a := r.adapter()
	req, hd := r.dispatch(a)
	first, err := a.Poll(t.Context(), hd)
	if err != nil {
		t.Fatal(err)
	}
	second, err := a.Poll(t.Context(), hd)
	if err != nil || !reflect.DeepEqual(first, second) {
		t.Fatalf("second Poll = %+v, %v, want %+v", second, err, first)
	}
	if n := r.v.notModifiedCount(); n != 1 {
		t.Fatalf("304 answers = %d, want 1: the second Poll should carry If-None-Match", n)
	}
	r.v.finish(req.AttemptID, provider.PhaseFailed)
	if pr, err := a.Poll(t.Context(), hd); err != nil || pr.Phase != provider.PhaseFailed {
		t.Errorf("Poll after the run changed = %+v, %v, want failed", pr, err)
	}
	// A restarted adapter has no ETag and still answers.
	if pr, err := r.adapter().Poll(t.Context(), hd); err != nil || pr.Phase != provider.PhaseFailed {
		t.Errorf("Poll on a fresh adapter = %+v, %v, want failed", pr, err)
	}
	if n := r.v.notModifiedCount(); n != 1 {
		t.Errorf("304 answers = %d after the fresh adapter, want still 1", n)
	}
}

func TestGHA_LogsStayOffTheCredentialAndHandleHoldsNone(t *testing.T) {
	r := newRig(t)
	a := r.adapter()
	req, hd := r.dispatch(a)
	r.v.finish(req.AttemptID, provider.PhasePassed)
	var buf bytes.Buffer
	if err := a.StreamLogs(t.Context(), hd, &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "=== job ciproxy ===") || !strings.Contains(buf.String(), "step 1 ok") {
		t.Errorf("log = %q", buf.String())
	}
	if r.v.blobRequests() == 0 {
		t.Error("the log was not fetched from the blob origin")
	} // the blob handler fails the test if the credential reached it
	raw, _ := json.Marshal(hd)
	if strings.Contains(string(raw), testToken) || strings.Contains(string(raw), "sig=") {
		t.Errorf("handle holds a credential or signed URL: %s", raw)
	}
	var d map[string]any
	json.Unmarshal(hd.Data, &d)
	if d["repo"] != testRepo || d["workflow"] != testWorkflow || d["run_id"] == nil {
		t.Errorf("Handle.Data = %s", hd.Data)
	}
}

func TestGHA_CancelAndErrors(t *testing.T) {
	r := newRig(t)
	a := r.adapter()
	req, hd := r.dispatch(a)
	if err := a.Cancel(t.Context(), hd); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	r.v.finish(req.AttemptID, provider.PhasePassed)
	if err := a.Cancel(t.Context(), hd); err != nil {
		t.Errorf("Cancel of a finished run = %v, want nil (409 is not an error)", err)
	}

	bad := req
	bad.Platform = provider.Platform{OS: "plan9", Arch: "mips"}
	if _, err := a.Dispatch(t.Context(), bad); !asErrorDefinite(t, err, provider.ClassInvalid) {
		t.Errorf("Dispatch for an unconfigured platform = %v, want Definite invalid", err)
	}
	bad = req
	bad.Project = "other"
	if _, err := a.Dispatch(t.Context(), bad); !asErrorDefinite(t, err, provider.ClassInvalid) {
		t.Errorf("Dispatch for an unconfigured project = %v, want Definite invalid", err)
	}
	r.v.set(func(v *vendor) {
		v.override = func(w http.ResponseWriter, _ *http.Request) bool { http.Error(w, "oops", 502); return true }
	})
	_, err := a.Dispatch(t.Context(), req)
	if pe := asError(t, err); pe.Definite || pe.Class != provider.ClassTransient {
		t.Errorf("Dispatch on a 502 = %v, want an ambiguous transient error", err)
	}
	if _, err := a.Poll(t.Context(), provider.Handle{ExternalID: "1"}); !asErrorDefinite(t, err, provider.ClassInvalid) {
		t.Errorf("Poll on a handle without data = %v, want invalid", err)
	}
}

// asErrorOrNil returns the *provider.Error in err's chain, if any. A zip the
// adapter downloaded and fsstore refused is a plain error, not a vendor error.
func asErrorOrNil(err error) *provider.Error {
	var pe *provider.Error
	if errors.As(err, &pe) {
		return pe
	}
	return nil
}

func asErrorDefinite(t *testing.T, err error, class provider.ErrClass) bool {
	t.Helper()
	pe := asError(t, err)
	return pe.Definite && pe.Class == class
}

func TestGHA_NewRejectsBadConfig(t *testing.T) {
	r := newRig(t)
	if _, err := githubactions.New(r.entry, githubactions.Options{}); err == nil {
		t.Error("New without Resolve succeeded")
	}
	_, err := githubactions.New(r.entry, githubactions.Options{Resolve: func(string) (string, error) { return "", errors.New("unset") }})
	if err == nil || strings.Contains(err.Error(), testToken) {
		t.Errorf("New with a failing Resolve = %v", err)
	}
	r.entry.Projects["example-app"] = config.ProviderProject{Repo: "no-slash", Workflow: "w.yml", DefaultBranch: "main"}
	if _, err := githubactions.New(r.entry, githubactions.Options{Resolve: func(string) (string, error) { return testToken, nil }}); err == nil {
		t.Error("New accepted a repo without an owner")
	}
}
