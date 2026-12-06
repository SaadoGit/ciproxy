package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
)

func writeTempConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPowerConfigDefaultsAndValidation(t *testing.T) {
	t.Run("oci defaults", func(t *testing.T) {
		p := writeTempConfig(t, `
providers:
  - id: vm-1
    type: worker
    trust: private-vm
    priority: 110
    token: env:W1_TOK
    power:
      driver: oci
      instance_id: ocid1.instance.oc1.example.aaaa
      platforms: ["linux/arm64"]
      docker: true
      tags: [gpu]
`)
		cfg, err := config.LoadWith(p, func(string) string { return "" })
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		pw := cfg.Providers[0].Power
		if pw == nil {
			t.Fatal("expected power block")
		}
		if pw.IdleTimeout.Std() != 15*time.Minute {
			t.Fatalf("idle_timeout = %v, want 15m", pw.IdleTimeout.Std())
		}
		if pw.WakeTimeout.Std() != 3*time.Minute {
			t.Fatalf("wake_timeout = %v, want 3m", pw.WakeTimeout.Std())
		}
		if pw.Auth != "config" {
			t.Fatalf("auth = %q, want config", pw.Auth)
		}
	})

	t.Run("azure and command valid", func(t *testing.T) {
		p := writeTempConfig(t, `
providers:
  - id: az-1
    type: worker
    trust: private-vm
    token: env:W1_TOK
    power:
      driver: azure
      resource_group: example-rg
      vm_name: example-vm
      subscription: 00000000-0000-0000-0000-000000000000
      idle_timeout: 10m
      wake_timeout: 2m
      wake_penalty: 25
  - id: cmd-1
    type: worker
    trust: local
    token: env:W2_TOK
    power:
      driver: command
      wake_cmd: ["/usr/local/bin/wake-vm", "cmd-1"]
      sleep_cmd: ["/usr/local/bin/sleep-vm", "cmd-1"]
      state_cmd: ["/usr/local/bin/state-vm", "cmd-1"]
`)
		if _, err := config.LoadWith(p, func(string) string { return "" }); err != nil {
			t.Fatalf("Load: %v", err)
		}
	})

	cases := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "hosted provider refuses power",
			yaml: `
providers:
  - id: gha
    type: github-actions
    token: env:GH_TOK
    power:
      driver: oci
      instance_id: ocid1.instance.oc1.example.aaaa
`,
			want: "only supported on worker providers",
		},
		{
			name: "oci missing instance_id",
			yaml: `
providers:
  - id: vm-1
    type: worker
    trust: private-vm
    token: env:W1_TOK
    power:
      driver: oci
`,
			want: "instance_id: required",
		},
		{
			name: "oci invalid auth",
			yaml: `
providers:
  - id: vm-1
    type: worker
    trust: private-vm
    token: env:W1_TOK
    power:
      driver: oci
      instance_id: ocid1.instance.oc1.example.aaaa
      auth: magic
`,
			want: "want config or instance_principal",
		},
		{
			name: "azure missing vm_name",
			yaml: `
providers:
  - id: az-1
    type: worker
    trust: private-vm
    token: env:W1_TOK
    power:
      driver: azure
      resource_group: example-rg
`,
			want: "vm_name: required",
		},
		{
			name: "command missing sleep_cmd",
			yaml: `
providers:
  - id: cmd-1
    type: worker
    trust: local
    token: env:W1_TOK
    power:
      driver: command
      wake_cmd: ["true"]
`,
			want: "sleep_cmd: required",
		},
		{
			name: "negative wake_penalty and bad platform",
			yaml: `
providers:
  - id: vm-1
    type: worker
    trust: private-vm
    token: env:W1_TOK
    power:
      driver: oci
      instance_id: ocid1.instance.oc1.example.aaaa
      wake_penalty: -5
      platforms: ["linux"]
`,
			want: "wake_penalty: must be non-negative",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeTempConfig(t, tc.yaml)
			_, err := config.LoadWith(p, func(string) string { return "" })
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load err = %v, want substring %q", err, tc.want)
			}
		})
	}
}
