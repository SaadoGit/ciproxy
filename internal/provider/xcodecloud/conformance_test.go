package xcodecloud_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/providertest"
)

// vendor is a stateful fake of the App Store Connect calls the adapter makes:
// repositories with git references, workflow build runs and their actions,
// issues and artifacts. Its fault switches are the Harness controls.
type vendor struct {
	r    *rig
	zip  []byte
	mu   sync.Mutex
	refs map[string]string // indexed branch -> reference id
	runs []*fakeRun
	cur  string // the branch of the latest Request

	n, dropReply, failLogs, failBlobs int
}

type fakeRun struct {
	id, ref, refID, progress, status, commit string
	created, finished                        time.Time
}

func newVendor(t *testing.T) (*rig, *vendor) {
	r := newRig(t)
	v := &vendor{r: r, refs: map[string]string{"main": "ref-main"}, zip: zipOf(t, map[string]string{"out/result.txt": "ok\n"})}
	routeRepo(r)
	r.mux.HandleFunc("GET /v1/ciProducts", func(w http.ResponseWriter, q *http.Request) { reply(w, 200, fixture(t, "ci_products.json")) })
	r.mux.HandleFunc("GET /v1/ciProducts/{id}/workflows", func(w http.ResponseWriter, q *http.Request) {
		reply(w, 200, fixture(t, "ci_workflows.json"))
	})
	r.mux.HandleFunc("GET /v1/scmRepositories/{id}/gitReferences", v.gitReferences)
	r.mux.HandleFunc("POST /v1/ciBuildRuns", v.create)
	r.mux.HandleFunc("GET /v1/ciBuildRuns/{id}", func(w http.ResponseWriter, q *http.Request) {
		v.withRun(w, q.PathValue("id"), func(run *fakeRun) { replyJSON(w, 200, map[string]any{"data": v.json(run)}) })
	})
	r.mux.HandleFunc("GET /v1/ciWorkflows/{id}/buildRuns", v.list)
	r.mux.HandleFunc("GET /v1/ciBuildRuns/{id}/actions", func(w http.ResponseWriter, q *http.Request) {
		v.withRun(w, q.PathValue("id"), func(run *fakeRun) {
			replyJSON(w, 200, map[string]any{"data": []any{map[string]any{"type": "ciBuildActions", "id": "act-" + run.id, "attributes": map[string]any{
				"name": "Test - iOS", "actionType": "TEST", "executionProgress": "COMPLETE", "completionStatus": "SUCCEEDED",
				"startedDate": run.created.Add(time.Minute), "finishedDate": run.created.Add(4 * time.Minute)}}}})
		})
	})
	r.mux.HandleFunc("GET /v1/ciBuildActions/{id}/issues", func(w http.ResponseWriter, q *http.Request) {
		if v.take(&v.failLogs) {
			w.WriteHeader(500)
			return
		}
		reply(w, 200, fixture(t, "ci_issues.json"))
	})
	r.mux.HandleFunc("GET /v1/ciBuildActions/{id}/artifacts", func(w http.ResponseWriter, q *http.Request) { reply(w, 200, r.blobFixture("ci_artifacts.json")) })
	r.blobMux.HandleFunc("GET /blob/xcode/ciproxy-out.zip", func(w http.ResponseWriter, q *http.Request) {
		if v.take(&v.failBlobs) {
			w.WriteHeader(500)
			return
		}
		w.Write(v.zip)
	})
	return r, v
}

// take consumes one scripted failure of the counter, if any.
func (v *vendor) take(counter *int) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if *counter > 0 {
		*counter--
		return true
	}
	return false
}

func (v *vendor) withRun(w http.ResponseWriter, id string, fn func(*fakeRun)) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, run := range v.runs {
		if run.id == id {
			fn(run)
			return
		}
	}
	w.WriteHeader(404)
}

func (v *vendor) json(run *fakeRun) map[string]any {
	attrs := map[string]any{"number": 1, "createdDate": run.created, "executionProgress": run.progress}
	if run.status != "" {
		attrs["completionStatus"] = run.status
		attrs["finishedDate"] = run.finished
	}
	if run.commit != "" {
		attrs["sourceCommit"] = map[string]any{"commitSha": run.commit}
	}
	return map[string]any{"type": "ciBuildRuns", "id": run.id, "attributes": attrs,
		"relationships": map[string]any{"sourceBranchOrTag": map[string]any{"data": map[string]any{"type": "scmGitReferences", "id": run.refID}}}}
}

func (v *vendor) gitReferences(w http.ResponseWriter, q *http.Request) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var data []any
	for name, id := range v.refs {
		data = append(data, map[string]any{"type": "scmGitReferences", "id": id,
			"attributes": map[string]any{"name": name, "canonicalName": "refs/heads/" + name, "isDeleted": false, "kind": "BRANCH"}})
	}
	replyJSON(w, 200, map[string]any{"data": data})
}

func (v *vendor) create(w http.ResponseWriter, q *http.Request) {
	var body struct {
		Data struct {
			Relationships struct {
				Workflow, SourceBranchOrTag struct{ Data struct{ ID string } }
			}
		}
	}
	if err := json.NewDecoder(q.Body).Decode(&body); err != nil || body.Data.Relationships.Workflow.Data.ID != wfID {
		w.WriteHeader(422)
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	refID := body.Data.Relationships.SourceBranchOrTag.Data.ID
	var ref string
	for name, id := range v.refs {
		if id == refID {
			ref = name
		}
	}
	if ref == "" {
		w.WriteHeader(422) // a branch App Store Connect has not indexed
		return
	}
	run := &fakeRun{id: fmt.Sprintf("run-%d", len(v.runs)+1), ref: ref, refID: refID, progress: "PENDING", created: v.r.clk.Now()}
	v.runs = append(v.runs, run)
	if v.dropReply > 0 { // the build exists; the caller never hears of it
		v.dropReply--
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
		return
	}
	replyJSON(w, 201, map[string]any{"data": v.json(run)})
}

// list is the workflow's build runs, newest first, with source references included,
// next to one foreign build on main.
func (v *vendor) list(w http.ResponseWriter, q *http.Request) {
	v.mu.Lock()
	defer v.mu.Unlock()
	data := []any{}
	included := []any{map[string]any{"type": "scmGitReferences", "id": "ref-main", "attributes": map[string]any{"name": "main"}}}
	for _, run := range slices.Backward(v.runs) {
		data = append(data, v.json(run))
		included = append(included, map[string]any{"type": "scmGitReferences", "id": run.refID, "attributes": map[string]any{"name": run.ref}})
	}
	foreign := &fakeRun{id: "run-foreign", refID: "ref-main", progress: "COMPLETE", created: t0.Add(-time.Hour)}
	data = append(data, v.json(foreign))
	replyJSON(w, 200, map[string]any{"data": data, "included": included})
}

func (v *vendor) current() []*fakeRun {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []*fakeRun
	for _, run := range v.runs {
		if run.ref == v.cur {
			out = append(out, run)
		}
	}
	return out
}

func TestASC_Conformance(t *testing.T) {
	r, v := newVendor(t)
	providertest.Run(t, providertest.Harness{
		New: func() provider.Provider { return r.adapter() },
		Request: func() provider.DispatchRequest {
			v.mu.Lock()
			defer v.mu.Unlock()
			v.n++
			v.cur = fmt.Sprintf("_ciproxy/attempt-%d", v.n)
			v.refs[v.cur] = fmt.Sprintf("ref-%d", v.n) // the hub pushed it and App Store Connect indexed it
			v.failLogs, v.failBlobs = 0, 0             // download failures belong to one attempt
			return provider.DispatchRequest{AttemptID: fmt.Sprintf("attempt-%d", v.n), RunID: "run-1", Project: "example-app",
				Job: manifest.Job{Name: "ios"}, Commit: fixtureCommit, Ref: v.cur, CreatedAt: r.clk.Now(), Timeout: time.Hour}
		},
		DropNextDispatchReply: func() { v.mu.Lock(); v.dropReply = 1; v.mu.Unlock() },
		Finish: func(phase provider.Phase) {
			status := map[provider.Phase]string{provider.PhasePassed: "SUCCEEDED", provider.PhaseFailed: "FAILED", provider.PhaseCanceled: "CANCELED", provider.PhaseInfraError: "ERRORED"}[phase]
			for _, run := range v.current() {
				v.mu.Lock()
				run.progress, run.status, run.commit, run.finished = "COMPLETE", status, strings.Clone(fixtureCommit), r.clk.Now()
				v.mu.Unlock()
			}
		},
		FailNextDownloads: func(n int) { v.mu.Lock(); v.failLogs, v.failBlobs = n, n; v.mu.Unlock() },
		Builds:            func() int { return len(v.current()) },
		Advance:           r.clk.Advance,
	})
}
