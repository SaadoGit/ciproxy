package stubs

import (
	"github.com/SaadoGit/ciproxy/internal/manifest"
)

type githubInput struct{ Name, Desc string }

type githubEnv struct{ Name, Input string }

type githubData struct {
	Install                                Install
	Source                                 bool
	InstallScript                          string
	RunName, Artifact, OutDir, ExecCommand string
	PlanKey, PlanRestoreKey, PlanPaths     string
	Inputs                                 []githubInput
	Env                                    []githubEnv
	Secrets                                []secretBinding
}

// GitHub renders .github/workflows/ciproxy.yml (§7.2) for the manifest's
// hosted secrets and the install mode. Every name comes from contract.go.
func GitHub(m *manifest.Manifest, in Install) ([]byte, error) {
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
	d := githubData{
		Install: in, Source: in.Mode == InstallSource, InstallScript: script,
		RunName: RunNameTemplate, Artifact: ArtifactName("${{ inputs." + InputAttempt + " }}"), OutDir: OutDir, ExecCommand: ExecCommand(),
		PlanKey: PlanKey, PlanRestoreKey: PlanRestoreKey, PlanPaths: PlanPaths,
		Inputs: []githubInput{
			{InputAttempt, "attempt ID"}, {InputJob, "manifest job to run"}, {InputSHA, "commit to check out and verify"},
			{InputRunsOn, "runner label"}, {InputTimeoutMin, "job timeout in minutes"},
		},
		Secrets: secrets,
	}
	for _, env := range []string{EnvAttempt, EnvJob, EnvSHA} {
		d.Env = append(d.Env, githubEnv{env, GitHubEnv[env]})
	}
	return render("github.yml.tmpl", d)
}
