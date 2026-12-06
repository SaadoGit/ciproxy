package stubs

import (
	"bytes"
	"embed"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"text/template"

	"github.com/SaadoGit/ciproxy/internal/manifest"
)

// Files a generated stub is written to, relative to the repository root.
// GitHubPath is the `workflow: ciproxy.yml` of the provider config (§2.2).
const (
	GitHubPath    = ".github/workflows/ciproxy.yml"
	CodemagicPath = "codemagic.yaml"
)

//go:embed templates/*.tmpl
var templateFS embed.FS

// Delimiters are {% %}: GitHub expressions already use {{ }}.
var templates = template.Must(template.New("").Delims("{%", "%}").Funcs(template.FuncMap{
	"indent": func(n int, s string) string {
		pad := strings.Repeat(" ", n)
		return pad + strings.ReplaceAll(strings.TrimSuffix(s, "\n"), "\n", "\n"+pad)
	},
}).ParseFS(templateFS, "templates/*.tmpl"))

func render(name string, data any) ([]byte, error) {
	var b bytes.Buffer
	if err := templates.ExecuteTemplate(&b, name, data); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

var (
	secretRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	jobRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
)

// reservedPrefixes cannot name a hosted secret: GitHub refuses GITHUB_, and
// the others are the stub's own environment.
var reservedPrefixes = []string{"GITHUB_", "RUNNER_", "CIPROXY_"}

// secretBinding is one hosted secret and the jobs that declare it.
type secretBinding struct {
	Name string
	Jobs []string
	Expr string // GitHub expression: the secret for those jobs only, else ''
}

// secretBindings lists every secret any job declares, with its guard (§6.2).
// Names are written into expressions, so they are re-checked here. GitHub
// compares strings case-insensitively, so a job whose name differs from a
// declaring job's only by case would receive the secret: that is refused.
func secretBindings(m *manifest.Manifest) ([]secretBinding, error) {
	jobsOf := map[string][]string{}
	for _, name := range slices.Sorted(maps.Keys(m.Jobs)) {
		if !jobRe.MatchString(name) {
			return nil, fmt.Errorf("job name %q: want [A-Za-z0-9][A-Za-z0-9_-]*", name)
		}
		for _, s := range m.Jobs[name].Secrets {
			if !secretRe.MatchString(s) || slices.ContainsFunc(reservedPrefixes, func(p string) bool { return strings.HasPrefix(strings.ToUpper(s), p) }) {
				return nil, fmt.Errorf("job %s: secret %q cannot be bound by a hosted stub (want [A-Za-z_][A-Za-z0-9_]*, not starting with GITHUB_, RUNNER_ or CIPROXY_)", name, s)
			}
			if !slices.Contains(jobsOf[s], name) {
				jobsOf[s] = append(jobsOf[s], name)
			}
		}
	}
	var out []secretBinding
	for _, s := range slices.Sorted(maps.Keys(jobsOf)) {
		jobs := jobsOf[s]
		for other := range m.Jobs {
			if slices.Contains(jobs, other) {
				continue
			}
			for _, j := range jobs {
				if strings.EqualFold(other, j) {
					return nil, fmt.Errorf("jobs %s and %s differ only by case and %s declares secret %s but %s does not: GitHub compares job names case-insensitively, so rename one", j, other, j, s, other)
				}
			}
		}
		conds := make([]string, len(jobs))
		for i, j := range jobs {
			conds[i] = "inputs.job == '" + j + "'"
		}
		guard := conds[0]
		if len(conds) > 1 {
			guard = "(" + strings.Join(conds, " || ") + ")"
		}
		out = append(out, secretBinding{Name: s, Jobs: jobs, Expr: guard + " && secrets." + s + " || ''"})
	}
	return out, nil
}
