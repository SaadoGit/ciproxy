package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

func TestPrintProviders_WorkerLoadReason(t *testing.T) {
	worker := func(l wire.WorkerLoad) []wire.ProviderStatus {
		return []wire.ProviderStatus{{ID: "mac-1", Type: "worker", Trust: "private-vm", Healthy: true,
			Worker: &wire.WorkerState{Caps: wire.WorkerCaps{OS: "linux", Arch: "amd64"}, Load: l}}}
	}
	cases := []struct {
		name string
		load wire.WorkerLoad
		want string
		not  string
	}{
		{"disk low", wire.WorkerLoad{CPU: 0.1, MemFreeMB: 8192, Reason: "disk low"}, "NOT accepting (disk low)", "cpu 0.10"},
		{"docker unavailable", wire.WorkerLoad{Reason: "docker unavailable"}, "NOT accepting (docker unavailable)", "mem free"},
		{"cpu and memory", wire.WorkerLoad{CPU: 0.93, MemFreeMB: 512}, "NOT accepting (cpu 0.93, mem free 512 MB)", "disk low"},
		{"accepting", wire.WorkerLoad{Accepting: true}, "accepting", "NOT accepting"},
	}
	for _, c := range cases {
		var out bytes.Buffer
		printProviders(&out, worker(c.load), false)
		if got := out.String(); !strings.Contains(got, c.want) || strings.Contains(got, c.not) {
			t.Errorf("%s: output %q, want it to hold %q and not %q", c.name, got, c.want, c.not)
		}
	}
}

func TestPrintProviders_WorkerContainerPlatform(t *testing.T) {
	var out bytes.Buffer
	printProviders(&out, []wire.ProviderStatus{{ID: "win-1", Type: "worker", Trust: "local", Healthy: true,
		Worker: &wire.WorkerState{Caps: wire.WorkerCaps{OS: "windows", Arch: "amd64", Docker: true, ContainerPlatform: "linux/amd64"},
			Load: wire.WorkerLoad{Accepting: true}}}}, false)
	if got := out.String(); !strings.Contains(got, "worker windows/amd64 +linux/amd64 (docker) accepting") {
		t.Fatalf("output %q, want both platforms", got)
	}
}
