package manifest

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	shardIndex = "CIPROXY_SHARD_INDEX"
	shardCount = "CIPROXY_SHARD_COUNT"
	maxShards  = 32
)

// ShardCount is optional. Reject fractions rather than letting YAML truncate them.
type ShardCount int

func (s *ShardCount) UnmarshalYAML(n *yaml.Node) error {
	var count int
	if n.Tag != "!!int" || n.Decode(&count) != nil || count < 1 || count > maxShards {
		return fmt.Errorf("line %d: shards must be an integer from 1 to %d", n.Line, maxShards)
	}
	*s = ShardCount(count)
	return nil
}

func partName(name string, index int, count ShardCount) string {
	return fmt.Sprintf("%s--%d-of-%d", name, index, count)
}

func (m *Manifest) validateShards(p *problems, name string, j Job) {
	if j.Shards < 0 || j.Shards > maxShards {
		p.add("jobs."+name+".shards", "must be an integer from 1 to %d", maxShards)
		return
	}
	if j.Shards <= 1 {
		return
	}
	check := func(k string) {
		if strings.EqualFold(k, shardIndex) || strings.EqualFold(k, shardCount) {
			p.add("jobs."+name+".shards", "%s is reserved for the shard assignment", k)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(j.Env)) {
		check(k)
	}
	for _, k := range j.Secrets {
		check(k)
	}
	for i := 1; i <= int(j.Shards); i++ {
		part := partName(name, i, j.Shards)
		_, job := m.Jobs[part]
		_, group := m.Groups[part]
		if job || group {
			p.add("jobs."+name+".shards", "generated name %q already exists", part)
		}
	}
}

// parts runs after logical dependency resolution. Every dependent waits for
// every physical part, including when the dependent is itself sharded.
func (m *Manifest) parts(name string) []Job {
	j := m.effective(name)
	var after []string
	for _, dep := range j.After {
		n := m.Jobs[dep].Shards
		if n <= 1 {
			after = append(after, dep)
			continue
		}
		for i := 1; i <= int(n); i++ {
			after = append(after, partName(dep, i, n))
		}
	}
	if len(after) > 0 {
		j.After = after
	}
	if j.Shards <= 1 {
		j.Shards = 0
		return []Job{j}
	}
	parts := make([]Job, j.Shards)
	for i := range parts {
		part := j.clone()
		part.Name = partName(name, i+1, j.Shards)
		if part.Env == nil {
			part.Env = map[string]string{}
		}
		part.Env[shardIndex] = strconv.Itoa(i + 1)
		part.Env[shardCount] = strconv.Itoa(int(j.Shards))
		part.Shards = 0
		part.ShardGroup = name
		// A container cache key is held exclusively. Sharing it would serialize
		// siblings on a multi-slot worker, even with distinct workspaces.
		if part.Container != nil {
			for k := range part.Cache {
				part.Cache[k].Key += "--" + part.Name
			}
		}
		parts[i] = part
	}
	return parts
}

// ExecJob selects a single executable part for local exec or plan.
func (m *Manifest) ExecJob(name string) (Job, error) {
	if j, ok := m.Jobs[name]; ok {
		if j.Shards > 1 {
			return Job{}, fmt.Errorf("exec requires a concrete shard, for example %q", partName(name, 1, j.Shards))
		}
		return m.parts(name)[0], nil
	}
	for base, j := range m.Jobs {
		if j.Shards > 1 && strings.HasPrefix(name, base+"--") {
			for _, part := range m.parts(base) {
				if part.Name == name {
					return part, nil
				}
			}
		}
	}
	return Job{}, fmt.Errorf("exec runs one job: %q is not a job of .ciproxy.yaml", name)
}
