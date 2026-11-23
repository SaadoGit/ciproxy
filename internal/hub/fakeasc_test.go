package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// A fake App Store Connect for the Xcode Cloud adapter. It indexes the real
// bare repository the hub publishes to, so the adapter's wait for the owned
// branch is the real one, and it builds whatever commit that branch points at
// unless the script says it observed another.

const (
	ascWorkflow = "11111111-aaaa-bbbb-cccc-000000000001"
	ascRepo     = "44444444-aaaa-bbbb-cccc-000000000004"
)

// ascScript decides what the next builds look like.
type ascScript struct {
	observed   string // commit the build reports; "" = the one its branch points at
	runningFor int    // polls answered RUNNING before the build completes
	completion string // completionStatus once complete; "" = SUCCEEDED
	hideCommit bool   // sourceCommit stays null
}

type ascBuild struct {
	id, branch, commit string
	created            time.Time
	polls              int
	script             ascScript
}

type fakeASC struct {
	t      *testing.T
	srv    *httptest.Server
	remote string // the bare repository the branches are read from
	now    func() time.Time

	mu       sync.Mutex
	script   ascScript
	builds   []*ascBuild
	bearer   []string // the token of every request
	complete int      // times a terminal build answer was served
}

func newFakeASC(t *testing.T, remote string, now func() time.Time) *fakeASC {
	a := &fakeASC{t: t, remote: remote, now: now}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/ciProducts", func(w http.ResponseWriter, r *http.Request) { // the startup probe
		ghJSON(w, 200, map[string]any{"data": []any{}})
	})
	mux.HandleFunc("GET /v1/ciWorkflows/{id}/repository", func(w http.ResponseWriter, r *http.Request) {
		ghJSON(w, 200, map[string]any{"data": map[string]any{"type": "scmRepositories", "id": ascRepo}})
	})
	mux.HandleFunc("GET /v1/scmRepositories/{id}/gitReferences", a.gitReferences)
	mux.HandleFunc("POST /v1/ciBuildRuns", a.createBuild)
	mux.HandleFunc("GET /v1/ciBuildRuns/{id}", a.getBuild)
	mux.HandleFunc("GET /v1/ciBuildRuns/{id}/actions", a.actions)
	mux.HandleFunc("GET /v1/ciBuildActions/{id}/issues", func(w http.ResponseWriter, r *http.Request) {
		ghJSON(w, 200, map[string]any{"data": []any{}})
	})
	mux.HandleFunc("GET /v1/ciBuildActions/{id}/artifacts", a.artifacts)
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		a.bearer = append(a.bearer, tok)
		if strings.Count(tok, ".") != 2 {
			http.Error(w, `{"errors":[{"status":"401","code":"NOT_AUTHORIZED"}]}`, http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(a.srv.Close)
	return a
}

func (a *fakeASC) setScript(s ascScript) { a.mu.Lock(); a.script = s; a.mu.Unlock() }

func (a *fakeASC) buildCount() int { a.mu.Lock(); defer a.mu.Unlock(); return len(a.builds) }

func (a *fakeASC) pollsOf(i int) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.builds[i].polls
}

func (a *fakeASC) tokens() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.bearer...)
}

// branchTip is the commit of a branch of the remote, "" when it is absent.
func (a *fakeASC) branchTip(name string) string {
	out, err := exec.Command("git", "-C", a.remote, "rev-parse", "--verify", "-q", "refs/heads/"+name).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (a *fakeASC) gitReferences(w http.ResponseWriter, r *http.Request) {
	out, err := exec.Command("git", "-C", a.remote, "for-each-ref", "--format=%(refname:short)", "refs/heads/").Output()
	if err != nil {
		http.Error(w, "git", http.StatusInternalServerError)
		return
	}
	var refs []any
	for _, name := range strings.Fields(string(out)) {
		refs = append(refs, map[string]any{"type": "scmGitReferences", "id": "ref:" + name,
			"attributes": map[string]any{"name": name, "isDeleted": false, "kind": "BRANCH"}})
	}
	ghJSON(w, 200, map[string]any{"data": refs})
}

func (a *fakeASC) createBuild(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Data struct {
			Relationships struct {
				Ref struct {
					Data struct{ ID string } `json:"data"`
				} `json:"sourceBranchOrTag"`
			} `json:"relationships"`
		} `json:"data"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	branch := strings.TrimPrefix(in.Data.Relationships.Ref.Data.ID, "ref:")
	b := &ascBuild{id: fmt.Sprintf("33333333-aaaa-bbbb-cccc-%012d", len(a.builds)+1), branch: branch,
		commit: a.branchTip(branch), created: a.now(), script: a.script}
	a.builds = append(a.builds, b)
	ghJSON(w, 201, map[string]any{"data": map[string]any{"type": "ciBuildRuns", "id": b.id,
		"attributes": map[string]any{"createdDate": b.created.UTC().Format(time.RFC3339), "executionProgress": "PENDING"}}})
}

func (a *fakeASC) build(w http.ResponseWriter, r *http.Request) *ascBuild {
	for _, b := range a.builds {
		if b.id == r.PathValue("id") {
			return b
		}
	}
	http.NotFound(w, r)
	return nil
}

func (a *fakeASC) getBuild(w http.ResponseWriter, r *http.Request) {
	b := a.build(w, r)
	if b == nil {
		return
	}
	b.polls++
	ts := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	at := map[string]any{"createdDate": ts(b.created), "startedDate": ts(b.created.Add(5 * time.Second)),
		"executionProgress": "RUNNING", "completionStatus": nil}
	if !b.script.hideCommit {
		commit := b.commit
		if b.script.observed != "" {
			commit = b.script.observed
		}
		at["sourceCommit"] = map[string]any{"commitSha": commit}
	}
	if b.polls > b.script.runningFor {
		a.complete++
		status := b.script.completion
		if status == "" {
			status = "SUCCEEDED"
		}
		at["executionProgress"], at["completionStatus"] = "COMPLETE", status
		at["finishedDate"] = ts(b.created.Add(125 * time.Second))
	}
	ghJSON(w, 200, map[string]any{"data": map[string]any{"type": "ciBuildRuns", "id": b.id, "attributes": at}})
}

func (a *fakeASC) actions(w http.ResponseWriter, r *http.Request) {
	b := a.build(w, r)
	if b == nil {
		return
	}
	ts := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	ghJSON(w, 200, map[string]any{"data": []any{map[string]any{"type": "ciBuildActions", "id": "act-" + b.id,
		"attributes": map[string]any{"name": "Test - iOS", "actionType": "TEST", "executionProgress": "COMPLETE",
			"completionStatus": "SUCCEEDED", "startedDate": ts(b.created.Add(5 * time.Second)), "finishedDate": ts(b.created.Add(125 * time.Second))}}}})
}

func (a *fakeASC) artifacts(w http.ResponseWriter, r *http.Request) {
	ghJSON(w, 200, map[string]any{"data": []any{}})
}
