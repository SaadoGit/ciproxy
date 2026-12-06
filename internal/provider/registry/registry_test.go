package registry

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/fsstore"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/store"
)

func deps(t *testing.T, yaml string, env map[string]string) Deps {
	t.Helper()
	home := t.TempDir()
	path := filepath.Join(home, "config.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadWith(path, func(k string) string {
		if k == "CIPROXY_HOME" {
			return home
		}
		return env[k]
	})
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	db, err := store.Open(filepath.Join(home, "ciproxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	files, err := fsstore.Open(home, fsstore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { files.Close() })
	return Deps{Config: cfg, Home: home, DB: db, Files: files}
}

func TestBuild_WorkersInConfigOrderWithHandler(t *testing.T) {
	d := deps(t, `providers:
  - {id: mac-1, type: worker, trust: local, priority: 100, token: "env:W1"}
  - {id: linux-arm-1, type: worker, trust: private-vm, priority: 80, token: "env:W2"}
`, map[string]string{"W1": "worker-token-one", "W2": "worker-token-two"})
	ps, h, err := Build(d)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if h == nil {
		t.Fatal("no worker handler")
	}
	if len(ps) != 2 || ps[0].Info().ID != "mac-1" || ps[1].Info().ID != "linux-arm-1" {
		t.Fatalf("providers = %v", ps)
	}
	if i := ps[1].Info(); i.Trust != provider.TrustPrivateVM || i.Priority != 80 || i.Ref != provider.RefNone {
		t.Fatalf("info = %+v", i)
	}
}

func TestBuildServer_AlwaysConstructsWorkerServer(t *testing.T) {
	ps, srv, err := BuildServer(deps(t, "{}\n", nil))
	if err != nil || srv == nil || len(ps) != 0 {
		t.Fatalf("BuildServer = %v, %v, %v; want empty providers and non-nil server", ps, srv, err)
	}
	ps2, h, err := Build(deps(t, "{}\n", nil))
	if err != nil || h == nil || len(ps2) != 0 {
		t.Fatalf("Build = %v, %v, %v; want empty providers and non-nil handler", ps2, h, err)
	}
}

func TestBuild_RefusesSharedWorkerToken(t *testing.T) {
	d := deps(t, `providers:
  - {id: mac-1, type: worker, trust: local, token: "env:W"}
  - {id: mac-2, type: worker, trust: local, token: "env:W"}
`, map[string]string{"W": "same-worker-token"})
	_, _, err := Build(d)
	if err == nil || !strings.Contains(err.Error(), "same token") || strings.Contains(err.Error(), "same-worker-token") {
		t.Fatalf("err = %v; want a refusal that does not echo the token", err)
	}
}

func TestBuild_CodemagicAndCredentials(t *testing.T) {
	d := deps(t, `projects: {example-app: {remote: {url: "https://git.example.com/example-org/example-app.git", token: "env:R"}}}
providers:
  - {id: cm, type: codemagic, token: "env:C", projects: {example-app: {app_id: "app-1", workflows: {macos/arm64: ciproxy-macos}}}}
`, map[string]string{"C": "codemagic-token-1", "R": "remote-push-token"})
	ps, h, err := Build(d)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if h == nil || len(ps) != 1 || ps[0].Info().Type != "codemagic" {
		t.Fatalf("providers = %v, handler %v", ps, h)
	}
	creds, err := Credentials(d.Config)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(creds, ",") != "codemagic-token-1,remote-push-token" {
		t.Fatalf("credentials = %d values, want the provider token and the remote token", len(creds))
	}
}

func TestBuild_GitHubActions(t *testing.T) {
	d := deps(t, `providers:
  - {id: gha, type: github-actions, token: "env:G", projects: {example-app: {repo: example-org/example-app, workflow: ciproxy.yml, default_branch: main}}, runners: {linux/amd64: ubuntu-24.04}}
`, map[string]string{"G": "dispatch-token"})
	ps, _, err := Build(d)
	if err != nil || len(ps) != 1 || ps[0].Info().Type != "github-actions" || ps[0].Info().Ref != provider.RefReachable {
		t.Fatalf("Build = %v, %v", ps, err)
	}
}

func TestBuildPowerWith(t *testing.T) {
	d := deps(t, `providers:
  - id: vm-1
    type: worker
    trust: private-vm
    priority: 100
    token: "env:W1"
    power:
      driver: command
      wake_cmd: ["echo", "wake"]
      sleep_cmd: ["echo", "sleep"]
`, map[string]string{"W1": "worker-token-one"})
	ctrls, err := BuildPowerWith(d.Config, "http://hub.example.internal:7878", "http://standby.example.internal:7878")
	if err != nil {
		t.Fatalf("BuildPowerWith: %v", err)
	}
	ctrl := ctrls["vm-1"]
	if ctrl == nil || ctrl.Driver() != config.PowerDriverCommand {
		t.Fatalf("ctrl = %v, want command controller", ctrl)
	}
}
