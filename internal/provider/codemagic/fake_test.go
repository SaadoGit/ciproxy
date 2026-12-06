package codemagic_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/codemagic"
)

const (
	testToken = "cm-secret-token-123"
	appID     = "5fabc6e1d3a3b1d7a3e1f001"
	workflow  = "ciproxy-fast"
	project   = "example-org/example-app"
	commit    = "0123456789abcdef0123456789abcdef01234567"
)

var t0 = time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)

// fixture reads a file of testdata/vendor/codemagic.
func fixture(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "vendor", "codemagic", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type fakeBuild struct {
	id, app, wf, branch, attempt, status string
	created                              time.Time
	finished                             *time.Time
	cancels                              int
}

// fake is Codemagic on httptest: an API origin and, on a second origin, the
// signed blob store the build payload points its log and artifact URLs at.
type fake struct {
	t         *testing.T
	api, blob *httptest.Server

	mu         sync.Mutex
	now        time.Time
	builds     []*fakeBuild
	attempt    string
	n, reqs    int
	dropNext   bool
	failLogs   int
	failArts   int
	listStatus int  // non-zero: GET /builds answers it
	yamlIDs    bool // the list names the workflow as fileWorkflowId and leaves workflowId null
	onAPI      bool // the artifact URL is on the API origin and needs the token
	zip        []byte
	posted     []byte // the last POST /builds body
	blobHits   []string
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, now: t0, zip: makeZip(t, [][2]string{{"ciproxy-result.json", `{"v":1}`}, {"out/log.txt", "hello"}})}
	f.api = httptest.NewServer(http.HandlerFunc(f.serveAPI))
	f.blob = httptest.NewServer(http.HandlerFunc(f.serveBlob))
	t.Cleanup(f.api.Close)
	t.Cleanup(f.blob.Close)
	return f
}

func makeZip(t testing.TB, entries [][2]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		w, err := zw.Create(e[0])
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(e[1]))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func (f *fake) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fake) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

// add creates a build at the fake's clock without any API call.
func (f *fake) add(attempt, app, wf, branch string) *fakeBuild {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.addLocked(attempt, app, wf, branch)
}

func (f *fake) addLocked(attempt, app, wf, branch string) *fakeBuild {
	f.n++
	b := &fakeBuild{id: fmt.Sprintf("build%03d", f.n), app: app, wf: wf, branch: branch, attempt: attempt, status: "queued", created: f.now}
	f.builds = append(f.builds, b)
	return b
}

func (f *fake) setStatus(id, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, b := range f.builds {
		if b.id == id {
			b.status = status
			switch status {
			case "finished", "failed", "timeout", "canceled", "skipped":
				now := f.now
				b.finished = &now
			}
		}
	}
}

func (f *fake) byID(id string) *fakeBuild {
	for _, b := range f.builds {
		if b.id == id {
			return b
		}
	}
	return nil
}

func ts(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// listJSON is one entry of the list payload.
func (f *fake) listJSON(b *fakeBuild) map[string]any {
	m := map[string]any{"_id": b.id, "appId": b.app, "workflowId": b.wf, "branch": b.branch, "status": b.status, "createdAt": ts(b.created)}
	if f.yamlIDs {
		m["workflowId"], m["fileWorkflowId"] = nil, b.wf
	}
	return m
}

// buildJSON is GET /builds/{id}: the fixture with this build's fields.
func (f *fake) buildJSON(b *fakeBuild) map[string]any {
	var doc map[string]any
	raw := strings.ReplaceAll(string(fixture(f.t, "build_get_finished.json")), "https://ci.example.com", f.blob.URL)
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		f.t.Fatal(err)
	}
	m := doc["build"].(map[string]any)
	m["_id"], m["appId"], m["workflowId"], m["branch"], m["status"] = b.id, b.app, b.wf, b.branch, b.status
	m["createdAt"], m["startedAt"] = ts(b.created), ts(b.created)
	m["finishedAt"] = nil
	if b.finished != nil {
		m["finishedAt"] = ts(*b.finished)
	}
	arts := m["artefacts"].([]any)
	if f.onAPI {
		arts[0].(map[string]any)["url"] = f.api.URL + "/artifacts/ciproxy-out.zip"
	}
	m["artefacts"] = append(arts, map[string]any{"name": "report.txt", "type": "txt", "size": 6, "url": f.blob.URL + "/blob/codemagic/report.txt?sig=EXAMPLESIG"})
	return doc
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (f *fake) serveAPI(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("x-auth-token") != testToken {
		reply(w, http.StatusUnauthorized, map[string]string{"error": "no"})
		return
	}
	if r.URL.Path == "/artifacts/ciproxy-out.zip" { // an artifact URL on the API origin
		f.file(w, "ciproxy-out.zip")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method + " " + r.URL.Path {
	case "POST /builds":
		body := new(bytes.Buffer)
		body.ReadFrom(r.Body)
		f.posted = body.Bytes()
		var in struct {
			AppID, WorkflowID, Branch string
			Environment               struct{ Variables map[string]string }
		}
		if err := json.Unmarshal(f.posted, &in); err != nil || in.AppID == "" || in.WorkflowID == "" || in.Branch == "" {
			reply(w, http.StatusBadRequest, map[string]string{"error": "bad body"})
			return
		}
		b := f.addLocked(in.Environment.Variables["CIPROXY_ATTEMPT"], in.AppID, in.WorkflowID, in.Branch)
		if f.dropNext {
			f.dropNext = false
			panic(http.ErrAbortHandler) // the build exists, the reply never arrives
		}
		reply(w, http.StatusOK, map[string]string{"buildId": b.id})
	case "GET /builds":
		if f.listStatus != 0 {
			reply(w, f.listStatus, map[string]string{"error": "no"})
			return
		}
		list := []any{}
		for _, b := range f.builds {
			if b.app == r.URL.Query().Get("appId") && b.branch == r.URL.Query().Get("branch") {
				list = append(list, f.listJSON(b))
			}
		}
		reply(w, http.StatusOK, map[string]any{"builds": list})
	default:
		f.serveBuild(w, r)
	}
}

// serveBuild answers the routes with a build id; f.mu is held.
func (f *fake) serveBuild(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) >= 2 && parts[0] == "apps" && r.Method == http.MethodGet {
		if parts[1] != appID {
			reply(w, http.StatusNotFound, map[string]string{"error": "no app"})
			return
		}
		reply(w, http.StatusOK, map[string]any{"application": map[string]any{"_id": appID, "appName": "example-app"}})
		return
	}
	var b *fakeBuild
	if len(parts) >= 2 && parts[0] == "builds" {
		b = f.byID(parts[1])
	}
	switch {
	case b == nil:
		reply(w, http.StatusNotFound, map[string]string{"error": "no build"})
	case len(parts) == 2 && r.Method == http.MethodGet:
		reply(w, http.StatusOK, f.buildJSON(b))
	case len(parts) == 3 && parts[2] == "cancel" && r.Method == http.MethodPost:
		if b.finished != nil {
			reply(w, http.StatusAlreadyReported, map[string]string{"message": "already finished"})
			return
		}
		b.cancels++
		reply(w, http.StatusOK, map[string]string{"message": "cancelled"})
	default:
		reply(w, http.StatusNotFound, nil)
	}
}

func (f *fake) serveBlob(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("x-auth-token") != "" || r.Header.Get("Authorization") != "" {
		f.t.Errorf("credential sent to the blob origin on %s", r.URL.Path)
	}
	f.file(w, filepath.Base(r.URL.Path))
}

// file serves one blob, or the failure the test scheduled.
func (f *fake) file(w http.ResponseWriter, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blobHits = append(f.blobHits, name)
	if strings.HasSuffix(name, ".txt") && strings.HasPrefix(name, "log") {
		if f.failLogs > 0 {
			f.failLogs--
			reply(w, http.StatusInternalServerError, nil)
			return
		}
	} else if f.failArts > 0 {
		f.failArts--
		reply(w, http.StatusInternalServerError, nil)
		return
	}
	switch name {
	case "log-1.txt":
		w.Write([]byte("log one\n"))
	case "log-2.txt":
		w.Write([]byte("log two")) // no final newline
	case "ciproxy-out.zip":
		w.Write(f.zip)
	case "report.txt":
		w.Write([]byte("report"))
	default:
		reply(w, http.StatusNotFound, nil)
	}
}

func (f *fake) entry() config.Provider {
	return config.Provider{ID: "cm-1", Type: config.TypeCodemagic, Token: "env:CM_TOKEN", Priority: 3,
		Projects: map[string]config.ProviderProject{project: {AppID: appID, Workflows: map[string]string{"linux/amd64": workflow, "darwin/arm64": "ciproxy-mac"}}}}
}

func (f *fake) adapter(t testing.TB) *codemagic.Adapter {
	t.Helper()
	a, err := codemagic.New(f.entry(), codemagic.Options{BaseURL: f.api.URL, Clock: f.clock,
		Resolve: func(string) (string, error) { return testToken, nil }})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// request is a new attempt, ten minutes after the previous one.
func (f *fake) request() provider.DispatchRequest {
	f.advance(10 * time.Minute)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failLogs, f.failArts = 0, 0 // scheduled download failures belong to the attempt they were set for
	f.reqs++
	f.attempt = fmt.Sprintf("attempt-%d", f.reqs)
	return provider.DispatchRequest{AttemptID: f.attempt, RunID: "run-1", Project: project, Job: manifest.Job{Name: "fast"},
		Platform: provider.Platform{OS: "linux", Arch: "amd64"}, Commit: commit, Ref: "main", CreatedAt: f.now, Timeout: time.Hour}
}

func (f *fake) buildOf(attempt string) *fakeBuild {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, b := range f.builds {
		if b.attempt == attempt {
			return b
		}
	}
	return nil
}
