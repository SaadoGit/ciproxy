package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"testing"
)

// hashes returns the JobHash of every job. A job is the last of its own
// expansion: its prerequisites come first.
func hashes(t *testing.T, m *Manifest) map[string]string {
	t.Helper()
	out := map[string]string{}
	for name := range m.Jobs {
		legs := mustExpand(t, m, name)
		out[name] = JobHash(legs[len(legs)-1])
	}
	return out
}

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestJobHash_StableAcrossKeyOrder(t *testing.T) {
	a := mustParse(t, `
version: 1
project: example-app
defaults: {timeout: 20m, retry: infra}
jobs:
  fast:
    requires: {os: linux, arch: [arm64, amd64], min_trust: hosted-ci}
    env: {B: "2", A: "1"}
    cache: [{key: k, paths: [p1, p2]}]
    run: [make, make test]
  ios:
    run: [xcodebuild]
    after: [fast]
    timeout: 45m
`)
	// Same manifest: top-level, job, requires and env keys reordered; job order
	// swapped; `os` written as a list; timeout spelled in seconds; defaults
	// spelled out where they were implied.
	b := mustParse(t, `
jobs:
  ios:
    timeout: 2700s
    after: [fast]
    run: [xcodebuild]
    workspace: clean
  fast:
    run: [make, make test]
    cache: [{paths: [p1, p2], key: k}]
    env: {A: "1", B: "2"}
    requires: {min_trust: hosted-ci, arch: [arm64, amd64], os: [linux]}
defaults: {retry: infra, timeout: 20m}
project: example-app
version: 1
`)
	ha, hb := hashes(t, a), hashes(t, b)
	if !maps.Equal(ha, hb) {
		t.Fatalf("hash depends on spelling:\n%v\n%v", ha, hb)
	}

	changed := mustParse(t, `
version: 1
project: example-app
defaults: {timeout: 20m, retry: infra}
jobs:
  fast:
    requires: {os: linux, arch: [arm64, amd64], min_trust: hosted-ci}
    env: {B: "2", A: "changed"}
    cache: [{key: k, paths: [p1, p2]}]
    run: [make, make test]
  ios:
    run: [xcodebuild]
    after: [fast]
    timeout: 45m
`)
	hc := hashes(t, changed)
	if hc["fast"] == ha["fast"] {
		t.Error("changing env.A did not change the hash of fast")
	}
	if hc["ios"] != ha["ios"] {
		t.Error("changing fast changed the hash of ios: a job's hash covers that job only")
	}
}

func TestJobHash_EveryFieldMatters(t *testing.T) {
	base := `
version: 1
project: example-app
jobs:
  a:
    run: [make]
`
	variants := map[string]string{
		"run":          "    run: [make, more]\n",
		"os":           "    run: [make]\n    requires: {os: linux}\n",
		"os list":      "    run: [make]\n    requires: {os: [linux, macos]}\n",
		"arch order":   "    run: [make]\n    requires: {arch: [arm64, amd64]}\n",
		"tags":         "    run: [make]\n    requires: {tags: [x]}\n",
		"min_trust":    "    run: [make]\n    requires: {min_trust: local}\n",
		"paths":        "    run: [make]\n    paths: [\"src/**\"]\n",
		"paths_ignore": "    run: [make]\n    paths_ignore: [\"*.md\"]\n",
		"env":          "    run: [make]\n    env: {A: b}\n",
		"cache":        "    run: [make]\n    cache: [{key: k, paths: [p]}]\n",
		"container":    "    run: [make]\n    container: {image: img}\n",
		"artifacts":    "    run: [make]\n    artifacts: [out]\n",
		"secrets":      "    run: [make]\n    secrets: [KEY]\n",
		"timeout":      "    run: [make]\n    timeout: 1m\n",
		"workspace":    "    run: [make]\n    workspace: reuse\n",
		"retry":        "    run: [make]\n    retry: never\n",
		"dedupe":       "    run: [make]\n    dedupe: false\n",
		"shell":        "    run: [make]\n    shell: sh\n",
	}
	seen := map[string]string{hashes(t, mustParse(t, base))["a"]: "base"}
	for name, job := range variants {
		doc := "version: 1\nproject: example-app\njobs:\n  a:\n" + job
		h := hashes(t, mustParse(t, doc))["a"]
		if prev, dup := seen[h]; dup {
			t.Errorf("variant %q hashes like %q", name, prev)
		}
		seen[h] = name
	}
}

func TestJobHash_IncludesMergedDefaults(t *testing.T) {
	doc := func(timeout string) string {
		return "version: 1\nproject: example-app\ndefaults: {timeout: " + timeout + "}\njobs:\n" +
			"  inherits: {run: [x]}\n  own: {run: [x], timeout: 7m}\n"
	}
	h10 := hashes(t, mustParse(t, doc("10m")))
	h15 := hashes(t, mustParse(t, doc("15m")))
	if h10["inherits"] == h15["inherits"] {
		t.Error("defaults.timeout changed but the hash of the job inheriting it did not")
	}
	if h10["own"] != h15["own"] {
		t.Error("defaults.timeout changed the hash of a job that sets its own timeout")
	}
	// An explicit value equal to the default is the same effective job.
	explicit := mustParse(t, "version: 1\nproject: example-app\njobs:\n  inherits: {run: [x], timeout: 10m}\n")
	if hashes(t, explicit)["inherits"] != h10["inherits"] {
		t.Error("explicit timeout equal to the default hashes differently from the inherited one")
	}
	// The built-in 30m is merged too.
	builtin := mustParse(t, "version: 1\nproject: example-app\njobs:\n  inherits: {run: [x]}\n")
	thirty := mustParse(t, "version: 1\nproject: example-app\ndefaults: {timeout: 30m}\njobs:\n  inherits: {run: [x]}\n")
	if hashes(t, builtin)["inherits"] != hashes(t, thirty)["inherits"] {
		t.Error("built-in timeout is not part of the hash")
	}
}

// Independent oracle: the canonical bytes and the digest are written out by hand.
func TestJobHash_CanonicalBytes(t *testing.T) {
	m := mustParse(t, `
version: 1
project: example-app
jobs:
  a:
    requires: {os: linux}
    env: {B: "2", A: "1"}
    run: [make]
`)
	j := mustExpand(t, m, "a")[0]
	const want = `{"name":"a","requires":{"os":["linux"],"min_trust":"hosted-ci"},"env":{"A":"1","B":"2"},` +
		`"run":["make"],"timeout":"30m0s","workspace":"clean","retry":"infra","dedupe":true}`
	if got := string(canonicalJSON(j)); got != want {
		t.Fatalf("canonical JSON\n got %s\nwant %s", got, want)
	}
	if got := JobHash(j); got != sha(want) {
		t.Errorf("JobHash = %s, want %s", got, sha(want))
	}
}

func TestInputHash_Layout(t *testing.T) {
	jh := sha("job")
	got := InputHash("example-app", "fast", jh, "tree")
	if want := sha("v2\x00example-app\x00fast\x00" + jh + "\x00tree"); got != want {
		t.Errorf("InputHash = %s, want %s", got, want)
	}
	// Moving a byte across a field boundary must change the hash.
	seen := map[string]bool{}
	for _, in := range [][4]string{
		{"ab", "c", jh, "t"}, {"a", "bc", jh, "t"}, {"a", "b", jh, "ct"}, {"a", "b", jh, "c"},
	} {
		seen[InputHash(in[0], in[1], in[2], in[3])] = true
	}
	if len(seen) != 4 {
		t.Errorf("field boundaries are ambiguous: %d distinct hashes of 4", len(seen))
	}
	if len(got) != 64 {
		t.Errorf("want 64 hex chars, got %d", len(got))
	}
}
