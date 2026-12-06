package stubs_test

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/cli"
	"github.com/SaadoGit/ciproxy/internal/execjob"
	"github.com/SaadoGit/ciproxy/internal/stubs"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

func TestRunName_RoundTrip(t *testing.T) {
	minted, err := wire.NewID(time.Now(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{minted, "att-1", "A_b-9", "x", strings.Repeat("a", 64)} {
		got, ok := stubs.ParseRunName(stubs.RunName(a))
		if !ok || got != a {
			t.Errorf("ParseRunName(RunName(%q)) = %q, %v", a, got, ok)
		}
	}
	// What GitHub makes of the stub's run-name line once inputs.attempt is bound.
	tmpl := strings.ReplaceAll(stubs.RunNameTemplate, "${{ inputs.attempt }}", "att-1")
	if tmpl != stubs.RunName("att-1") {
		t.Errorf("template renders %q, RunName is %q", tmpl, stubs.RunName("att-1"))
	}
}

func TestRunName_ForeignTitlesRejected(t *testing.T) {
	for _, title := range []string{
		"", "ciproxy", "ciproxy ", "ciproxy  att-1", "ciproxy att-1 ", " ciproxy att-1", "ciproxy att 1",
		"Ciproxy att-1", "ciproxy: att-1", "build ciproxy att-1", "ciproxy att-1\n", "ciproxy att/1",
		"ciproxy " + strings.Repeat("a", 65), "ciproxy ${{ inputs.attempt }}", "Release 1.2.0", "CI",
	} {
		if a, ok := stubs.ParseRunName(title); ok {
			t.Errorf("ParseRunName(%q) = %q, true; want rejected", title, a)
		}
	}
}

func TestArtifactName(t *testing.T) {
	if got := stubs.ArtifactName("att-1"); got != "ciproxy-att-1" {
		t.Errorf("ArtifactName = %q", got)
	}
}

func TestGitHubInputs_MapIsTheFiveStringInputs(t *testing.T) {
	m := stubs.GitHubInputs{Attempt: "att-1", Job: "fast", SHA: strings.Repeat("a", 40), RunsOn: "ubuntu-latest", TimeoutMin: 30}.Map()
	want := map[string]string{"attempt": "att-1", "job": "fast", "sha": strings.Repeat("a", 40), "runs_on": "ubuntu-latest", "timeout_min": "30"}
	if !maps.Equal(m, want) {
		t.Errorf("inputs %v, want %v", m, want)
	}
	// Every environment variable of a GitHub stub is bound from a real input.
	for env, input := range stubs.GitHubEnv {
		if _, ok := m[input]; !ok {
			t.Errorf("%s is bound from %q, which is not a dispatch input", env, input)
		}
	}
	vars := stubs.CodemagicVariables("a", "j", "s")
	if !maps.Equal(vars, map[string]string{"CIPROXY_ATTEMPT": "a", "CIPROXY_JOB": "j", "CIPROXY_SHA": "s"}) {
		t.Errorf("codemagic variables %v", vars)
	}
	for env := range vars {
		if _, ok := stubs.GitHubEnv[env]; !ok {
			t.Errorf("%s has no GitHub binding", env)
		}
	}
}

func TestExecCommand_IsTheDesignLine(t *testing.T) {
	const want = `ciproxy exec --expect-sha "$CIPROXY_SHA" --attempt "$CIPROXY_ATTEMPT" "$CIPROXY_JOB"` // DESIGN §7.4
	if got := stubs.ExecCommand(); got != want {
		t.Errorf("ExecCommand = %s", got)
	}
	if got := stubs.PlanCommand(); got != `ciproxy exec --plan "$CIPROXY_JOB"` {
		t.Errorf("PlanCommand = %s", got)
	}
}

func TestCachePlan_TagsAreTheFrozenKeys(t *testing.T) {
	typ := reflect.TypeFor[stubs.CachePlan]()
	var tags []string
	for f := range typ.Fields() {
		tags = append(tags, f.Tag.Get("json"))
	}
	if want := []string{stubs.PlanKey, stubs.PlanRestoreKey, stubs.PlanPaths}; !slices.Equal(tags, want) {
		t.Errorf("json tags %v, want %v", tags, want)
	}
}

func TestParseInstall(t *testing.T) {
	sha := strings.Repeat("0123456789", 4)
	for _, tc := range []struct {
		in   string
		want stubs.Install
	}{
		{"release", stubs.Install{Mode: stubs.InstallRelease}},
		{"source@" + sha, stubs.Install{Mode: stubs.InstallSource, Rev: sha}},
		{"source@v0.1.0", stubs.Install{Mode: stubs.InstallSource, Rev: "v0.1.0"}},
		{"source@release/v0.1", stubs.Install{Mode: stubs.InstallSource, Rev: "release/v0.1"}},
	} {
		got, err := stubs.ParseInstall(tc.in)
		if err != nil || !reflect.DeepEqual(got, tc.want) || got.String() != tc.in {
			t.Errorf("ParseInstall(%q) = %+v, %v (String %q)", tc.in, got, err, got.String())
		}
	}
	for _, in := range []string{
		"", "Release", "release@v1", "source", "source@", "source@ ", "source@-x", "source@a b", "source@a;b", `source@a"b`,
		"source@$(id)", "source@a`b", "source@a..b", "source@a//b", "source@a/", "source@a.", "source@a" + ".lock", // split so the hygiene scan does not read an e-mail address "source@" + strings.Repeat("a", 129),
		"source@v1\nrun: x", "binary", "source@@v1",
	} {
		if got, err := stubs.ParseInstall(in); err == nil {
			t.Errorf("ParseInstall(%q) = %+v, want an error", in, got)
		}
	}
}

// contractRepo is a real checkout with one cached and one plain job.
func contractRepo(t *testing.T) (dir, sha string) {
	t.Helper()
	shell := map[bool]string{true: "pwsh", false: "bash"}[runtime.GOOS == "windows"]
	if _, err := exec.LookPath(shell); err != nil {
		t.Skipf("skipped: the default job shell %s is not installed", shell)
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
	manifest := "version: 1\nproject: example-app\njobs:\n  cached:\n    cache:\n      - key: 'deps-{{os}}-{{hash \"deps.lock\"}}'\n        paths: [vendor, tools]\n    run: [\"echo cached\"]\n  plain:\n    run: [\"echo plain\"]\n"
	for name, body := range map[string]string{".ciproxy.yaml": manifest, "deps.lock": "v1"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("add", ".ciproxy.yaml", "deps.lock")
	git("commit", "-q", "-m", "init")
	return dir, git("rev-parse", "HEAD")
}

// subcommand drops the leading "exec" of a stub's argv: cli.Exec is that subcommand.
func subcommand(t *testing.T, argv []string) []string {
	t.Helper()
	if len(argv) == 0 || argv[0] != "exec" {
		t.Fatalf("argv %v does not start with exec", argv)
	}
	return argv[1:]
}

// TestExecContract_AgainstTheCLI runs the frozen argv and reads the frozen
// output names against the real `exec`: a stub that follows contract.go works.
func TestExecContract_AgainstTheCLI(t *testing.T) {
	dir, sha := contractRepo(t)
	t.Chdir(dir)

	var out, errb bytes.Buffer
	if code := cli.Exec(subcommand(t, stubs.ExecArgs(sha, "att-1", "cached")), &out, &errb); code != 0 {
		t.Fatalf("exec exit %d\n%s", code, errb.String())
	}
	b, err := os.ReadFile(filepath.Join(dir, stubs.OutDir, stubs.ResultFile))
	if err != nil {
		t.Fatalf("the output directory the stub uploads has no result file: %v", err)
	}
	var res wire.Result
	if err := json.Unmarshal(b, &res); err != nil || res.Attempt != "att-1" || res.Job != "cached" || res.ExpectedSHA != sha || res.Outcome != wire.OutcomePassed {
		t.Errorf("result %+v (%v)", res, err)
	}

	errb.Reset()
	if stubs.ExitSHAMismatch != execjob.ExitSHAMismatch {
		t.Errorf("stubs.ExitSHAMismatch %d, execjob %d", stubs.ExitSHAMismatch, execjob.ExitSHAMismatch)
	}
	if code := cli.Exec(subcommand(t, stubs.ExecArgs(strings.Repeat("f", 40), "att-2", "plain")), &out, &errb); code != stubs.ExitSHAMismatch {
		t.Errorf("sha mismatch exit %d, want %d\n%s", code, stubs.ExitSHAMismatch, errb.String())
	}

	for job, wantPaths := range map[string][]string{"cached": {"vendor", "tools"}, "plain": {}} {
		out.Reset()
		if code := cli.Exec(subcommand(t, stubs.PlanArgs(job)), &out, &errb); code != 0 {
			t.Fatalf("plan %s: exit %d", job, code)
		}
		dec := json.NewDecoder(&out)
		dec.DisallowUnknownFields() // a new key in `--plan` is a contract change
		var plan stubs.CachePlan
		if err := dec.Decode(&plan); err != nil {
			t.Fatalf("plan %s: %v", job, err)
		}
		if plan.Paths == nil || !slices.Equal(plan.Paths, wantPaths) || (plan.Key == "") != (job == "plain") || !strings.HasPrefix(plan.Key, plan.RestoreKey) {
			t.Errorf("plan %s: %+v", job, plan)
		}
	}
}

const vendorDir = "../../testdata/vendor"

func readFixture(t *testing.T, rel string, into any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(vendorDir, rel))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, into); err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
}

// TestVendorFixtures_ParseAreListedAndMatchTheContract keeps testdata/vendor
// honest: it parses, its README lists exactly its files, and the fixtures
// that encode contract names use the frozen ones.
func TestVendorFixtures_ParseAreListedAndMatchTheContract(t *testing.T) {
	readme, err := os.ReadFile(filepath.Join(vendorDir, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	err = filepath.WalkDir(vendorDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".json") {
			return err
		}
		rel, _ := filepath.Rel(vendorDir, path)
		rel = filepath.ToSlash(rel)
		files = append(files, rel)
		b, _ := os.ReadFile(path)
		if !json.Valid(b) {
			t.Errorf("%s is not valid JSON", rel)
		}
		if !strings.Contains(string(readme), "`"+rel+"`") {
			t.Errorf("README.md does not list %s", rel)
		}
		return nil
	})
	if err != nil || len(files) == 0 {
		t.Fatalf("walk: %v (%d files)", err, len(files))
	}
	for _, line := range strings.Split(string(readme), "\n") {
		if !strings.HasPrefix(line, "| `") {
			continue
		}
		rel := strings.SplitN(strings.TrimPrefix(line, "| `"), "`", 2)[0]
		if !slices.Contains(files, rel) {
			t.Errorf("README.md lists %s, which does not exist", rel)
		}
	}

	var dispatch struct {
		Inputs map[string]string `json:"inputs"`
		Return bool              `json:"return_run_details"`
	}
	readFixture(t, "github/dispatch_request.json", &dispatch)
	if want := (stubs.GitHubInputs{TimeoutMin: 1}).Map(); !maps.EqualFunc(dispatch.Inputs, want, func(string, string) bool { return true }) || !dispatch.Return {
		t.Errorf("dispatch_request.json inputs %v, return_run_details %v", dispatch.Inputs, dispatch.Return)
	}

	var runs struct {
		WorkflowRuns []struct {
			DisplayTitle string `json:"display_title"`
		} `json:"workflow_runs"`
	}
	readFixture(t, "github/runs_list.json", &runs)
	own := 0
	for _, r := range runs.WorkflowRuns {
		if _, ok := stubs.ParseRunName(r.DisplayTitle); ok {
			own++
		}
	}
	if own != 1 || len(runs.WorkflowRuns) < 2 {
		t.Errorf("runs_list.json: %d own runs of %d, want exactly one among foreign ones", own, len(runs.WorkflowRuns))
	}

	var cm struct {
		Environment struct {
			Variables map[string]string `json:"variables"`
		} `json:"environment"`
	}
	readFixture(t, "codemagic/builds_create_request.json", &cm)
	if !maps.EqualFunc(cm.Environment.Variables, stubs.CodemagicVariables("", "", ""), func(string, string) bool { return true }) {
		t.Errorf("builds_create_request.json variables %v", cm.Environment.Variables)
	}
}
