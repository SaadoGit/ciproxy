package config_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
)

func TestPowerConfig_HetznerAndEphemeral(t *testing.T) {
	t.Run("hetzner ephemeral defaults and json roundtrip", func(t *testing.T) {
		p := writeTempConfig(t, `
providers:
  - id: hz-burst
    type: worker
    trust: private-vm
    priority: 105
    token: env:W_TOK
    power:
      driver: hetzner
      mode: ephemeral
      api_token: env:HETZNER_TOKEN
      tailscale_auth_key: env:TS_AUTH_KEY
      server_type: cax21
      location: fsn1
      platforms: ["linux/arm64"]
      hub_url: http://hub.example.internal:7878
`)
		cfg, err := config.LoadWith(p, func(string) string { return "" })
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		pw := cfg.Providers[0].Power
		if pw.Mode != config.PowerModeEphemeral || pw.Image != "ubuntu-24.04" || pw.MaxUptime.Std() != 2*time.Hour || !pw.DockerOnly || !pw.Docker || pw.WorkerSlots != 2 {
			t.Fatalf("unexpected hetzner ephemeral defaults: %+v", pw)
		}
		raw, err := json.Marshal(pw)
		if err != nil {
			t.Fatal(err)
		}
		var decoded config.Power
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.Driver != config.PowerDriverHetzner || decoded.MaxUptime != pw.MaxUptime || decoded.ServerType != "cax21" {
			t.Fatalf("roundtrip = %+v, want %+v", decoded, pw)
		}
	})

	t.Run("oci ephemeral valid", func(t *testing.T) {
		pw := &config.Power{
			Driver:             config.PowerDriverOCI,
			Mode:               config.PowerModeEphemeral,
			TailscaleAuthKey:   "env:TS_AUTH_KEY",
			CompartmentID:      "ocid1.compartment.oc1..example",
			AvailabilityDomain: "AD-1",
			SubnetID:           "ocid1.subnet.oc1..example",
			ImageID:            "ocid1.image.oc1..example",
			Shape:              "VM.Standard.A1.Flex",
			OCPUs:              4,
			MemoryGB:           24,
			Platforms:          []string{"linux/arm64"},
		}
		config.ApplyPowerDefaults(pw)
		if err := config.ValidatePower(pw); err != nil {
			t.Fatalf("ValidatePower: %v", err)
		}
	})

	t.Run("hetzner stop valid", func(t *testing.T) {
		pw := &config.Power{
			Driver:   config.PowerDriverHetzner,
			Mode:     config.PowerModeStop,
			APIToken: "env:HETZNER_TOKEN",
			ServerID: "123456",
		}
		config.ApplyPowerDefaults(pw)
		if err := config.ValidatePower(pw); err != nil {
			t.Fatalf("ValidatePower: %v", err)
		}
	})

	cases := []struct {
		name string
		pw   config.Power
		want string
	}{
		{"invalid mode", config.Power{Driver: "oci", Mode: "destroy", InstanceID: "i"}, "power.mode"},
		{"azure refuses ephemeral", config.Power{Driver: "azure", Mode: "ephemeral", TailscaleAuthKey: "env:TS", ResourceGroup: "rg", VMName: "vm"}, "ephemeral mode is only supported"},
		{"hetzner ephemeral missing tailscale key", config.Power{Driver: "hetzner", Mode: "ephemeral", APIToken: "env:HZ", ServerType: "cax21", Location: "fsn1"}, "tailscale_auth_key: required"},
		{"hetzner ephemeral missing server_type", config.Power{Driver: "hetzner", Mode: "ephemeral", APIToken: "env:HZ", TailscaleAuthKey: "env:TS", Location: "fsn1"}, "server_type: required"},
		{"hetzner stop missing server_id", config.Power{Driver: "hetzner", Mode: "stop", APIToken: "env:HZ"}, "server_id: required"},
		{"oci ephemeral missing fields", config.Power{Driver: "oci", Mode: "ephemeral", TailscaleAuthKey: "env:TS"}, "compartment_id: required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pw := tc.pw
			config.ApplyPowerDefaults(&pw)
			err := config.ValidatePower(&pw)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}
