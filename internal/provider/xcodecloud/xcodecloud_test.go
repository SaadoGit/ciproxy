package xcodecloud_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/provider"
)

// routeRepo serves the workflow's repository.
func routeRepo(r *rig) {
	r.mux.HandleFunc("GET /v1/ciWorkflows/{id}/repository", func(w http.ResponseWriter, q *http.Request) {
		replyJSON(w, 200, map[string]any{"data": map[string]any{"type": "scmRepositories", "id": repoID}})
	})
}

func TestASC_JWTVerifiesWithPublicKey_RawRS(t *testing.T) {
	r := newRig(t)
	r.mux.HandleFunc("GET /v1/ciProducts", func(w http.ResponseWriter, q *http.Request) { reply(w, 200, fixture(t, "ci_products.json")) })
	r.mux.HandleFunc("GET /v1/ciProducts/{id}/workflows", func(w http.ResponseWriter, q *http.Request) {
		reply(w, 200, fixture(t, "ci_workflows.json"))
	})
	a := r.adapter()
	if _, err := a.Probe(t.Context()); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	r.mu.Lock()
	first := r.tokens[0]
	for _, tok := range r.tokens {
		if tok != first {
			t.Errorf("one Probe used two different tokens")
		}
	}
	r.mu.Unlock()
	hdr, claims, err := verifyJWT(first, &r.key.PublicKey) // 64 raw bytes, ecdsa.Verify on the public key
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"alg": "ES256", "kid": "EXAMPLEKID1", "typ": "JWT"}; !reflect.DeepEqual(hdr, want) {
		t.Errorf("header = %v, want %v", hdr, want)
	}
	iat, exp := int64(claims["iat"].(float64)), int64(claims["exp"].(float64))
	if claims["iss"] != "00000000-0000-0000-0000-000000000000" || claims["aud"] != "appstoreconnect-v1" || len(claims) != 4 {
		t.Errorf("claims = %v", claims)
	}
	if iat != t0.Unix() || exp <= iat || exp-iat > int64(20*time.Minute/time.Second) {
		t.Errorf("iat %d exp %d: want iat = now and 0 < exp-iat <= 20m", iat, exp)
	}

	token := func() string { r.mu.Lock(); defer r.mu.Unlock(); return r.tokens[len(r.tokens)-1] }
	r.clk.Advance(14 * time.Minute)
	a.Probe(t.Context())
	if token() != first {
		t.Error("the token was minted again inside its 15 minutes")
	}
	r.clk.Advance(2 * time.Minute)
	a.Probe(t.Context())
	if token() == first {
		t.Fatal("the token was reused after 16 minutes")
	}
	if _, claims, err := verifyJWT(token(), &r.key.PublicKey); err != nil || int64(claims["iat"].(float64)) != r.clk.Now().Unix() {
		t.Errorf("refreshed token: claims %v, err %v", claims, err)
	}
}

func TestASC_WaitsForGitReference(t *testing.T) {
	setup := func(indexedAfter int32) (*rig, *atomic.Int32, func() []byte) {
		r := newRig(t)
		routeRepo(r)
		var polls atomic.Int32
		var posted atomic.Pointer[[]byte]
		r.mux.HandleFunc("GET /v1/scmRepositories/{id}/gitReferences", func(w http.ResponseWriter, q *http.Request) {
			if q.PathValue("id") != repoID {
				t.Errorf("git references of %q, want the workflow's repository", q.PathValue("id"))
			}
			if polls.Add(1) > indexedAfter {
				reply(w, 200, fixture(t, "scm_git_references.json"))
				return
			}
			reply(w, 200, fixture(t, "scm_git_references_not_indexed.json"))
		})
		r.mux.HandleFunc("POST /v1/ciBuildRuns", func(w http.ResponseWriter, q *http.Request) {
			var buf bytes.Buffer
			buf.ReadFrom(q.Body)
			body := buf.Bytes()
			posted.Store(&body)
			reply(w, 201, fixture(t, "ci_build_runs_create_response.json"))
		})
		return r, &polls, func() []byte {
			if p := posted.Load(); p != nil {
				return *p
			}
			return nil
		}
	}

	t.Run("indexed after two polls", func(t *testing.T) {
		r, polls, posted := setup(2)
		hd, err := r.adapter().Dispatch(t.Context(), r.request())
		if err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		if polls.Load() != 3 || !reflect.DeepEqual(r.sleeps, []time.Duration{5 * time.Second, 5 * time.Second}) {
			t.Errorf("polls %d, sleeps %v: want 3 polls with two 5s waits", polls.Load(), r.sleeps)
		}
		var got, want any
		json.Unmarshal(posted(), &got)
		json.Unmarshal(fixture(t, "ci_build_runs_create_request.json"), &want)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("POST body = %s, want the create_request fixture", posted())
		}
		if hd.ExternalID != runID || string(hd.Data) != fmt.Sprintf(`{"run_id":%q,"workflow_id":%q}`, runID, wfID) {
			t.Errorf("handle = %+v", hd)
		}
	})

	t.Run("never indexed is a definite failure", func(t *testing.T) {
		r, polls, posted := setup(1 << 30)
		a := r.adapter(func(e *config.Provider) { e.RefSyncTimeout = config.Duration(12 * time.Second) })
		_, err := a.Dispatch(t.Context(), r.request())
		var pe *provider.Error
		if !errors.As(err, &pe) || !pe.Definite {
			t.Fatalf("Dispatch = %v, want a Definite *provider.Error", err)
		}
		if polls.Load() != 4 || len(posted()) != 0 {
			t.Errorf("polls %d, POST body %q: want 4 polls (0s,5s,10s,15s) and no build created", polls.Load(), posted())
		}
	})
}

func TestASC_DispatchRefusesWhatItCannotBuild(t *testing.T) {
	r := newRig(t)
	a := r.adapter()
	for name, mutate := range map[string]func(*provider.DispatchRequest){
		"job without a mapped workflow": func(q *provider.DispatchRequest) { q.Job = manifest.Job{Name: "unmapped"} },
		"no owned ref":                  func(q *provider.DispatchRequest) { q.Ref = "" },
	} {
		req := r.request()
		mutate(&req)
		_, err := a.Dispatch(t.Context(), req)
		var pe *provider.Error
		if !errors.As(err, &pe) || !pe.Definite || pe.Class != provider.ClassInvalid {
			t.Errorf("%s: Dispatch = %v, want a Definite invalid error", name, err)
		}
	}
	if n := len(r.requests()); n != 0 {
		t.Errorf("%d API requests for requests that cannot be built", n)
	}
}

// runRoutes serves a build run whose successive GETs return the given bodies
// (the last repeats), and the actions fixture.
func runRoutes(t *testing.T, r *rig, bodies ...[]byte) {
	var n atomic.Int32
	r.mux.HandleFunc("GET /v1/ciBuildRuns/{id}", func(w http.ResponseWriter, q *http.Request) {
		reply(w, 200, bodies[min(int(n.Add(1))-1, len(bodies)-1)])
	})
	r.mux.HandleFunc("GET /v1/ciBuildRuns/{id}/actions", func(w http.ResponseWriter, q *http.Request) {
		reply(w, 200, fixture(t, "ci_build_actions.json"))
	})
}

func handle() provider.Handle {
	return provider.Handle{ExternalID: runID, Data: json.RawMessage(fmt.Sprintf(`{"run_id":%q,"workflow_id":%q}`, runID, wfID))}
}

func TestASC_CommitCheckedInPollOncePopulated(t *testing.T) {
	r := newRig(t)
	runRoutes(t, r, fixture(t, "ci_build_run_running_no_commit.json"), fixture(t, "ci_build_run_complete.json"))
	a := r.adapter()
	first, err := a.Poll(t.Context(), handle())
	if err != nil {
		t.Fatal(err)
	}
	if first.Phase != provider.PhaseRunning || first.ObservedCommit != "" || !first.FinishedAt.IsZero() || first.BilledMinutes != nil {
		t.Errorf("running build: %+v, want running, no commit, no finish, no billing yet", first)
	}
	second, err := a.Poll(t.Context(), handle())
	if err != nil {
		t.Fatal(err)
	}
	if second.Phase != provider.PhasePassed || second.ObservedCommit != fixtureCommit {
		t.Errorf("completed build: phase %q commit %q, want passed and %s", second.Phase, second.ObservedCommit, fixtureCommit)
	}
	if second.BilledMinutes == nil || *second.BilledMinutes != 7.5 { // the action ran 10:01:00 to 10:08:30
		t.Errorf("BilledMinutes = %v, want 7.5", second.BilledMinutes)
	}
	if want := time.Date(2026, 1, 1, 10, 9, 12, 0, time.UTC); !second.FinishedAt.Equal(want) {
		t.Errorf("FinishedAt = %v, want %v", second.FinishedAt, want)
	}
}

func TestASC_StatusMapping(t *testing.T) {
	var table []struct {
		ExecutionProgress string  `json:"executionProgress"`
		CompletionStatus  *string `json:"completionStatus"`
		Expect            string  `json:"expect"`
		ExitCode          *int    `json:"exit_code"`
	}
	if err := json.Unmarshal(fixture(t, "ci_build_run_status_mapping.json"), &table); err != nil {
		t.Fatal(err)
	}
	for _, row := range table {
		status := "<nil>"
		if row.CompletionStatus != nil {
			status = *row.CompletionStatus
		}
		t.Run(row.ExecutionProgress+"/"+status, func(t *testing.T) {
			attrs := map[string]any{"executionProgress": row.ExecutionProgress, "completionStatus": row.CompletionStatus, "createdDate": "2026-01-01T10:00:03Z"}
			if row.ExecutionProgress == "COMPLETE" {
				attrs["finishedDate"] = "2026-01-01T10:09:12Z"
			}
			body, _ := json.Marshal(map[string]any{"data": map[string]any{"type": "ciBuildRuns", "id": runID, "attributes": attrs}})
			r := newRig(t)
			runRoutes(t, r, body)
			pr, err := r.adapter().Poll(t.Context(), handle())
			if err != nil {
				t.Fatal(err)
			}
			if string(pr.Phase) != row.Expect {
				t.Errorf("phase = %q, want %q", pr.Phase, row.Expect)
			}
			if !reflect.DeepEqual(pr.ExitCode, row.ExitCode) {
				t.Errorf("exit code = %v, want %v", pr.ExitCode, row.ExitCode)
			}
		})
	}
	t.Run("an unknown completion status is an error, not a verdict", func(t *testing.T) {
		r := newRig(t)
		runRoutes(t, r, []byte(`{"data":{"id":"x","attributes":{"executionProgress":"COMPLETE","completionStatus":"SOMETHING_NEW"}}}`))
		if pr, err := r.adapter().Poll(t.Context(), handle()); err == nil {
			t.Errorf("Poll = %+v, want an error", pr)
		}
	})
}

func TestASC_CancelUnsupportedKeepsPollingAndBilling(t *testing.T) {
	r := newRig(t)
	runRoutes(t, r, fixture(t, "ci_build_run_running_no_commit.json"), fixture(t, "ci_build_run_complete.json"))
	a := r.adapter()
	if err := a.Cancel(t.Context(), handle()); !errors.Is(err, provider.ErrUnsupported) {
		t.Fatalf("Cancel = %v, want ErrUnsupported", err)
	}
	if n := len(r.requests()); n != 0 {
		t.Errorf("Cancel sent %d API requests; there is no route to call", n)
	}
	if pr, err := a.Poll(t.Context(), handle()); err != nil || pr.Phase != provider.PhaseRunning {
		t.Errorf("Poll after Cancel = %+v, %v: the build keeps running", pr, err)
	}
	pr, err := a.Poll(t.Context(), handle())
	if err != nil || pr.Phase != provider.PhasePassed || pr.BilledMinutes == nil || *pr.BilledMinutes != 7.5 {
		t.Errorf("final Poll = %+v, %v: the build ends on its own and its minutes are billed", pr, err)
	}
}

func TestASC_ReconcileByOwnedRef(t *testing.T) {
	var query string
	serve := func(r *rig, body func() []byte) {
		r.mux.HandleFunc("GET /v1/ciWorkflows/{id}/buildRuns", func(w http.ResponseWriter, q *http.Request) {
			query = q.URL.RawQuery
			if q.PathValue("id") != wfID {
				t.Errorf("builds of workflow %q, want %q", q.PathValue("id"), wfID)
			}
			reply(w, 200, body())
		})
	}
	r := newRig(t)
	serve(r, func() []byte { return fixture(t, "ci_build_runs_for_workflow.json") })
	a := r.adapter()

	hs, err := a.Reconcile(t.Context(), r.request())
	if err != nil || len(hs) != 1 || hs[0].ExternalID != runID {
		t.Fatalf("Reconcile = %+v, %v: want exactly the build on the owned ref (the build on main is foreign)", hs, err)
	}
	if string(hs[0].Data) != fmt.Sprintf(`{"run_id":%q,"workflow_id":%q}`, runID, wfID) {
		t.Errorf("handle data = %s", hs[0].Data)
	}
	if !strings.Contains(query, "include=sourceBranchOrTag") || !strings.Contains(query, "sort=-number") {
		t.Errorf("query %q: the reference is learned through include=sourceBranchOrTag, newest first", query)
	}

	for _, c := range []struct {
		name   string
		mutate func(*provider.DispatchRequest)
		want   int
	}{
		{"another attempt's ref", func(q *provider.DispatchRequest) { q.Ref = "_ciproxy/other" }, 0},
		{"created before the attempt", func(q *provider.DispatchRequest) { q.CreatedAt = t0.Add(30 * time.Minute) }, 0},
		{"the ref spelled refs/heads/...", func(q *provider.DispatchRequest) { q.Ref = "refs/heads/" + fixtureRef }, 1},
	} {
		req := r.request()
		c.mutate(&req)
		if got, err := a.Reconcile(t.Context(), req); err != nil || len(got) != c.want {
			t.Errorf("%s: Reconcile = %d handles, %v, want %d", c.name, len(got), err, c.want)
		}
	}

	t.Run("a page that never reaches the window's start cannot be searched to its end", func(t *testing.T) {
		var runs []map[string]any
		for i := range 100 {
			runs = append(runs, map[string]any{"id": fmt.Sprint("r", i), "attributes": map[string]any{"createdDate": "2026-01-01T10:00:03Z"}})
		}
		full, _ := json.Marshal(map[string]any{"data": runs})
		r := newRig(t)
		serve(r, func() []byte { return full })
		if hs, err := r.adapter().Reconcile(t.Context(), r.request()); !errors.Is(err, provider.ErrUnsupported) {
			t.Errorf("Reconcile = %v, %v, want ErrUnsupported (the attempt becomes unknown)", hs, err)
		}
	})
}

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestASC_LogsAndArtifacts(t *testing.T) {
	r := newRig(t)
	runRoutes(t, r, fixture(t, "ci_build_run_complete.json"))
	r.mux.HandleFunc("GET /v1/ciBuildActions/{id}/issues", func(w http.ResponseWriter, q *http.Request) { reply(w, 200, fixture(t, "ci_issues.json")) })
	r.mux.HandleFunc("GET /v1/ciBuildActions/{id}/artifacts", func(w http.ResponseWriter, q *http.Request) { reply(w, 200, r.blobFixture("ci_artifacts.json")) })
	archive := zipOf(t, map[string]string{"out/result.txt": "ok\n", "out/deep/log.txt": "log\n"})
	r.blobMux.HandleFunc("GET /blob/xcode/ciproxy-out.zip", func(w http.ResponseWriter, q *http.Request) { w.Write(archive) })
	a := r.adapter()

	var logs bytes.Buffer
	if err := a.StreamLogs(t.Context(), handle(), &logs); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Test - iOS", "WARNING: Sources/Example.swift:12: example warning text"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, logs.String())
		}
	}

	dir := t.TempDir()
	arts, err := a.FetchArtifacts(t.Context(), handle(), dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, art := range arts {
		got[art.Name] = art.Size
		if fi, err := os.Stat(filepath.Join(dir, filepath.FromSlash(art.Name))); err != nil || fi.Size() != art.Size {
			t.Errorf("artifact %q: stat %v, err %v", art.Name, fi, err)
		}
	}
	if want := map[string]int64{"Test_-_iOS/ciproxy-out/out/result.txt": 3, "Test_-_iOS/ciproxy-out/out/deep/log.txt": 4}; !reflect.DeepEqual(got, want) {
		t.Errorf("artifacts = %v, want %v", got, want)
	}
	for _, auth := range r.blobAuth {
		if auth != "" {
			t.Error("a signed-URL download carried a credential (I8)")
		}
	}
	if len(r.blobAuth) != 1 {
		t.Errorf("%d downloads, want 1", len(r.blobAuth))
	}

	t.Run("an unsafe archive writes nothing", func(t *testing.T) {
		archive = zipOf(t, map[string]string{"../escape.txt": "x"})
		dir := t.TempDir()
		if _, err := a.FetchArtifacts(t.Context(), handle(), dir); err == nil {
			t.Fatal("FetchArtifacts accepted a path leaving the directory")
		}
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Errorf("%d entries left behind after a failed fetch", len(left))
		}
	})
}
