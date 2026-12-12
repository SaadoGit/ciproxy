package manifest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	stdpath "path"
	"regexp"
	"slices"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"go.yaml.in/yaml/v3"
)

var (
	projectRe = regexp.MustCompile(`^[a-z0-9-]+$`)
	// Job and group names become path segments of a worker workspace
	// (work/ws/<project>/<job>/<n>): no separators, dots or spaces.
	nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	envRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Parse decodes `.ciproxy.yaml` strictly (an unknown key at any depth is an
// error), names each job after its key, and validates the result.
func Parse(data []byte) (*Manifest, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("manifest: empty document")
		}
		return nil, fmt.Errorf("manifest: %w", err)
	}
	if err := dec.Decode(&yaml.Node{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("manifest: more than one YAML document")
	}
	for name, j := range m.Jobs {
		j.Name = name
		m.Jobs[name] = j
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// Validate checks every rule of DESIGN §2.1 and reports all violations, each
// naming its field path, in a deterministic order.
func (m *Manifest) Validate() error {
	var p problems
	if m.Version != 1 {
		p.add("version", "must be 1, got %d", m.Version)
	}
	if !projectRe.MatchString(m.Project) {
		p.add("project", "%q must match [a-z0-9-]+", m.Project)
	}
	checkGlobs(&p, "supersede.branches_ignore", m.Supersede.BranchesIgnore)
	if len(m.Jobs) == 0 {
		p.add("jobs", "at least one job is required")
	}
	for _, name := range slices.Sorted(maps.Keys(m.Jobs)) {
		if !nameRe.MatchString(name) {
			p.add("jobs."+name, "name must match %s", nameRe)
		}
		m.validateJob(&p, name, m.Jobs[name])
	}
	for _, name := range slices.Sorted(maps.Keys(m.Groups)) {
		m.validateGroup(&p, name, m.Groups[name])
	}
	for _, cycle := range findCycles(m) {
		p.add("jobs."+cycle[0]+".after", "cycle %s", strings.Join(cycle, " -> "))
	}
	checkEnum(&p, "defaults.workspace", m.Defaults.Workspace, WorkspaceClean, WorkspaceReuse)
	checkEnum(&p, "defaults.retry", m.Defaults.Retry, RetryInfra, RetryNever)
	if m.Defaults.Timeout < 0 {
		p.add("defaults.timeout", "must be positive")
	}
	return errors.Join(p...)
}

func (m *Manifest) validateGroup(p *problems, name string, members []string) {
	path := "groups." + name
	if !nameRe.MatchString(name) {
		p.add(path, "name must match %s", nameRe)
	}
	if _, clash := m.Jobs[name]; clash {
		p.add(path, "group name is also a job name")
	}
	if len(members) == 0 {
		p.add(path, "needs at least one member")
	}
	checkJobRefs(p, m, path, members)
}

func (m *Manifest) validateJob(p *problems, name string, j Job) {
	path := "jobs." + name
	m.validateShards(p, name, j)
	if len(j.Run) == 0 {
		p.add(path+".run", "at least one entry is required")
	}
	for i, r := range j.Run {
		if strings.TrimSpace(r) == "" {
			p.add(fmt.Sprintf("%s.run[%d]", path, i), "empty script")
		}
	}
	checkNonEmpty(p, path+".requires.os", j.Requires.OS)
	checkNonEmpty(p, path+".requires.arch", j.Requires.Arch)
	checkNonEmpty(p, path+".requires.tags", j.Requires.Tags)
	checkEnum(p, path+".requires.min_trust", j.Requires.MinTrust, TrustHostedCI, TrustPrivateVM, TrustLocal)
	checkEnum(p, path+".workspace", j.Workspace, WorkspaceClean, WorkspaceReuse)
	checkEnum(p, path+".retry", j.Retry, RetryInfra, RetryNever)
	checkEnum(p, path+".shell", j.Shell, ShellBash, ShellSh, ShellPwsh, ShellCmd)
	if j.Timeout < 0 {
		p.add(path+".timeout", "must be positive")
	}
	checkGlobs(p, path+".paths", j.Paths)
	checkGlobs(p, path+".paths_ignore", j.PathsIgnore)
	checkGlobs(p, path+".artifacts", j.Artifacts)
	for k := range j.Env {
		if !envRe.MatchString(k) {
			p.add(path+".env."+k, "not a valid environment variable name")
		}
	}
	for i, s := range j.Secrets {
		if !envRe.MatchString(s) {
			p.add(fmt.Sprintf("%s.secrets[%d]", path, i), "%q is not a valid environment variable name", s)
		}
	}
	for i, c := range j.Cache {
		cp := fmt.Sprintf("%s.cache[%d]", path, i)
		if c.Key == "" {
			p.add(cp+".key", "required")
		}
		if len(c.Paths) == 0 {
			p.add(cp+".paths", "at least one path is required")
		}
		checkNonEmpty(p, cp+".paths", c.Paths)
	}
	if j.Container != nil {
		hasImage := j.Container.Image != ""
		hasDockerfile := j.Container.Dockerfile != ""
		switch {
		case hasImage && hasDockerfile:
			p.add(path+".container", "image and dockerfile are mutually exclusive")
		case !hasImage && !hasDockerfile:
			p.add(path+".container.image", "required (or set dockerfile)")
		}
		if hasDockerfile {
			df := j.Container.Dockerfile
			if strings.HasPrefix(df, "/") || strings.Contains(df, `\`) || strings.HasPrefix(df, "~") {
				p.add(path+".container.dockerfile", "must be a relative path inside the repository")
			} else if slices.Contains(strings.Split(df, "/"), "..") {
				p.add(path+".container.dockerfile", "must stay inside the repository")
			} else {
				clean := stdpath.Clean(df)
				if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
					p.add(path+".container.dockerfile", "must stay inside the repository")
				}
			}
		}
		checkEnum(p, path+".container.fallback", j.Container.Fallback, ContainerFallbackNative)
	}
	checkJobRefs(p, m, path+".after", j.After)
}

// checkJobRefs requires every name to be an existing job, listed once.
func checkJobRefs(p *problems, m *Manifest, path string, names []string) {
	seen := map[string]bool{}
	for i, n := range names {
		at := fmt.Sprintf("%s[%d]", path, i)
		if _, ok := m.Jobs[n]; !ok {
			p.add(at, "unknown job %q", n)
		}
		if seen[n] {
			p.add(at, "%q is listed twice", n)
		}
		seen[n] = true
	}
}

// problems collects validation errors.
type problems []error

func (p *problems) add(path, format string, args ...any) {
	*p = append(*p, fmt.Errorf("%s: %s", path, fmt.Sprintf(format, args...)))
}

func checkEnum[T ~string](p *problems, path string, got T, allowed ...T) {
	if got == "" || slices.Contains(allowed, got) {
		return
	}
	p.add(path, "%q is not one of %v", got, allowed)
}

func checkNonEmpty(p *problems, path string, list []string) {
	for i, s := range list {
		if s == "" {
			p.add(fmt.Sprintf("%s[%d]", path, i), "empty entry")
		}
	}
}

func checkGlobs(p *problems, path string, globs []string) {
	for i, g := range globs {
		if g == "" || !doublestar.ValidatePattern(g) {
			p.add(fmt.Sprintf("%s[%d]", path, i), "invalid glob %q", g)
		}
	}
}

// findCycles returns every cycle found by a depth-first walk over `after`,
// each as a closed name path (first name repeated last). References to
// unknown jobs are ignored here; validation reports them separately.
func findCycles(m *Manifest) [][]string {
	const (
		unseen = iota
		active
		done
	)
	state := map[string]int{}
	var stack []string
	var cycles [][]string
	var visit func(n string)
	visit = func(n string) {
		state[n] = active
		stack = append(stack, n)
		for _, a := range m.Jobs[n].After {
			if _, ok := m.Jobs[a]; !ok {
				continue
			}
			switch state[a] {
			case unseen:
				visit(a)
			case active:
				i := slices.Index(stack, a)
				cycles = append(cycles, append(slices.Clone(stack[i:]), a))
			}
		}
		stack = stack[:len(stack)-1]
		state[n] = done
	}
	for _, n := range slices.Sorted(maps.Keys(m.Jobs)) {
		if state[n] == unseen {
			visit(n)
		}
	}
	return cycles
}
