package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/gitx"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

func TestLease_StaleSessionResultRejected(t *testing.T) {
	e := newEnv(t, 5*time.Millisecond)
	old := e.worker(tokA, t0)
	old.hello()
	id := e.lease("r1", provA)
	old.acquire(id)
	wantStatus(t, old.postLog(id, 0, "partial output\n", false), http.StatusOK, "log of the live session")
	wantStatus(t, old.putArtifact(id, "out/early.txt", "early"), http.StatusNoContent, "artifact of the live session")

	// The worker restarts: a new boot, a new session; the old lease is lost
	// and the leg is queued for its retry.
	restarted := e.worker(tokA, t0.Add(time.Second))
	if h := restarted.hello(); h.Session != 2 {
		t.Fatalf("new boot session = %d, want 2", h.Session)
	}
	if a := e.attempt(id); a.Attempt.State != wire.AttemptLost || a.Leg.State != wire.LegQueued {
		t.Fatalf("after the new hello: attempt %s, leg %s; want lost, queued", a.Attempt.State, a.Leg.State)
	}
	before := e.state("r1", id)

	// Everything the dead session still sends is fenced and changes nothing.
	wantStatus(t, old.postLog(id, 15, "more\n", false), http.StatusConflict, "log of the old session")
	wantStatus(t, old.putArtifact(id, "out/late.txt", "late"), http.StatusConflict, "artifact of the old session")
	if got := e.state("r1", id); got != before {
		t.Fatalf("fenced log or artifact changed state:\n%s\n%s", before, got)
	}
	r := old.postResult(id, result(id, wire.OutcomePassed, 0))
	if r.status != http.StatusConflict || r.errBody(t).Code != wire.CodeStale {
		t.Fatalf("old session result = %d %s, want 409 stale", r.status, r.body)
	}
	d := e.attempt(id)
	if d.Attempt.State != wire.AttemptLost || d.Attempt.ExitCode != nil || d.Leg.State != wire.LegQueued ||
		!strings.Contains(d.Attempt.ErrMsg, "stale result") {
		t.Fatalf("after a stale result: %+v, leg %s", d.Attempt, d.Leg.State)
	}
	// The new session cannot finish a lease it never held either.
	wantStatus(t, restarted.postResult(id, result(id, wire.OutcomePassed, 0)), http.StatusConflict, "result from another session")
	if got := e.attempt(id); got.Attempt.State != wire.AttemptLost || got.Leg.State != wire.LegQueued {
		t.Fatalf("result from the new session changed the lost lease: %+v", got.Attempt)
	}
}

func TestLogs_AppendIsIdempotentByOffset(t *testing.T) {
	e := newEnv(t, 5*time.Millisecond)
	w := e.worker(tokA, t0)
	w.hello()
	id := e.lease("r1", provA)
	w.acquire(id)

	ackOf := func(r reply) int64 {
		t.Helper()
		if r.status == http.StatusOK {
			var a wire.LogAck
			ok(t, json.Unmarshal(r.body, &a))
			return a.RawOffset
		}
		b := r.errBody(t)
		if r.status != http.StatusConflict || b.Code != wire.CodeWrongOffset || b.RawOffset == nil {
			t.Fatalf("log answer %d %s, want 200 or 409 wrong_offset", r.status, r.body)
		}
		return *b.RawOffset
	}

	p1 := "step 1 ok\n"
	if ack := ackOf(w.postLog(id, 0, p1, false)); ack != int64(len(p1)) {
		t.Fatalf("first post ack %d", ack)
	}
	// A replay (lost ack), an offset inside the accepted bytes and one past
	// them: none writes, each answers the acknowledged offset.
	for _, at := range []int64{0, 3, int64(len(p1)) + 5} {
		r := w.postLog(id, at, p1, false)
		wantStatus(t, r, http.StatusConflict, "post at a wrong offset")
		if ack := ackOf(r); ack != int64(len(p1)) {
			t.Fatalf("post at %d acknowledged %d, want %d", at, ack, len(p1))
		}
	}
	if got := e.logFile(id); got != p1 {
		t.Fatalf("log after replays = %q", got)
	}

	// The hub redacts the job's secret and its own credentials again.
	p2 := "key=" + secretValue + " hub=" + hubCred + "\n"
	if ack := ackOf(w.postLog(id, int64(len(p1)), p2, false)); ack != int64(len(p1+p2)) {
		t.Fatalf("second post ack %d", ack)
	}
	// A chunk ending on a possible secret prefix: the hub withholds it.
	p3 := "tail " + secretValue[:6]
	at := int64(len(p1 + p2))
	ack := ackOf(w.postLog(id, at, p3, false))
	if ack != at+int64(len("tail ")) {
		t.Fatalf("held-back tail: ack %d, want %d", ack, at+5)
	}
	// The final post (complete=1) re-sends the rest and flushes it.
	total := int64(len(p1 + p2 + p3))
	if got := ackOf(w.postLog(id, ack, p3[ack-at:], true)); got != total {
		t.Fatalf("complete post ack %d, want %d", got, total)
	}
	want := p1 + "key=*** hub=***\n" + p3
	if got := e.logFile(id); got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
	// Replaying the complete post (its ack was lost) is acknowledged without a write.
	if got := ackOf(w.postLog(id, total, "", true)); got != total {
		t.Fatalf("replayed complete post ack %d", got)
	}
	if got := ackOf(w.postLog(id, ack, p3[ack-at:], true)); got != total {
		t.Fatalf("replay from the old offset ack %d", got)
	}

	wantStatus(t, w.postResult(id, result(id, wire.OutcomePassed, 0)), http.StatusOK, "result")
	a := e.attempt(id).Attempt
	if !a.LogComplete || a.RawInputOffset != total || a.PublicLogBytes != int64(len(want)) {
		t.Fatalf("cursors raw %d public %d complete %v; want %d %d true", a.RawInputOffset, a.PublicLogBytes, a.LogComplete, total, len(want))
	}
	wantStatus(t, w.postLog(id, total, "after the end\n", false), http.StatusConflict, "log after the result")
	if got := e.logFile(id); got != want {
		t.Fatalf("log changed after the result: %q", got)
	}
}

func TestLogs_ResultClosesLogWithoutCompletePost(t *testing.T) {
	e := newEnv(t, 5*time.Millisecond)
	w := e.worker(tokA, t0)
	w.hello()
	id := e.lease("r1", provA)
	w.acquire(id)
	// No log at all: the result still leaves an empty, complete log.
	wantStatus(t, w.postResult(id, result(id, wire.OutcomeFailed, 2)), http.StatusOK, "result")
	if a := e.attempt(id).Attempt; !a.LogComplete || a.PublicLogBytes != 0 {
		t.Fatalf("log not closed: %+v", a)
	}
	if _, err := os.Stat(filepath.Join(e.home, "logs", id+".log")); err != nil {
		t.Fatalf("no log file: %v", err)
	}
}

func TestAuthz_WorkerCannotTouchForeignLease(t *testing.T) {
	e := newEnv(t, 5*time.Millisecond)
	wa := e.worker(tokA, t0)
	wa.hello()
	wb := e.worker(tokB, t0)
	wb.hello()
	id := e.lease("r1", provA)
	wa.acquire(id)
	wantStatus(t, wa.postLog(id, 0, "own output\n", false), http.StatusOK, "own log")
	expiry := e.attempt(id).Attempt.LeaseExpiresAt
	before := e.state("r1", id)

	routes := []struct {
		method, path string
		body         []byte
	}{
		{http.MethodGet, "/v1/leases/" + id + "/bundle", nil},
		{http.MethodPost, "/v1/leases/" + id + "/logs?offset=11", []byte("injected\n")},
		{http.MethodPut, "/v1/leases/" + id + "/artifacts/out/x.txt", []byte("injected")},
		{http.MethodPost, "/v1/leases/" + id + "/result", mustJSON(t, result(id, wire.OutcomePassed, 0))},
	}
	url := e.http.URL
	for _, rt := range routes {
		what := rt.method + " " + rt.path
		// Another provider's token, with that worker's own current session.
		wantStatus(t, doRequest(t, rt.method, url+rt.path, rt.body, tokB, wb.session), http.StatusConflict, "foreign token: "+what)
		// No token, or a token no provider has.
		wantStatus(t, doRequest(t, rt.method, url+rt.path, rt.body, "", wa.session), http.StatusUnauthorized, "no token: "+what)
		wantStatus(t, doRequest(t, rt.method, url+rt.path, rt.body, "not-a-worker-token", wa.session), http.StatusUnauthorized, "bad token: "+what)
		// The right token with a wrong or missing session epoch.
		for _, s := range []int64{0, 2, -1} {
			wantStatus(t, doRequest(t, rt.method, url+rt.path, rt.body, tokA, s), http.StatusConflict, "wrong session: "+what)
		}
	}
	wantStatus(t, doRequest(t, http.MethodPost, url+"/v1/worker/sync", mustJSON(t, wa.syncReq(1, nil)), "", 0),
		http.StatusUnauthorized, "sync without a token")

	// The other worker's sync neither receives nor renews the lease.
	rep := wb.sync(running(id)...)
	if len(rep.Assign) != 0 || len(rep.Unknown) != 1 || rep.Unknown[0] != id {
		t.Fatalf("foreign sync = %+v, want only unknown [%s]", rep, id)
	}
	if got := e.attempt(id).Attempt.LeaseExpiresAt; !got.Equal(expiry) {
		t.Fatalf("foreign sync moved the lease expiry %v -> %v", expiry, got)
	}
	if got := e.state("r1", id); got != before {
		t.Fatalf("a rejected call changed state:\n%s\n%s", before, got)
	}
	// And the owner still holds it.
	wantStatus(t, wa.postLog(id, 11, "more\n", false), http.StatusOK, "own log after the attempts")
}

func TestWorker_ArtifactPathTraversalRejected(t *testing.T) {
	e := newEnv(t, 5*time.Millisecond)
	w := e.worker(tokA, t0)
	w.hello()
	id := e.lease("r1", provA)
	w.acquire(id)
	wantStatus(t, w.putArtifact(id, "out/ok.txt", "fine"), http.StatusNoContent, "a clean path")

	outside := t.TempDir()
	symlink := os.Symlink(outside, filepath.Join(e.home, "artifacts", id, "link")) == nil

	raw := []string{
		"../escape.txt",
		"%2E%2E/escape.txt",
		"..%2Fescape.txt",
		"a/../../escape.txt",
		"a%2F..%2F..%2F..%2Fescape.txt",
		"%2F..%2Fescape.txt",
		"%2Ftmp%2Fescape.txt",
		"..%5Cescape.txt",
		"C:%2Fescape.txt",
		"./escape.txt",
		"a//escape.txt",
		"escape.txt%00",
		wire.ResultFile,
	}
	if symlink {
		raw = append(raw, "link/escape.txt")
	} else {
		t.Log("symlinks unavailable here: the symlink case is not run")
	}
	for _, p := range raw {
		r := doRequest(t, http.MethodPut, e.http.URL+"/v1/leases/"+id+"/artifacts/"+p, []byte("escaped"), tokA, w.session)
		if r.status >= 200 && r.status < 300 {
			t.Errorf("PUT %q accepted with %d", p, r.status)
		}
	}
	for _, root := range []string{e.home, outside} {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Name() == "escape.txt" || (d.Name() == wire.ResultFile && !d.IsDir()) {
				t.Errorf("a rejected upload was written: %s", p)
			}
			return nil
		})
		ok(t, err)
	}
	arts, err := e.files.ListArtifacts(id)
	ok(t, err)
	if len(arts) != 1 || arts[0].Path != "out/ok.txt" {
		t.Fatalf("artifacts = %+v, want only out/ok.txt", arts)
	}
}

func TestResult_OutcomeMapping(t *testing.T) {
	other := strings.Repeat("f", 40)
	cases := []struct {
		name      string
		res       func(id string) wire.Result
		cancel    func(e *env, id string)
		state     wire.AttemptState
		exit      *int
		class     wire.ErrClass
		leg       wire.LegState
		legReason wire.LegReason
		phase     provider.Phase
	}{
		{name: "Passed", res: func(id string) wire.Result { return result(id, wire.OutcomePassed, 0) },
			state: wire.AttemptPassed, exit: intp(0), leg: wire.LegPassed, phase: provider.PhasePassed},
		{name: "FailedExit86IsOrdinary", res: func(id string) wire.Result { return result(id, wire.OutcomeFailed, 86) },
			state: wire.AttemptFailed, exit: intp(86), leg: wire.LegFailed, phase: provider.PhaseFailed},
		{name: "TimeoutWithoutCode", res: func(id string) wire.Result { return result(id, wire.OutcomeTimeout, 0) },
			state: wire.AttemptFailed, exit: intp(1), leg: wire.LegFailed, phase: provider.PhaseFailed},
		{name: "SHAMismatch", res: func(id string) wire.Result { return result(id, wire.OutcomeSHAMismatch, 86) },
			state: wire.AttemptInfraError, class: wire.ErrClassSourceMismatch, leg: wire.LegQueued, phase: provider.PhaseInfraError},
		{name: "PassedOnAnotherCommit", res: func(id string) wire.Result {
			r := result(id, wire.OutcomePassed, 0)
			r.ObservedSHA = other
			return r
		}, state: wire.AttemptInfraError, class: wire.ErrClassSourceMismatch, leg: wire.LegQueued, phase: provider.PhaseInfraError},
		{name: "KilledByTimeoutBackstop", res: func(id string) wire.Result { return result(id, wire.OutcomeFailed, 137) },
			cancel: func(e *env, id string) { ok(e.t, e.db.RequestAttemptCancel(context.Background(), id, e.clk.Now())) },
			state:  wire.AttemptCanceled, exit: intp(137), leg: wire.LegFailed, legReason: wire.ReasonTimeout, phase: provider.PhaseCanceled},
		{name: "KilledByUserCancel", res: func(id string) wire.Result { return result(id, wire.OutcomeFailed, 143) },
			cancel: func(e *env, id string) {
				ok(e.t, e.db.RequestCancel(context.Background(), e.attempt(id).Run.ID, wire.CancelUser, e.clk.Now()))
			},
			state: wire.AttemptCanceled, exit: intp(143), leg: wire.LegCanceled, legReason: wire.ReasonUser, phase: provider.PhaseCanceled},
		{name: "CancelLostTheRace", res: func(id string) wire.Result { return result(id, wire.OutcomePassed, 0) },
			cancel: func(e *env, id string) { ok(e.t, e.db.RequestAttemptCancel(context.Background(), id, e.clk.Now())) },
			state:  wire.AttemptPassed, exit: intp(0), leg: wire.LegPassed, phase: provider.PhasePassed},
	}
	e := newEnv(t, 5*time.Millisecond)
	w := e.worker(tokA, t0)
	w.hello()
	p := e.adapter(provA)
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			run := "m" + string(rune('a'+i))
			id := e.lease(run, provA)
			w.acquire(id)
			if c.cancel != nil {
				c.cancel(e, id)
				if rep := w.sync(running(id)...); len(rep.Cancel) != 1 || rep.Cancel[0] != id {
					t.Fatalf("cancel not in the sync reply: %+v", rep)
				}
			}
			e.clk.Advance(time.Minute)
			wantStatus(t, w.postResult(id, c.res(id)), http.StatusOK, "result")
			d := e.attempt(id)
			a := d.Attempt
			if a.State != c.state || a.ErrClass != c.class || !sameInt(a.ExitCode, c.exit) {
				t.Fatalf("attempt = state %s class %q exit %v; want %s %q %v", a.State, a.ErrClass, deref(a.ExitCode), c.state, c.class, deref(c.exit))
			}
			if d.Leg.State != c.leg || d.Leg.Reason != c.legReason {
				t.Fatalf("leg = %s (%s), want %s (%s)", d.Leg.State, d.Leg.Reason, c.leg, c.legReason)
			}
			if a.BilledMin != 0 || !a.LogComplete || a.ArtifactsState != wire.ArtifactsComplete || !a.FinishedAt.Equal(sec(e.clk.Now())) {
				t.Fatalf("attempt bookkeeping = %+v", a)
			}
			_, hit, err := e.db.LookupCache(t.Context(), "example-app", jobName, "hash-"+run, e.clk.Now())
			ok(t, err)
			if hit != (c.leg == wire.LegPassed) {
				t.Fatalf("cache entry = %v, want %v", hit, c.leg == wire.LegPassed)
			}
			pr, err := p.Poll(t.Context(), provider.Handle{ExternalID: id})
			ok(t, err)
			if pr.Phase != c.phase || pr.FinishedAt.IsZero() || !sameInt(pr.ExitCode, c.exit) {
				t.Fatalf("Poll = %+v, want phase %s", pr, c.phase)
			}
		})
	}
}

func TestResult_RepeatIsIdempotent(t *testing.T) {
	e := newEnv(t, 5*time.Millisecond)
	w := e.worker(tokA, t0)
	w.hello()
	id := e.lease("r1", provA)
	w.acquire(id)
	wantStatus(t, w.postResult(id, result(id, wire.OutcomeFailed, 3)), http.StatusOK, "result")
	before := e.state("r1", id)
	// The reply was lost: the same session posts again, even a different body.
	e.clk.Advance(time.Minute)
	wantStatus(t, w.postResult(id, result(id, wire.OutcomeFailed, 3)), http.StatusOK, "repeated result")
	wantStatus(t, w.postResult(id, result(id, wire.OutcomePassed, 0)), http.StatusOK, "repeated, different result")
	if got := e.state("r1", id); got != before {
		t.Fatalf("a repeated result changed state:\n%s\n%s", before, got)
	}
	// Malformed results are refused before anything happens.
	bad := result(id, "exploded", 1)
	wantStatus(t, w.postResult(id, bad), http.StatusBadRequest, "unknown outcome")
}

func TestSecrets_OnlyInSyncReply(t *testing.T) {
	e := newEnv(t, 5*time.Millisecond)
	w := e.worker(tokA, t0)
	w.hello()
	id := e.lease("r1", provA)
	as := w.acquire(id)
	if as.Secrets[secretName] != secretValue {
		t.Fatalf("assignment secrets = %v", as.Secrets)
	}
	wantStatus(t, w.postLog(id, 0, "deploying with "+secretValue+"\n", true), http.StatusOK, "log")
	wantStatus(t, w.putArtifact(id, "out/report.txt", "report"), http.StatusNoContent, "artifact")
	wantStatus(t, w.postResult(id, result(id, wire.OutcomePassed, 0)), http.StatusOK, "result")
	p := e.adapter(provA)
	pr, err := p.Poll(t.Context(), provider.Handle{ExternalID: id})
	ok(t, err)
	st, err := p.Probe(t.Context())
	ok(t, err)
	seen, err := json.Marshal([]any{pr, st, p.Info()})
	ok(t, err)
	if bytes.Contains(seen, []byte(secretValue)) {
		t.Fatal("a secret reached a Progress, Status or Info")
	}

	// A resolver failure ends the attempt with the secret's name only.
	id3 := e.lease("r3", provA)
	w.acquire(id3)
	e.mu.Lock()
	e.secretErr[secretName] = true
	e.mu.Unlock()
	// Log bytes cannot be redacted without the job's secret: refused, not
	// stored unredacted. The result needs no secret and still lands.
	wantStatus(t, w.postLog(id3, 0, "output\n", false), http.StatusInternalServerError, "log without a resolvable secret")
	if got := e.logFile(id3); got != "" {
		t.Fatalf("log written without its redactor: %q", got)
	}
	wantStatus(t, w.postResult(id3, result(id3, wire.OutcomePassed, 0)), http.StatusOK, "result without a resolvable secret")
	if a := e.attempt(id3).Attempt; a.State != wire.AttemptPassed || !a.LogComplete {
		t.Fatalf("result blocked by the resolver: %+v", a)
	}
	// The 500 is logged with its route and class, never the resolver's text.
	logged := e.logs.String()
	if !strings.Contains(logged, `route="POST /v1/leases/{id}/logs"`) || !strings.Contains(logged, `class="secret resolution failed"`) {
		t.Fatalf("5xx not logged with route and class: %q", logged)
	}
	if strings.Contains(logged, "secret unavailable") || strings.Contains(logged, secretValue) {
		t.Fatalf("resolver text reached the log: %q", logged)
	}
	id2 := e.lease("r2", provA)
	if rep := w.sync(); len(rep.Assign) != 0 {
		t.Fatalf("assignment sent without its secret: %+v", rep)
	}
	d := e.attempt(id2)
	if d.Attempt.State != wire.AttemptInfraError || d.Attempt.ErrClass != wire.ErrClassInvalid ||
		!strings.Contains(d.Attempt.ErrMsg, secretName) || d.Leg.State != wire.LegQueued {
		t.Fatalf("unresolvable secret: attempt %+v, leg %s", d.Attempt, d.Leg.State)
	}

	// Nothing on disk holds the value: SQLite (with its WAL), logs, artifacts.
	ok(t, filepath.WalkDir(e.home, func(p string, de fs.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if bytes.Contains(b, []byte(secretValue)) || bytes.Contains(b, []byte(hubCred)) {
			t.Errorf("%s holds a secret value", p)
		}
		return nil
	}))
}

func TestLease_BundleServesPinnedCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := newEnv(t, 5*time.Millisecond)
	src := t.TempDir()
	git(t, src, "init", "-q")
	ok(t, os.WriteFile(filepath.Join(src, "README.md"), []byte("hello\n"), 0o600))
	git(t, src, "add", "README.md")
	git(t, src, "commit", "-q", "-m", "first")
	commit := strings.TrimSpace(git(t, src, "rev-parse", "HEAD"))

	ctx := context.Background()
	b, err := gitx.CreateBundle(ctx, src, commit, nil, t0)
	ok(t, err)
	defer b.Close()
	ok(t, gitx.VerifyAndPin(ctx, filepath.Join(e.home, "repos", "example-app.git"), b.Path, "rb", commit))

	w := e.worker(tokA, t0)
	w.hello()
	e.submitCommit("rb", commit, testJob())
	e.claim("rb", "a-rb", provA)
	w.acquire("a-rb")

	r := w.do(http.MethodGet, "/v1/leases/a-rb/bundle?have="+strings.Repeat("0", 40), nil, w.session)
	wantStatus(t, r, http.StatusOK, "bundle")
	path := filepath.Join(t.TempDir(), "lease.bundle")
	ok(t, os.WriteFile(path, r.body, 0o600))
	mirror := filepath.Join(t.TempDir(), "mirror.git")
	ok(t, gitx.FetchBundle(ctx, mirror, path))
	if got := strings.TrimSpace(git(t, mirror, "rev-parse", "refs/ciproxy/runs/rb")); got != commit {
		t.Fatalf("worker mirror has %s, want %s", got, commit)
	}
	wantStatus(t, w.do(http.MethodGet, "/v1/leases/a-rb/bundle", nil, w.session+1), http.StatusConflict, "bundle for a stale session")
	warmURL := "/v1/leases/a-rb/bundle?have=" + commit
	wantStatus(t, w.do(http.MethodGet, warmURL, nil, w.session+1), http.StatusConflict, "warm bundle for a stale session")
	warm := w.do(http.MethodGet, warmURL, nil, w.session)
	wantStatus(t, warm, http.StatusOK, "warm bundle")
	if len(warm.body) >= len(r.body) {
		t.Fatalf("warm bundle %d bytes, full %d", len(warm.body), len(r.body))
	}
	ok(t, os.WriteFile(path, warm.body, 0o600))
	ok(t, gitx.FetchBundle(ctx, mirror, path))
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=ciproxy-test", "GIT_AUTHOR_EMAIL=dev@example.com", "GIT_AUTHOR_DATE=2026-01-01T00:00:00Z",
		"GIT_COMMITTER_NAME=ciproxy-test", "GIT_COMMITTER_EMAIL=dev@example.com", "GIT_COMMITTER_DATE=2026-01-01T00:00:00Z")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	ok(t, err)
	return b
}

func intp(n int) *int { return &n }

func sameInt(a, b *int) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

func deref(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestResult_ArtifactsStateIsFailSafe(t *testing.T) {
	e := newEnv(t, 5*time.Millisecond)
	w := e.worker(tokA, t0)
	w.hello()
	for i, c := range []struct {
		name   string
		posted wire.ArtifactsState
		want   wire.ArtifactsState
	}{
		{"Incomplete", wire.ArtifactsIncomplete, wire.ArtifactsIncomplete},
		{"Absent", "", wire.ArtifactsIncomplete},
		{"Unknown", "mostly", wire.ArtifactsIncomplete},
		{"Complete", wire.ArtifactsComplete, wire.ArtifactsComplete},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := "f" + string(rune('a'+i))
			id := e.lease(run, provA)
			w.acquire(id)
			res := result(id, wire.OutcomePassed, 0)
			res.Artifacts = c.posted
			wantStatus(t, w.postResult(id, res), http.StatusOK, "result")
			a := e.attempt(id)
			if a.Attempt.State != wire.AttemptPassed || a.Leg.State != wire.LegPassed || a.Attempt.ArtifactsState != c.want {
				t.Fatalf("attempt %s artifacts %q, leg %s; want passed %q passed", a.Attempt.State, a.Attempt.ArtifactsState, a.Leg.State, c.want)
			}
			_, hit, err := e.db.LookupCache(t.Context(), "example-app", jobName, "hash-"+run, e.clk.Now())
			ok(t, err)
			if hit != (c.want == wire.ArtifactsComplete) {
				t.Fatalf("cache entry = %v with artifacts %q", hit, c.want)
			}
		})
	}
}

// gatedBody is a request body read by the server: the first read hands out
// part of the upload and reports it, the rest waits for the gate.
type gatedBody struct {
	first, rest string
	started     chan struct{}
	gate        chan struct{}
	step        int
}

func newGatedBody(first, rest string) *gatedBody {
	return &gatedBody{first: first, rest: rest, started: make(chan struct{}), gate: make(chan struct{})}
}

func (b *gatedBody) Read(p []byte) (int, error) {
	if b.step == 0 { // first read: part of the body, and report it
		b.step++
		close(b.started)
		n := copy(p, b.first)
		b.first = b.first[n:]
		return n, nil
	}
	if b.step == 1 { // the rest waits for the gate
		b.step++
		<-b.gate
	}
	if b.first == "" {
		b.first, b.rest = b.rest, ""
	}
	if b.first == "" {
		return 0, io.EOF
	}
	n := copy(p, b.first)
	b.first = b.first[n:]
	return n, nil
}

// serveGated runs one request through the handler from another goroutine
// and returns once the handler has read the first part of the body.
func serveGated(t *testing.T, e *env, method, path string, body *gatedBody, session int64) <-chan int {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	req.Header.Set("Authorization", "Bearer "+tokA)
	req.Header.Set(wire.HeaderSession, strconv.FormatInt(session, 10))
	rec := httptest.NewRecorder()
	handler := e.srv.Handler()
	done := async(func() int { handler.ServeHTTP(rec, req); return rec.Code })
	await(t, async(func() struct{} { <-body.started; return struct{}{} }), "request start")
	return done
}

func TestWorker_UploadRacingResultIsDiscarded(t *testing.T) {
	e := newEnv(t, 5*time.Millisecond)
	w := e.worker(tokA, t0)
	w.hello()
	id := e.lease("r1", provA)
	w.acquire(id)
	wantStatus(t, w.putArtifact(id, "out/early.txt", "early"), http.StatusNoContent, "upload before the result")

	// The upload passes the lease check and streams; the result lands meanwhile.
	body := newGatedBody("partial ", "rest")
	done := serveGated(t, e, http.MethodPut, "/v1/leases/"+id+"/artifacts/out/late.txt", body, w.session)
	wantStatus(t, w.postResult(id, result(id, wire.OutcomePassed, 0)), http.StatusOK, "result during the upload")
	close(body.gate)
	if code := await(t, done, "racing upload"); code != http.StatusConflict {
		t.Fatalf("upload that outlasted its lease = %d, want 409", code)
	}
	arts, err := e.files.ListArtifacts(id)
	ok(t, err)
	if len(arts) != 1 || arts[0].Path != "out/early.txt" {
		t.Fatalf("artifacts = %+v, want only out/early.txt", arts)
	}
}

// TestResult_MapsFromFreshSnapshot: a cancel requested while the result is in
// flight (after authorization) is seen by the outcome mapping.
func TestResult_MapsFromFreshSnapshot(t *testing.T) {
	e := newEnv(t, 5*time.Millisecond)
	w := e.worker(tokA, t0)
	w.hello()
	id := e.lease("r1", provA)
	w.acquire(id)
	raw := string(mustJSON(t, result(id, wire.OutcomeFailed, 137)))
	body := newGatedBody(raw[:10], raw[10:])
	done := serveGated(t, e, http.MethodPost, "/v1/leases/"+id+"/result", body, w.session)
	ok(t, e.db.RequestAttemptCancel(t.Context(), id, e.clk.Now()))
	close(body.gate)
	if code := await(t, done, "result"); code != http.StatusOK {
		t.Fatalf("result = %d", code)
	}
	if a := e.attempt(id); a.Attempt.State != wire.AttemptCanceled || a.Leg.Reason != wire.ReasonTimeout {
		t.Fatalf("attempt %s, leg %s (%s); want canceled, failed (timeout)", a.Attempt.State, a.Leg.State, a.Leg.Reason)
	}
}
