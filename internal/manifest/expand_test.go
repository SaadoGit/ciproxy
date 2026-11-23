package manifest

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

const dag = head + `
jobs:
  e: {run: [x]}
  d: {run: [x], after: [a]}
  c: {run: [x], after: [b]}
  b: {run: [x], after: [a]}
  a: {run: [x]}
groups:
  g: [c, d]
  all: [e, c]
`

func TestExpand_GroupWithAfterClosure(t *testing.T) {
	m := mustParse(t, dag)
	cases := map[string]string{
		"g":   "a,b,c,d", // members c and d plus prerequisites b and a; unrelated e left out
		"c":   "a,b,c",
		"d":   "a,d",
		"a":   "a",
		"e":   "e",
		"all": "a,b,c,e", // ties by name among ready jobs: a and e are both ready, a first
	}
	for target, want := range cases {
		if got := names(mustExpand(t, m, target)); got != want {
			t.Errorf("Expand(%q) = %s, want %s", target, got, want)
		}
	}
	for i := 0; i < 20; i++ { // map iteration must not leak into the order
		if got := names(mustExpand(t, m, "g")); got != "a,b,c,d" {
			t.Fatalf("run %d: order changed to %s", i, got)
		}
	}
	for _, j := range mustExpand(t, m, "g") {
		if j.Dedupe == nil || j.Workspace != WorkspaceClean {
			t.Errorf("%s is not an effective job: %+v", j.Name, j)
		}
	}
}

func TestExpand_UnknownTarget(t *testing.T) {
	m := mustParse(t, dag)
	if _, err := m.Expand("nope"); err == nil || !strings.Contains(err.Error(), `"nope"`) {
		t.Fatalf("got %v", err)
	}
}

func TestExpand_CycleIsError(t *testing.T) {
	_, err := Parse([]byte(head + "jobs:\n  a: {run: [x], after: [b]}\n  b: {run: [x], after: [c]}\n  c: {run: [x], after: [a]}\n"))
	if err == nil || !strings.Contains(err.Error(), "cycle a -> b -> c -> a") {
		t.Fatalf("Parse must name the cycle, got %v", err)
	}
	// A manifest built by hand skips Parse; Expand must still refuse it.
	m := &Manifest{Version: 1, Project: "example-app", Jobs: map[string]Job{
		"a": {Run: []string{"x"}, After: []string{"b"}},
		"b": {Run: []string{"x"}, After: []string{"a"}},
	}}
	if _, err := m.Expand("a"); err == nil || !strings.Contains(err.Error(), "cycle a -> b -> a") {
		t.Fatalf("Expand must name the cycle, got %v", err)
	}
}

func TestExpand_UnknownAfterInHandBuiltManifest(t *testing.T) {
	m := &Manifest{Jobs: map[string]Job{"a": {Run: []string{"x"}, After: []string{"zz"}}}}
	if _, err := m.Expand("a"); err == nil || !strings.Contains(err.Error(), `"zz"`) {
		t.Fatalf("got %v", err)
	}
}

func TestExpand_EffectiveDefaults(t *testing.T) {
	m := mustParse(t, head+`
defaults: {timeout: 10m, workspace: reuse}
jobs:
  bare: {run: [x]}
  own:
    run: [x]
    timeout: 5m
    workspace: clean
    retry: never
    requires: {min_trust: local}
  boxed: {run: [x], container: {image: img}}
`)
	bare := mustExpand(t, m, "bare")[0]
	if bare.Timeout != Duration(10*time.Minute) || bare.Workspace != WorkspaceReuse ||
		bare.Retry != RetryInfra || bare.Requires.MinTrust != TrustHostedCI ||
		*bare.Dedupe != true || bare.Shell != "" || bare.Name != "bare" {
		t.Errorf("bare = %+v", bare)
	}
	own := mustExpand(t, m, "own")[0]
	if own.Timeout != Duration(5*time.Minute) || own.Workspace != WorkspaceClean ||
		own.Retry != RetryNever || own.Requires.MinTrust != TrustLocal || *own.Dedupe {
		t.Errorf("own = %+v", own)
	}
	if !mustExpand(t, m, "boxed")[0].Requires.Docker {
		t.Error("container must imply requires.docker")
	}

	builtin := mustParse(t, head+"jobs:\n  a: {run: [x]}\n")
	if got := mustExpand(t, builtin, "a")[0].Timeout; got != Duration(BuiltinTimeout) || BuiltinTimeout != 30*time.Minute {
		t.Errorf("built-in timeout = %v", time.Duration(got))
	}
}

func TestExpand_ResultSharesNothingWithManifest(t *testing.T) {
	m := mustParse(t, head+`
jobs:
  a:
    run: [x]
    env: {K: v}
    requires: {os: [linux], tags: [t]}
    cache: [{key: k, paths: [p]}]
    container: {image: img}
    dedupe: true
`)
	before := mustExpand(t, m, "a")[0]
	j := mustExpand(t, m, "a")[0]
	j.Run[0] = "evil"
	j.Env["K"] = "evil"
	j.Requires.OS[0] = "evil"
	j.Cache[0].Paths[0] = "evil"
	j.Container.Image = "evil"
	*j.Dedupe = false
	if after := mustExpand(t, m, "a")[0]; !reflect.DeepEqual(before, after) {
		t.Fatalf("mutating an effective job changed the manifest:\n%+v\n%+v", before, after)
	}
}
