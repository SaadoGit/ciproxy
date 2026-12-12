package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/execjob"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

const execManifest = `version: 1
project: example-app
jobs:
  ok:
    run: ["echo hello"]
  bad:
    run: ["exit 3"]
  slow:
    timeout: 1s
    run: ["sleep 30"]
  cached:
    cache:
      - key: 'deps-{{os}}-{{hash "deps.lock"}}'
        paths: [vendor, tools]
    run: ["echo cached"]
  needs:
    secrets: [CIPROXY_TEST_SECRET]
    run: ["echo needs"]
groups:
  all: [ok, bad]
`

// execRepo is a real checkout holding execManifest, and its commit.
func execRepo(t *testing.T) (dir, sha string) {
	t.Helper()
	if _, err := exec.LookPath(map[bool]string{true: "pwsh", false: "bash"}[runtime.GOOS == "windows"]); err != nil {
		t.Skip("the default job shell is not installed")
	}
	dir = t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", append([]string{"-c", "user.name=dev", "-c", "user.email=dev@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		c.Dir = dir
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	for name, body := range map[string]string{manifestFile: execManifest, "deps.lock": "v1"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("add", manifestFile, "deps.lock")
	git("commit", "-q", "-m", "init")
	return dir, git("rev-parse", "HEAD")
}

func execRun(t *testing.T, dir string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errb bytes.Buffer
	code = execIn(context.Background(), dir, args, &out, &errb)
	return code, out.String(), errb.String()
}

func readExecResult(t *testing.T, out string) wire.Result {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(out, wire.ResultFile))
	if err != nil {
		t.Fatalf("result file: %v", err)
	}
	var r wire.Result
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestExec_ExpectSHAMismatchExits86(t *testing.T) {
	dir, sha := execRepo(t)
	out := filepath.Join(t.TempDir(), "out")
	wrong := strings.Repeat("0", 40)

	code, stdout, stderr := execRun(t, dir, "ok", "--expect-sha", wrong, "--attempt", "att-9", "--out", out)
	if code != 86 {
		t.Fatalf("exit %d, want 86\n%s", code, stderr)
	}
	if stdout != "" {
		t.Errorf("the job ran: %q", stdout)
	}
	r := readExecResult(t, out)
	if r.Outcome != wire.OutcomeSHAMismatch || r.ExitCode != 86 || r.ExpectedSHA != wrong || r.ObservedSHA != sha || r.Attempt != "att-9" || r.Job != "ok" {
		t.Errorf("result %+v", r)
	}

	// The right commit runs the job.
	code, stdout, stderr = execRun(t, dir, "ok", "--expect-sha", sha, "--out", out)
	if code != 0 || !strings.Contains(stdout, "hello") {
		t.Fatalf("matching sha: exit %d, stdout %q\n%s", code, stdout, stderr)
	}
}

func TestExec_WritesResultFileOnEveryOutcome(t *testing.T) {
	dir, sha := execRepo(t)
	for _, tc := range []struct {
		name    string
		args    []string
		code    int
		outcome wire.Outcome
	}{
		{"passed", []string{"ok"}, 0, wire.OutcomePassed},
		{"failed", []string{"bad"}, 3, wire.OutcomeFailed},
		{"timeout", []string{"slow"}, execjob.ExitTimeout, wire.OutcomeTimeout},
		{"sha_mismatch", []string{"ok", "--expect-sha", strings.Repeat("1", 40)}, execjob.ExitSHAMismatch, wire.OutcomeSHAMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "out")
			code, _, stderr := execRun(t, dir, append(tc.args, "--attempt", "att-1", "--out", out)...)
			if code != tc.code {
				t.Fatalf("exit %d, want %d\n%s", code, tc.code, stderr)
			}
			r := readExecResult(t, out)
			if r.V != wire.ResultVersion || r.Outcome != tc.outcome || r.ExitCode != tc.code || r.Attempt != "att-1" ||
				r.Job != tc.args[0] || r.ObservedSHA != sha || r.StartedAt == 0 || r.FinishedAt < r.StartedAt {
				t.Errorf("result %+v", r)
			}
		})
	}
}

func TestExec_DefaultOutIsInTheCheckout(t *testing.T) {
	dir, _ := execRepo(t)
	if code, _, stderr := execRun(t, dir, "ok"); code != 0 {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	if r := readExecResult(t, filepath.Join(dir, defaultExecOut)); r.Outcome != wire.OutcomePassed {
		t.Errorf("result %+v", r)
	}
}

func TestExec_PlanEmitsKeyAndRestoreKey(t *testing.T) {
	dir, _ := execRepo(t)
	code, stdout, stderr := execRun(t, dir, "cached", "--plan")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	var plan struct {
		Key        string   `json:"key"`
		RestoreKey string   `json:"restore_key"`
		Paths      []string `json:"paths"`
	}
	if err := json.Unmarshal([]byte(stdout), &plan); err != nil || strings.Count(strings.TrimSpace(stdout), "\n") != 0 {
		t.Fatalf("stdout is not one JSON object: %q (%v)", stdout, err)
	}
	osName, arch := execjob.HostPlatform()
	prefix := "ciproxy-cached-" + osName + "-" + arch + "-"
	if plan.RestoreKey != prefix || !regexp.MustCompile("^"+regexp.QuoteMeta(prefix)+"[0-9a-f]{64}$").MatchString(plan.Key) {
		t.Errorf("plan %+v", plan)
	}
	if strings.Join(plan.Paths, ",") != "vendor,tools" {
		t.Errorf("paths %v", plan.Paths)
	}
	if _, err := os.Stat(filepath.Join(dir, defaultExecOut)); err == nil {
		t.Error("--plan ran the job")
	}

	// A job without a cache has no step: empty keys, an empty list, exit 0.
	code, stdout, _ = execRun(t, dir, "ok", "--plan")
	if code != 0 || strings.TrimSpace(stdout) != `{"key":"","restore_key":"","paths":[]}` {
		t.Errorf("no cache: exit %d, %q", code, stdout)
	}
}

func TestExec_UsageAndManifestErrorsExit64(t *testing.T) {
	dir, _ := execRepo(t)
	t.Setenv("CIPROXY_TEST_SECRET", "")
	for _, args := range [][]string{
		{}, {"ok", "extra"}, {"all"}, {"nope"}, {"ok", "--attempt", "bad id"}, {"ok", "--no-such-flag"},
		{"needs"}, // declares a secret the environment lacks
	} {
		if code, _, stderr := execRun(t, dir, args...); code != 64 {
			t.Errorf("exec %v: exit %d, want 64\n%s", args, code, stderr)
		}
	}
	if code, _, _ := execRun(t, t.TempDir(), "ok"); code != 64 {
		t.Errorf("no manifest: exit %d, want 64", code)
	}
}

func TestExec_ResolvesDeclaredSecretsFromTheEnvironment(t *testing.T) {
	dir, _ := execRepo(t)
	const secret = "s3cr3t-value-123"
	t.Setenv("CIPROXY_TEST_SECRET", secret)
	t.Setenv("CIPROXY_TEST_UNDECLARED", "undeclared-value-1")
	manifest := strings.Replace(execManifest, `run: ["echo needs"]`,
		`run: ['`+map[bool]string{false: `echo "s=$CIPROXY_TEST_SECRET u=[${CIPROXY_TEST_UNDECLARED-}]"`, true: `Write-Output "s=$env:CIPROXY_TEST_SECRET u=[$env:CIPROXY_TEST_UNDECLARED]"`}[runtime.GOOS == "windows"]+`']`, 1)
	if err := os.WriteFile(filepath.Join(dir, manifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := execRun(t, dir, "needs", "--out", filepath.Join(t.TempDir(), "out"))
	if code != 0 || !strings.Contains(stdout, "s=*** u=[]") || strings.Contains(stdout+stderr, secret) {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
}

func TestExecShardRequiresConcretePart(t *testing.T) {
	dir, _ := execRepo(t)
	script := "echo $CIPROXY_SHARD_INDEX/$CIPROXY_SHARD_COUNT"
	if runtime.GOOS == "windows" {
		script = "echo \"$env:CIPROXY_SHARD_INDEX/$env:CIPROXY_SHARD_COUNT\""
	}
	doc := "version: 1\nproject: example-app\njobs:\n  test:\n    shards: 3\n    run:\n      - " + script + "\n"
	if err := os.WriteFile(filepath.Join(dir, manifestFile), []byte(doc), 0644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"test", "test--4-of-3"} {
		if code, _, _ := execRun(t, dir, name); code != 64 {
			t.Errorf("exec %s: %d", name, code)
		}
	}
	if code, out, stderr := execRun(t, dir, "test--2-of-3"); code != 0 || !strings.Contains(out, "2/3") {
		t.Fatalf("%d %s %s", code, out, stderr)
	}
}
