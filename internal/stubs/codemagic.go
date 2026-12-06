package stubs

import (
	"maps"
	"slices"
	"time"

	"github.com/SaadoGit/ciproxy/internal/manifest"
)

// codemagicInstances are the platforms a Codemagic stub covers and the
// machine type of each; a job that needs another platform has no Codemagic
// workflow. Codemagic's longest build is 120 minutes.
var codemagicInstances = map[string]string{"macos": "mac_mini_m2", "linux": "linux_x2"}

const codemagicMaxMinutes = 120

type codemagicWorkflow struct {
	Name, Instance string
	Minutes        int
}

type codemagicData struct {
	Install             Install
	Source              bool
	InstallScript       string
	OutDir, ExecCommand string
	Secrets             []string
	Workflows           []codemagicWorkflow
}

// codemagicPlatforms are the platforms that get a workflow, named
// `ciproxy-<os>` as in the provider config's `workflows: {macos/arm64:
// ciproxy-macos}` (§2.2): those some job's requires.os names. A manifest
// naming none gets macos, Codemagic's reason to be a provider.
func codemagicPlatforms(m *manifest.Manifest) []string {
	need := map[string]bool{}
	for _, j := range m.Jobs {
		for _, os := range j.Requires.OS {
			if _, ok := codemagicInstances[os]; ok {
				need[os] = true
			}
		}
	}
	if len(need) == 0 {
		need["macos"] = true
	}
	return slices.Sorted(maps.Keys(need))
}

// Codemagic renders codemagic.yaml (§7.4): one workflow per platform, each
// installing ciproxy and running the attempt. Codemagic cannot scope a secret
// to one job of a shared workflow; `exec` passes a job only the secrets it
// declares (§6.2), so the stub never names a secret value.
func Codemagic(m *manifest.Manifest, in Install) ([]byte, error) {
	if err := checkInstall(in); err != nil {
		return nil, err
	}
	script, err := installScript(in)
	if err != nil {
		return nil, err
	}
	secrets, err := secretBindings(m)
	if err != nil {
		return nil, err
	}
	d := codemagicData{Install: in, Source: in.Mode == InstallSource, InstallScript: script, OutDir: OutDir, ExecCommand: ExecCommand()}
	for _, s := range secrets {
		d.Secrets = append(d.Secrets, s.Name)
	}
	// One shared workflow runs any job of its platform: it must outlast the longest.
	longest := time.Duration(0)
	for _, j := range m.Jobs {
		t := time.Duration(j.Timeout)
		if t == 0 {
			t = time.Duration(m.Defaults.Timeout)
		}
		if t == 0 {
			t = manifest.BuiltinTimeout
		}
		longest = max(longest, t)
	}
	minutes := min(int(longest.Minutes())+1, codemagicMaxMinutes)
	for _, os := range codemagicPlatforms(m) {
		d.Workflows = append(d.Workflows, codemagicWorkflow{Name: "ciproxy-" + os, Instance: codemagicInstances[os], Minutes: minutes})
	}
	return render("codemagic.yml.tmpl", d)
}
