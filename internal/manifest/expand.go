package manifest

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// BuiltinTimeout is the timeout of a job that neither sets one nor inherits
// one from `defaults`. DESIGN §2.1 shows 30m in its example but names no
// built-in, so it is recorded here.
const BuiltinTimeout = 30 * time.Minute

// Expand resolves target, a job or a group, into the legs of a run: the named
// jobs plus every job they reach through `after`, each as its effective job.
// The order is topological (a job follows its prerequisites), ties broken by
// name, so equal inputs always give equal output.
func (m *Manifest) Expand(target string) ([]Job, error) {
	var roots []string
	if _, ok := m.Jobs[target]; ok {
		roots = []string{target}
	} else if members, ok := m.Groups[target]; ok {
		roots = members
	} else {
		return nil, fmt.Errorf("unknown target %q: want one of the jobs or groups of the manifest", target)
	}
	if cycles := findCycles(m); len(cycles) > 0 {
		return nil, fmt.Errorf("jobs.%s.after: cycle %s", cycles[0][0], strings.Join(cycles[0], " -> "))
	}

	// Closure over `after`.
	in := map[string]bool{}
	for todo := slices.Clone(roots); len(todo) > 0; {
		n := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if in[n] {
			continue
		}
		j, ok := m.Jobs[n]
		if !ok {
			return nil, fmt.Errorf("unknown job %q", n)
		}
		in[n] = true
		todo = append(todo, j.After...)
	}

	// Kahn's algorithm, always taking the smallest ready name. The cycle check
	// above guarantees every job in the closure is emitted.
	waiting := map[string]int{}
	dependents := map[string][]string{}
	for n := range in {
		for _, a := range m.Jobs[n].After {
			waiting[n]++
			dependents[a] = append(dependents[a], n)
		}
	}
	var ready []string
	for n := range in {
		if waiting[n] == 0 {
			ready = append(ready, n)
		}
	}
	out := make([]Job, 0, len(in))
	for len(ready) > 0 {
		slices.Sort(ready)
		n := ready[0]
		ready = ready[1:]
		out = append(out, m.effective(n))
		for _, d := range dependents[n] {
			if waiting[d]--; waiting[d] == 0 {
				ready = append(ready, d)
			}
		}
	}
	return out, nil
}

// effective returns the named job with defaults merged, per field: the job's
// own value, else `defaults`, else the built-in. It shares no memory with m.
//
//	timeout   job, defaults.timeout, BuiltinTimeout (30m)
//	workspace job, defaults.workspace, clean
//	retry     job, defaults.retry, infra
//	min_trust job, hosted-ci
//	dedupe    false under retry: never (forced, even if the job says true),
//	          else the job's value, else true
//	docker    true when the job has a container (DESIGN: implied by container)
//
// Shell stays "": the platform default is chosen at execution.
func (m *Manifest) effective(name string) Job {
	j := m.Jobs[name].clone()
	j.Name = name
	j.Timeout = first(j.Timeout, m.Defaults.Timeout, Duration(BuiltinTimeout))
	j.Workspace = first(j.Workspace, m.Defaults.Workspace, WorkspaceClean)
	j.Retry = first(j.Retry, m.Defaults.Retry, RetryInfra)
	j.Requires.MinTrust = first(j.Requires.MinTrust, TrustHostedCI)
	dedupe := j.Retry != RetryNever && (j.Dedupe == nil || *j.Dedupe)
	j.Dedupe = &dedupe
	if j.Container != nil && j.Container.Fallback != ContainerFallbackNative {
		j.Requires.Docker = true
	}
	return j
}

// first returns the first value that is not the zero value.
func first[T comparable](vals ...T) T {
	var zero T
	for _, v := range vals {
		if v != zero {
			return v
		}
	}
	return zero
}

// clone deep-copies the reference-typed fields of j.
func (j Job) clone() Job {
	j.Requires.OS = slices.Clone(j.Requires.OS)
	j.Requires.Arch = slices.Clone(j.Requires.Arch)
	j.Requires.Tags = slices.Clone(j.Requires.Tags)
	j.Paths = slices.Clone(j.Paths)
	j.PathsIgnore = slices.Clone(j.PathsIgnore)
	j.Env = maps.Clone(j.Env)
	j.Cache = slices.Clone(j.Cache)
	for i := range j.Cache {
		j.Cache[i].Paths = slices.Clone(j.Cache[i].Paths)
	}
	j.Run = slices.Clone(j.Run)
	if j.Container != nil {
		c := *j.Container
		j.Container = &c
	}
	j.After = slices.Clone(j.After)
	j.Artifacts = slices.Clone(j.Artifacts)
	j.Secrets = slices.Clone(j.Secrets)
	if j.Dedupe != nil {
		d := *j.Dedupe
		j.Dedupe = &d
	}
	return j
}
