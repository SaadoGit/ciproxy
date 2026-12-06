//go:build e2e

package security

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// twoJobs is a manifest of two independent jobs and a group of both. The
// test plays the workers, so the jobs never really run.
const twoJobs = `version: 1
project: example-app
jobs:
  a:
    artifacts: ["out/**"]
    run: ["echo a"]
  b:
    run: ["echo b"]
groups:
  both: [a, b]
`

const oneJob = `version: 1
project: example-app
jobs:
  a:
    artifacts: ["out/**"]
    run: ["echo a"]
`

// leaseRoute is one worker lease route, with a request that would succeed for
// the lease's own worker in its current session.
type leaseRoute struct {
	method, path string
	body         []byte
}

func leaseRoutes(lease string) []leaseRoute {
	result, _ := json.Marshal(wire.Result{V: wire.ResultVersion, Attempt: lease, Job: "a",
		Outcome: wire.OutcomePassed, Artifacts: wire.ArtifactsComplete})
	return []leaseRoute{
		{"GET", "/v1/leases/" + lease + "/bundle", nil},
		{"POST", "/v1/leases/" + lease + "/logs?offset=0", []byte("refused bytes\n")},
		{"PUT", "/v1/leases/" + lease + "/artifacts/out/refused.txt", []byte("refused")},
		{"POST", "/v1/leases/" + lease + "/result", result},
	}
}

// TestAuthz_Matrix is claims A1–A5 of docs/security.md: every client route
// refuses a request without the client token, and every worker route refuses
// anything but the lease's own worker in its current session, with the
// documented code; /healthz is open. Refused requests change nothing: the
// same lease then accepts its first log byte at offset 0, holds only the
// artifact its owner uploaded, and finalizes once.
func TestAuthz_Matrix(t *testing.T) {
	h := startHub(t, hubOpts{workers: []workerDef{{"local", "local", 100}, {"spare", "local", 50}}})
	g := newRepo(t, twoJobs)
	wl, ws := h.fakeWorker("local"), h.fakeWorker("spare")
	wl.hello()
	ws.hello()
	runID := h.submit(g, "both")
	la := wl.waitAssign(30 * time.Second)
	sa := ws.waitAssign(30 * time.Second)
	if la.LeaseID == sa.LeaseID {
		t.Fatal("both workers hold the same lease")
	}
	wrong := randHex(t, 16)

	t.Run("healthz is open", func(t *testing.T) {
		st, body := call(t, "GET", h.url+"/healthz", "", "", nil)
		if st != http.StatusOK || strings.TrimSpace(string(body)) != "ok" {
			t.Fatalf("/healthz without a token = %d %q, want 200 ok", st, body)
		}
	})

	t.Run("client routes", func(t *testing.T) {
		usage, _ := json.Marshal(wire.UsageAdjust{UsedMin: 1})
		submit, _ := json.Marshal(wire.SubmitRequest{SubmissionID: "refused-submission", Project: "example-app",
			Commit: strings.Repeat("0", 40), Branch: "main", Target: "a"})
		routes := []leaseRoute{
			{"POST", "/v1/runs", submit},
			{"PUT", "/v1/runs/" + runID + "/bundle", []byte("not a bundle")},
			{"GET", "/v1/runs/" + runID, nil},
			{"GET", "/v1/runs/" + runID + "?wait=0", nil},
			{"POST", "/v1/runs/" + runID + "/cancel", nil},
			{"GET", "/v1/runs/" + runID + "/legs/a/log?offset=0", nil},
			{"GET", "/v1/runs/" + runID + "/legs/a/artifacts", nil},
			{"GET", "/v1/runs/" + runID + "/legs/a/artifacts/out/x.txt", nil},
			{"GET", "/v1/status", nil},
			{"POST", "/v1/providers/local/probe", nil},
			{"POST", "/v1/providers/local/usage", usage},
		}
		callers := []struct{ name, header string }{
			{"no token", ""},
			{"wrong token", "Bearer " + wrong},
			{"empty bearer", "Bearer "},
			{"client token without Bearer", h.client},
			{"client token as Basic", "Basic " + h.client},
			{"local worker token", "Bearer " + h.tokens["local"]},
			{"spare worker token", "Bearer " + h.tokens["spare"]},
		}
		for _, rt := range routes {
			for _, c := range callers {
				hdr := map[string]string{}
				if c.header != "" {
					hdr["Authorization"] = c.header
				}
				st, body := raw(t, h.addr, rt.method, rt.path, hdr, rt.body)
				if st != http.StatusUnauthorized || errCode(body) != wire.CodeUnauthorized {
					t.Errorf("%s %s with %s = %d %s, want 401 unauthorized", rt.method, rt.path, c.name, st, body)
				}
			}
		}
		// The refused cancel did nothing, and the client token itself works.
		if r := h.run(runID); r.State != wire.RunActive {
			t.Errorf("run is %s after refused requests, want active", r.State)
		}
		if st, body := call(t, "GET", h.url+"/v1/status", h.client, "", nil); st != http.StatusOK {
			t.Errorf("GET /v1/status with the client token = %d %s, want 200", st, body)
		}
	})

	t.Run("sync route", func(t *testing.T) {
		for _, c := range []struct{ name, token string }{{"no token", ""}, {"wrong token", wrong}, {"client token", h.client}} {
			st, body := call(t, "POST", h.url+"/v1/worker/sync", c.token, "", wl.request(wl.epoch, wl.boot))
			if st != http.StatusUnauthorized || errCode(body) != wire.CodeUnauthorized {
				t.Errorf("sync with %s = %d %s, want 401 unauthorized", c.name, st, body)
			}
		}
	})

	t.Run("lease routes", func(t *testing.T) {
		type caller struct {
			name, token, session string
			want                 int
			code                 wire.ErrorCode
		}
		for _, target := range []struct {
			name  string
			lease string
			owner *fakeWorker
			other *fakeWorker
		}{{"local's lease", la.LeaseID, wl, ws}, {"spare's lease", sa.LeaseID, ws, wl}} {
			callers := []caller{
				{"no token", "", target.owner.session(), 401, wire.CodeUnauthorized},
				{"wrong token", wrong, target.owner.session(), 401, wire.CodeUnauthorized},
				{"client token", h.client, target.owner.session(), 401, wire.CodeUnauthorized},
				{"another worker's token and its own session", target.other.token, target.other.session(), 409, wire.CodeStale},
				{"another worker's token and the owner's session", target.other.token, target.owner.session(), 409, wire.CodeStale},
				{"the owner's token, no session", target.owner.token, "", 409, wire.CodeStale},
				{"the owner's token, a session that is not current", target.owner.token, strconv.FormatInt(target.owner.epoch+1, 10), 409, wire.CodeStale},
				{"the owner's token, a session that is not a number", target.owner.token, "current", 409, wire.CodeStale},
			}
			for _, rt := range leaseRoutes(target.lease) {
				for _, c := range callers {
					st, body := call(t, rt.method, h.url+rt.path, c.token, c.session, rt.body)
					if st != c.want || errCode(body) != c.code {
						t.Errorf("%s %s (%s) with %s = %d %s, want %d %s", rt.method, rt.path, target.name, c.name, st, body, c.want, c.code)
					}
				}
			}
		}
	})

	t.Run("refused requests changed nothing", func(t *testing.T) {
		body := []byte("first accepted bytes\n")
		st, resp := call(t, "POST", h.url+"/v1/leases/"+la.LeaseID+"/logs?offset=0", wl.token, wl.session(), body)
		var ack wire.LogAck
		if st != http.StatusOK || json.Unmarshal(resp, &ack) != nil || ack.RawOffset > int64(len(body)) {
			t.Fatalf("the owner's first log post at offset 0 = %d %s, want 200 with an offset ≤ %d", st, resp, len(body))
		}
		st, resp = call(t, "PUT", h.url+"/v1/leases/"+la.LeaseID+"/artifacts/out/ok.txt", wl.token, wl.session(), []byte("ok"))
		if st != http.StatusNoContent {
			t.Fatalf("the owner's artifact upload = %d %s, want 204", st, resp)
		}
		if st, b := call(t, "GET", h.url+"/v1/leases/"+la.LeaseID+"/bundle", wl.token, wl.session(), nil); st != http.StatusOK || len(b) == 0 {
			t.Fatalf("the owner's bundle fetch = %d (%d bytes), want 200 with a bundle", st, len(b))
		}
		for _, l := range []struct {
			id string
			w  *fakeWorker
		}{{la.LeaseID, wl}, {sa.LeaseID, ws}} {
			rt := leaseRoutes(l.id)[3]
			if st, b := call(t, rt.method, h.url+rt.path, l.w.token, l.w.session(), rt.body); st != http.StatusOK {
				t.Fatalf("the owner's result for %s = %d %s, want 200", l.id, st, b)
			}
		}
		r := h.waitRun(runID, 30*time.Second)
		if r.State != wire.RunPassed {
			t.Fatalf("run = %s, want passed", r.State)
		}
		for _, l := range r.Legs {
			if len(l.Attempts) != 1 {
				t.Errorf("leg %s has %d attempts, want 1: a refused request ended or retried none", l.Job, len(l.Attempts))
			}
		}
		st, resp = call(t, "GET", h.url+"/v1/runs/"+runID+"/legs/a/artifacts", h.client, "", nil)
		var list wire.ArtifactList
		if st != http.StatusOK || json.Unmarshal(resp, &list) != nil {
			t.Fatalf("artifact list = %d %s", st, resp)
		}
		if len(list.Artifacts) != 1 || list.Artifacts[0].Path != "out/ok.txt" {
			t.Errorf("artifacts = %+v, want only out/ok.txt: a refused upload wrote a file", list.Artifacts)
		}
	})
}

// TestAuthz_StaleSessionAfterNewHello is claim A6: once a worker says hello
// with a newer boot ID, everything from the previous session is refused with
// 409 stale (sync, every lease route, the result), a hello from the older
// boot is refused with the current boot ID, the old session's lease ends
// lost, and it is never sent again.
func TestAuthz_StaleSessionAfterNewHello(t *testing.T) {
	h := startHub(t, hubOpts{})
	g := newRepo(t, oneJob)
	w := h.fakeWorker("local")
	w.hello()
	runID := h.submit(g, "a")
	la := w.waitAssign(30 * time.Second)
	old := *w // the previous session: same boot ID, same epoch

	w.hello() // a new boot
	if w.epoch <= old.epoch {
		t.Fatalf("new hello epoch %d, want > %d", w.epoch, old.epoch)
	}

	st, body := call(t, "POST", h.url+"/v1/worker/sync", old.token, "", old.request(old.epoch, old.boot))
	var eb wire.ErrorBody
	_ = json.Unmarshal(body, &eb)
	if st != http.StatusConflict || eb.Code != wire.CodeStale || eb.BootID != w.boot {
		t.Errorf("sync from the old session = %d %s, want 409 stale carrying the new boot ID", st, body)
	}
	for _, rt := range leaseRoutes(la.LeaseID) {
		st, body := call(t, rt.method, h.url+rt.path, old.token, old.session(), rt.body)
		if st != http.StatusConflict || errCode(body) != wire.CodeStale {
			t.Errorf("%s %s from the old session = %d %s, want 409 stale", rt.method, rt.path, st, body)
		}
	}
	st, body = call(t, "POST", h.url+"/v1/worker/sync", old.token, "", old.request(0, old.boot))
	eb = wire.ErrorBody{}
	_ = json.Unmarshal(body, &eb)
	if st != http.StatusConflict || eb.Code != wire.CodeStale || eb.BootID != w.boot {
		t.Errorf("hello from the older boot = %d %s, want 409 stale carrying the new boot ID", st, body)
	}

	r := h.run(runID)
	if len(r.Legs) != 1 || len(r.Legs[0].Attempts) == 0 || r.Legs[0].Attempts[0].State != wire.AttemptLost {
		t.Fatalf("after the new hello the first attempt = %+v, want lost", r.Legs)
	}
	// The retry may come to the new session; the old lease never does.
	next := w.waitAssign(30 * time.Second)
	if next.LeaseID == la.LeaseID {
		t.Errorf("the old session's lease %s was sent again to the new session", la.LeaseID)
	}
}

// TestHold_NeverPast25s is claim A8: the hub never holds a response longer
// than 25s (run view, log follow) and a worker sync at most 10s.
func TestHold_NeverPast25s(t *testing.T) {
	t.Parallel()
	h := startHub(t, hubOpts{})
	g := newRepo(t, oneJob)
	w := h.fakeWorker("local")
	w.hello()
	runID := h.submit(g, "a")
	w.waitAssign(30 * time.Second) // the leg is running and its log is empty
	version := h.run(runID).Version

	type held struct {
		name     string
		max, min time.Duration
		do       func() int
	}
	cases := []held{
		{"run view ?wait", wire.MaxHold, 15 * time.Second, func() int {
			st, _ := call(t, "GET", h.url+"/v1/runs/"+runID+"?wait="+strconv.FormatInt(version, 10), h.client, "", nil)
			return st
		}},
		{"log follow", wire.MaxHold, 15 * time.Second, func() int {
			st, _ := call(t, "GET", h.url+"/v1/runs/"+runID+"/legs/a/log?offset=0&follow=1", h.client, "", nil)
			return st
		}},
		{"worker sync", wire.SyncHold, 5 * time.Second, func() int {
			idle := *w
			idle.leases = nil // listing nothing renews nothing, so the run's version stays put
			st, _ := call(t, "POST", h.url+"/v1/worker/sync", w.token, "", idle.request(w.epoch, w.boot))
			return st
		}},
	}
	type outcome struct {
		took time.Duration
		st   int
	}
	res := make([]chan outcome, len(cases))
	for i, c := range cases {
		res[i] = make(chan outcome, 1)
		go func() {
			start := time.Now()
			st := c.do()
			res[i] <- outcome{time.Since(start), st}
		}()
	}
	for i, c := range cases {
		o := <-res[i]
		if o.st != http.StatusOK {
			t.Errorf("%s answered %d, want 200", c.name, o.st)
		}
		if o.took > c.max+2*time.Second {
			t.Errorf("%s was held %v, want at most %v", c.name, o.took, c.max)
		}
		if o.took < c.min {
			t.Errorf("%s answered after %v: it was not held, so the bound was not exercised", c.name, o.took)
		}
	}
}

// TestShutdown_HeldSyncAnswers503 is claim A9: a sync the hub cuts short
// because it is stopping is never an empty 200 (a worker would count it as a
// successful sync and move its self-fence deadline).
func TestShutdown_HeldSyncAnswers503(t *testing.T) {
	h := startHub(t, hubOpts{})
	w := h.fakeWorker("local")
	w.hello()
	type outcome struct {
		st  int
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		req, _ := http.NewRequest("POST", h.url+"/v1/worker/sync", strings.NewReader(string(w.request(w.epoch, w.boot))))
		req.Header.Set("Authorization", "Bearer "+w.token)
		resp, err := httpc.Do(req)
		if err != nil {
			done <- outcome{err: err}
			return
		}
		resp.Body.Close()
		done <- outcome{st: resp.StatusCode}
	}()
	time.Sleep(time.Second) // the sync is now held (nothing to send for up to 10s)
	h.proc.stop(20 * time.Second)
	o := <-done
	switch {
	case o.err != nil: // Windows has no graceful stop: the connection drops
		t.Logf("held sync ended with a transport error: %v", o.err)
	case o.st != http.StatusServiceUnavailable:
		t.Errorf("held sync during shutdown answered %d, want 503 (never a 200)", o.st)
	}
}
