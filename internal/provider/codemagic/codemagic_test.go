package codemagic_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/codemagic"
	"github.com/SaadoGit/ciproxy/internal/provider/providertest"
)

func mustDispatch(t *testing.T, a *codemagic.Adapter, req provider.DispatchRequest) provider.Handle {
	t.Helper()
	h, err := a.Dispatch(t.Context(), req)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	return h
}

func poll(t *testing.T, a *codemagic.Adapter, h provider.Handle) provider.Progress {
	t.Helper()
	p, err := a.Poll(t.Context(), h)
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	return p
}

func TestCM_TriggerPollArtifacts(t *testing.T) {
	for _, onAPI := range []bool{false, true} {
		name := "artifact on the blob origin, fetched without the token"
		if onAPI {
			name = "artifact on the API origin, fetched with the token"
		}
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.onAPI = onAPI
			a := f.adapter(t)

			// The request is the fixture's, with the fixture's values.
			req := f.request()
			req.AttemptID, req.Commit = "01hzx3k9m2n4p5q6r7s8t9v0w1", commit
			h := mustDispatch(t, a, req)
			var got, want any
			if err := json.Unmarshal(f.posted, &got); err != nil {
				t.Fatal(err)
			}
			json.Unmarshal(fixture(t, "builds_create_request.json"), &want)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("POST /builds body = %s\nwant the fixture %s", f.posted, fixture(t, "builds_create_request.json"))
			}
			if h.ExternalID != "build001" {
				t.Errorf("ExternalID = %q, want the buildId of the reply", h.ExternalID)
			}
			if strings.Contains(string(h.Data), testToken) || strings.Contains(h.URL, testToken) || !strings.Contains(string(h.Data), `"build001"`) {
				t.Errorf("Handle = %+v: ids only, never the token", h)
			}

			if p := poll(t, a, h); p.Phase != provider.PhaseQueued || !p.FinishedAt.IsZero() {
				t.Errorf("fresh build polls as %+v, want queued and unfinished", p)
			}
			f.advance(6 * time.Minute)
			f.setStatus(h.ExternalID, "finished")
			p := poll(t, a, h)
			if p.Phase != provider.PhasePassed || p.ObservedCommit != commit ||
				!p.StartedAt.Equal(f.byID(h.ExternalID).created) || !p.FinishedAt.Equal(f.clock()) {
				t.Errorf("Poll = %+v, want passed, the commit, and the payload's times", p)
			}

			var log bytes.Buffer
			if err := a.StreamLogs(t.Context(), h, &log); err != nil {
				t.Fatalf("StreamLogs: %v", err)
			}
			if want := "==> Install ciproxy <==\nlog one\n==> Run ciproxy <==\nlog two\n"; log.String() != want {
				t.Errorf("log = %q, want %q", log.String(), want)
			}

			dir := t.TempDir()
			arts, err := a.FetchArtifacts(t.Context(), h, dir)
			if err != nil {
				t.Fatalf("FetchArtifacts: %v", err)
			}
			for name, content := range map[string]string{"ciproxy-result.json": `{"v":1}`, "out/log.txt": "hello", "report.txt": "report"} {
				if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != content {
					t.Errorf("%s = %q, %v; want %q", name, b, err, content)
				}
			}
			if len(arts) != 3 {
				t.Errorf("FetchArtifacts reported %v, want 3 files", arts)
			}
		})
	}
}

func TestCM_ArtifactZipEscapingTheDirectoryIsRejected(t *testing.T) {
	f := newFake(t)
	f.zip = makeZip(t, [][2]string{{"ciproxy-result.json", "{}"}, {"../evil", "x"}})
	a := f.adapter(t)
	h := mustDispatch(t, a, f.request())
	f.setStatus(h.ExternalID, "finished")
	parent := t.TempDir()
	dir := filepath.Join(parent, "attempt")
	if _, err := a.FetchArtifacts(t.Context(), h, dir); err == nil {
		t.Fatal("FetchArtifacts accepted a zip with a .. entry")
	}
	if _, err := os.Stat(filepath.Join(parent, "evil")); err == nil {
		t.Error("an entry escaped the attempt directory")
	}
	if _, err := os.Stat(filepath.Join(dir, "ciproxy-result.json")); err == nil {
		t.Error("a rejected zip left files behind")
	}
}

func TestCM_StatusMapping(t *testing.T) {
	var table []struct{ Status, Expect string }
	if err := json.Unmarshal(fixture(t, "build_status_mapping.json"), &table); err != nil {
		t.Fatal(err)
	}
	// Statuses of the current build-status documentation the fixture lacks,
	// and one nobody has seen: not terminal, so the hub keeps polling.
	table = append(table, struct{ Status, Expect string }{"initializing", "queued"}, struct{ Status, Expect string }{"waiting", "queued"},
		struct{ Status, Expect string }{"a-future-status", "running"})
	f := newFake(t)
	a := f.adapter(t)
	h := mustDispatch(t, a, f.request())
	for _, c := range table {
		t.Run(c.Status, func(t *testing.T) {
			f.setStatus(h.ExternalID, c.Status)
			p := poll(t, a, h)
			if string(p.Phase) != c.Expect {
				t.Fatalf("status %q = phase %q, want %q", c.Status, p.Phase, c.Expect)
			}
			terminal := c.Expect != "queued" && c.Expect != "running"
			if terminal == p.FinishedAt.IsZero() {
				t.Errorf("phase %q with FinishedAt %v", p.Phase, p.FinishedAt)
			}
			if c.Status == "timeout" && p.Detail != "timeout" {
				t.Errorf("Detail = %q, want timeout", p.Detail)
			}
		})
	}
	if _, err := a.Poll(t.Context(), provider.Handle{ExternalID: "nope"}); !errors.Is(err, provider.ErrNotFound) {
		t.Errorf("Poll of an unknown build = %v, want ErrNotFound", err)
	}
}

func TestCM_CancelHandles208(t *testing.T) {
	f := newFake(t)
	a := f.adapter(t)
	h := mustDispatch(t, a, f.request())
	b := f.byID(h.ExternalID)

	if err := a.Cancel(t.Context(), h); err != nil { // 200
		t.Fatalf("Cancel (200): %v", err)
	}
	if b.cancels != 1 {
		t.Errorf("the vendor saw %d cancels, want 1", b.cancels)
	}
	if p := poll(t, a, h); p.Phase != provider.PhaseQueued {
		t.Errorf("a cancel request alone made the build %q: the hub polls to the vendor's terminal state", p.Phase)
	}
	f.setStatus(h.ExternalID, "canceled")
	if err := a.Cancel(t.Context(), h); err != nil { // 208: already finished
		t.Fatalf("Cancel (208): %v", err)
	}
	if p := poll(t, a, h); p.Phase != provider.PhaseCanceled {
		t.Errorf("Poll = %q, want canceled", p.Phase)
	}
	if err := a.Cancel(t.Context(), provider.Handle{ExternalID: "nope"}); !errors.Is(err, provider.ErrNotFound) {
		t.Errorf("Cancel of an unknown build = %v, want ErrNotFound", err)
	}
}

func TestCM_ReconcileExactlyOneElseUnknown(t *testing.T) {
	reconcile := func(f *fake, req provider.DispatchRequest) ([]provider.Handle, error) {
		return f.adapter(t).Reconcile(t.Context(), req)
	}
	ids := func(hs []provider.Handle) (out []string) {
		for _, h := range hs {
			out = append(out, h.ExternalID)
		}
		return out
	}

	t.Run("one candidate, others ignored", func(t *testing.T) {
		f := newFake(t)
		old := f.add("old", appID, workflow, "main")
		f.advance(10 * time.Minute)
		req := f.request()
		f.add("other-branch", appID, workflow, "feature")
		f.add("other-workflow", appID, "ciproxy-mac", "main")
		f.add("other-app", "app-2", workflow, "main")
		ours := f.add(req.AttemptID, appID, workflow, "main")
		hs, err := reconcile(f, req)
		if err != nil || len(hs) != 1 || hs[0].ExternalID != ours.id || hs[0].ExternalID == old.id {
			t.Fatalf("Reconcile = %v, %v; want only %s", ids(hs), err, ours.id)
		}
	})
	t.Run("the workflow named as fileWorkflowId", func(t *testing.T) {
		f := newFake(t)
		f.yamlIDs = true
		req := f.request()
		ours := f.add(req.AttemptID, appID, workflow, "main")
		if hs, err := reconcile(f, req); err != nil || len(hs) != 1 || hs[0].ExternalID != ours.id {
			t.Fatalf("Reconcile = %v, %v; want %s", ids(hs), err, ours.id)
		}
	})
	t.Run("several candidates are all returned: the hub makes the attempt unknown", func(t *testing.T) {
		f := newFake(t)
		req := f.request()
		f.add("a", appID, workflow, "main")
		f.add("b", appID, workflow, "main")
		if hs, err := reconcile(f, req); err != nil || len(hs) != 2 {
			t.Fatalf("Reconcile = %v, %v; want both", ids(hs), err)
		}
	})
	t.Run("none", func(t *testing.T) {
		f := newFake(t)
		if hs, err := reconcile(f, f.request()); err != nil || len(hs) != 0 {
			t.Fatalf("Reconcile = %v, %v; want nothing", ids(hs), err)
		}
	})
	t.Run("a build of the window that names no workflow is unsupported", func(t *testing.T) {
		f := newFake(t)
		req := f.request()
		f.add("x", appID, "", "main")
		if _, err := reconcile(f, req); !errors.Is(err, provider.ErrUnsupported) {
			t.Fatalf("Reconcile = %v, want ErrUnsupported", err)
		}
	})
	t.Run("an API that cannot list builds is unsupported", func(t *testing.T) {
		f := newFake(t)
		f.listStatus = 404
		if _, err := reconcile(f, f.request()); !errors.Is(err, provider.ErrUnsupported) {
			t.Fatalf("Reconcile = %v, want ErrUnsupported", err)
		}
	})
	t.Run("a server error is not unsupported", func(t *testing.T) {
		f := newFake(t)
		f.listStatus = 503
		_, err := reconcile(f, f.request())
		var pe *provider.Error
		if errors.Is(err, provider.ErrUnsupported) || !errors.As(err, &pe) || pe.Class != provider.ClassTransient {
			t.Fatalf("Reconcile = %v, want a transient provider error", err)
		}
	})
}

func TestCM_DispatchRefusals(t *testing.T) {
	f := newFake(t)
	a := f.adapter(t)
	for name, mutate := range map[string]func(*provider.DispatchRequest){
		"unknown project":  func(r *provider.DispatchRequest) { r.Project = "example-org/other" },
		"unmapped os/arch": func(r *provider.DispatchRequest) { r.Platform = provider.Platform{OS: "windows", Arch: "amd64"} },
		"no branch":        func(r *provider.DispatchRequest) { r.Ref = "" },
	} {
		req := f.request()
		mutate(&req)
		_, err := a.Dispatch(t.Context(), req)
		var pe *provider.Error
		if !errors.As(err, &pe) || pe.Class != provider.ClassInvalid || !pe.Definite {
			t.Errorf("%s: Dispatch = %v, want a definite invalid error", name, err)
		}
	}
	if len(f.builds) != 0 {
		t.Errorf("a refused dispatch created %d builds", len(f.builds))
	}
	// A wrong token is auth, and the error text never holds it.
	bad, err := codemagic.New(f.entry(), codemagic.Options{BaseURL: f.api.URL, Resolve: func(string) (string, error) { return "wrong-token-value", nil }})
	if err != nil {
		t.Fatal(err)
	}
	_, err = bad.Dispatch(t.Context(), f.request())
	var pe *provider.Error
	if !errors.As(err, &pe) || pe.Class != provider.ClassAuth || strings.Contains(err.Error(), "wrong-token-value") {
		t.Errorf("Dispatch with a bad token = %v, want an auth error without the token", err)
	}
	if _, err := codemagic.New(f.entry(), codemagic.Options{}); err == nil {
		t.Error("New without Resolve succeeded")
	}
}

func TestCM_Probe(t *testing.T) {
	f := newFake(t)
	st, err := f.adapter(t).Probe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := []provider.Platform{{OS: "darwin", Arch: "arm64"}, {OS: "linux", Arch: "amd64"}}
	if !reflect.DeepEqual(st.Platforms, want) || len(st.Detail) != 1 {
		t.Errorf("Probe = %+v, want platforms %v and one detail line", st, want)
	}
	entry := f.entry()
	entry.Projects[project] = config.ProviderProject{AppID: "missing-app", Workflows: map[string]string{"linux/amd64": workflow}}
	a, err := codemagic.New(entry, codemagic.Options{BaseURL: f.api.URL, Resolve: func(string) (string, error) { return testToken, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Probe(t.Context()); err == nil || !strings.Contains(err.Error(), "missing-app") {
		t.Errorf("Probe of an unknown app = %v, want an error naming it", err)
	}
}

func TestCM_Conformance(t *testing.T) {
	f := newFake(t)
	providertest.Run(t, providertest.Harness{
		New:     func() provider.Provider { return f.adapter(t) },
		Request: f.request,
		DropNextDispatchReply: func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.dropNext = true
		},
		Finish: func(phase provider.Phase) {
			status := map[provider.Phase]string{provider.PhasePassed: "finished", provider.PhaseFailed: "failed", provider.PhaseCanceled: "canceled"}[phase]
			f.mu.Lock()
			attempt := f.attempt
			f.mu.Unlock()
			f.setStatus(f.buildOf(attempt).id, status)
		},
		FailNextDownloads: func(n int) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.failLogs, f.failArts = n, n
		},
		Builds: func() int {
			f.mu.Lock()
			defer f.mu.Unlock()
			n := 0
			for _, b := range f.builds {
				if b.attempt == f.attempt {
					n++
				}
			}
			return n
		},
		Advance: f.advance,
	})
}
