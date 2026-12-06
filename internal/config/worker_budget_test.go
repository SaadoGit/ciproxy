package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
)

func TestWorkerStorageCapsAndDockerOnly(t *testing.T) {
	t.Run("valid caps and docker_only", func(t *testing.T) {
		p := writeTempConfig(t, `
providers:
  - id: docker-1
    type: worker
    trust: private-vm
    token: env:W_TOK
    power:
      driver: oci
      instance_id: ocid1.instance.oc1.example.aaaa
      platforms: ["linux/amd64"]
      docker_only: true
worker:
  id: docker-1
  hub: http://127.0.0.1:7878
  token: env:W_TOK
  max_work_gb: 20
  min_free_disk_gb: 5
  ws_ttl: 7d
  docker_max_gb: 15
  docker_only: true
`)
		cfg, err := config.LoadWith(p, func(string) string { return "" })
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !cfg.Providers[0].Power.DockerOnly || !cfg.Providers[0].Power.Docker {
			t.Fatalf("power docker_only should imply docker: %+v", cfg.Providers[0].Power)
		}
		w := cfg.Worker
		if w.MaxWorkGB != 20 || w.MinFreeDiskGB != 5 || w.WSTTL.Std() != 7*24*time.Hour || w.DockerMaxGB != 15 || !w.DockerOnly {
			t.Fatalf("worker = %+v", w)
		}
	})

	cases := []struct {
		name string
		line string
		want string
	}{
		{"negative max_work_gb", "max_work_gb: -1", "worker.max_work_gb"},
		{"negative min_free_disk_gb", "min_free_disk_gb: -2", "worker.min_free_disk_gb"},
		{"negative docker_max_gb", "docker_max_gb: -3", "worker.docker_max_gb"},
		{"invalid ws_ttl", "ws_ttl: -5m", "invalid duration"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeTempConfig(t, "worker:\n  id: w1\n  hub: http://127.0.0.1:7878\n  token: env:W_TOK\n  "+tc.line+"\n")
			_, err := config.LoadWith(p, func(string) string { return "" })
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}
