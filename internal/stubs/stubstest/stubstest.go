// Package stubstest decodes a generated hosted-CI stub into the facts its
// adapter depends on, so an adapter's test can read the real generated file
// instead of a hand-copied one (DESIGN §7.2, §7.4). Tests only.
package stubstest

import (
	"testing"

	"go.yaml.in/yaml/v3"
)

// Step is one step of the GitHub stub's single job.
type Step struct {
	ID   string            `yaml:"id"`
	Name string            `yaml:"name"`
	If   string            `yaml:"if"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	Env  map[string]string `yaml:"env"`
	With map[string]any    `yaml:"with"`
}

// GitHub is a generated .github/workflows/ciproxy.yml.
type GitHub struct {
	RunName     string            `yaml:"run-name"`
	Permissions map[string]string `yaml:"permissions"`
	On          struct {
		Dispatch struct {
			Inputs map[string]map[string]any `yaml:"inputs"`
		} `yaml:"workflow_dispatch"`
	} `yaml:"on"`
	Jobs map[string]struct {
		RunsOn         string            `yaml:"runs-on"`
		TimeoutMinutes string            `yaml:"timeout-minutes"`
		Env            map[string]string `yaml:"env"`
		Steps          []Step            `yaml:"steps"`
	} `yaml:"jobs"`
}

// Steps returns the steps of the one job.
func (g GitHub) Steps(t testing.TB) []Step {
	t.Helper()
	if len(g.Jobs) != 1 {
		t.Fatalf("a GitHub stub has one job, got %d", len(g.Jobs))
	}
	for _, j := range g.Jobs {
		return j.Steps
	}
	return nil
}

// Step returns the step whose uses starts with prefix ("actions/checkout@"),
// or whose name is prefix.
func (g GitHub) Step(t testing.TB, prefix string) Step {
	t.Helper()
	for _, s := range g.Steps(t) {
		if s.Name == prefix || (s.Uses != "" && len(s.Uses) >= len(prefix) && s.Uses[:len(prefix)] == prefix) {
			return s
		}
	}
	t.Fatalf("no step %q", prefix)
	return Step{}
}

// DecodeGitHub parses a generated GitHub workflow.
func DecodeGitHub(t testing.TB, data []byte) GitHub {
	t.Helper()
	var g GitHub
	if err := yaml.Unmarshal(data, &g); err != nil {
		t.Fatalf("generated GitHub stub is not YAML: %v\n%s", err, data)
	}
	return g
}

// Workflow is one workflow of a generated codemagic.yaml.
type Workflow struct {
	Name             string `yaml:"name"`
	InstanceType     string `yaml:"instance_type"`
	MaxBuildDuration int    `yaml:"max_build_duration"`
	Scripts          []struct {
		Name   string `yaml:"name"`
		Script string `yaml:"script"`
	} `yaml:"scripts"`
	Artifacts []string `yaml:"artifacts"`
}

// DecodeCodemagic parses a generated codemagic.yaml into its workflows by key.
func DecodeCodemagic(t testing.TB, data []byte) map[string]Workflow {
	t.Helper()
	var f struct {
		Workflows map[string]Workflow `yaml:"workflows"`
	}
	if err := yaml.Unmarshal(data, &f); err != nil {
		t.Fatalf("generated Codemagic stub is not YAML: %v\n%s", err, data)
	}
	return f.Workflows
}
