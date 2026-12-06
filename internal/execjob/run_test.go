package execjob

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/contain"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// scriptFor picks the entry written in the default job shell of this OS
// (bash on Unix, pwsh on Windows).
func scriptFor(unix, windows string) string {
	if runtime.GOOS == "windows" {
		return windows
	}
	return unix
}

// needShell skips with the reason when the default job shell is absent.
func needShell(t *testing.T) {
	t.Helper()
	shell := scriptFor("bash", "pwsh")
	if _, err := exec.LookPath(shell); err != nil {
		t.Skipf("the default job shell %s of %s is not installed", shell, runtime.GOOS)
	}
}

// newSpec is a Spec in fresh temp directories whose log lands in the returned buffer.
func newSpec(t *testing.T, job manifest.Job) (Spec, *bytes.Buffer) {
	t.Helper()
	needShell(t)
	log := &bytes.Buffer{}
	job.Name = "fast"
	return Spec{Job: job, Project: "example-app", Attempt: "att-1", Dir: t.TempDir(), OutDir: filepath.Join(t.TempDir(), "out"),
		Timeout: time.Minute, Log: log}, log
}

func readResult(t *testing.T, dir string) wire.Result {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, wire.ResultFile))
	if err != nil {
		t.Fatalf("result file: %v", err)
	}
	var r wire.Result
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatalf("result file: %v", err)
	}
	return r
}

func TestRun_ExitCodePassthrough(t *testing.T) {
	for _, tc := range []struct {
		name    string
		run     []string
		outcome wire.Outcome
		code    int
	}{
		{"passed", []string{"echo one", "echo two"}, wire.OutcomePassed, 0},
		{"failed", []string{"echo one", "exit 7", "echo never"}, wire.OutcomeFailed, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, log := newSpec(t, manifest.Job{Run: tc.run})
			res, err := Run(context.Background(), s)
			if err != nil {
				t.Fatal(err)
			}
			if res.Wire.Outcome != tc.outcome || res.Wire.ExitCode != tc.code {
				t.Fatalf("got %s/%d, want %s/%d", res.Wire.Outcome, res.Wire.ExitCode, tc.outcome, tc.code)
			}
			if !strings.Contains(log.String(), "one") || strings.Contains(log.String(), "never") {
				t.Fatalf("the first non-zero exit must stop the job; log:\n%s", log)
			}
			if got := readResult(t, s.OutDir); got != res.Wire || got.Attempt != "att-1" || got.Job != "fast" {
				t.Fatalf("result file %+v differs from the returned %+v", got, res.Wire)
			}
		})
	}
}

func TestRun_OnlyAllowlistedEnv(t *testing.T) {
	const secret = "s3cr3t-value-123"
	t.Setenv("CIPROXY_TEST_LEAK", "leak-value-xyz")
	t.Setenv("CIPROXY_TEST_OTHER_SECRET", "other-secret-456")
	entry := scriptFor(
		`echo "leak=[${CIPROXY_TEST_LEAK-}] other=[${CIPROXY_TEST_OTHER_SECRET-}] job=$FROM_JOB secret=$DECLARED_SECRET ci=$CI"; env`,
		`Write-Output "leak=[$env:CIPROXY_TEST_LEAK] other=[$env:CIPROXY_TEST_OTHER_SECRET] job=$env:FROM_JOB secret=$env:DECLARED_SECRET ci=$env:CI"; Get-ChildItem Env: | ForEach-Object { $_.Name }`)
	s, log := newSpec(t, manifest.Job{Run: []string{entry}, Env: map[string]string{"FROM_JOB": "job-val", "CI": "false"}})
	s.Secrets = map[string]string{"DECLARED_SECRET": secret}
	res, err := Run(context.Background(), s)
	if err != nil || res.Wire.Outcome != wire.OutcomePassed {
		t.Fatalf("%+v, %v\n%s", res.Wire, err, log)
	}
	out := log.String()
	for _, want := range []string{"leak=[] other=[] job=job-val secret=*** ci=false"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	for _, bad := range []string{"leak-value-xyz", "other-secret-456", secret, "CIPROXY_TEST_LEAK=", "CIPROXY_TEST_OTHER_SECRET"} {
		if strings.Contains(out, bad) {
			t.Errorf("log contains %q:\n%s", bad, out)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(s.OutDir, wire.ResultFile)); bytes.Contains(b, []byte(secret)) {
		t.Error("the result file holds a secret")
	}
}

func TestRun_CIIsTrueUnlessTheJobSetsIt(t *testing.T) {
	s, log := newSpec(t, manifest.Job{Run: []string{scriptFor(`echo "ci=$CI"`, `Write-Output "ci=$env:CI"`)}})
	if _, err := Run(context.Background(), s); err != nil || !strings.Contains(log.String(), "ci=true") {
		t.Fatalf("%v\n%s", err, log)
	}
}

func TestRun_CollectsArtifactGlobs_NoSymlinks(t *testing.T) {
	s, _ := newSpec(t, manifest.Job{Run: []string{"echo built"}, Artifacts: []string{"out/**/*.txt", "*.json"}})
	outside := t.TempDir()
	write := func(path, body string) {
		t.Helper()
		p := filepath.Join(s.Dir, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("out/a.txt", "a")
	write("out/sub/b.txt", "bb")
	write("out/skip.log", "no glob")
	write(wire.ResultFile, "a user file that must not replace the result")
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlinks := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(s.Dir, "out", "link.txt")) == nil &&
		os.Symlink(outside, filepath.Join(s.Dir, "out", "dirlink")) == nil
	if !symlinks {
		t.Log("symlinks cannot be created here: only the glob and result-file rules are checked")
	}

	res, err := Run(context.Background(), s)
	if err != nil || res.Wire.Outcome != wire.OutcomePassed {
		t.Fatalf("%+v, %v", res.Wire, err)
	}
	var got []string
	for _, a := range res.Artifacts {
		got = append(got, a.Path)
	}
	if want := []string{"out/a.txt", "out/sub/b.txt"}; !slices.Equal(got, want) {
		t.Fatalf("artifacts %v, want %v", got, want)
	}
	if res.Artifacts[1].Size != 2 {
		t.Errorf("size %d, want 2", res.Artifacts[1].Size)
	}
	if b, err := os.ReadFile(filepath.Join(s.OutDir, "out", "sub", "b.txt")); err != nil || string(b) != "bb" {
		t.Errorf("copied file: %q, %v", b, err)
	}
	for _, absent := range []string{"out/link.txt", "out/dirlink", "out/skip.log"} {
		if _, err := os.Lstat(filepath.Join(s.OutDir, filepath.FromSlash(absent))); err == nil {
			t.Errorf("%s was collected", absent)
		}
	}
	if r := readResult(t, s.OutDir); r.Outcome != wire.OutcomePassed {
		t.Errorf("the user's ciproxy-result.json replaced the result: %+v", r)
	}
}

func TestRun_ArtifactsAreCollectedAfterAFailure_AndOutDirInsideDirIsSkipped(t *testing.T) {
	s, _ := newSpec(t, manifest.Job{Run: []string{"exit 1"}, Artifacts: []string{"**"}})
	s.OutDir = filepath.Join(s.Dir, "ciproxy-out")
	if err := os.WriteFile(filepath.Join(s.Dir, "report.txt"), []byte("r"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), s)
	if err != nil || res.Wire.Outcome != wire.OutcomeFailed {
		t.Fatalf("%+v, %v", res.Wire, err)
	}
	if len(res.Artifacts) != 1 || res.Artifacts[0].Path != "report.txt" {
		t.Fatalf("artifacts %+v, want only report.txt", res.Artifacts)
	}
	if _, err := os.Stat(filepath.Join(s.OutDir, "ciproxy-out")); err == nil {
		t.Error("the output directory collected itself")
	}
}

func TestRun_TimeoutKillsTheJobAndRecordsIt(t *testing.T) {
	s, _ := newSpec(t, manifest.Job{Run: []string{"sleep 30"}})
	s.Timeout = 500 * time.Millisecond
	start := time.Now()
	res, err := Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if res.Wire.Outcome != wire.OutcomeTimeout || res.Wire.ExitCode != ExitTimeout {
		t.Fatalf("got %s/%d", res.Wire.Outcome, res.Wire.ExitCode)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("took %s", d)
	}
}

func TestRun_TimeoutIsOneBudgetForAllSteps(t *testing.T) {
	s, _ := newSpec(t, manifest.Job{Run: []string{"sleep 1", "sleep 1", "echo never"}})
	s.Timeout = 1500 * time.Millisecond
	res, err := Run(context.Background(), s)
	if err != nil || res.Wire.Outcome != wire.OutcomeTimeout {
		t.Fatalf("%+v, %v", res.Wire, err)
	}
}

// cancelOnceRunning cancels when the first process exists, so the test never
// guesses how long to wait.
func cancelOnceRunning(cancel func()) func(contain.Entry) error {
	return func(e contain.Entry) error {
		if e.PGID > 0 {
			cancel()
		}
		return nil
	}
}

func TestRun_CancelStopsTheTreeAndWritesNoResult(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
	}{{"graceful", nil}, {"fenced", ErrFenced}} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newSpec(t, manifest.Job{Run: []string{"sleep 30"}})
			ctx, cancel := context.WithCancelCause(context.Background())
			s.Journal = cancelOnceRunning(func() { cancel(tc.cause) })
			start := time.Now()
			_, err := Run(ctx, s)
			if err == nil || !errors.Is(err, context.Cause(ctx)) {
				t.Fatalf("error %v does not wrap the cause %v", err, context.Cause(ctx))
			}
			if tc.cause != nil && !errors.Is(err, ErrFenced) {
				t.Fatalf("a fenced Run must wrap ErrFenced: %v", err)
			}
			if d := time.Since(start); d > 20*time.Second {
				t.Fatalf("took %s", d)
			}
			if _, err := os.Stat(filepath.Join(s.OutDir, wire.ResultFile)); err == nil {
				t.Fatal("a cancelled job wrote a result file")
			}
		})
	}
}

// A fence during a graceful stop ends the grace: a step that ignores SIGTERM is
// gone well before contain.KillGrace (10s) once Spec.Fence is closed.
func TestRun_FenceEscalatesAGracefulStop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Kill is TerminateJobObject on Windows: there is no grace to cut short")
	}
	s, _ := newSpec(t, manifest.Job{Run: []string{"trap '' TERM; while true; do sleep 0.1; done"}})
	fence := make(chan struct{})
	s.Fence = fence
	ctx, cancel := context.WithCancel(context.Background())
	s.Journal = func(e contain.Entry) error {
		if e.PGID > 0 {
			go func() {
				time.Sleep(300 * time.Millisecond) // let bash install its trap
				cancel()                           // graceful: SIGTERM, which the step ignores
				time.Sleep(500 * time.Millisecond)
				close(fence) // now the grace must end
			}()
		}
		return nil
	}
	start := time.Now()
	_, err := Run(ctx, s)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v, want the cancellation", err)
	}
	if d := time.Since(start); d < 700*time.Millisecond || d > 5*time.Second {
		t.Fatalf("Run took %s: want the fence (about 0.8s) to end the grace, not SIGKILL after %s", d, contain.KillGrace)
	}
}

func TestRun_JournalSeesEveryStep(t *testing.T) {
	s, _ := newSpec(t, manifest.Job{Run: []string{"echo 1", "echo 2"}})
	var entries []contain.Entry
	s.Journal = func(e contain.Entry) error { entries = append(entries, e); return nil }
	if _, err := Run(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 4 { // two calls per process
		t.Fatalf("%d journal calls, want 4: %+v", len(entries), entries)
	}
	for _, e := range entries {
		if e.Lease != "att-1" {
			t.Errorf("entry %+v: lease is not the attempt", e)
		}
	}
}

func TestRun_SHAMismatchRunsNothing(t *testing.T) {
	dir, sha := gitRepo(t)
	s, log := newSpec(t, manifest.Job{Run: []string{"echo ran"}})
	s.Dir, s.ExpectedSHA = dir, strings.Repeat("0", 40)
	res, err := Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if res.Wire.Outcome != wire.OutcomeSHAMismatch || res.Wire.ExitCode != ExitSHAMismatch || res.Wire.ObservedSHA != sha {
		t.Fatalf("%+v", res.Wire)
	}
	if log.Len() != 0 {
		t.Fatalf("the job ran:\n%s", log)
	}
	s.ExpectedSHA = sha
	if res, err = Run(context.Background(), s); err != nil || res.Wire.Outcome != wire.OutcomePassed {
		t.Fatalf("matching sha: %+v, %v", res.Wire, err)
	}
}

func TestRun_InfrastructureErrorsWriteNoResult(t *testing.T) {
	s, _ := newSpec(t, manifest.Job{Run: []string{"echo x"}})
	s.Timeout = 0 // and the job has none
	if _, err := Run(context.Background(), s); err == nil {
		t.Fatal("no timeout: want an error")
	}
	s.Timeout = time.Minute
	s.Secrets = map[string]string{"SHORT": "abc"}
	if _, err := Run(context.Background(), s); err == nil || strings.Contains(err.Error(), "abc") {
		t.Fatalf("a too-short secret must be refused without echoing it: %v", err)
	}
	s.Secrets = nil
	s.ExpectedSHA = strings.Repeat("0", 40) // Dir is not a repository
	if _, err := Run(context.Background(), s); err == nil {
		t.Fatal("an unreadable commit with an expected one: want an error")
	}
	if _, err := os.Stat(filepath.Join(s.OutDir, wire.ResultFile)); err == nil {
		t.Fatal("an infrastructure error wrote a result file")
	}
}

func TestRun_Container(t *testing.T) {
	const image = "alpine:latest"
	if !contain.DockerAvailable() {
		t.Skip("docker: no docker binary on PATH or its daemon does not answer")
	}
	if err := exec.Command("docker", "image", "inspect", image).Run(); err != nil {
		t.Skipf("docker: image %s is not present locally (tests never pull)", image)
	}
	t.Setenv("CIPROXY_TEST_LEAK", "leak-value-xyz")
	const secret = "s3cr3t-value-123"
	cache := mountableTempDir(t)
	s, log := newSpec(t, manifest.Job{
		Container: &manifest.Container{Image: image},
		Env:       map[string]string{"FROM_JOB": "job-val"},
		Run: []string{
			`echo "ws=$(cat /work/marker.txt) job=$FROM_JOB secret=$DECLARED_SECRET leak=[${CIPROXY_TEST_LEAK-}] ci=$CI"`,
			`echo cached > /cache/entry && exit 5`,
		},
	})
	s.Dir = mountableTempDir(t)
	s.Attempt = "container-test"
	s.WorkerID = "execjob-test"
	s.Secrets = map[string]string{"DECLARED_SECRET": secret}
	s.CacheMounts = []contain.Mount{{Host: cache, Target: "/cache"}}
	if err := os.WriteFile(filepath.Join(s.Dir, "marker.txt"), []byte("from-host"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if res.Wire.Outcome != wire.OutcomeFailed || res.Wire.ExitCode != 5 {
		t.Fatalf("got %s/%d\n%s", res.Wire.Outcome, res.Wire.ExitCode, log)
	}
	out := log.String()
	if !strings.Contains(out, "ws=from-host job=job-val secret=*** leak=[] ci=true") {
		t.Errorf("container log:\n%s", out)
	}
	if strings.Contains(out, secret) {
		t.Errorf("the secret reached the log:\n%s", out)
	}
	if b, err := os.ReadFile(filepath.Join(cache, "entry")); err != nil || string(b) != "cached\n" {
		t.Errorf("cache mount: %q, %v", b, err)
	}
	left, _ := exec.Command("docker", "ps", "-aq", "--filter", "label=ciproxy.attempt=container-test").Output()
	if len(bytes.TrimSpace(left)) != 0 {
		t.Errorf("container left behind: %s", left)
	}
}

// mountableTempDir is a temporary directory a Docker VM can bind-mount: the
// system temp directory is not shared with it on macOS (Colima shares the home).
func mountableTempDir(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		return t.TempDir()
	}
	cache := filepath.Join(home, ".cache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		return t.TempDir()
	}
	dir, err := os.MkdirTemp(cache, "ciproxy-execjob-test-")
	if err != nil {
		return t.TempDir()
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// gitRepo is a real repository with one commit, and that commit.
func gitRepo(t *testing.T) (dir, sha string) {
	t.Helper()
	dir = t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", append([]string{"-c", "user.name=dev", "-c", "user.email=dev@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		c.Dir = dir
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-q", "-m", "init")
	return dir, run("rev-parse", "HEAD")
}
