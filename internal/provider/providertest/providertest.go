// Package providertest is the conformance suite every provider adapter must
// pass (DESIGN §3, reconciliation §2): it is the single definition of "an
// adapter behaves". An adapter's own test builds a Harness over a fake of its
// vendor and calls Run.
//
// The suite checks the recovery rules the hub relies on (DESIGN §3.1, §3.3, I5):
// a lost dispatch reply is recoverable with Reconcile and creates exactly one
// build, a restarted hub finds that build again from persisted data alone,
// cancel is followed by polling until the vendor is terminal, and a failed log
// or artifact download is retried on the same handle without a second build.
package providertest

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/provider"
)

// Harness connects the suite to one adapter and the fake vendor behind it. The
// suite runs its subtests one after another, never in parallel.
//
// Request starts a new attempt: every call returns a request with a fresh
// AttemptID and a CreatedAt on the fake vendor's clock. The controls below act
// on the attempt of the latest Request call.
type Harness struct {
	// New returns a fresh adapter value over the same vendor state. Calling it
	// again simulates a hub restart: the new value knows nothing the old one
	// held in memory.
	New func() provider.Provider
	// Request returns the request of a new attempt.
	Request func() provider.DispatchRequest
	// DropNextDispatchReply makes the vendor create the build for the next
	// Dispatch call of the attempt and lose the reply to the caller.
	DropNextDispatchReply func()
	// Finish completes the attempt's build at the vendor in the given terminal
	// phase, now. It is authoritative: a Cancel that reached the vendor earlier
	// must not have made the build terminal before Finish is called.
	Finish func(phase provider.Phase)
	// FailNextDownloads makes the next n StreamLogs calls and the next n
	// FetchArtifacts calls on the attempt's build fail at the vendor.
	FailNextDownloads func(n int)
	// Builds returns the number of builds the vendor created for the attempt.
	Builds func() int
	// Advance moves the fake vendor's clock, and so the adapter's, forward.
	Advance func(d time.Duration)
}

// Run runs the conformance suite against the adapter behind h.
func Run(t *testing.T, h Harness) {
	t.Helper()
	if h.New == nil || h.Request == nil || h.DropNextDispatchReply == nil || h.Finish == nil ||
		h.FailNextDownloads == nil || h.Builds == nil || h.Advance == nil {
		t.Fatal("providertest: every Harness field must be set")
	}
	t.Run("InfoAndProbe", func(t *testing.T) { infoAndProbe(t, h) })
	t.Run("HappyPath", func(t *testing.T) { happyPath(t, h) })
	t.Run("HandleData", func(t *testing.T) { handleData(t, h) })
	t.Run("LostDispatchReply", func(t *testing.T) { lostDispatchReply(t, h) })
	t.Run("RestartMidDispatch", func(t *testing.T) { restartMidDispatch(t, h) })
	t.Run("ReconcileNeverCreates", func(t *testing.T) { reconcileNeverCreates(t, h) })
	t.Run("CancelThenTerminal", func(t *testing.T) { cancelThenTerminal(t, h) })
	t.Run("DownloadRetryLogs", func(t *testing.T) { downloadRetryLogs(t, h) })
	t.Run("DownloadRetryArtifacts", func(t *testing.T) { downloadRetryArtifacts(t, h) })
}

func infoAndProbe(t *testing.T, h Harness) {
	h.Request()
	p := h.New()
	info := p.Info()
	if info.ID == "" || info.Type == "" {
		t.Errorf("Info needs an ID and a Type, got %+v", info)
	}
	if info.Trust < provider.TrustHostedCI || info.Trust > provider.TrustLocal {
		t.Errorf("Info.Trust %d is not a known trust level", info.Trust)
	}
	if info.Ref < provider.RefNone || info.Ref > provider.RefOwnedTip {
		t.Errorf("Info.Ref %d is not a known RefNeed", info.Ref)
	}
	if info.Logs < provider.LogPush || info.Logs > provider.LogLive {
		t.Errorf("Info.Logs %d is not a known LogMode", info.Logs)
	}
	if !reflect.DeepEqual(info, p.Info()) {
		t.Error("Info is static but changed between two calls")
	}
	st, err := p.Probe(t.Context())
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if st.Load < 0 || st.Load > 1 {
		t.Errorf("Status.Load %v is outside 0..1", st.Load)
	}
	if n := h.Builds(); n != 0 {
		t.Errorf("Probe created %d builds", n)
	}
}

func happyPath(t *testing.T, h Harness) {
	for _, phase := range []provider.Phase{provider.PhasePassed, provider.PhaseFailed} {
		t.Run(string(phase), func(t *testing.T) {
			p, req, hd := dispatch(t, h)
			checkHandle(t, hd)
			checkProgress(t, mustPoll(t, p, hd))
			h.Finish(phase)
			pr := waitTerminal(t, h, p, hd)
			if pr.Phase != phase {
				t.Fatalf("terminal phase = %q, want %q", pr.Phase, phase)
			}
			if pr.ObservedCommit != "" && pr.ObservedCommit != req.Commit {
				t.Errorf("ObservedCommit = %q, want %q", pr.ObservedCommit, req.Commit)
			}
			if code := pr.ExitCode; code != nil && (*code == 0) != (phase == provider.PhasePassed) {
				t.Errorf("phase %q reported with exit code %d", phase, *code)
			}
			if again := mustPoll(t, p, hd); again.Phase != pr.Phase || !again.FinishedAt.Equal(pr.FinishedAt) {
				t.Errorf("Poll is not idempotent on a terminal build: %+v then %+v", pr, again)
			}
			wantBuilds(t, h, 1)
		})
	}
}

func handleData(t *testing.T, h Harness) {
	_, _, hd := dispatch(t, h)
	saved := checkHandle(t, hd)
	h.Finish(provider.PhasePassed)
	// A restarted hub polls the handle it read back from the database.
	if pr := waitTerminal(t, h, h.New(), saved); pr.Phase != provider.PhasePassed {
		t.Errorf("Poll through a persisted handle = %q, want passed", pr.Phase)
	}
}

func lostDispatchReply(t *testing.T, h Harness) {
	req, p := dropReply(t, h)
	// The hub reconciles in the same process, and again after a restart.
	hd := adopt(t, h, p, req)
	if again := adopt(t, h, h.New(), req); again.ExternalID != hd.ExternalID {
		t.Errorf("Reconcile on a fresh adapter found %q, the first found %q", again.ExternalID, hd.ExternalID)
	}
	checkHandle(t, hd)
	checkProgress(t, mustPoll(t, p, hd))
	h.Finish(provider.PhasePassed)
	waitTerminal(t, h, p, hd)
	wantBuilds(t, h, 1)
}

func restartMidDispatch(t *testing.T, h Harness) {
	req, _ := dropReply(t, h) // the hub dies before it sees the reply: the dispatching adapter is gone
	hd := adopt(t, h, h.New(), req)
	// What the hub persists is the handle as JSON, read back by a third adapter.
	saved := checkHandle(t, hd)
	h.Finish(provider.PhasePassed)
	if pr := waitTerminal(t, h, h.New(), saved); pr.Phase != provider.PhasePassed {
		t.Errorf("Poll after restart = %q, want passed", pr.Phase)
	}
	wantBuilds(t, h, 1)
}

func reconcileNeverCreates(t *testing.T, h Harness) {
	req := h.Request()
	p := h.New()
	hs, err := p.Reconcile(t.Context(), req)
	switch {
	case errors.Is(err, provider.ErrUnsupported):
	case err != nil:
		t.Fatalf("Reconcile before any dispatch: %v", err)
	case len(hs) != 0:
		t.Fatalf("Reconcile before any dispatch returned %d handles for an attempt never dispatched", len(hs))
	}
	wantBuilds(t, h, 0)
	hd, err := p.Dispatch(t.Context(), req)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if got := adopt(t, h, p, req); got.ExternalID != hd.ExternalID {
		t.Errorf("Reconcile found %q, Dispatch returned %q", got.ExternalID, hd.ExternalID)
	}
	wantBuilds(t, h, 1)
}

func cancelThenTerminal(t *testing.T, h Harness) {
	// Whatever the vendor decides, the hub keeps polling until it is terminal:
	// a cancel can lose the race to a build that finishes by itself.
	for _, phase := range []provider.Phase{provider.PhaseCanceled, provider.PhasePassed} {
		t.Run(string(phase), func(t *testing.T) {
			p, _, hd := dispatch(t, h)
			if err := p.Cancel(t.Context(), hd); err != nil && !errors.Is(err, provider.ErrUnsupported) {
				t.Fatalf("Cancel: %v", err)
			}
			checkProgress(t, mustPoll(t, p, hd)) // not terminal yet is fine; an error is not
			h.Finish(phase)
			if pr := waitTerminal(t, h, p, hd); pr.Phase != phase {
				t.Fatalf("terminal phase after Cancel = %q, want the vendor's %q", pr.Phase, phase)
			}
			wantBuilds(t, h, 1)
		})
	}
}

func downloadRetryLogs(t *testing.T, h Harness) {
	p, _, hd := dispatch(t, h)
	if p.Info().Logs == provider.LogPush {
		t.Skip("LogPush: the provider writes the attempt log itself and the hub never calls StreamLogs")
	}
	h.Finish(provider.PhasePassed)
	waitTerminal(t, h, p, hd)
	var want bytes.Buffer
	if err := p.StreamLogs(t.Context(), hd, &want); err != nil {
		t.Fatalf("StreamLogs: %v", err)
	}
	h.FailNextDownloads(2)
	for i := range 2 {
		if err := p.StreamLogs(t.Context(), hd, &bytes.Buffer{}); err == nil {
			t.Fatalf("StreamLogs %d succeeded while the vendor failed the download", i+1)
		}
	}
	var got bytes.Buffer
	if err := p.StreamLogs(t.Context(), hd, &got); err != nil {
		t.Fatalf("StreamLogs retry on the same handle: %v", err)
	}
	if !bytes.Equal(got.Bytes(), want.Bytes()) {
		t.Errorf("log after retry = %q, first read was %q", got.Bytes(), want.Bytes())
	}
	wantBuilds(t, h, 1)
}

func downloadRetryArtifacts(t *testing.T, h Harness) {
	p, _, hd := dispatch(t, h)
	h.Finish(provider.PhasePassed)
	waitTerminal(t, h, p, hd)
	want := fetch(t, p, hd)
	h.FailNextDownloads(2)
	for i := range 2 {
		if _, err := p.FetchArtifacts(t.Context(), hd, t.TempDir()); err == nil {
			t.Fatalf("FetchArtifacts %d succeeded while the vendor failed the download", i+1)
		}
	}
	if got := fetch(t, p, hd); !slices.Equal(got, want) {
		t.Errorf("artifacts after retry = %v, first fetch was %v", got, want)
	}
	wantBuilds(t, h, 1)
}

// dispatch starts a new attempt and dispatches it.
func dispatch(t *testing.T, h Harness) (provider.Provider, provider.DispatchRequest, provider.Handle) {
	t.Helper()
	req := h.Request()
	if req.AttemptID == "" {
		t.Fatal("Harness.Request returned an empty AttemptID")
	}
	p := h.New()
	hd, err := p.Dispatch(t.Context(), req)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if hd.ExternalID == "" {
		t.Fatal("Dispatch returned a handle without an ExternalID")
	}
	return p, req, hd
}

// dropReply dispatches a new attempt whose reply the vendor loses.
func dropReply(t *testing.T, h Harness) (provider.DispatchRequest, provider.Provider) {
	t.Helper()
	req := h.Request()
	p := h.New()
	h.DropNextDispatchReply()
	_, err := p.Dispatch(t.Context(), req)
	if err == nil {
		t.Fatal("Dispatch succeeded although the vendor lost its reply")
	}
	var pe *provider.Error
	if errors.As(err, &pe) && pe.Definite {
		t.Fatalf("Dispatch reported a Definite failure but the vendor created the build; the hub would never reconcile: %v", err)
	}
	wantBuilds(t, h, 1)
	return req, p
}

// adopt applies the hub's exactly-one rule to Reconcile. An adapter that cannot
// isolate one build says so with ErrUnsupported (the attempt becomes unknown by
// design); the build count is still checked, the rest of the test is skipped.
func adopt(t *testing.T, h Harness, p provider.Provider, req provider.DispatchRequest) provider.Handle {
	t.Helper()
	hs, err := p.Reconcile(t.Context(), req)
	wantBuilds(t, h, 1) // Reconcile never creates a build
	if errors.Is(err, provider.ErrUnsupported) {
		t.Skip("adapter returns ErrUnsupported from Reconcile: the attempt becomes unknown (DESIGN §3.3)")
	}
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(hs) != 1 {
		t.Fatalf("Reconcile returned %d handles, want exactly one", len(hs))
	}
	return hs[0]
}

func mustPoll(t *testing.T, p provider.Provider, hd provider.Handle) provider.Progress {
	t.Helper()
	pr, err := p.Poll(t.Context(), hd)
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	return pr
}

func terminal(p provider.Phase) bool {
	switch p {
	case provider.PhasePassed, provider.PhaseFailed, provider.PhaseCanceled, provider.PhaseInfraError:
		return true
	}
	return false
}

func checkProgress(t *testing.T, pr provider.Progress) {
	t.Helper()
	if !terminal(pr.Phase) && pr.Phase != provider.PhaseQueued && pr.Phase != provider.PhaseRunning {
		t.Errorf("Poll returned unknown phase %q", pr.Phase)
	}
	if terminal(pr.Phase) != !pr.FinishedAt.IsZero() {
		t.Errorf("phase %q with FinishedAt %v: FinishedAt is set exactly when the build is terminal", pr.Phase, pr.FinishedAt)
	}
}

// waitTerminal polls, advancing the clock between polls, until the build is terminal.
func waitTerminal(t *testing.T, h Harness, p provider.Provider, hd provider.Handle) provider.Progress {
	t.Helper()
	for range 20 {
		pr := mustPoll(t, p, hd)
		checkProgress(t, pr)
		if terminal(pr.Phase) {
			return pr
		}
		h.Advance(10 * time.Second)
	}
	t.Fatal("build is not terminal after Finish and 200s of fake time")
	return provider.Progress{}
}

func wantBuilds(t *testing.T, h Harness, want int) {
	t.Helper()
	if got := h.Builds(); got != want {
		t.Fatalf("vendor saw %d builds for the attempt, want %d", got, want)
	}
}

// fetch downloads the artifacts into a new directory and returns "name:size"
// lines, checking each file is on disk with that size and stays inside the directory.
func fetch(t *testing.T, p provider.Provider, hd provider.Handle) []string {
	t.Helper()
	dir := t.TempDir()
	arts, err := p.FetchArtifacts(t.Context(), hd, dir)
	if err != nil {
		t.Fatalf("FetchArtifacts: %v", err)
	}
	var lines []string
	for _, a := range arts {
		if !filepath.IsLocal(a.Name) {
			t.Fatalf("artifact name %q leaves the attempt directory", a.Name)
		}
		fi, err := os.Stat(filepath.Join(dir, a.Name))
		if err != nil {
			t.Fatalf("artifact %q reported but not on disk: %v", a.Name, err)
		}
		if fi.Size() != a.Size {
			t.Errorf("artifact %q: Size %d, file has %d bytes", a.Name, a.Size, fi.Size())
		}
		lines = append(lines, a.Name+":"+strconv.FormatInt(a.Size, 10))
	}
	slices.Sort(lines)
	return lines
}

// credentialWords are fragments a Handle.Data key must not contain: Data is
// persisted and never holds a credential or signed URL.
var credentialWords = []string{"token", "secret", "password", "passwd", "credential", "authorization", "apikey", "api_key", "bearer", "jwt", "cookie", "signature"}

// checkHandle round-trips the handle through JSON as the store does, checks
// what the contract says of its content, and returns the persisted copy.
func checkHandle(t *testing.T, hd provider.Handle) provider.Handle {
	t.Helper()
	raw, err := json.Marshal(hd)
	if err != nil {
		t.Fatalf("Handle does not marshal: %v", err)
	}
	var saved provider.Handle
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("Handle does not unmarshal: %v", err)
	}
	if saved.ExternalID != hd.ExternalID || saved.URL != hd.URL {
		t.Errorf("Handle changed in a JSON round trip: %+v -> %+v", hd, saved)
	}
	if len(hd.Data) > 0 {
		var before, after any
		if err := json.Unmarshal(hd.Data, &before); err != nil {
			t.Fatalf("Handle.Data is not valid JSON: %v", err)
		}
		if err := json.Unmarshal(saved.Data, &after); err != nil || !reflect.DeepEqual(before, after) {
			t.Errorf("Handle.Data changed in a JSON round trip: %s -> %s", hd.Data, saved.Data)
		}
		checkKeys(t, before)
	}
	if hd.URL != "" {
		u, err := url.Parse(hd.URL)
		if err != nil {
			t.Fatalf("Handle.URL is not a URL: %v", err)
		}
		if u.User != nil {
			t.Error("Handle.URL carries user info")
		}
		for k := range u.Query() {
			checkKeys(t, map[string]any{k: nil})
		}
	}
	return saved
}

func checkKeys(t *testing.T, v any) {
	t.Helper()
	switch v := v.(type) {
	case map[string]any:
		for k, val := range v {
			for _, w := range credentialWords {
				if strings.Contains(strings.ToLower(k), w) {
					t.Errorf("Handle.Data has a field named %q: Data is persisted and holds no credential", k)
				}
			}
			checkKeys(t, val)
		}
	case []any:
		for _, val := range v {
			checkKeys(t, val)
		}
	}
}
