//go:build e2e

package security

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// refusingProxy stands in for the network a hosted adapter would reach: every
// request (a CONNECT to the vendor's API) is recorded and refused, so the hub
// exercises its hosted credential path without leaving the machine.
type refusingProxy struct {
	url string
	mu  sync.Mutex
	got []string // "METHOD host" plus every header value
}

func newRefusingProxy(t *testing.T) *refusingProxy {
	t.Helper()
	p := &refusingProxy{}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p.url = "http://" + ln.Addr().String()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		line := r.Method + " " + r.Host
		for k, v := range r.Header {
			line += " " + k + "=" + strings.Join(v, ",")
		}
		p.got = append(p.got, line)
		p.mu.Unlock()
		http.Error(w, "refused by the test", http.StatusForbidden)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { _ = srv.Close() })
	return p
}

func (p *refusingProxy) seen() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.got, "\n")
}

// TestCredentials_AbsentEverywhere is claims C1–C6 and S1–S2. A real worker
// runs a deliberately careless job that prints its secret (raw, base64,
// URL-encoded), prints the client, worker and hosted tokens it read from
// files, and prints three of them split in halves across separate log posts.
// The hub also holds a hosted provider token, used by its start-up probe
// through a refusing proxy. Then no credential appears in any process's
// argv while the job runs, in the public log, in any output of the hub, the
// worker or the client, in any file of the hub's home (SQLite and its WAL
// included) other than the token files themselves, or in any file the
// worker keeps; the secret never leaves the worker in a log post; the job's
// environment holds its declared secret only, nothing of the worker's own
// environment, and no hub credential.
func TestCredentials_AbsentEverywhere(t *testing.T) {
	jobSecret, otherSecret := randHex(t, 16), randHex(t, 16)
	ghaToken, canary := randHex(t, 20), randHex(t, 16)
	px := newRefusingProxy(t)
	h := startHub(t, hubOpts{
		providers: `  - id: gha
    type: github-actions
    priority: 10
    token: env:SEC_GHA
    max_concurrent: 1
    projects: {example-app: {repo: example-org/example-app, workflow: ciproxy.yml, default_branch: main}}
    runners: {linux/amd64: ubuntu-24.04}
`,
		extra: "secrets:\n  JOB_SECRET: {source: env:SEC_JOB}\n  OTHER_SECRET: {source: env:SEC_OTHER}\n",
		hubEnv: []string{"SEC_JOB=" + jobSecret, "SEC_OTHER=" + otherSecret, "SEC_GHA=" + ghaToken,
			"HTTPS_PROXY=" + px.url, "HTTP_PROXY=" + px.url},
	})
	creds := map[string]string{"client token": h.client, "worker token": h.tokens["local"],
		"hosted token": ghaToken, "job secret": jobSecret, "undeclared secret": otherSecret}
	hubSecrets := map[string]string{"job secret": jobSecret, "undeclared secret": otherSecret}

	scratch := t.TempDir() // the files the careless job reads; the test's own, never scanned
	tok := func(name, v string) string {
		p := filepath.Join(scratch, name)
		writeFile(t, p, v+"\n", 0o600)
		return p
	}
	clientF, workerF, ghaF := tok("client", h.client), tok("worker", h.tokens["local"]), tok("gha", ghaToken)
	canaryF := tok("canary", canary)
	holdDir := filepath.Join(scratch, "hold")

	rec := newRecorder(t, h.addr)
	_, whome := h.startWorker("local", rec.url, "SECURITY_CANARY="+canary)

	steps := []string{
		toolLine("leakenv", "JOB_SECRET", "OTHER_SECRET", "SECURITY_CANARY"),
		toolLine("envscan", clientF, workerF, ghaF, canaryF),
		toolLine("leakfile", clientF, workerF, ghaF),
		toolLine("splitenv", "JOB_SECRET", "1800"),
		toolLine("split", clientF, "1800"),
		toolLine("split", ghaF, "1800"),
		toolLine("hold", holdDir),
	}
	var m strings.Builder
	m.WriteString("version: 1\nproject: example-app\njobs:\n  leak:\n    requires: {min_trust: local}\n    secrets: [JOB_SECRET]\n    run:\n")
	for _, s := range steps {
		fmt.Fprintf(&m, "      - %s\n", quoteYAML(s))
	}
	g := newRepo(t, m.String())
	submit := h.cli(g.dir, "run", "leak", "--detach")
	if submit.code != 0 {
		t.Fatalf("run --detach: exit %d\n%s", submit.code, submit.stderr)
	}
	mm := regexp.MustCompile(`run ([A-Za-z0-9_-]+) submitted`).FindStringSubmatch(submit.stderr)
	if mm == nil {
		t.Fatalf("no run ID in %q", submit.stderr)
	}
	runID := mm[1]

	deadline := time.Now().Add(90 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(holdDir, "held")); err == nil {
			break
		}
		r := h.run(runID)
		if r.State != wire.RunActive || time.Now().After(deadline) {
			view, _ := json.MarshalIndent(r, "", " ")
			_, log := call(t, "GET", h.url+"/v1/runs/"+runID+"/legs/leak/log?offset=0", h.client, "", nil)
			t.Fatalf("the job did not reach its hold; run:\n%s\nlog:\n%s", view, log)
		}
		time.Sleep(50 * time.Millisecond)
	}

	t.Run("argv while the job runs", func(t *testing.T) {
		args, err := processArgs()
		if err != nil {
			t.Fatalf("listing processes: %v", err)
		}
		if !strings.Contains(strings.Join(args, "\n"), toolArg) {
			t.Fatalf("the process listing does not show the running job; it proves nothing")
		}
		assertAbsent(t, "a process's argv", []byte(strings.Join(args, "\n")), creds)
	})
	t.Run("worker files while the job runs", func(t *testing.T) {
		for rel, b := range files(t, whome, func(rel string) bool { return rel == "secrets/worker.token" }) {
			assertAbsent(t, "worker file "+rel, b, hubSecrets) // the spool included
		}
	})
	t.Run("hub files while the job runs", func(t *testing.T) {
		for rel, b := range files(t, h.home, func(rel string) bool { return strings.HasPrefix(rel, "secrets/") }) {
			assertAbsent(t, "hub file "+rel, b, creds)
		}
	})

	writeFile(t, filepath.Join(holdDir, "release"), "", 0o644)
	r := h.waitRun(runID, 60*time.Second)
	if r.State != wire.RunPassed {
		t.Fatalf("run = %s, want passed (the job only prints)", r.State)
	}
	attach := h.cli(g.dir, "run", "--attach", runID)
	status := h.cli(g.dir, "status", runID, "--json")
	providers := h.cli(g.dir, "providers", "--json")
	st, publog := call(t, "GET", h.url+"/v1/runs/"+runID+"/legs/leak/log?offset=0", h.client, "", nil)
	if st != http.StatusOK {
		t.Fatalf("log = %d %s", st, publog)
	}

	t.Run("public log", func(t *testing.T) {
		assertAbsent(t, "the public log", publog, creds)
		log := string(publog)
		for _, want := range []string{"ENV JOB_SECRET=set", "RAW ***", "B64 ***",
			"ENV OTHER_SECRET=unset", "ENV SECURITY_CANARY=unset",
			"ENVSCAN 0=false", "ENVSCAN 1=false", "ENVSCAN 2=false", "ENVSCAN 3=false",
			"FILE ***", "FILE64 ***"} {
			if !strings.Contains(log, want) {
				t.Errorf("the public log lacks %q:\n%s", want, log)
			}
		}
		if n := strings.Count(log, "SPLIT *** END"); n != 3 {
			t.Errorf("the public log has %d fully masked split lines, want 3:\n%s", n, log)
		}
		for name, v := range map[string]string{"job secret": jobSecret, "client token": h.client, "hosted token": ghaToken} {
			if strings.Contains(log, v[:len(v)/2]) || strings.Contains(log, v[len(v)/2:]) {
				t.Errorf("the public log holds half of the %s", name)
			}
		}
	})
	t.Run("split across log posts", func(t *testing.T) {
		posts := rec.logPosts()
		for i, p := range posts {
			assertAbsent(t, fmt.Sprintf("worker log post %d", i), p, hubSecrets) // scrubbed at the worker's pipe
		}
		// The worker's pipe scrubber holds back trailing bytes that could
		// begin one of the job secret's forms, so the post during the pause
		// may end a character or two short of the first half: a post that
		// carries the token's first quarter but not its second half is one
		// the hub received in pieces.
		for name, v := range map[string]string{"client token": h.client, "hosted token": ghaToken} {
			head, rest := []byte("SPLIT "+v[:len(v)/4]), []byte(v[len(v)/2:])
			split := false
			for _, p := range posts {
				if bytes.Contains(p, head) && !bytes.Contains(p, rest) {
					split = true
				}
			}
			if !split {
				t.Errorf("no log post carried the first half of the %s without the rest: the split was not exercised", name)
			}
		}
	})
	t.Run("hosted credential path was used", func(t *testing.T) {
		if !strings.Contains(px.seen(), "api.github.com") {
			t.Errorf("the hub never tried the hosted API; the hosted token was not exercised (proxy saw %q)", px.seen())
		}
		assertAbsent(t, "requests to the proxy", []byte(px.seen()), creds)
		var ps []wire.ProviderStatus
		if err := json.Unmarshal([]byte(providers.stdout), &ps); err != nil {
			t.Fatalf("providers --json: %v\n%s", err, providers.stdout)
		}
		for _, p := range ps {
			if p.ID == "gha" && p.LastError == "" {
				t.Errorf("gha has no last_error after a refused probe: the error path was not exercised")
			}
		}
	})

	h.mu.Lock()
	workers := h.workers
	h.mu.Unlock()
	for _, w := range workers {
		w.stop(20 * time.Second)
	}
	h.proc.stop(20 * time.Second)

	t.Run("outputs", func(t *testing.T) {
		for name, out := range map[string]string{
			"hub stdout": h.proc.stdout.String(), "hub stderr": h.proc.stderr.String(),
			"worker stdout": workers[0].stdout.String(), "worker stderr": workers[0].stderr.String(),
			"run --detach": submit.stdout + submit.stderr, "run --attach": attach.stdout + attach.stderr,
			"status --json": status.stdout + status.stderr, "providers --json": providers.stdout + providers.stderr,
		} {
			assertAbsent(t, name, []byte(out), creds)
		}
		if !strings.Contains(attach.stdout+attach.stderr, "SPLIT *** END") {
			t.Errorf("run --attach did not stream the job's log; the check proves nothing:\n%s", attach.stdout+attach.stderr)
		}
	})
	t.Run("hub files after stop", func(t *testing.T) {
		all := files(t, h.home, func(rel string) bool { return strings.HasPrefix(rel, "secrets/") })
		if _, ok := all["ciproxy.db"]; !ok {
			t.Fatalf("no ciproxy.db in the hub home; the scan proves nothing")
		}
		for rel, b := range all {
			assertAbsent(t, "hub file "+rel, b, creds)
		}
	})
	t.Run("worker files after stop", func(t *testing.T) {
		// The job printed hub tokens the worker cannot know; its spool held
		// them (the hub redacts them) and is removed when the job ends.
		for rel, b := range files(t, whome, func(rel string) bool { return rel == "secrets/worker.token" }) {
			assertAbsent(t, "worker file "+rel, b, creds)
		}
	})
}

// TestSecret_ShortValueNeverReachesAJob is claim S3: a secret value under 6
// bytes cannot be redacted, so it is refused wherever it is resolved. A hub
// whose config already resolves to one refuses to start, naming the secret
// without its value. A file: secret that shrinks under 6 bytes after the hub
// started is refused when its job is dispatched: no assignment carries it,
// and the leg ends errored without the job running.
func TestSecret_ShortValueNeverReachesAJob(t *testing.T) {
	t.Run("at hub start", func(t *testing.T) {
		short := randHex(t, 3)[:5]
		h := launchHub(t, hubOpts{extra: "secrets:\n  SHORT: {source: env:SEC_SHORT}\n",
			hubEnv: []string{"SEC_SHORT=" + short}})
		waitFor(t, 20*time.Second, "the hub to refuse its config", h.proc.exited)
		stderr := h.proc.stderr.String()
		if h.proc.exitCode() == 0 || !strings.Contains(stderr, "secrets.SHORT") || !strings.Contains(stderr, "shorter than 6 bytes") {
			t.Fatalf("hub exit %d, stderr %q; want a refusal naming secrets.SHORT", h.proc.exitCode(), stderr)
		}
		if strings.Contains(stderr+h.proc.stdout.String(), short) {
			t.Fatalf("the hub's refusal echoes the secret's value")
		}
	})
	t.Run("shrunk after start", func(t *testing.T) {
		short := randHex(t, 3)[:5]
		// The leg's retry excludes the provider (class invalid), so the short
		// queue timeout is what ends it.
		h := startHub(t, hubOpts{extra: "routing: {queue_timeout: 3s}\nsecrets:\n  SHORT: {source: file:secrets/short.secret}\n",
			homeFiles: map[string]string{"secrets/short.secret": randHex(t, 16) + "\n"}})
		writeFile(t, filepath.Join(h.home, "secrets", "short.secret"), short+"\n", 0o600)
		g := newRepo(t, "version: 1\nproject: example-app\njobs:\n  a:\n    secrets: [SHORT]\n    run: [\"echo a\"]\n")
		w := h.fakeWorker("local")
		w.hello()
		runID := h.submit(g, "a")
		deadline := time.Now().Add(45 * time.Second)
		var r wire.Run
		for time.Now().Before(deadline) {
			reply := w.syncOnce()
			for _, a := range reply.Assign {
				t.Fatalf("lease %s was assigned with secrets %v: a 5-byte secret reached a worker", a.LeaseID, keys(a.Secrets))
			}
			if r = h.run(runID); r.State != wire.RunActive {
				break
			}
		}
		if r.State != wire.RunErrored || len(r.Legs) != 1 || r.Legs[0].State != wire.LegErrored {
			t.Fatalf("run = %s %+v, want errored with the leg errored", r.State, r.Legs)
		}
		for _, a := range r.Legs[0].Attempts {
			if a.State != wire.AttemptInfraError || !strings.Contains(a.ErrMsg, "SHORT") || strings.Contains(a.ErrMsg, short) {
				t.Errorf("attempt %s = %s %q, want infra_error naming SHORT without its value", a.ID, a.State, a.ErrMsg)
			}
		}
	})
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestSecret_MinTrustKeepsSecretOffLowerZone is claim Z1: a hub-held secret
// goes only to a zone its min_trust allows. With only a private-vm worker, a
// job declaring a local-only secret is never assigned (it ends errored
// no_provider), while a job without it runs there; no sync reply carries the
// secret.
func TestSecret_MinTrustKeepsSecretOffLowerZone(t *testing.T) {
	secret := randHex(t, 16)
	h := startHub(t, hubOpts{workers: []workerDef{{"local", "private-vm", 100}},
		extra:  "routing: {queue_timeout: 3s}\nsecrets:\n  LOCAL_ONLY: {source: env:SEC_LOCAL, min_trust: local}\n",
		hubEnv: []string{"SEC_LOCAL=" + secret}})
	g := newRepo(t, `version: 1
project: example-app
jobs:
  secretive:
    secrets: [LOCAL_ONLY]
    run: ["echo s"]
  plain:
    run: ["echo p"]
groups:
  both: [secretive, plain]
`)
	w := h.fakeWorker("local")
	w.hello()
	runID := h.submit(g, "both")
	var got []wire.Assignment
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		st, body := call(t, "POST", h.url+"/v1/worker/sync", w.token, "", w.request(w.epoch, w.boot))
		if st != http.StatusOK {
			t.Fatalf("sync = %d %s", st, body)
		}
		assertAbsent(t, "a sync reply to the private-vm worker", body, map[string]string{"local-only secret": secret})
		var reply wire.SyncResponse
		_ = json.Unmarshal(body, &reply)
		for _, a := range reply.Assign {
			got = append(got, a)
			w.leases = append(w.leases, wire.LeaseReport{ID: a.LeaseID, State: wire.LeaseRunning})
		}
		r := h.run(runID)
		var secretive wire.Leg
		for _, l := range r.Legs {
			if l.Job == "secretive" {
				secretive = l
			}
		}
		if secretive.State == wire.LegErrored && len(got) > 0 {
			break
		}
	}
	if len(got) != 1 || got[0].Job.Name != "plain" {
		names := []string{}
		for _, a := range got {
			names = append(names, a.Job.Name)
		}
		t.Fatalf("assignments to the private-vm worker = %v, want exactly [plain]", names)
	}
	for _, l := range h.run(runID).Legs {
		if l.Job == "secretive" && (l.State != wire.LegErrored || l.Reason != wire.ReasonNoProvider || len(l.Attempts) != 0) {
			t.Errorf("leg secretive = %s (%s) with %d attempts, want errored no_provider and none", l.State, l.Reason, len(l.Attempts))
		}
	}
}
