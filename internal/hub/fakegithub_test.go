package hub

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/stubs"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// A fake GitHub for the hub-level tests: the Actions routes the real
// githubactions adapter calls and the commit-status route the outbox calls, on
// one API origin, with a second origin for the log and artifact blobs a real
// API redirects to. The adapter and the outbox are the real packages; only the
// vendor is fake.

const (
	ghToken    = "gh-token-" + "7d1e9a4c02b6"
	ghRepo     = "example-org/example-app"
	ghWorkflow = "ciproxy.yml"
	ghSig      = "EXAMPLESIG-" + "4c9f0a17" // the signed part of a blob URL
)

// ghScript is how the next dispatched runs end. The zero value is a green run
// whose result file says passed.
type ghScript struct {
	conclusion string       // GitHub's conclusion: success (default), failure, cancelled
	outcome    wire.Outcome // result file outcome; "" = passed
	exit       int
	noResult   bool   // the artifact zip has no ciproxy-result.json
	observed   string // result file observed_sha; "" = the dispatched commit
}

type ghRun struct {
	id                      int64
	attempt, job, sha, name string
	created                 time.Time
	script                  ghScript
}

type ghPost struct {
	Repo, SHA, Context, State, Description string
}

type fakeGitHub struct {
	t         *testing.T
	api, blob *httptest.Server
	now       func() time.Time // the hub's clock: runs are created "now"

	mu           sync.Mutex
	script       ghScript // applied to each run at its dispatch
	runs         []*ghRun
	dispatches   int
	dropReply    int // the next n dispatches create their run, then the reply is lost
	zipFail      int // the next n artifact downloads answer 500; negative = every one
	statuses     []ghPost
	statusCode   map[string]int // by context: the code the status route answers (default 201)
	tried        map[string]int // by context: requests the status route received, refused or not
	echoToken    bool           // error bodies echo the request's token, as a careless vendor might
	polls        int
	dropped      int // dispatch replies lost
	zipFailed    int // artifact downloads answered 500
	dispatchCode int // when set, the dispatch route answers it (with the token echoed if echoToken)
	probeCode    int // when set, the workflow route the probe reads answers it
}

func newFakeGitHub(t *testing.T, now func() time.Time) *fakeGitHub {
	g := &fakeGitHub{t: t, now: now, statusCode: map[string]int{}, tried: map[string]int{}}
	mux := http.NewServeMux()
	const pre = "POST /repos/{o}/{r}/"
	mux.HandleFunc(pre+"actions/workflows/{wf}/dispatches", g.dispatch)
	mux.HandleFunc("GET /repos/{o}/{r}/actions/workflows/{wf}/runs", g.listRuns)
	mux.HandleFunc("GET /repos/{o}/{r}/actions/workflows/{wf}", func(w http.ResponseWriter, r *http.Request) {
		if g.probeCode != 0 {
			g.fail(w, r, g.probeCode, "probe refused")
			return
		}
		ghJSON(w, 200, map[string]any{"id": 4242, "state": "active"})
	})
	mux.HandleFunc("GET /repos/{o}/{r}/actions/runs/{id}", g.getRun)
	mux.HandleFunc("GET /repos/{o}/{r}/actions/runs/{id}/jobs", g.listJobs)
	mux.HandleFunc("GET /repos/{o}/{r}/actions/runs/{id}/artifacts", g.listArtifacts)
	mux.HandleFunc("GET /repos/{o}/{r}/actions/jobs/{id}/logs", g.jobLog)
	mux.HandleFunc("GET /repos/{o}/{r}/actions/artifacts/{id}/zip", g.artifactZip)
	mux.HandleFunc(pre+"statuses/{sha}", g.postStatus)
	g.api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if got := r.Header.Get("Authorization"); got != "Bearer "+ghToken {
			code := http.StatusUnauthorized
			msg := `{"message":"Bad credentials"}`
			if g.echoToken {
				msg = fmt.Sprintf(`{"message":"Bad credentials for %q"}`, got)
			}
			http.Error(w, msg, code)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/repos/"+ghRepo+"/") {
			http.NotFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	g.blob = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if r.Header.Get("Authorization") != "" {
			t.Errorf("the credential reached the blob origin: %s", r.URL.Path)
		}
		if !strings.Contains(r.URL.RawQuery, ghSig) {
			http.NotFound(w, r)
			return
		}
		id, _ := strconv.ParseInt(strings.TrimSuffix(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], ".zip"), 10, 64)
		if strings.HasPrefix(r.URL.Path, "/logs/") {
			fmt.Fprintf(w, "log of job %d\nstep 1 ok\n", id)
			return
		}
		if run := g.run(id); run != nil {
			w.Write(g.zipOf(run))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(func() { g.api.Close(); g.blob.Close() })
	return g
}

func ghJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// set changes the script of the runs dispatched from now on.
func (g *fakeGitHub) setScript(s ghScript) { g.mu.Lock(); g.script = s; g.mu.Unlock() }

func (g *fakeGitHub) runCount() int { g.mu.Lock(); defer g.mu.Unlock(); return len(g.runs) }
func (g *fakeGitHub) dispatchCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dispatches
}
func (g *fakeGitHub) set(f func(g *fakeGitHub)) { g.mu.Lock(); f(g); g.mu.Unlock() }

// posted returns the statuses received for a context, in order.
func (g *fakeGitHub) posted(context string) []ghPost {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []ghPost
	for _, p := range g.statuses {
		if p.Context == context {
			out = append(out, p)
		}
	}
	return out
}

func (g *fakeGitHub) postCount() int { g.mu.Lock(); defer g.mu.Unlock(); return len(g.statuses) }

func (g *fakeGitHub) run(id int64) *ghRun {
	for _, r := range g.runs {
		if r.id == id {
			return r
		}
	}
	return nil
}

func (g *fakeGitHub) dispatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Inputs map[string]string `json:"inputs"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.PathValue("wf") != ghWorkflow {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	g.dispatches++
	if g.dispatchCode != 0 {
		g.fail(w, r, g.dispatchCode, "dispatch refused")
		return
	}
	in := body.Inputs
	run := &ghRun{id: 9000 + int64(len(g.runs)) + 1, attempt: in[stubs.InputAttempt], job: in[stubs.InputJob], sha: in[stubs.InputSHA],
		name: stubs.RunName(in[stubs.InputAttempt]), created: g.now(), script: g.script}
	g.runs = append(g.runs, run)
	if g.dropReply > 0 {
		g.dropReply--
		g.dropped++
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close() // the run exists; the reply is lost
		}
		return
	}
	ghJSON(w, 200, map[string]any{"workflow_run_id": run.id, "run_url": "https://api.example.invalid/run",
		"html_url": fmt.Sprintf("https://github.example.invalid/%s/actions/runs/%d", ghRepo, run.id)})
}

func (g *fakeGitHub) runBody(r *ghRun) map[string]any {
	conclusion := r.script.conclusion
	if conclusion == "" {
		conclusion = "success"
	}
	ts := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	return map[string]any{"id": r.id, "display_title": r.name, "status": "completed", "conclusion": conclusion,
		"html_url":   fmt.Sprintf("https://github.example.invalid/%s/actions/runs/%d", ghRepo, r.id),
		"created_at": ts(r.created), "run_started_at": ts(r.created), "updated_at": ts(r.created.Add(90 * time.Second))}
}

func (g *fakeGitHub) listRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	since, err := time.Parse(time.RFC3339, strings.TrimPrefix(q.Get("created"), ">="))
	if err != nil || q.Get("event") != "workflow_dispatch" {
		http.Error(w, `{"message":"bad filter"}`, http.StatusUnprocessableEntity)
		return
	}
	var match []any
	for i := len(g.runs) - 1; i >= 0; i-- {
		if !g.runs[i].created.Before(since) {
			match = append(match, g.runBody(g.runs[i]))
		}
	}
	ghJSON(w, 200, map[string]any{"total_count": len(match), "workflow_runs": match})
}

func (g *fakeGitHub) pathRun(w http.ResponseWriter, r *http.Request) *ghRun {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if id > 1e5 { // job ids are run id × 10 + n
		id /= 10
	}
	run := g.run(id)
	if run == nil {
		http.NotFound(w, r)
	}
	return run
}

func (g *fakeGitHub) getRun(w http.ResponseWriter, r *http.Request) {
	if run := g.pathRun(w, r); run != nil {
		g.polls++
		ghJSON(w, 200, g.runBody(run))
	}
}

func (g *fakeGitHub) listJobs(w http.ResponseWriter, r *http.Request) {
	run := g.pathRun(w, r)
	if run == nil {
		return
	}
	ts := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	ghJSON(w, 200, map[string]any{"total_count": 1, "jobs": []any{map[string]any{"id": run.id*10 + 1, "run_id": run.id,
		"name": "ciproxy", "conclusion": "success", "labels": []string{"ubuntu-latest"},
		"started_at": ts(run.created), "completed_at": ts(run.created.Add(90 * time.Second))}}})
}

func (g *fakeGitHub) listArtifacts(w http.ResponseWriter, r *http.Request) {
	run := g.pathRun(w, r)
	if run == nil {
		return
	}
	name := stubs.ArtifactName(run.attempt)
	arts := []any{}
	if r.URL.Query().Get("name") == name {
		arts = append(arts, map[string]any{"id": run.id + 5500, "name": name, "expired": false})
	}
	ghJSON(w, 200, map[string]any{"total_count": len(arts), "artifacts": arts})
}

func (g *fakeGitHub) jobLog(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, fmt.Sprintf("%s/logs/%s.txt?sig=%s", g.blob.URL, r.PathValue("id"), ghSig), http.StatusFound)
}

func (g *fakeGitHub) artifactZip(w http.ResponseWriter, r *http.Request) {
	if g.zipFail != 0 {
		if g.zipFail > 0 {
			g.zipFail--
		}
		g.zipFailed++
		g.fail(w, r, http.StatusInternalServerError, "boom")
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	http.Redirect(w, r, fmt.Sprintf("%s/zip/%d.zip?sig=%s", g.blob.URL, id-5500, ghSig), http.StatusFound)
}

// zipOf is the artifact the stub uploads: the output directory, with the
// result file `ciproxy exec` wrote unless the script says it never did.
func (g *fakeGitHub) zipOf(r *ghRun) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	add := func(name, body string) {
		w, err := zw.Create(name)
		if err != nil {
			g.t.Error(err)
			return
		}
		w.Write([]byte(body))
	}
	add("out/report.txt", "report")
	if !r.script.noResult {
		outcome := r.script.outcome
		if outcome == "" {
			outcome = wire.OutcomePassed
		}
		observed := r.script.observed
		if observed == "" {
			observed = r.sha
		}
		b, _ := json.Marshal(wire.Result{V: wire.ResultVersion, Attempt: r.attempt, Job: r.job, ExpectedSHA: r.sha,
			ObservedSHA: observed, Outcome: outcome, ExitCode: r.script.exit})
		add(wire.ResultFile, string(b))
	}
	if err := zw.Close(); err != nil {
		g.t.Error(err)
	}
	return buf.Bytes()
}

// postStatus is POST /repos/{o}/{r}/statuses/{sha}.
func (g *fakeGitHub) postStatus(w http.ResponseWriter, r *http.Request) {
	var in struct{ State, Context, Description string }
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	g.tried[in.Context]++
	code := 201
	if c, ok := g.statusCode[in.Context]; ok {
		code = c
	}
	if code >= 400 {
		msg := `{"message":"no"}`
		if g.echoToken {
			msg = fmt.Sprintf(`{"message":"no for %q"}`, r.Header.Get("Authorization"))
		}
		http.Error(w, msg, code)
		return
	}
	g.statuses = append(g.statuses, ghPost{Repo: r.PathValue("o") + "/" + r.PathValue("r"), SHA: r.PathValue("sha"),
		Context: in.Context, State: in.State, Description: in.Description})
	ghJSON(w, 201, map[string]any{"id": len(g.statuses), "state": in.State, "context": in.Context})
}

// fail answers an error whose body echoes the request's credential when the
// vendor is set to be careless (echoToken): what a hub must never store.
func (g *fakeGitHub) fail(w http.ResponseWriter, r *http.Request, code int, msg string) {
	if g.echoToken {
		msg += " for " + r.Header.Get("Authorization")
	}
	http.Error(w, `{"message":"`+msg+`"}`, code)
}
