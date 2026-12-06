package githubactions_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/provider"
)

const (
	testToken    = "example-token-value"
	testRepo     = "example-org/example-app"
	testWorkflow = "ciproxy.yml"
)

var t0 = time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)

// fixture reads a file of testdata/vendor/github.
func fixture(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "vendor", "github", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func fixtureMap(t testing.TB, name string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(fixture(t, name), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

type file struct{ name, body string }

// makeZip builds an artifact zip. A name ending in "->" makes a symlink entry.
func makeZip(t testing.TB, files ...file) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		h := &zip.FileHeader{Name: f.name, Method: zip.Deflate}
		if strings.HasSuffix(f.name, "->") {
			h.Name = strings.TrimSuffix(f.name, "->")
			h.SetMode(os.ModeSymlink | 0o777)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(f.body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type fakeJob struct {
	id         int64
	name       string
	labels     []string
	start, end time.Time
}

type fakeRun struct {
	id                 int64
	attempt, title     string
	created, updated   time.Time
	status, conclusion string
	version            int
	jobs               []*fakeJob
	zip                []byte
	logFail, zipFail   int // downloads of this run's logs and zip that fail next
}

func (r *fakeRun) done() bool { return r.status == "completed" }

// vendor is a fake GitHub: an API origin and, on another origin, the blob store
// its log and artifact redirects point at. Its clock is the adapter's clock.
type vendor struct {
	t         *testing.T
	api, blob *httptest.Server

	mu         sync.Mutex
	now        time.Time
	runs       []*fakeRun
	nextID     int64
	drop       map[string]bool // attempt -> lose the next dispatch reply
	no200      bool            // dispatch answers 204, as a server without return_run_details
	override   func(w http.ResponseWriter, r *http.Request) bool
	dispatches []json.RawMessage
	listQuery  []url.Values
	notMod     int
	blobHits   int
}

func newVendor(t *testing.T) *vendor {
	v := &vendor{t: t, now: t0, nextID: 9000, drop: map[string]bool{}}
	mux := http.NewServeMux()
	const pre = "/repos/{o}/{r}/actions/"
	mux.HandleFunc("POST "+pre+"workflows/{wf}/dispatches", v.dispatch)
	mux.HandleFunc("GET "+pre+"workflows/{wf}/runs", v.listRuns)
	mux.HandleFunc("GET "+pre+"workflows/{wf}", v.workflow)
	mux.HandleFunc("GET "+pre+"runs/{id}", v.getRun)
	mux.HandleFunc("GET "+pre+"runs/{id}/jobs", v.listJobs)
	mux.HandleFunc("GET "+pre+"runs/{id}/artifacts", v.listArtifacts)
	mux.HandleFunc("POST "+pre+"runs/{id}/cancel", v.cancel)
	mux.HandleFunc("GET "+pre+"jobs/{id}/logs", v.jobLogs)
	mux.HandleFunc("GET "+pre+"artifacts/{id}/zip", v.artifactZip)
	v.api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v.mu.Lock()
		defer v.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+testToken {
			http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/repos/"+testRepo+"/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "4999")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(v.now.Add(time.Hour).Unix(), 10))
		if v.override != nil && v.override(w, r) {
			return
		}
		mux.ServeHTTP(w, r)
	}))
	v.blob = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v.mu.Lock()
		defer v.mu.Unlock()
		v.blobHits++
		if r.Header.Get("Authorization") != "" {
			t.Errorf("the credential reached the blob origin: %s", r.URL.Path)
		}
		id, _ := strconv.ParseInt(strings.TrimSuffix(filepath.Base(r.URL.Path), filepath.Ext(r.URL.Path)), 10, 64)
		if strings.HasPrefix(r.URL.Path, "/logs/") {
			fmt.Fprintf(w, "log of job %d\nstep 1 ok\n", id)
			return
		}
		if run := v.run(id); run != nil {
			w.Write(run.zip)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(func() { v.api.Close(); v.blob.Close() })
	return v
}

func (v *vendor) run(id int64) *fakeRun {
	for _, r := range v.runs {
		if r.id == id {
			return r
		}
	}
	return nil
}

func (v *vendor) runFor(attempt string) *fakeRun {
	for _, r := range v.runs {
		if r.attempt == attempt {
			return r
		}
	}
	return nil
}

// newRun creates a running run titled title (a foreign run has no attempt).
func (v *vendor) newRun(attempt, title string) *fakeRun {
	v.nextID++
	r := &fakeRun{id: v.nextID, attempt: attempt, title: title, created: v.now, updated: v.now, status: "in_progress", version: 1,
		zip: makeZip(v.t, file{"ciproxy-result.json", `{"v":1,"outcome":"passed"}`}, file{"out/report.txt", "report"})}
	r.jobs = []*fakeJob{{id: r.id*10 + 1, name: "ciproxy", labels: []string{"ubuntu-latest"}, start: v.now}}
	v.runs = append(v.runs, r)
	return r
}

// Controls used by the tests; all take the lock.

func (v *vendor) advance(d time.Duration) { v.mu.Lock(); v.now = v.now.Add(d); v.mu.Unlock() }
func (v *vendor) clock() time.Time        { v.mu.Lock(); defer v.mu.Unlock(); return v.now }
func (v *vendor) dropReply(attempt string) {
	v.mu.Lock()
	v.drop[attempt] = true
	v.mu.Unlock()
}
func (v *vendor) set(f func(v *vendor)) { v.mu.Lock(); f(v); v.mu.Unlock() }
func (v *vendor) notModifiedCount() int { v.mu.Lock(); defer v.mu.Unlock(); return v.notMod }
func (v *vendor) blobRequests() int     { v.mu.Lock(); defer v.mu.Unlock(); return v.blobHits }

// failDownloads makes the next n log and n zip downloads of the attempt's run fail.
func (v *vendor) failDownloads(attempt string, n int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	run := v.runFor(attempt)
	run.logFail, run.zipFail = n, n
}
func (v *vendor) builds(attempt string) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	n := 0
	for _, r := range v.runs {
		if r.attempt == attempt {
			n++
		}
	}
	return n
}

// seed creates a run the way a dispatch would (or a foreign one) and returns it.
func (v *vendor) seed(attempt, title string, age time.Duration) *fakeRun {
	v.mu.Lock()
	defer v.mu.Unlock()
	r := v.newRun(attempt, title)
	r.created = v.now.Add(-age)
	return r
}

// finish completes the attempt's run in phase now.
func (v *vendor) finish(attempt string, phase provider.Phase) {
	v.mu.Lock()
	defer v.mu.Unlock()
	r := v.runFor(attempt)
	if r == nil {
		v.t.Fatalf("finish: no run for attempt %q", attempt)
	}
	r.status, r.updated, r.version = "completed", v.now, r.version+1
	r.conclusion = map[provider.Phase]string{provider.PhasePassed: "success", provider.PhaseFailed: "failure", provider.PhaseCanceled: "cancelled"}[phase]
	for _, j := range r.jobs {
		if j.end.IsZero() {
			j.end = v.now
		}
	}
}

func ts(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format(time.RFC3339)
}

func (v *vendor) runBody(r *fakeRun) map[string]any {
	m := fixtureMap(v.t, "run.json")
	m["id"], m["display_title"], m["status"] = r.id, r.title, r.status
	m["conclusion"] = nil
	if r.conclusion != "" {
		m["conclusion"] = r.conclusion
	}
	m["created_at"], m["run_started_at"], m["updated_at"] = ts(r.created), ts(r.created), ts(r.updated)
	m["html_url"] = fmt.Sprintf("https://github.com/%s/actions/runs/%d", testRepo, r.id)
	return m
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func (v *vendor) dispatch(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("wf") != testWorkflow {
		http.NotFound(w, r)
		return
	}
	var raw json.RawMessage
	var body struct {
		Inputs map[string]string `json:"inputs"`
		Return bool              `json:"return_run_details"`
	}
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil || json.Unmarshal(raw, &body) != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	v.dispatches = append(v.dispatches, raw)
	attempt := body.Inputs["attempt"]
	run := v.newRun(attempt, "ciproxy "+attempt)
	if v.drop[attempt] {
		delete(v.drop, attempt)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close() // the run exists; the reply is lost
		}
		return
	}
	if v.no200 || !body.Return {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	resp := fixtureMap(v.t, "dispatch_response_200.json")
	resp["workflow_run_id"] = run.id
	resp["html_url"] = fmt.Sprintf("https://github.com/%s/actions/runs/%d", testRepo, run.id)
	writeJSON(w, http.StatusOK, resp)
}

func (v *vendor) listRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	v.listQuery = append(v.listQuery, q)
	since, err := time.Parse(time.RFC3339, strings.TrimPrefix(q.Get("created"), ">="))
	if err != nil || q.Get("event") != "workflow_dispatch" {
		http.Error(w, `{"message":"bad filter"}`, http.StatusUnprocessableEntity)
		return
	}
	var match []any
	for i := len(v.runs) - 1; i >= 0; i-- { // newest first, as GitHub lists them
		if !v.runs[i].created.Before(since) {
			match = append(match, v.runBody(v.runs[i]))
		}
	}
	per, _ := strconv.Atoi(q.Get("per_page"))
	page, _ := strconv.Atoi(q.Get("page"))
	lo := min((page-1)*per, len(match))
	writeJSON(w, http.StatusOK, map[string]any{"total_count": len(match), "workflow_runs": match[lo:min(lo+per, len(match))]})
}

func (v *vendor) workflow(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("wf") != testWorkflow {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": 4242, "state": "active"})
}

func (v *vendor) pathRun(w http.ResponseWriter, r *http.Request) *fakeRun {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	run := v.run(id)
	if run == nil {
		http.NotFound(w, r)
	}
	return run
}

func (v *vendor) getRun(w http.ResponseWriter, r *http.Request) {
	run := v.pathRun(w, r)
	if run == nil {
		return
	}
	etag := fmt.Sprintf(`W/"%d-%d"`, run.id, run.version)
	if r.Header.Get("If-None-Match") == etag {
		v.notMod++
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", etag)
	writeJSON(w, http.StatusOK, v.runBody(run))
}

func (v *vendor) listJobs(w http.ResponseWriter, r *http.Request) {
	run := v.pathRun(w, r)
	if run == nil {
		return
	}
	var jobs []any
	for _, j := range run.jobs {
		m := fixtureMap(v.t, "jobs.json")["jobs"].([]any)[0].(map[string]any)
		m["id"], m["run_id"], m["name"], m["labels"] = j.id, run.id, j.name, j.labels
		m["started_at"], m["completed_at"] = ts(j.start), ts(j.end)
		m["status"], m["conclusion"] = "in_progress", nil
		if !j.end.IsZero() {
			m["status"], m["conclusion"] = "completed", "success"
		}
		jobs = append(jobs, m)
	}
	writeJSON(w, http.StatusOK, map[string]any{"total_count": len(jobs), "jobs": jobs})
}

func (v *vendor) listArtifacts(w http.ResponseWriter, r *http.Request) {
	run := v.pathRun(w, r)
	if run == nil {
		return
	}
	arts := []any{}
	if name := "ciproxy-" + run.attempt; run.done() && r.URL.Query().Get("name") == name {
		m := fixtureMap(v.t, "artifacts_list.json")["artifacts"].([]any)[0].(map[string]any)
		m["id"], m["name"] = run.id+5500, name
		arts = append(arts, m)
	}
	writeJSON(w, http.StatusOK, map[string]any{"total_count": len(arts), "artifacts": arts})
}

func (v *vendor) cancel(w http.ResponseWriter, r *http.Request) {
	run := v.pathRun(w, r)
	switch {
	case run == nil:
	case run.done():
		writeJSON(w, http.StatusConflict, map[string]any{"message": "Cannot cancel a workflow run that is completed."})
	default:
		w.WriteHeader(http.StatusAccepted) // the vendor decides later; finish() is authoritative
	}
}

func (v *vendor) jobLogs(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if run := v.run(id / 10); run != nil && run.logFail > 0 { // job ids are run id × 10 + n
		run.logFail--
		http.Error(w, "boom", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, v.blob.URL+"/logs/"+r.PathValue("id")+".txt?sig=EXAMPLESIG", http.StatusFound)
}

func (v *vendor) artifactZip(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if run := v.run(id - 5500); run != nil && run.zipFail > 0 {
		run.zipFail--
		http.Error(w, "boom", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("%s/zip/%d.zip?sig=EXAMPLESIG", v.blob.URL, id-5500), http.StatusFound)
}
