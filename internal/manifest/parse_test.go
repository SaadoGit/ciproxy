package manifest

import (
	"encoding/json"
	"flag"
	"os"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite testdata golden files")

const head = "version: 1\nproject: example-app\n"

func mustParse(t *testing.T, doc string) *Manifest {
	t.Helper()
	m, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v\n%s", err, doc)
	}
	return m
}

func mustExpand(t *testing.T, m *Manifest, target string) []Job {
	t.Helper()
	jobs, err := m.Expand(target)
	if err != nil {
		t.Fatalf("Expand(%q): %v", target, err)
	}
	return jobs
}

func names(jobs []Job) string {
	var n []string
	for _, j := range jobs {
		n = append(n, j.Name)
	}
	return strings.Join(n, ",")
}

// The expected output pins the effective jobs and their hashes: a change to
// either is a change to every cache key, so it must be a deliberate -update.
func TestParse_Golden(t *testing.T) {
	data, err := os.ReadFile("testdata/example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	m, err := Parse(data)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	type leg struct {
		Job  Job    `json:"job"`
		Hash string `json:"hash"`
	}
	got := map[string][]leg{}
	for _, target := range []string{"full", "publish"} {
		for _, j := range mustExpand(t, m, target) {
			got[target] = append(got[target], leg{j, JobHash(j)})
		}
	}
	b, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, '\n')
	const golden = "testdata/example.effective.json"
	if *update {
		if err := os.WriteFile(golden, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != string(want) {
		t.Errorf("effective jobs differ from %s (run with -update if intended):\n%s", golden, b)
	}
}

func TestParse_RejectsUnknownField(t *testing.T) {
	job := "jobs:\n  a:\n    run: [make]\n"
	cases := []struct{ name, doc, field string }{
		{"top level", head + job + "colour: red\n", "colour"},
		{"job", head + job + "    flavour: x\n", "flavour"},
		{"job name key", head + job + "    name: b\n", "name"},
		{"requires", head + "jobs:\n  a:\n    run: [make]\n    requires: {arch2: arm64}\n", "arch2"},
		{"defaults", head + "defaults: {retries: 2}\n" + job, "retries"},
		{"supersede", head + "supersede: {branches: [main]}\n" + job, "branches"},
		{"container", head + "jobs:\n  a:\n    run: [make]\n    container: {image: x, user: root}\n", "user"},
		{"cache entry", head + "jobs:\n  a:\n    run: [make]\n    cache: [{key: k, paths: [p], ttl: 1}]\n", "ttl"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.doc))
			if err == nil || !strings.Contains(err.Error(), tc.field) || !strings.Contains(err.Error(), "not found") {
				t.Fatalf("want an unknown-field error naming %q, got %v", tc.field, err)
			}
		})
	}
}

func TestParse_Document(t *testing.T) {
	cases := []struct{ name, doc, want string }{
		{"empty", "", "empty"},
		{"two documents", head + "jobs:\n  a: {run: [make]}\n---\nversion: 1\n", "more than one"},
		{"run as scalar", head + "jobs:\n  a: {run: make}\n", "cannot unmarshal !!str `make` into []string"},
		{"duplicate job key", head + "jobs:\n  a: {run: [x]}\n  a: {run: [y]}\n", "already defined"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.doc)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestParse_NamesJobsAfterKeys(t *testing.T) {
	m := mustParse(t, head+"jobs:\n  a: {run: [x]}\n  b: {run: [y]}\n")
	if m.Jobs["a"].Name != "a" || m.Jobs["b"].Name != "b" {
		t.Fatalf("names not set: %+v", m.Jobs)
	}
}

func TestParse_StringListAndDuration(t *testing.T) {
	m := mustParse(t, head+"jobs:\n  a: {run: [x], timeout: 1h30m, requires: {os: linux, arch: [arm64, amd64]}}\n")
	a := m.Jobs["a"]
	if a.Timeout != Duration(90*time.Minute) {
		t.Errorf("timeout = %v", time.Duration(a.Timeout))
	}
	if len(a.Requires.OS) != 1 || a.Requires.OS[0] != "linux" || len(a.Requires.Arch) != 2 {
		t.Errorf("requires = %+v", a.Requires)
	}
	b, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"os":["linux"]`) || !strings.Contains(string(b), `"timeout":"1h30m0s"`) {
		t.Errorf("canonical JSON = %s", b)
	}
	var back Job
	if err := json.Unmarshal(b, &back); err != nil || back.Timeout != a.Timeout {
		t.Errorf("JSON round trip: %v, %v", err, back.Timeout)
	}
}

func TestValidate_Rules(t *testing.T) {
	cases := []struct{ name, doc, want string }{
		{"version", "version: 2\nproject: example-app\njobs:\n  a: {run: [x]}\n", "version: must be 1"},
		{"version missing", "project: example-app\njobs:\n  a: {run: [x]}\n", "version: must be 1"},
		{"project uppercase", "version: 1\nproject: Example\njobs:\n  a: {run: [x]}\n", "project:"},
		{"project underscore", "version: 1\nproject: my_app\njobs:\n  a: {run: [x]}\n", "project:"},
		{"project missing", "version: 1\njobs:\n  a: {run: [x]}\n", "project:"},
		{"no jobs", head, "jobs: at least one"},
		{"job name with slash", head + "jobs:\n  \"a/b\": {run: [x]}\n", "jobs.a/b: name must match"},
		{"job name dotdot", head + "jobs:\n  \"..\": {run: [x]}\n", "jobs...: name must match"},
		{"job name empty", head + "jobs:\n  \"\": {run: [x]}\n", "name must match"},
		{"group named like job", head + "jobs:\n  a: {run: [x]}\ngroups:\n  a: [a]\n", "groups.a: group name is also a job name"},
		{"group bad name", head + "jobs:\n  a: {run: [x]}\ngroups:\n  \"\": [a]\n", "name must match"},
		{"group unknown member", head + "jobs:\n  a: {run: [x]}\ngroups:\n  g: [a, zz]\n", `groups.g[1]: unknown job "zz"`},
		{"group of groups", head + "jobs:\n  a: {run: [x]}\ngroups:\n  g: [a]\n  h: [g]\n", `groups.h[0]: unknown job "g"`},
		{"group empty", head + "jobs:\n  a: {run: [x]}\ngroups:\n  g: []\n", "groups.g: needs at least one member"},
		{"group duplicate member", head + "jobs:\n  a: {run: [x]}\ngroups:\n  g: [a, a]\n", "listed twice"},
		{"run missing", head + "jobs:\n  a: {}\n", "jobs.a.run: at least one"},
		{"run empty list", head + "jobs:\n  a: {run: []}\n", "jobs.a.run: at least one"},
		{"run blank entry", head + "jobs:\n  a: {run: [\"  \"]}\n", "jobs.a.run[0]: empty"},
		{"min_trust", head + "jobs:\n  fast: {run: [x], requires: {min_trust: root}}\n", "jobs.fast.requires.min_trust"},
		{"workspace", head + "jobs:\n  a: {run: [x], workspace: dirty}\n", "jobs.a.workspace"},
		{"retry", head + "jobs:\n  a: {run: [x], retry: always}\n", "jobs.a.retry"},
		{"shell", head + "jobs:\n  a: {run: [x], shell: zsh}\n", "jobs.a.shell"},
		{"defaults workspace", head + "defaults: {workspace: dirty}\njobs:\n  a: {run: [x]}\n", "defaults.workspace"},
		{"defaults retry", head + "defaults: {retry: always}\njobs:\n  a: {run: [x]}\n", "defaults.retry"},
		{"empty arch entry", head + "jobs:\n  fast: {run: [x], requires: {arch: [arm64, \"\"]}}\n", "jobs.fast.requires.arch[1]"},
		{"empty tag", head + "jobs:\n  a: {run: [x], requires: {tags: [\"\"]}}\n", "jobs.a.requires.tags[0]"},
		{"after unknown", head + "jobs:\n  a: {run: [x], after: [nope]}\n", `jobs.a.after[0]: unknown job "nope"`},
		{"after duplicate", head + "jobs:\n  a: {run: [x]}\n  b: {run: [x], after: [a, a]}\n", "jobs.b.after[1]"},
		{"after cycle", head + "jobs:\n  a: {run: [x], after: [b]}\n  b: {run: [x], after: [a]}\n", "cycle a -> b -> a"},
		{"after self", head + "jobs:\n  a: {run: [x], after: [a]}\n", "cycle a -> a"},
		{"paths glob", head + "jobs:\n  a: {run: [x], paths: [\"src/[\"]}\n", "jobs.a.paths[0]: invalid glob"},
		{"paths_ignore glob", head + "jobs:\n  a: {run: [x], paths_ignore: [\"{a\"]}\n", "jobs.a.paths_ignore[0]"},
		{"artifacts glob", head + "jobs:\n  a: {run: [x], artifacts: [\"out/[\"]}\n", "jobs.a.artifacts[0]"},
		{"empty glob", head + "jobs:\n  a: {run: [x], paths: [\"\"]}\n", "jobs.a.paths[0]"},
		{"supersede glob", head + "supersede: {branches_ignore: [\"[\"]}\njobs:\n  a: {run: [x]}\n", "supersede.branches_ignore[0]"},
		{"container without image", head + "jobs:\n  a: {run: [x], container: {}}\n", "jobs.a.container.image"},
		{"secret name digit first", head + "jobs:\n  a: {run: [x], secrets: [\"1KEY\"]}\n", "jobs.a.secrets[0]"},
		{"secret name dash", head + "jobs:\n  a: {run: [x], secrets: [NUGET-KEY]}\n", "jobs.a.secrets[0]"},
		{"env name", head + "jobs:\n  a: {run: [x], env: {\"A=B\": c}}\n", "jobs.a.env.A=B"},
		{"cache without key", head + "jobs:\n  a: {run: [x], cache: [{paths: [p]}]}\n", "jobs.a.cache[0].key"},
		{"cache without paths", head + "jobs:\n  a: {run: [x], cache: [{key: k}]}\n", "jobs.a.cache[0].paths"},
		{"timeout without unit", head + "jobs:\n  a: {run: [x], timeout: 30}\n", "invalid duration"},
		{"timeout negative", head + "jobs:\n  a: {run: [x], timeout: -5m}\n", "must be positive"},
		{"timeout zero", head + "defaults: {timeout: 0s}\njobs:\n  a: {run: [x]}\n", "must be positive"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.doc))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestValidate_ReportsEveryProblem(t *testing.T) {
	_, err := Parse([]byte("version: 3\nproject: Bad\njobs:\n  a: {run: []}\n"))
	if err == nil {
		t.Fatal("want errors")
	}
	for _, want := range []string{"version:", "project:", "jobs.a.run:"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

func TestValidate_AcceptsDesignExample(t *testing.T) {
	data, err := os.ReadFile("testdata/example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(data); err != nil {
		t.Fatal(err)
	}
}

func TestValidate_RetryNeverForcesDedupeOff(t *testing.T) {
	// A silent force, not an error: DESIGN §2.1 says "Forced false by retry: never".
	m := mustParse(t, head+`
defaults: {retry: never}
jobs:
  explicit: {run: [x], retry: never, dedupe: true}
  viadefault: {run: [x], dedupe: true}
  infra: {run: [x], retry: infra}
  infraoff: {run: [x], retry: infra, dedupe: false}
`)
	want := map[string]bool{"explicit": false, "viadefault": false, "infra": true, "infraoff": false}
	for name, dedupe := range want {
		j := mustExpand(t, m, name)[0]
		if j.Dedupe == nil || *j.Dedupe != dedupe {
			t.Errorf("%s: dedupe = %v, want %v", name, j.Dedupe, dedupe)
		}
		if Cacheable(j) != dedupe {
			t.Errorf("%s: Cacheable = %v, want %v", name, Cacheable(j), dedupe)
		}
	}
	// The manifest itself is not rewritten: the force lives in the effective job.
	if d := m.Jobs["explicit"].Dedupe; d == nil || !*d {
		t.Errorf("manifest job was mutated: %v", d)
	}
}
