package ghstatus_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/ghstatus"
)

const (
	token   = "example-token-value"
	repo    = "example-org/example-app"
	sha     = "0123456789abcdef0123456789abcdef01234567"
	shaGone = "89abcdef0123456789abcdef0123456789abcdef" // GitHub does not have this commit
	shaBoom = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "vendor", "github", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type posted struct {
	sha  string
	body map[string]string
}

// fake serves POST /repos/example-org/example-app/statuses/{sha} from the fixtures.
func fake(t *testing.T) (*httptest.Server, func() []posted) {
	t.Helper()
	var mu sync.Mutex
	var got []posted
	mux := http.NewServeMux()
	mux.HandleFunc("POST /repos/"+repo+"/statuses/{sha}", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
			return
		}
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		got = append(got, posted{r.PathValue("sha"), body})
		mu.Unlock()
		switch r.PathValue("sha") {
		case shaGone:
			w.WriteHeader(http.StatusUnprocessableEntity)
			w.Write(fixture(t, "status_422.json"))
		case shaBoom:
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusCreated)
			w.Write(fixture(t, "status_201.json"))
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, func() []posted { mu.Lock(); defer mu.Unlock(); return append([]posted(nil), got...) }
}

func TestStatus_PostsPerJobAndGroup_Skips422(t *testing.T) {
	srv, posts := fake(t)
	c, err := ghstatus.New(srv.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	post := func(sha string, s ghstatus.Status) error {
		return c.Post(ctx, repo, sha, s.Context, s.State, "https://ci.example.com/runs/1", s.Description)
	}

	if err := post(sha, ghstatus.ForLeg("fast", "passed")); err != nil {
		t.Fatalf("leg status: %v", err)
	}
	if err := post(sha, ghstatus.ForGroup("ci", []string{"passed", "failed"})); err != nil {
		t.Fatalf("group status: %v", err)
	}
	want := []posted{
		{sha, map[string]string{"state": "success", "context": "ciproxy/fast", "description": "passed", "target_url": "https://ci.example.com/runs/1"}},
		{sha, map[string]string{"state": "failure", "context": "ciproxy/ci", "description": "1 of 2 jobs passed", "target_url": "https://ci.example.com/runs/1"}},
	}
	if got := posts(); !reflect.DeepEqual(got, want) {
		t.Errorf("posted %+v, want %+v", got, want)
	}

	// The request body matches the fixture's shape.
	var fx map[string]string
	json.Unmarshal(fixture(t, "status_request.json"), &fx)
	for k := range fx {
		if _, ok := want[0].body[k]; !ok {
			t.Errorf("fixture key %q is not in the request body", k)
		}
	}

	// A commit GitHub does not have is skipped; a real failure is not.
	if err := post(shaGone, ghstatus.ForLeg("fast", "passed")); err != nil {
		t.Errorf("422 was reported as an error: %v", err)
	}
	if err := post(shaBoom, ghstatus.ForLeg("fast", "passed")); err == nil {
		t.Error("a 500 was swallowed")
	} else if strings.Contains(err.Error(), token) {
		t.Errorf("error carries the token: %v", err)
	}
	bad, _ := ghstatus.New(srv.URL, "another-token-value")
	if err := bad.Post(ctx, repo, sha, "ciproxy/fast", ghstatus.Success, "", ""); err == nil {
		t.Error("a 401 was swallowed")
	}
	for _, tc := range []struct{ repo, sha string }{{"no-slash", sha}, {repo, "../x"}} {
		if err := c.Post(ctx, tc.repo, tc.sha, "ciproxy/fast", ghstatus.Success, "", ""); err == nil {
			t.Errorf("Post(%q, %q) was sent", tc.repo, tc.sha)
		}
	}
	if err := c.Post(ctx, repo, sha, "ciproxy/fast", "green", "", ""); err == nil {
		t.Error("an unknown state was sent")
	}
	long := strings.Repeat("é", 300)
	before := len(posts())
	if err := c.Post(ctx, repo, sha, "ciproxy/fast", ghstatus.Pending, "", long); err != nil {
		t.Fatal(err)
	}
	if d := posts()[before].body["description"]; len([]rune(d)) != 140 {
		t.Errorf("description has %d runes, want it cut to 140", len([]rune(d)))
	}
}

func TestStatus_NoSuccessForCanceledLeg(t *testing.T) {
	legStates := map[string]ghstatus.State{
		"passed": ghstatus.Success, "failed": ghstatus.Failure,
		"errored": ghstatus.Error, "canceled": ghstatus.Error, "skipped": ghstatus.Error, "no-such-state": ghstatus.Error,
		"created": ghstatus.Pending, "blocked": ghstatus.Pending, "queued": ghstatus.Pending, "assigned": ghstatus.Pending, "running": ghstatus.Pending,
	}
	for leg, want := range legStates {
		if got := ghstatus.ForLeg("fast", leg); got.State != want || got.Context != "ciproxy/fast" {
			t.Errorf("leg %q = %+v, want state %q on ciproxy/fast", leg, got, want)
		}
	}
	for _, tc := range []struct {
		name string
		legs []string
		want ghstatus.State
	}{
		{"all passed", []string{"passed", "passed"}, ghstatus.Success},
		{"one canceled", []string{"passed", "canceled"}, ghstatus.Error},
		{"all canceled", []string{"canceled", "canceled"}, ghstatus.Error},
		{"errored", []string{"passed", "errored"}, ghstatus.Error},
		{"failed beats errored", []string{"errored", "failed"}, ghstatus.Failure},
		{"canceled and failed", []string{"canceled", "failed"}, ghstatus.Failure},
		{"still running", []string{"passed", "running"}, ghstatus.Pending},
		{"failed but still running", []string{"failed", "queued"}, ghstatus.Pending},
		{"no legs", nil, ghstatus.Error},
	} {
		if got := ghstatus.ForGroup("ci", tc.legs); got.State != tc.want || got.Context != "ciproxy/ci" {
			t.Errorf("group %s = %+v, want state %q on ciproxy/ci", tc.name, got, tc.want)
		}
	}
}
