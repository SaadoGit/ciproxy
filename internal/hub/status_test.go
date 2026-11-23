package hub

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/ciproxy/ciproxy/internal/config"
	"github.com/ciproxy/ciproxy/internal/provider"
	"github.com/ciproxy/ciproxy/internal/provider/mock"
	"github.com/ciproxy/ciproxy/internal/wire"
)

// §7.2 commit statuses: the real outbox and the real ghstatus client over a
// fake GitHub, a real SQLite file and mock providers. The jobs run on "ci", a
// provider that is not the status provider: statuses are posted for legs run
// by any provider, with the token of the provider config names.

const statusManifest = `version: 1
project: example-app
jobs:
  build:
    run: ["a"]
  test:
    after: [build]
    run: ["b"]
  lint:
    run: ["c"]
groups:
  all: [test, lint]
`

const twoManifest = `version: 1
project: example-app
jobs:
  a:
    run: ["a"]
  b:
    run: ["b"]
groups:
  both: [a, b]
`

type statusHarness struct {
	*harness
	gh *fakeGitHub
	ci *mock.Provider
}

func newStatusHarness(t *testing.T) *statusHarness {
	t.Helper()
	h := newHarness(t)
	s := &statusHarness{harness: h, gh: newFakeGitHub(t, h.clock.Now)}
	t.Setenv("CIPROXY_TEST_GHA_TOKEN", ghToken)
	old := statusAPI
	statusAPI = s.gh.api.URL
	t.Cleanup(func() { h.stop(); statusAPI = old })
	s.ci = h.hosted("ci", 50, linux)
	// The status provider is configuration only: no adapter of it runs a job.
	h.cfg.Providers = append(h.cfg.Providers, config.Provider{ID: "gha", Type: config.TypeGitHubActions, Token: "env:CIPROXY_TEST_GHA_TOKEN",
		Projects: map[string]config.ProviderProject{"example-app": {Repo: ghRepo, Workflow: ghWorkflow, DefaultBranch: "main"}}})
	h.cfg.Projects = map[string]config.Project{"example-app": {CommitStatus: config.CommitStatus{Provider: "gha"}}}
	return s
}

func states(ps []ghPost) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.State
	}
	return out
}

// last returns the state last posted to a context, "" before the first.
func (s *statusHarness) last(context string) string {
	if st := states(s.gh.posted(context)); len(st) > 0 {
		return st[len(st)-1]
	}
	return ""
}

// idle waits until the outbox has nothing pending.
func (s *statusHarness) idle() {
	s.t.Helper()
	s.until("the outbox to drain", 5*time.Second, func() bool {
		ps, err := s.db.PendingStatuses(context.Background())
		return err == nil && len(ps) == 0
	})
}

func TestStatus_PerJobAndGroupContextsPostedOnce(t *testing.T) {
	s := newStatusHarness(t)
	s.ci.Vendor().SetJob("lint", mock.Script{Phase: provider.PhaseFailed, ExitCode: 1})
	s.start()
	settle()
	c := s.commit(map[string]string{".ciproxy.yaml": statusManifest})
	r := s.submit(c, "all", "main") // no --report: the project's commit_status makes it a fact
	if run := s.finished(r); run.State != wire.RunFailed {
		t.Fatalf("run: %s", run.State)
	}
	s.until("every final status", 5*time.Second, func() bool {
		return s.last("ciproxy/build") == "success" && s.last("ciproxy/test") == "success" &&
			s.last("ciproxy/lint") == "failure" && s.last("ciproxy/all") == "failure"
	})
	s.idle()
	s.gh.set(func(g *fakeGitHub) {
		for _, p := range g.statuses {
			if p.SHA != c || p.Repo != ghRepo {
				t.Errorf("status %+v: want commit %s on %s", p, c, ghRepo)
			}
		}
		// Once each: a context never repeats a status it already holds. The
		// group's description is its progress ("1 of 3 jobs passed"), so a
		// progress change is a new status and a repeat is not.
		seen := map[ghPost]bool{}
		for _, p := range g.statuses {
			if seen[p] {
				t.Errorf("%s posted %s (%q) twice", p.Context, p.State, p.Description)
			}
			seen[p] = true
		}
		if seen[ghPost{Repo: ghRepo, SHA: c, Context: "ciproxy/all", State: "success", Description: "3 of 3 jobs passed"}] {
			t.Error("the group went green with a failed job")
		}
	})
	if got := s.gh.posted("ciproxy/all"); got[len(got)-1].Description != "2 of 3 jobs passed" {
		t.Fatalf("group statuses %+v", got)
	}
	if got := s.gh.posted("ciproxy/test"); len(got) == 0 || got[0].State != "pending" {
		t.Fatalf("test statuses %v: the first report is pending", states(got))
	}
}

func TestStatus_CanceledLegPostsErrorNeverSuccess(t *testing.T) {
	s := newStatusHarness(t)
	s.ci.Vendor().SetDefault(mock.Script{Duration: time.Hour})
	s.start()
	settle()
	r := s.submit(s.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
	s.until("running", 0, s.legState(r, "fast", wire.LegRunning))
	s.until("pending posted", 0, func() bool { return s.last("ciproxy/fast") == "pending" })
	if code := s.call("POST", "/v1/runs/"+r+"/cancel", nil, nil); code != http.StatusOK {
		t.Fatalf("cancel: %d", code)
	}
	if run := s.finished(r); run.State != wire.RunCanceled {
		t.Fatalf("run: %s", run.State)
	}
	s.until("error posted", 5*time.Second, func() bool { return s.last("ciproxy/fast") == "error" })
	s.idle()
	for _, st := range states(s.gh.posted("ciproxy/fast")) {
		if st == "success" {
			t.Fatalf("a canceled leg posted success: %v", states(s.gh.posted("ciproxy/fast")))
		}
	}
}

func TestStatus_422IsSkippedAndMarkedDone(t *testing.T) {
	s := newStatusHarness(t)
	s.gh.set(func(g *fakeGitHub) { g.statusCode["ciproxy/lint"] = http.StatusUnprocessableEntity }) // the commit is not on GitHub
	s.start()
	settle()
	r := s.submit(s.commit(map[string]string{".ciproxy.yaml": statusManifest}), "all", "main")
	if run := s.finished(r); run.State != wire.RunPassed {
		t.Fatalf("run: %s", run.State)
	}
	s.until("the other contexts", 5*time.Second, func() bool { return s.last("ciproxy/all") == "success" && s.last("ciproxy/test") == "success" })
	s.idle() // lint is marked done although GitHub refused it
	s.gh.set(func(g *fakeGitHub) {
		if g.tried["ciproxy/lint"] == 0 || len(states(g.statuses)) == 0 {
			t.Errorf("lint was never tried: %v", g.tried)
		}
	})
	if got := s.gh.posted("ciproxy/lint"); len(got) != 0 {
		t.Fatalf("a refused status was recorded: %+v", got)
	}
	before := s.gh.postCount()
	tried := func() int { s.gh.mu.Lock(); defer s.gh.mu.Unlock(); return s.gh.tried["ciproxy/lint"] }
	n := tried()
	s.clock.Advance(30 * time.Minute) // far beyond any retry
	settle()
	if tried() != n || s.gh.postCount() != before {
		t.Fatalf("lint tried %d -> %d times: a skipped status was retried", n, tried())
	}
}

func TestStatus_RestartPostsNothingTwiceThatItMarked(t *testing.T) {
	s := newStatusHarness(t)
	s.gh.set(func(g *fakeGitHub) { g.statusCode["ciproxy/b"] = http.StatusInternalServerError })
	s.start()
	settle()
	r := s.submit(s.commit(map[string]string{".ciproxy.yaml": twoManifest}), "both", "main")
	if run := s.finished(r); run.State != wire.RunPassed {
		t.Fatalf("run: %s", run.State)
	}
	s.until("a reported", 5*time.Second, func() bool { return s.last("ciproxy/a") == "success" })
	s.until("b tried and refused", 5*time.Second, func() bool {
		s.gh.mu.Lock()
		defer s.gh.mu.Unlock()
		return s.gh.tried["ciproxy/b"] > 0
	})
	if ps, err := s.db.PendingStatuses(context.Background()); err != nil || len(ps) != 1 || ps[0].Leg.Job != "b" {
		t.Fatalf("pending after the failure: %+v, %v", ps, err)
	}
	if got := s.gh.posted("ciproxy/b"); len(got) != 0 {
		t.Fatalf("b recorded despite the 500: %+v", got)
	}
	a := len(s.gh.posted("ciproxy/a"))

	s.stop()
	s.gh.set(func(g *fakeGitHub) { delete(g.statusCode, "ciproxy/b") })
	s.start()
	s.until("b reported", 5*time.Second, func() bool { return s.last("ciproxy/b") == "success" })
	s.until("the group's final status", 5*time.Second, func() bool { return s.last("ciproxy/both") == "success" })
	s.idle()
	if got := len(s.gh.posted("ciproxy/a")); got != a {
		t.Fatalf("a was posted %d times after the restart, was %d: a marked status was posted again", got-a, a)
	}
	if got := states(s.gh.posted("ciproxy/b")); len(got) != 1 {
		t.Fatalf("b statuses %v, want its final one once", got)
	}
}

func TestStatus_FailedPostBacksOffThenRetries(t *testing.T) {
	s := newStatusHarness(t)
	s.gh.set(func(g *fakeGitHub) { g.statusCode["ciproxy/fast"] = http.StatusBadGateway })
	s.start()
	settle()
	r := s.submit(s.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
	s.finished(r)
	tries := func() int { s.gh.mu.Lock(); defer s.gh.mu.Unlock(); return s.gh.tried["ciproxy/fast"] }
	s.until("a first try", 0, func() bool { return tries() > 0 })
	// Retries the advancing clock already fired may still be in flight: wait
	// for the outbox to go quiet, then show that time standing still and no
	// event bring no further try (it is in backoff).
	n := tries()
	for i := 0; ; i++ {
		settle()
		if m := tries(); m == n {
			break
		} else if n = m; i == 20 {
			t.Fatal("the outbox never went quiet")
		}
	}
	settle()
	if tries() != n {
		t.Fatalf("retried at once: %d -> %d", n, tries())
	}
	s.gh.set(func(g *fakeGitHub) { delete(g.statusCode, "ciproxy/fast") })
	s.until("the retry", 5*time.Second, func() bool { return s.last("ciproxy/fast") == "success" })
}
