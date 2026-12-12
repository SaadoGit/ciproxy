package manifest

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestShardsExpandDependenciesAndUseOrdinaryWorkerJobs(t *testing.T) {
	m := mustParse(t, head+`
jobs:
  prepare: {run: [p]}
  test: {shards: 3, run: [t], after: [prepare], env: {SUITE: small}}
  verify: {shards: 2, run: [v], after: [test]}
groups:
  all: [prepare, test, verify]
`)
	jobs := mustExpand(t, m, "all")
	if names(jobs) != "prepare,test--1-of-3,test--2-of-3,test--3-of-3,verify--1-of-2,verify--2-of-2" {
		t.Fatal(names(jobs))
	}
	for i, j := range jobs[1:4] {
		if !slices.Equal(j.After, []string{"prepare"}) || j.Env["SUITE"] != "small" || j.Env[shardIndex] != []string{"1", "2", "3"}[i] || j.Env[shardCount] != "3" {
			t.Fatalf("bad shard: %+v", j)
		}
		var dispatched Job
		if err := json.Unmarshal(canonicalJSON(j), &dispatched); err != nil || j.ShardGroup != "test" || dispatched.ShardGroup != "" || JobHash(dispatched) != JobHash(j) {
			t.Fatalf("round trip %v: %+v", err, dispatched)
		}
	}
	for _, j := range jobs[4:] {
		if !slices.Equal(j.After, []string{"test--1-of-3", "test--2-of-3", "test--3-of-3"}) {
			t.Fatal(j.After)
		}
	}
	jobs[1].Env["SUITE"] = "large"
	if jobs[2].Env["SUITE"] != "small" || m.Jobs["test"].Env["SUITE"] != "small" {
		t.Fatal("shared mutable environment")
	}
}

func TestShardKeysAndValidation(t *testing.T) {
	key := func(count string) string {
		m := mustParse(t, head+"jobs:\n  t: {run: [t]"+count+"}\n")
		return JobHash(mustExpand(t, m, "t")[0])
	}
	if key("") != key(", shards: 1") || key(", shards: 2") == key(", shards: 3") {
		t.Fatal("incompatible shard caching")
	}
	for _, bad := range []string{"0", "33", "-1", "1.5", "'2'", "true", "[3]", "2, env: {ciproxy_shard_count: '8'}", "2, secrets: [CIPROXY_SHARD_INDEX]", "2}\n  t--1-of-2: {run: [x]", "2}\ngroups: {t--2-of-2: [t]"} {
		if _, err := Parse([]byte(head + "jobs:\n  t: {run: [t], shards: " + bad + "}\n")); err == nil || !strings.Contains(err.Error(), "shards") {
			t.Errorf("shards %q: %v", bad, err)
		}
	}
}

func TestShardContainerCacheIsolation(t *testing.T) {
	m := mustParse(t, head+`
jobs:
  test:
    shards: 2
    container: {image: example}
    cache: [{key: "build-{{os}}", paths: [target]}]
    run: [test]
`)
	parts := mustExpand(t, m, "test")
	for _, j := range parts {
		if j.Cache[0].Key != "build-{{os}}--"+j.Name {
			t.Fatal(j.Cache)
		}
	}
}
