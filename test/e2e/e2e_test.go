//go:build e2e

package e2e

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

func contains(t *testing.T, what, haystack, needle string) {
	t.Helper()
	if !strings.Contains(haystack, needle) {
		t.Errorf("%s does not contain %q\n%s", what, needle, haystack)
	}
}

func wantExit(t *testing.T, res result, want int) {
	t.Helper()
	if res.code != want {
		t.Fatalf("exit code = %d, want %d\nstdout: %s\nstderr: %s", res.code, want, res.stdout, res.stderr)
	}
}

func TestE2E_RunPassStreamsLogsAndFetchesArtifacts(t *testing.T) {
	t.Parallel()
	r := newRig(t, rigOpts{})
	r.startWorker()
	art := "artifact-" + randHex(t, 6)
	g := newRepo(t, manifestYAML(jobDef{Name: "build", Artifacts: []string{"out/**"}, Run: []string{
		toolLine("stamp", "4", "1500"), // four lines over 4.5s: the log must arrive while the job runs
		toolLine("write", "out/hello.txt", art),
		toolLine("write", "out/sub/deep.txt", "deep-"+art),
	}}), nil)

	var mu sync.Mutex
	var stamps []time.Time
	outDir := t.TempDir()
	c := r.start(g, func(line string, at time.Time) {
		if strings.HasPrefix(line, "TS ") {
			mu.Lock()
			stamps = append(stamps, at)
			mu.Unlock()
		}
	}, "run", "build", "--out", outDir)
	res := c.wait(t, 90*time.Second)
	wantExit(t, res, 0)

	mu.Lock()
	defer mu.Unlock()
	if len(stamps) != 4 {
		t.Fatalf("client printed %d log lines of the job, want 4\nstdout: %s", len(stamps), res.stdout)
	}
	if lead := c.exitAt.Sub(stamps[0]); lead < 2*time.Second {
		t.Errorf("the first log line reached the client only %v before the command ended: logs are not streamed while the job runs", lead)
	}
	for name, want := range map[string]string{"out/hello.txt": art, "out/sub/deep.txt": "deep-" + art} {
		got, err := os.ReadFile(filepath.Join(outDir, "build", filepath.FromSlash(name)))
		if err != nil {
			t.Errorf("artifact %s was not fetched into --out: %v", name, err)
		} else if string(got) != want {
			t.Errorf("artifact %s = %q, want %q", name, got, want)
		}
	}
}

func TestE2E_FailingJobExitCode(t *testing.T) {
	t.Parallel()
	r := newRig(t, rigOpts{})
	r.startWorker()
	g := newRepo(t, manifestYAML(jobDef{Name: "bad", Run: []string{toolLine("stamp", "1", "1"), "exit 3"}}), nil)

	res := r.run(g, "run", "bad", "--json")
	wantExit(t, res, 3) // a single job's own exit code is the run's
	out := parseRunJSON(t, res)
	if out.State != "failed" || out.ExitCode != 3 || len(out.Legs) != 1 {
		t.Fatalf("run --json = %+v, want state failed, exit_code 3, one leg", out)
	}
	leg := out.Legs[0]
	if leg.State != "failed" || leg.ExitCode == nil || *leg.ExitCode != 3 {
		t.Errorf("leg = %+v, want failed with exit_code 3", leg)
	}
	if leg.Attempts != 1 {
		t.Errorf("a failed job ran %d times: a real failure is never retried (§4.2)", leg.Attempts)
	}
	contains(t, "the job log (stderr with --json)", res.stderr, "TS ")
}

func TestE2E_SecondRunIsCached(t *testing.T) {
	t.Parallel()
	r := newRig(t, rigOpts{})
	r.startWorker()
	marks := r.holdDir()
	g := newRepo(t, manifestYAML(jobDef{Name: "unit", Run: []string{toolLine("marker", marks), toolLine("stamp", "1", "1")}}), nil)
	executions := func() int {
		entries, _ := os.ReadDir(marks)
		return len(entries)
	}

	wantExit(t, r.run(g, "run", "unit"), 0)
	if n := executions(); n != 1 {
		t.Fatalf("the job executed %d times after the first run, want 1", n)
	}

	res := r.run(g, "run", "unit", "--json")
	wantExit(t, res, 0)
	out := parseRunJSON(t, res)
	if len(out.Legs) != 1 || out.Legs[0].State != "passed" || out.Legs[0].Reason != "cached" || out.Legs[0].CachedFrom == "" {
		t.Fatalf("second run = %+v, want one leg passed with reason cached and cached_from set", out)
	}
	if n := executions(); n != 1 {
		t.Errorf("the cached run executed the job again: %d executions", n)
	}
	contains(t, "the cached run's log", res.stderr, "TS ") // a cached leg serves the log of the run it came from

	wantExit(t, r.run(g, "run", "unit", "--no-cache"), 0)
	if n := executions(); n != 2 {
		t.Errorf("--no-cache: %d executions, want 2", n)
	}
}

func TestE2E_DeclaredCacheStaysWarm(t *testing.T) {
	t.Parallel()
	r := newRig(t, rigOpts{})
	r.startWorker()
	g := newRepo(t, manifestYAML(jobDef{Name: "build", CacheKey: "e2e-warm-v1", CachePaths: []string{"warm-cache"},
		Run: []string{toolLine("cachecheck", "warm-cache", "build-out")}}), map[string]string{"notes.txt": "v1"})

	res := r.run(g, "run", "build")
	wantExit(t, res, 0)
	contains(t, "run 1 log", res.stdout, "CACHE=absent BUILD=absent")

	g.write("notes.txt", "v2")
	g.commit("change an input") // a new tree: no result-cache hit, the job really runs again
	res = r.run(g, "run", "build")
	wantExit(t, res, 0)
	contains(t, "run 2 log (declared cache kept, undeclared output cleaned)", res.stdout, "CACHE=present BUILD=absent")
}

func TestE2E_DirtySnapshotRuns(t *testing.T) {
	t.Parallel()
	r := newRig(t, rigOpts{})
	r.startWorker()
	g := newRepo(t, manifestYAML(jobDef{Name: "show", Run: []string{toolLine("cat", "message.txt", "extra.txt", "ignored.log")}}),
		map[string]string{"message.txt": "committed", ".gitignore": "*.log\n"})
	head := g.git("rev-parse", "HEAD")
	dirty, untracked, ignored := "dirty-"+randHex(t, 6), "untracked-"+randHex(t, 6), "ignored-"+randHex(t, 6)
	g.write("message.txt", dirty)
	g.write("extra.txt", untracked)
	g.write("ignored.log", ignored)
	statusBefore := g.git("status", "--porcelain")

	res := r.run(g, "run", "show")
	wantExit(t, res, 64)
	contains(t, "the refusal", res.stderr, "uncommitted")

	res = r.run(g, "run", "show", "--dirty")
	wantExit(t, res, 0)
	contains(t, "log of the snapshot run", res.stdout, "FILE message.txt: "+dirty)
	contains(t, "log of the snapshot run", res.stdout, "FILE extra.txt: "+untracked)
	contains(t, "log of the snapshot run", res.stdout, "FILE ignored.log: missing")
	if strings.Contains(res.stdout, ignored) {
		t.Error("an ignored file was part of the snapshot")
	}

	// The snapshot is made without touching the branch, the index or the tree.
	if got := g.git("rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD moved from %s to %s", head, got)
	}
	if got := g.git("status", "--porcelain"); got != statusBefore {
		t.Errorf("git status changed: %q -> %q", statusBefore, got)
	}
	if staged := g.git("diff", "--cached", "--name-only"); staged != "" {
		t.Errorf("the real index was written: %q staged", staged)
	}
}

func TestE2E_DetachThenAttach(t *testing.T) {
	t.Parallel()
	r := newRig(t, rigOpts{})
	r.startWorker()
	dir := r.holdDir()
	g := newRepo(t, manifestYAML(jobDef{Name: "slow", Run: []string{toolLine("hold", dir)}}), nil)

	res := r.run(g, "run", "slow", "--detach")
	wantExit(t, res, 0)
	id := strings.TrimSpace(res.stdout)
	if !regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`).MatchString(id) {
		t.Fatalf("--detach printed %q, want the run ID alone", res.stdout)
	}
	pid := waitHeld(t, dir)
	if !processAlive(pid) {
		t.Fatal("the job is not running although --detach returned")
	}
	if st := r.status(g, id); st.State != wire.RunActive {
		t.Fatalf("run state after --detach = %q, want active", st.State)
	}

	attach := r.start(g, nil, "run", "--attach", id)
	release(t, dir, 0)
	res = attach.wait(t, 60*time.Second)
	wantExit(t, res, 0)
	contains(t, "attached log", res.stdout, "held pid=")
	contains(t, "attached log", res.stdout, "released code=0")

	// A run that already ended can be attached again: the whole log, the same code.
	again := r.run(g, "run", "--attach", id)
	wantExit(t, again, 0)
	contains(t, "second attach log", again.stdout, "released code=0")
}

// R6-3: a run submitted with a title and a description reads them back from
// GET /v1/status (`status --json`), with the client that submitted it.
func TestE2E_RunTitleReadBackFromStatus(t *testing.T) {
	t.Parallel()
	r := newRig(t, rigOpts{})
	r.startWorker()
	g := newRepo(t, manifestYAML(jobDef{Name: "unit", Run: []string{toolLine("stamp", "1", "1")}}), nil)

	const title, desc = "e2e: check the run registry", "first line\nsecond line"
	res := r.run(g, "run", "unit", "--title", title, "--description", desc, "--json")
	wantExit(t, res, 0)
	id := parseRunJSON(t, res).RunID

	st := r.run(g, "status", "--json")
	wantExit(t, st, 0)
	var status wire.Status
	if err := json.Unmarshal([]byte(st.stdout), &status); err != nil {
		t.Fatalf("status --json: %v\n%s", err, st.stdout)
	}
	var found *wire.Run
	for i := range status.Runs {
		if status.Runs[i].ID == id {
			found = &status.Runs[i]
		}
	}
	if found == nil || found.Title != title || found.Description != desc || found.Client != "local" {
		t.Fatalf("GET /v1/status run %s = %+v, want title %q, description %q, client local", id, found, title, desc)
	}
	text := r.run(g, "status")
	wantExit(t, text, 0)
	contains(t, "status", text.stdout, title)
}

func TestE2E_KillWorkerMidJobRetriesOrErrors(t *testing.T) {
	t.Parallel()
	// With one worker the retry goes back to it once it is back: a lost
	// attempt is transient (R6-1), so §4.2 may reuse the only eligible
	// provider. A short queue_timeout makes a regression fail fast.
	t.Run("single_worker", func(t *testing.T) { killWorkerMidJob(t, false) })
	// With a spare provider the retry has somewhere to go and must pass.
	t.Run("with_spare_worker", func(t *testing.T) { killWorkerMidJob(t, true) })
}

func killWorkerMidJob(t *testing.T, spare bool) {
	r := newRig(t, rigOpts{extraConfig: "routing: {queue_timeout: 25s}", spare: spare})
	w1 := r.startWorker()
	if spare {
		r.startSpare()
	}
	dir := r.holdDir()
	g := newRepo(t, manifestYAML(jobDef{Name: "slow", Run: []string{toolLine("hold", dir)}}), nil)

	c := r.start(g, nil, "run", "slow", "--json")
	pid1 := waitHeld(t, dir)
	w1.kill() // kill -9: no graceful stop, no chance to kill the job's tree itself
	r.startWorker()
	waitFor(t, 40*time.Second, "the killed job's process to be gone (the new worker's sweep, §6.4)", func() bool { return !processAlive(pid1) })
	release(t, dir, 0) // the retry, if there is one, may now finish

	res := c.wait(t, 90*time.Second)
	out := parseRunJSON(t, res)
	if len(out.Legs) != 1 {
		t.Fatalf("run --json = %+v", out)
	}
	leg := out.Legs[0]
	run := r.status(g, out.RunID)
	var states []string
	passed := 0
	for _, a := range run.Legs[0].Attempts {
		states = append(states, string(a.State)+"@"+a.Provider)
		if a.State == wire.AttemptPassed {
			passed++
		}
	}
	t.Logf("run %s: state=%s leg=%s/%s exit=%d attempts=%v", out.RunID, out.State, leg.State, leg.Reason, res.code, states)

	if passed > 1 {
		t.Errorf("%d attempts passed: a job must never pass twice", passed)
	}
	if len(run.Legs[0].Attempts) == 0 || run.Legs[0].Attempts[0].State != wire.AttemptLost {
		t.Errorf("the attempt on the killed worker ended %v, want lost first", states)
	}
	switch leg.State {
	case "passed":
		wantExit(t, res, 0)
		if len(states) != 2 || passed != 1 {
			t.Errorf("passed after a retry should show lost then passed, got %v", states)
		}
		if !spare && (len(states) != 2 || states[0] != "lost@local" || states[1] != "passed@local") {
			t.Errorf("single worker: attempts %v, want [lost@local passed@local] (R6-1)", states)
		}
		if got := len(pidFiles(dir)); got != 2 {
			t.Errorf("the job ran %d times, want 2 (the killed one and the retry)", got)
		}
	case "errored":
		// R6-1: with a spare worker, or the same worker back, the retry must run.
		t.Errorf("errored/%s although an eligible provider was available for the retry (spare=%v)", leg.Reason, spare)
		switch leg.Reason {
		case "retries_exhausted", "outcome_unknown", "no_provider":
		default:
			t.Errorf("errored with reason %q, want a §4.2 reason", leg.Reason)
		}
		if res.code != 70 && res.code != 75 {
			t.Errorf("exit code %d for an errored leg, want 70 or 75", res.code)
		}
	default:
		t.Errorf("leg ended %s/%s, want passed on retry or errored", leg.State, leg.Reason)
	}
	if processAlive(pid1) {
		t.Errorf("the killed job's process %d is still alive", pid1)
	}
}

func TestE2E_InterruptCancelsRemoteProcess(t *testing.T) {
	t.Parallel()
	if !canInterrupt {
		t.Skip("a Ctrl-C cannot be delivered to one child process on Windows; the cancel path is covered by the client unit test and the hub's cancel by the other platforms' run of this test")
	}
	r := newRig(t, rigOpts{})
	r.startWorker()
	dir := r.holdDir()
	g := newRepo(t, manifestYAML(jobDef{Name: "slow", Run: []string{toolLine("hold", dir)}}), nil)

	c := r.start(g, nil, "run", "slow")
	pid := waitHeld(t, dir)
	waitFor(t, 10*time.Second, "the run ID on stderr", func() bool { return runIDFromStderr(c.stderr.String()) != "" })
	id := runIDFromStderr(c.stderr.String())
	if err := interrupt(c.cmd.Process); err != nil {
		t.Fatal(err)
	}
	res := c.wait(t, 30*time.Second)
	wantExit(t, res, 130)
	contains(t, "stderr", res.stderr, "canceled")

	if st := r.status(g, id); st.State != wire.RunCanceled {
		t.Errorf("run state after the interrupt = %q, want canceled", st.State)
	}
	waitFor(t, 30*time.Second, "the job's process on the worker to be gone", func() bool { return !processAlive(pid) })
}

func TestE2E_SecretNeverInLogArgvOrDB(t *testing.T) {
	t.Parallel()
	secret := "s3cr3t-" + randHex(t, 8)
	undeclared := "0th3r-" + randHex(t, 8)
	forms := []string{secret, base64.StdEncoding.EncodeToString([]byte(secret)), url.QueryEscape(secret)}
	r := newRig(t, rigOpts{
		extraConfig: "secrets:\n" +
			"  E2E_SECRET: {source: \"env:E2E_SECRET_SRC\", min_trust: local}\n" +
			"  E2E_UNDECLARED: {source: \"env:E2E_UNDECLARED_SRC\", min_trust: local}\n",
		hubEnv: []string{"E2E_SECRET_SRC=" + secret, "E2E_UNDECLARED_SRC=" + undeclared},
	})
	w := r.startWorker()
	dir := r.holdDir()
	g := newRepo(t, manifestYAML(jobDef{Name: "deploy", Secrets: []string{"E2E_SECRET"},
		Run: []string{toolLine("secret", "E2E_SECRET", "E2E_UNDECLARED", dir)}}), nil)

	c := r.start(g, nil, "run", "deploy")
	waitHeld(t, dir)
	// While the job runs: no process on the machine carries the secret in its
	// command line, and the listing demonstrably shows the job's own.
	sawJob := false
	for range 20 {
		lines, err := processArgs()
		if err != nil {
			t.Fatalf("listing processes: %v", err)
		}
		for _, l := range lines {
			for _, f := range forms {
				if strings.Contains(l, f) {
					t.Fatalf("a process command line carries the secret (%d bytes of %q): %q", len(f), f[:3]+"...", redact(l, forms))
				}
			}
			if strings.Contains(l, toolArg+" secret") {
				sawJob = true
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !sawJob {
		t.Error("the process listing never showed the job: the argv check proved nothing")
	}
	release(t, dir, 0)
	res := c.wait(t, 60*time.Second)
	wantExit(t, res, 0)

	// The job saw the declared secret (its hash matches) and not the other one.
	contains(t, "log", res.stdout, fmt.Sprintf("SEEN len=%d sha256=%s", len(secret), sha256Hex(secret)))
	contains(t, "log", res.stdout, "UNDECLARED=unset")
	// ...and printed it, and the copies, which scrubbing replaced.
	contains(t, "log", res.stdout, "ECHO value=***")
	contains(t, "log", res.stdout, "B64 ***")
	assertNone(t, "client stdout", res.stdout, forms)
	assertNone(t, "client stderr", res.stderr, forms)
	assertNone(t, "hub stderr", r.hub.stderr.String()+r.hub.stdout.String(), forms)
	assertNone(t, "worker output", w.stderr.String()+w.stdout.String(), forms)

	// Disk, hub and worker, with the hub still holding its database open (the
	// WAL has content), then again after both stopped cleanly.
	scan := func(when string) {
		for name, root := range map[string]string{"hub home": r.home, "worker home": r.workerHome} {
			n := scanTree(t, root, forms, when+": "+name)
			if n < 5 {
				t.Errorf("%s: only %d files under %s: the scan looked at nothing", when, n, name)
			}
		}
	}
	scan("hub running")
	w.stop(20 * time.Second)
	r.hub.stop(20 * time.Second)
	scan("after stop")

	// Positive controls: what was scanned really held the job's output.
	db, err := os.Stat(filepath.Join(r.home, "ciproxy.db"))
	if err != nil || db.Size() == 0 {
		t.Errorf("the hub database is missing or empty: %v", err)
	}
	logs, _ := filepath.Glob(filepath.Join(r.home, "logs", "*.log"))
	if len(logs) != 1 {
		t.Fatalf("hub logs = %v, want one attempt log", logs)
	}
	b, _ := os.ReadFile(logs[0])
	contains(t, "the hub's stored log", string(b), "ECHO value=***")
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func redact(line string, forms []string) string {
	for _, f := range forms {
		line = strings.ReplaceAll(line, f, "<secret>")
	}
	return line
}

func assertNone(t *testing.T, what, text string, forms []string) {
	t.Helper()
	for _, f := range forms {
		if strings.Contains(text, f) {
			t.Errorf("%s contains the secret (or an encoding of it)", what)
			return
		}
	}
}

// scanTree reads every regular file under root and reports the ones holding a
// form of the secret. It returns how many files it read.
func scanTree(t *testing.T, root string, forms []string, what string) int {
	t.Helper()
	var read int
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // a file that vanished (a temp file) is not a leak
		}
		if !d.Type().IsRegular() {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		read++
		for _, f := range forms {
			if strings.Contains(string(b), f) {
				rel, _ := filepath.Rel(root, path)
				t.Errorf("%s: the secret is on disk in %s", what, rel)
				break
			}
		}
		return nil
	})
	if err != nil {
		t.Errorf("%s: walking %s: %v", what, root, err)
	}
	return read
}

// ---- latency ----------------------------------------------------------------

// percentile is the nearest-rank percentile (0 < p <= 1) of a sorted sample.
func percentile(sorted []time.Duration, p float64) time.Duration {
	i := int(float64(len(sorted))*p+0.999999) - 1
	return sorted[max(0, min(i, len(sorted)-1))]
}

func summarize(t *testing.T, name string, samples []time.Duration) (p50, p95 time.Duration) {
	t.Helper()
	s := slices.Clone(samples)
	slices.Sort(s)
	p50, p95 = percentile(s, 0.50), percentile(s, 0.95)
	t.Logf("%s: n=%d min=%v p50=%v p95=%v max=%v", name, len(s), s[0], p50, p95, s[len(s)-1])
	return p50, p95
}

// TestE2E_AssignAndLogLatency measures the two numbers of checkpoint C2, apart:
//
//	assignment wake-up: the run is ready at the hub -> the worker holds its lease
//	log line to client: the job prints a timestamped line -> `ciproxy run` prints it
//
// An observing proxy between the processes times the first (see proxy). Each
// sample is a full run of a job, so the numbers include everything the real
// processes do. It does not run in parallel with the other tests.
func TestE2E_AssignAndLogLatency(t *testing.T) {
	r := newRig(t, rigOpts{proxy: true})
	r.startWorker()
	g := newRepo(t, manifestYAML(jobDef{Name: "lat", Run: []string{toolLine("stamp", "3", "250")}}), nil)
	g2 := newRepo(t, manifestYAML(jobDef{Name: "stream", Run: []string{toolLine("stamp", "70", "120")}}), nil)

	// Warm-up: uploads the commit (so every sample's submission is "ready" at
	// once) and brings the worker's session and mirror up. Not a sample.
	wantExit(t, r.run(g, "run", "lat", "--no-cache"), 0)
	r.px.take()

	const runs = 20
	var assign, logs []time.Duration
	for i := range runs {
		var mu sync.Mutex
		var got []time.Duration
		c := r.start(g, func(line string, at time.Time) {
			var ns int64
			if _, err := fmt.Sscanf(line, "TS %d", &ns); err == nil {
				mu.Lock()
				got = append(got, at.Sub(time.Unix(0, ns)))
				mu.Unlock()
			}
		}, "run", "lat", "--no-cache")
		res := c.wait(t, 60*time.Second)
		wantExit(t, res, 0)

		ready, leases, pending := r.px.take()
		if len(ready) != 1 || len(leases) != 1 || pending != 0 {
			t.Fatalf("run %d: the proxy saw %d ready submissions, %d pending, %d leases; want 1, 0, 1", i, len(ready), pending, len(leases))
		}
		assign = append(assign, leases[0].Sub(ready[0]))
		mu.Lock()
		if len(got) != 3 {
			t.Fatalf("run %d: %d timestamped lines reached the client, want 3\n%s", i, len(got), res.stdout)
		}
		logs = append(logs, got...)
		mu.Unlock()
	}

	// The short jobs end 0.5s after their first line, so the worker's final
	// post at job end delivers most of their lines. One long job exposes the
	// steady-state path, where a line waits for the worker's posting cadence.
	var mu sync.Mutex
	var steady []time.Duration
	c := r.start(g2, func(line string, at time.Time) {
		var ns int64
		if _, err := fmt.Sscanf(line, "TS %d", &ns); err == nil {
			mu.Lock()
			steady = append(steady, at.Sub(time.Unix(0, ns)))
			mu.Unlock()
		}
	}, "run", "stream", "--no-cache")
	wantExit(t, c.wait(t, 60*time.Second), 0)
	mu.Lock()
	if len(steady) != 70 {
		t.Fatalf("the long job's lines: %d reached the client, want 70", len(steady))
	}
	mu.Unlock()

	_, assignP95 := summarize(t, "assignment wake-up (run ready -> lease at the worker)", assign)
	_, logP95 := summarize(t, "log line -> client, short jobs (3 lines over 0.5s)", logs)
	_, steadyP95 := summarize(t, "log line -> client, steady stream (70 lines over 8.4s)", steady)
	if assignP95 >= time.Second {
		t.Errorf("assignment wake-up p95 = %v, budget < 1s (this is the number that can reopen bet B6)", assignP95)
	}
	if logP95 >= 2*time.Second {
		t.Errorf("log line to client p95 (short jobs) = %v, budget < 2s", logP95)
	}
	if steadyP95 >= 2*time.Second {
		t.Errorf("log line to client p95 (steady stream) = %v, budget < 2s", steadyP95)
	}
}

func TestE2E_ShardsDetachAndCollectEachPart(t *testing.T) {
	t.Parallel()
	r := newRig(t, rigOpts{spare: true})
	r.startWorker()
	r.startSpare()
	g := newRepo(t, fmt.Sprintf(`version: 1
project: example-app
jobs:
  test:
    shards: 3
    run: [%s]
    artifacts: ["out/**"]
`, quoteYAML(toolLine("shard"))), nil)

	res := r.run(g, "run", "test", "--detach")
	wantExit(t, res, 0)
	id := strings.TrimSpace(res.stdout)
	out := t.TempDir()
	wantExit(t, r.run(g, "run", "--attach", id, "--out", out), 0)
	if st := r.status(g, id); len(st.Legs) != 3 {
		t.Fatalf("expected three legs on one run, got %+v", st)
	}
	for i := 1; i <= 3; i++ {
		name := fmt.Sprintf("test--%d-of-3", i)
		got, err := os.ReadFile(filepath.Join(out, name, "out", "part.txt"))
		if err != nil || string(got) != fmt.Sprintf("%d/3", i) {
			t.Errorf("%s artifact: %q, %v", name, got, err)
		}
	}
}
