package stubs_test

import (
	"crypto/sha256"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/stubs"
	"github.com/SaadoGit/ciproxy/internal/stubs/stubstest"
)

var update = flag.Bool("update", false, "rewrite testdata golden files")

const rev = "0123456789abcdef0123456789abcdef01234567"

func fixtureManifest(t *testing.T) *manifest.Manifest {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "manifest.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func installs(t *testing.T) map[string]stubs.Install {
	t.Helper()
	src, err := stubs.ParseInstall("source@" + rev)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]stubs.Install{"source": src, "release": releaseInstall(t, "v0.1.0")}
}

// fakeSums is the SHA256SUMS of a release that was never built: each checksum
// is the SHA-256 of the archive's own name, so it is fixed and obviously not a
// real archive's.
func fakeSums(tag string) string {
	var b strings.Builder
	for _, p := range stubs.ReleasePlatforms() {
		name := stubs.ArchiveName(tag, p)
		fmt.Fprintf(&b, "%x  %s\n", sha256.Sum256([]byte(name)), name)
	}
	return b.String()
}

func releaseInstall(t *testing.T, tag string) stubs.Install {
	t.Helper()
	in, err := stubs.ParseReleaseSums(tag, []byte(fakeSums(tag)))
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func TestInit_GoldenStubs(t *testing.T) {
	m := fixtureManifest(t)
	gens := map[string]func(*manifest.Manifest, stubs.Install) ([]byte, error){"github": stubs.GitHub, "codemagic": stubs.Codemagic}
	for _, vendor := range slices.Sorted(maps.Keys(gens)) {
		for _, mode := range slices.Sorted(maps.Keys(installs(t))) {
			t.Run(vendor+"_"+mode, func(t *testing.T) {
				got, err := gens[vendor](m, installs(t)[mode])
				if err != nil {
					t.Fatal(err)
				}
				golden := filepath.Join("testdata", vendor+"_"+mode+".yml")
				if *update {
					if err := os.WriteFile(golden, got, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				want, err := os.ReadFile(golden)
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != string(want) {
					t.Errorf("stub differs from %s (run with -update if intended):\n%s", golden, got)
				}
			})
		}
	}
}

func TestStub_ContractMatchesAdapters(t *testing.T) {
	m := fixtureManifest(t)
	for mode, in := range installs(t) {
		data, err := stubs.GitHub(m, in)
		if err != nil {
			t.Fatal(err)
		}
		g := stubstest.DecodeGitHub(t, data)
		// The five dispatch inputs an adapter sends, no more and no fewer.
		var inputs []string
		for name := range g.On.Dispatch.Inputs {
			inputs = append(inputs, name)
		}
		want := slices.Sorted(maps.Keys(stubs.GitHubInputs{}.Map()))
		if slices.Sort(inputs); !slices.Equal(inputs, want) {
			t.Errorf("%s: inputs %v, want %v", mode, inputs, want)
		}
		if g.RunName != stubs.RunNameTemplate {
			t.Errorf("%s: run-name %q, want %q", mode, g.RunName, stubs.RunNameTemplate)
		}
		if !maps.Equal(g.Permissions, map[string]string{"contents": "read"}) {
			t.Errorf("%s: permissions %v", mode, g.Permissions)
		}
		job := g.Jobs["exec"]
		if job.RunsOn != "${{ inputs.runs_on }}" || !strings.Contains(job.TimeoutMinutes, "inputs.timeout_min") {
			t.Errorf("%s: runs-on %q timeout-minutes %q", mode, job.RunsOn, job.TimeoutMinutes)
		}
		for env, input := range stubs.GitHubEnv {
			if got := job.Env[env]; got != "${{ inputs."+input+" }}" {
				t.Errorf("%s: %s = %q, want the %s input", mode, env, got, input)
			}
		}
		co := g.Step(t, "actions/checkout@")
		if co.With["ref"] != "${{ inputs.sha }}" || co.With["persist-credentials"] != false {
			t.Errorf("%s: checkout %v", mode, co.With)
		}
		if run := g.Step(t, "Run job").Run; run != stubs.ExecCommand() {
			t.Errorf("%s: exec step runs %q, want %q", mode, run, stubs.ExecCommand())
		}
		plan := g.Step(t, "Cache plan")
		for _, key := range []string{stubs.PlanKey, stubs.PlanRestoreKey, stubs.PlanPaths} {
			if !strings.Contains(plan.Run, key) {
				t.Errorf("%s: plan step does not read %q", mode, key)
			}
		}
		if !strings.Contains(plan.Run, strings.Join(stubs.PlanArgs(`"$`+stubs.EnvJob+`"`), " ")) {
			t.Errorf("%s: plan step does not run %v", mode, stubs.PlanArgs("$CIPROXY_JOB"))
		}
		cache := g.Step(t, "actions/cache@")
		for with, key := range map[string]string{"key": stubs.PlanKey, "restore-keys": stubs.PlanRestoreKey, "path": stubs.PlanPaths} {
			if cache.With[with] != "${{ steps.plan.outputs."+key+" }}" {
				t.Errorf("%s: cache %s = %v", mode, with, cache.With[with])
			}
		}
		up := g.Step(t, "actions/upload-artifact@")
		if up.If != "always()" || up.With["name"] != stubs.ArtifactName("${{ inputs.attempt }}") || up.With["path"] != stubs.OutDir {
			t.Errorf("%s: upload step %+v", mode, up)
		}
		for _, s := range g.Steps(t) {
			if s.Uses != "" && !regexp.MustCompile(`@[0-9a-f]{40}$`).MatchString(strings.Fields(s.Uses)[0]) {
				t.Errorf("%s: action %q is not pinned by commit SHA", mode, s.Uses)
			}
		}

		cm, err := stubs.Codemagic(m, in)
		if err != nil {
			t.Fatal(err)
		}
		wfs := stubstest.DecodeCodemagic(t, cm)
		if got := slices.Sorted(maps.Keys(wfs)); !slices.Equal(got, []string{"ciproxy-linux", "ciproxy-macos"}) {
			t.Fatalf("%s: workflows %v", mode, got)
		}
		for name, wf := range wfs {
			if len(wf.Scripts) != 2 || wf.Scripts[1].Script != stubs.ExecCommand() {
				t.Errorf("%s/%s: scripts %+v", mode, name, wf.Scripts)
			}
			if !slices.Equal(wf.Artifacts, []string{stubs.OutDir + "/**"}) {
				t.Errorf("%s/%s: artifacts %v", mode, name, wf.Artifacts)
			}
			if wf.MaxBuildDuration != 46 { // longest job timeout (defaults.timeout 45m) plus a minute
				t.Errorf("%s/%s: max_build_duration %d", mode, name, wf.MaxBuildDuration)
			}
		}
		// The variables the stub reads are the ones the adapter sends.
		for env := range stubs.CodemagicVariables("a", "j", "s") {
			if !strings.Contains(stubs.ExecCommand(), "$"+env) {
				t.Errorf("exec command does not read %s", env)
			}
		}
	}
}

// guarded evaluates the shape secretBindings emits, `(inputs.job == 'a' || …)
// && secrets.X || ”`, for one job name with GitHub's case-insensitive ==, and
// returns whether the secret is bound.
func guarded(t *testing.T, expr, job, secret string) bool {
	t.Helper()
	m := regexp.MustCompile(`^(?:\((.+)\)|(inputs\.job == '[^']+')) && secrets\.` + secret + ` \|\| ''$`).FindStringSubmatch(expr)
	if m == nil {
		t.Fatalf("expression %q is not a guarded secret expression", expr)
	}
	for _, name := range regexp.MustCompile(`inputs\.job == '([^']+)'`).FindAllStringSubmatch(m[1]+m[2], -1) {
		if strings.EqualFold(name[1], job) {
			return true
		}
	}
	return false
}

func TestInit_SecretsScopedToJob(t *testing.T) {
	m := fixtureManifest(t)
	for mode, in := range installs(t) {
		data, err := stubs.GitHub(m, in)
		if err != nil {
			t.Fatal(err)
		}
		g := stubstest.DecodeGitHub(t, data)
		bound := map[string]string{} // secret name -> expression, from the exec step only
		for _, s := range g.Steps(t) {
			for name, expr := range s.Env {
				if strings.Contains(expr, "secrets.") {
					if s.Name != "Run job" {
						t.Errorf("%s: secret %s bound in step %q: only the exec step may see one", mode, name, s.Name)
					}
					bound[name] = expr
				}
			}
			if strings.Contains(s.Run, "${{") {
				t.Errorf("%s: step %q interpolates an expression into run:\n%s", mode, s.Name, s.Run)
			}
		}
		if got := slices.Sorted(maps.Keys(bound)); !slices.Equal(got, []string{"DEPLOY_TOKEN", "NUGET_KEY"}) {
			t.Fatalf("%s: bound secrets %v", mode, got)
		}
		cases := map[string]map[string]bool{ // job -> secret -> bound
			"publish": {"NUGET_KEY": true, "DEPLOY_TOKEN": false},
			"deploy":  {"NUGET_KEY": true, "DEPLOY_TOKEN": true},
			"fast":    {"NUGET_KEY": false, "DEPLOY_TOKEN": false},
			"ios":     {"NUGET_KEY": false, "DEPLOY_TOKEN": false},
		}
		for job, secrets := range cases {
			for secret, want := range secrets {
				expr := strings.TrimSuffix(strings.TrimPrefix(bound[secret], "${{ "), " }}")
				if got := guarded(t, expr, job, secret); got != want {
					t.Errorf("%s: job %s gets %s = %v, want %v", mode, job, secret, got, want)
				}
			}
		}
		// Every secrets. reference in the file is one of those guarded expressions.
		refs := strings.Count(string(data), "secrets.")
		if refs != len(bound) {
			t.Errorf("%s: %d secrets. references, %d guarded bindings", mode, refs, len(bound))
		}
		// Inputs sit only in env, with, run-name, runs-on, timeout-minutes and if; never in a script.
		for _, line := range strings.Split(string(data), "\n") {
			if strings.Contains(line, "inputs.") && strings.HasPrefix(strings.TrimSpace(line), "run:") {
				t.Errorf("%s: input in a run line: %s", mode, line)
			}
		}
	}

	// Case-insensitive == would hand publish's secret to Publish: refused.
	clash, err := manifest.Parse([]byte("version: 1\nproject: example-app\njobs:\n  publish: {secrets: [NUGET_KEY], run: [./p.sh]}\n  Publish: {run: [./q.sh]}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stubs.GitHub(clash, installs(t)["release"]); err == nil || !strings.Contains(err.Error(), "differ only by case") {
		t.Errorf("job names differing by case: err %v", err)
	}
}

func TestStub_RefusesUnsafeNames(t *testing.T) {
	for _, secret := range []string{"GITHUB_TOKEN", "CIPROXY_JOB", "a-b"} {
		m := &manifest.Manifest{Jobs: map[string]manifest.Job{"j": {Secrets: []string{secret}}}}
		if _, err := stubs.GitHub(m, installs(t)["release"]); err == nil {
			t.Errorf("secret %q accepted", secret)
		}
	}
	if _, err := stubs.GitHub(fixtureManifest(t), stubs.Install{Mode: stubs.InstallSource, Rev: "x'; echo pwned"}); err == nil {
		t.Error("an unsafe revision was written into a stub")
	}
	if _, err := stubs.GitHub(fixtureManifest(t), stubs.Install{}); err == nil {
		t.Error("no install mode accepted")
	}
}

func TestStub_ReleaseInstallPinsEveryPlatform(t *testing.T) {
	in := releaseInstall(t, "v0.1.0")
	data, err := stubs.GitHub(fixtureManifest(t), in)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range stubs.ReleasePlatforms() {
		name := stubs.ArchiveName("v0.1.0", p)
		want := fmt.Sprintf("platform=%s; want=%x ;;", p, sha256.Sum256([]byte(name)))
		if !strings.Contains(string(data), want) {
			t.Errorf("stub lacks %q", want)
		}
	}
	if want := stubs.ReleaseBaseURL + "v0.1.0/ciproxy_0.1.0_${platform}.tar.gz"; !strings.Contains(string(data), want) {
		t.Errorf("stub does not download %s", want)
	}
	if strings.Contains(string(data), strings.Repeat("0", 64)) {
		t.Error("a placeholder checksum is in the stub")
	}

	// A release install that pins nothing, or something unsafe, never reaches a file.
	broken := map[string]stubs.Install{
		"no version":     {Mode: stubs.InstallRelease, Sums: in.Sums},
		"no sums":        {Mode: stubs.InstallRelease, Version: "v0.1.0"},
		"dev version":    {Mode: stubs.InstallRelease, Version: "dev", Sums: in.Sums},
		"unsafe version": {Mode: stubs.InstallRelease, Version: "v0.1.0$(id)", Sums: in.Sums},
		"short sum":      {Mode: stubs.InstallRelease, Version: "v0.1.0", Sums: map[string]string{"linux_amd64": "abc"}},
	}
	for name, bad := range broken {
		for vendor, gen := range map[string]func(*manifest.Manifest, stubs.Install) ([]byte, error){"github": stubs.GitHub, "codemagic": stubs.Codemagic} {
			if _, err := gen(fixtureManifest(t), bad); err == nil {
				t.Errorf("%s/%s: accepted", vendor, name)
			}
		}
	}
	missing := maps.Clone(in.Sums)
	delete(missing, "windows_amd64")
	if _, err := stubs.GitHub(fixtureManifest(t), stubs.Install{Mode: stubs.InstallRelease, Version: "v0.1.0", Sums: missing}); err == nil || !strings.Contains(err.Error(), "ciproxy_0.1.0_windows_amd64.tar.gz") {
		t.Errorf("missing platform: %v", err)
	}
}

func TestParseReleaseSums(t *testing.T) {
	good := fakeSums("v1.2.3-rc.1")
	t.Run("accepts text mode, binary mode, extra files, CRLF and blank lines", func(t *testing.T) {
		lines := strings.Split(strings.TrimSpace(good), "\n")
		lines[1] = strings.Replace(lines[1], "  ", " *", 1)
		text := strings.Join(lines, "\r\n") + "\r\n\n" + strings.Repeat("a", 64) + "  other.txt\n"
		in, err := stubs.ParseReleaseSums("v1.2.3-rc.1", []byte(text))
		if err != nil {
			t.Fatal(err)
		}
		if in.Version != "v1.2.3-rc.1" || len(in.Sums) != 5 || in.Sums["linux_arm64"] != fmt.Sprintf("%x", sha256.Sum256([]byte("ciproxy_1.2.3-rc.1_linux_arm64.tar.gz"))) {
			t.Errorf("got %+v", in)
		}
	})
	dupe := good + strings.Repeat("b", 64) + "  ciproxy_1.2.3-rc.1_linux_amd64.tar.gz\n"
	for name, c := range map[string]struct{ tag, text, want string }{
		"missing platform": {"v1.2.3-rc.1", strings.Join(strings.Split(good, "\n")[:4], "\n"), "ciproxy_1.2.3-rc.1_windows_amd64.tar.gz"},
		"another version":  {"v1.2.4", good, "ciproxy_1.2.4_"},
		"empty":            {"v1.2.3-rc.1", "", "lists no checksum"},
		"bad checksum":     {"v1.2.3-rc.1", "XYZ  ciproxy_1.2.3-rc.1_linux_amd64.tar.gz\n", "line 1"},
		"upper case":       {"v1.2.3-rc.1", strings.ToUpper(strings.Repeat("a", 64)) + "  ciproxy_1.2.3-rc.1_linux_amd64.tar.gz\n", "line 1"},
		"no file name":     {"v1.2.3-rc.1", strings.Repeat("a", 64) + "\n", "line 1"},
		"conflicting dupe": {"v1.2.3-rc.1", dupe, "twice"},
		"dev":              {"dev", good, "not a release tag"},
	} {
		if _, err := stubs.ParseReleaseSums(c.tag, []byte(c.text)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error mentioning %q", name, err, c.want)
		}
	}
}

func TestReleaseNaming(t *testing.T) {
	if got := stubs.ReleasePlatforms(); !slices.Equal(got, []string{"linux_amd64", "linux_arm64", "darwin_amd64", "darwin_arm64", "windows_amd64"}) {
		t.Errorf("platforms %v: DESIGN §1 lists five targets", got)
	}
	if got := stubs.ArchiveName("v0.1.0", "windows_amd64"); got != "ciproxy_0.1.0_windows_amd64.tar.gz" {
		t.Errorf("archive %q", got)
	}
	if stubs.BinaryName("windows_amd64") != "ciproxy.exe" || stubs.BinaryName("linux_arm64") != "ciproxy" {
		t.Error("binary names")
	}
	for tag, ok := range map[string]bool{"v0.1.0": true, "v10.20.30-rc.1": true, "v0.1.0-test": true, "dev": false, "0.1.0": false, "v1.2": false, "v01.2.3": false, "v1.2.3-": false, "v1.2.3;x": false, "v1.2.3-a/b": false, "": false} {
		if stubs.ValidReleaseTag(tag) != ok {
			t.Errorf("ValidReleaseTag(%q) = %v", tag, !ok)
		}
	}
}
