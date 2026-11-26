package execjob

import (
	"fmt"
	"os"
	"runtime"
	"strings"
)

// envSet is an ordered environment where a later set replaces an earlier one
// of the same name (case-insensitively on Windows, as the OS compares them).
type envSet struct {
	keys []string // normalised names, in first-set order
	kv   map[string]string
}

func fold(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(name)
	}
	return name
}

func (e *envSet) set(name, value string) {
	if e.kv == nil {
		e.kv = map[string]string{}
	}
	k := fold(name)
	if _, ok := e.kv[k]; !ok {
		e.keys = append(e.keys, k)
	}
	e.kv[k] = name + "=" + value
}

func (e *envSet) list() []string {
	out := make([]string, 0, len(e.keys))
	for _, k := range e.keys {
		out = append(out, e.kv[k])
	}
	return out
}

// dockerClientEnv is what the docker client needs besides BaseEnv (§6.2).
var dockerClientEnv = []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG"}

// clientNeeds are the names the docker client cannot lose: contain gives a
// name the job sets to the job only, so a job that sets one of these would
// break the client that starts it. It is refused rather than half-honoured.
var clientNeeds = append([]string{"PATH", "HOME", "USERPROFILE"}, dockerClientEnv...)

// buildEnv is the environment of a job (§6.2). Nothing of the process's own
// environment passes except the names of BaseEnv (and, for the docker client,
// dockerClientEnv): a secret present on the runner never reaches a job that did
// not declare it.
//
// Native: env is the process environment, jobNames is nil. Container: env is
// the docker client's environment plus the job's variables, and jobNames lists
// the job's variables (CI, Job.Env, Secrets), the only ones the container sees.
func buildEnv(s Spec, container bool) (env []string, jobNames []string, err error) {
	var all envSet
	names := BaseEnv
	if container {
		names = append(append([]string{}, BaseEnv...), dockerClientEnv...)
	}
	for _, n := range names {
		if v, ok := os.LookupEnv(n); ok {
			all.set(n, v)
		}
	}
	if !container {
		all.set("CI", "true")
		for k, v := range s.Job.Env {
			all.set(k, v)
		}
		for k, v := range s.Secrets {
			all.set(k, v)
		}
		return all.list(), nil, nil
	}

	var job envSet
	job.set("CI", "true")
	for k, v := range s.Job.Env {
		job.set(k, v)
	}
	for k, v := range s.Secrets {
		job.set(k, v)
	}
	for _, k := range job.keys {
		name, _, _ := strings.Cut(job.kv[k], "=")
		for _, n := range clientNeeds {
			if fold(n) == fold(name) {
				return nil, nil, fmt.Errorf("execjob: container job sets %s, which the docker client needs", name)
			}
		}
		all.set(name, job.kv[k][len(name)+1:])
		jobNames = append(jobNames, name)
	}
	return all.list(), jobNames, nil
}

// withoutNames is env without the variables called names: the docker client's
// environment, with the job's values removed.
func withoutNames(env, names []string) []string {
	drop := map[string]bool{}
	for _, n := range names {
		drop[fold(n)] = true
	}
	out := []string{} // never nil: nil would inherit the worker's environment
	for _, kv := range env {
		if name, _, _ := strings.Cut(kv, "="); !drop[fold(name)] {
			out = append(out, kv)
		}
	}
	return out
}
