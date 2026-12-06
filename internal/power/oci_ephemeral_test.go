package power

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/config"
)

func TestOCIEphemeralController_StateWakeSleep(t *testing.T) {
	dir := t.TempDir()
	callsFile := filepath.Join(dir, "calls.log")
	stateJSON := filepath.Join(dir, "instances.json")
	capturedUD := filepath.Join(dir, "captured-userdata.sh")
	capturedUDPath := filepath.Join(dir, "captured-userdata.path")
	capturedUDPerm := filepath.Join(dir, "captured-userdata.perm")
	launchArgsFile := filepath.Join(dir, "launch-args.txt")

	// Seed list with:
	// - one TERMINATED instance for our worker (must be ignored by State/Wake/Sleep)
	// - one RUNNING instance for a different worker (must be ignored)
	// - one RUNNING untagged instance (must be ignored)
	initial := `{
  "data": [
    {"id": "ocid1.instance.terminated", "lifecycle-state": "TERMINATED", "freeform-tags": {"ciproxy-worker": "oci-burst"}},
    {"id": "ocid1.instance.other", "lifecycle-state": "RUNNING", "freeform-tags": {"ciproxy-worker": "other-worker"}},
    {"id": "ocid1.instance.untagged", "lifecycle-state": "RUNNING", "freeform-tags": {}}
  ]
}`
	if err := os.WriteFile(stateJSON, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	fakeOCI := writeFakeScript(t, dir, "oci", `
echo "$@" >> "`+callsFile+`"
case "$3" in
  list)
    cat "`+stateJSON+`"
    ;;
  launch)
    printf '%s\n' "$@" > "`+launchArgsFile+`"
    prev=""
    for a in "$@"; do
      if [ "$prev" = "--user-data-file" ]; then
        cp "$a" "`+capturedUD+`"
        printf '%s' "$a" > "`+capturedUDPath+`"
        ls -ld "$a" > "`+capturedUDPerm+`"
      fi
      prev="$a"
    done
    cat <<'EOF' > "`+stateJSON+`"
{
  "data": [
    {"id": "ocid1.instance.terminated", "lifecycle-state": "TERMINATED", "freeform-tags": {"ciproxy-worker": "oci-burst"}},
    {"id": "ocid1.instance.other", "lifecycle-state": "RUNNING", "freeform-tags": {"ciproxy-worker": "other-worker"}},
    {"id": "ocid1.instance.live1", "lifecycle-state": "PROVISIONING", "freeform-tags": {"ciproxy-worker": "oci-burst"}}
  ]
}
EOF
    printf '{"data":{"id":"ocid1.instance.live1","lifecycle-state":"PROVISIONING"}}\n'
    ;;
  terminate)
    printf '{"data":{}}\n'
    ;;
esac
`)

	rawCtrl, err := NewWith(config.Power{
		Driver:             config.PowerDriverOCI,
		Mode:               config.PowerModeEphemeral,
		Auth:               "instance_principal",
		CompartmentID:      "ocid1.compartment.oc1..example",
		AvailabilityDomain: "AD-1",
		SubnetID:           "ocid1.subnet.oc1..example",
		ImageID:            "ocid1.image.oc1..example",
		Shape:              "VM.Standard.A1.Flex",
		BootVolumeGB:       60,
		TailscaleAuthKey:   "env:TS_KEY",
		WorkerTokenRef:     "env:W_TOK",
		Tags:               []string{"oci", "arm64"},
	}, Options{
		WorkerID:     "oci-burst",
		HubURL:       "http://hub.example.internal:7878",
		BackupHubURL: "http://standby.example.internal:7878",
		Resolve: func(ref string) (string, error) {
			switch ref {
			case "env:TS_KEY":
				return "tskey-auth-oci-ephemeral-1234", nil
			case "env:W_TOK":
				return "cpw_oci_ephemeral_token_5678", nil
			default:
				t.Fatalf("unexpected ref %q", ref)
				return "", nil
			}
		},
	})
	if err != nil {
		t.Fatalf("NewWith: %v", err)
	}
	ctrl := rawCtrl.(*ociEphemeralController)
	ctrl.bin = fakeOCI

	ctx := context.Background()

	// Initial state: only TERMINATED + unrelated instances -> StateStopped.
	st, err := ctrl.State(ctx)
	if err != nil || st != StateStopped {
		t.Fatalf("initial State = (%q, %v), want stopped", st, err)
	}

	// First Wake launches an instance.
	if err := ctrl.Wake(ctx); err != nil {
		t.Fatalf("Wake: %v", err)
	}

	// Verify temp user-data file was created with 0600 and deleted after Wake returned.
	udPathBytes, err := os.ReadFile(capturedUDPath)
	if err != nil {
		t.Fatalf("read captured userdata path: %v", err)
	}
	udPath := strings.TrimSpace(string(udPathBytes))
	if udPath == "" {
		t.Fatal("launch did not receive --user-data-file")
	}
	if _, err := os.Stat(udPath); !os.IsNotExist(err) {
		t.Fatalf("temp user-data file %q was not deleted after Wake (stat err=%v)", udPath, err)
	}
	permBytes, _ := os.ReadFile(capturedUDPerm)
	if !strings.HasPrefix(string(permBytes), "-rw-------") {
		t.Errorf("temp user-data file permissions = %q, want -rw------- (0600)", strings.TrimSpace(string(permBytes)))
	}

	// Verify user-data contents.
	udBytes, err := os.ReadFile(capturedUD)
	if err != nil {
		t.Fatalf("read captured userdata: %v", err)
	}
	ud := string(udBytes)
	for _, want := range []string{
		"iptables -I DOCKER-USER -d 169.254.169.254 -j REJECT",
		"iptables -I OUTPUT -m owner --uid-owner ciproxy-worker -d 169.254.169.254 -j REJECT",
		"docker_only: true",
		`backup_hub: "http://standby.example.internal:7878"`,
		"cpw_oci_ephemeral_token_5678",
		"tskey-auth-oci-ephemeral-1234",
	} {
		if !strings.Contains(ud, want) {
			t.Errorf("OCI user-data missing %q\nuser-data:\n%s", want, ud)
		}
	}

	// Verify launch argv: --freeform-tags, default .Flex --shape-config (4/24), --boot-volume-size-in-gbs, --auth.
	argsBytes, err := os.ReadFile(launchArgsFile)
	if err != nil {
		t.Fatal(err)
	}
	argv := strings.Split(strings.TrimSpace(string(argsBytes)), "\n")
	argVal := func(flag string) (string, bool) {
		for i := 0; i < len(argv)-1; i++ {
			if argv[i] == flag {
				return argv[i+1], true
			}
		}
		return "", false
	}
	if tagsRaw, ok := argVal("--freeform-tags"); !ok {
		t.Error("missing --freeform-tags")
	} else {
		var tags map[string]string
		if err := json.Unmarshal([]byte(tagsRaw), &tags); err != nil || tags["ciproxy-worker"] != "oci-burst" {
			t.Errorf("--freeform-tags = %q, want {\"ciproxy-worker\":\"oci-burst\"}", tagsRaw)
		}
	}
	if shapeCfgRaw, ok := argVal("--shape-config"); !ok {
		t.Error("missing --shape-config for .Flex shape")
	} else {
		var sc struct {
			OCPUs       float64 `json:"ocpus"`
			MemoryInGBs float64 `json:"memoryInGBs"`
		}
		if err := json.Unmarshal([]byte(shapeCfgRaw), &sc); err != nil || sc.OCPUs != 4 || sc.MemoryInGBs != 24 {
			t.Errorf("--shape-config = %q, want ocpus=4 memoryInGBs=24", shapeCfgRaw)
		}
	}
	if bv, ok := argVal("--boot-volume-size-in-gbs"); !ok || bv != "60" {
		t.Errorf("--boot-volume-size-in-gbs = (%q, %v), want 60", bv, ok)
	}
	if dn, ok := argVal("--display-name"); !ok || !strings.HasPrefix(dn, "ciproxy-oci-burst-") {
		t.Errorf("--display-name = (%q, %v), want prefix ciproxy-oci-burst-", dn, ok)
	}
	if auth, ok := argVal("--auth"); !ok || auth != "instance_principal" {
		t.Errorf("--auth = (%q, %v), want instance_principal", auth, ok)
	}

	// State after launch (PROVISIONING) -> StateStarting.
	st, err = ctrl.State(ctx)
	if err != nil || st != StateStarting {
		t.Fatalf("State(PROVISIONING) = (%q, %v), want starting", st, err)
	}

	// Second Wake while PROVISIONING MUST be idempotent (zero duplicate launches).
	if err := ctrl.Wake(ctx); err != nil {
		t.Fatalf("second Wake: %v", err)
	}
	callsRaw, _ := os.ReadFile(callsFile)
	if strings.Count(string(callsRaw), "compute instance launch") != 1 {
		t.Fatalf("expected exactly 1 launch call, got:\n%s", string(callsRaw))
	}

	// Seed two active instances (RUNNING + STOPPED) plus TERMINATED and unrelated,
	// verify State precedence (RUNNING) and Sleep terminates both non-TERMINATED matching ones.
	twoActive := `{
  "data": [
    {"id": "ocid1.instance.terminated", "lifecycle-state": "TERMINATED", "freeform-tags": {"ciproxy-worker": "oci-burst"}},
    {"id": "ocid1.instance.other", "lifecycle-state": "RUNNING", "freeform-tags": {"ciproxy-worker": "other-worker"}},
    {"id": "ocid1.instance.live1", "lifecycle-state": "RUNNING", "freeform-tags": {"ciproxy-worker": "oci-burst"}},
    {"id": "ocid1.instance.live2", "lifecycle-state": "STOPPED", "freeform-tags": {"ciproxy-worker": "oci-burst"}}
  ]
}`
	if err := os.WriteFile(stateJSON, []byte(twoActive), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err = ctrl.State(ctx)
	if err != nil || st != StateRunning {
		t.Fatalf("State(RUNNING+STOPPED) = (%q, %v), want running", st, err)
	}

	// Wake while RUNNING must also be a no-op.
	if err := ctrl.Wake(ctx); err != nil {
		t.Fatalf("Wake(RUNNING): %v", err)
	}
	callsRaw, _ = os.ReadFile(callsFile)
	if strings.Count(string(callsRaw), "compute instance launch") != 1 {
		t.Fatalf("expected still 1 launch call, got:\n%s", string(callsRaw))
	}

	// Sleep must terminate live1 and live2, and NOT touch terminated or other.
	if err := ctrl.Sleep(ctx); err != nil {
		t.Fatalf("Sleep: %v", err)
	}
	callsRaw, _ = os.ReadFile(callsFile)
	calls := string(callsRaw)
	if !strings.Contains(calls, "compute instance terminate --instance-id ocid1.instance.live1 --force --auth instance_principal") {
		t.Errorf("missing terminate for live1:\n%s", calls)
	}
	if !strings.Contains(calls, "compute instance terminate --instance-id ocid1.instance.live2 --force --auth instance_principal") {
		t.Errorf("missing terminate for live2:\n%s", calls)
	}
	if strings.Contains(calls, "ocid1.instance.terminated") {
		t.Errorf("Sleep must not terminate already-TERMINATED instance:\n%s", calls)
	}
	if strings.Contains(calls, "ocid1.instance.other") {
		t.Errorf("Sleep must not terminate unrelated instance:\n%s", calls)
	}
}

func TestOCIEphemeralController_NonFlexOmitsShapeConfig(t *testing.T) {
	dir := t.TempDir()
	launchArgsFile := filepath.Join(dir, "launch-args.txt")

	fakeOCI := writeFakeScript(t, dir, "oci", `
case "$3" in
  list)
    printf '{"data":[]}\n'
    ;;
  launch)
    printf '%s\n' "$@" > "`+launchArgsFile+`"
    printf '{"data":{"id":"ocid1.instance.fixed1"}}\n'
    ;;
esac
`)

	rawCtrl, err := NewWith(config.Power{
		Driver:             config.PowerDriverOCI,
		Mode:               config.PowerModeEphemeral,
		CompartmentID:      "ocid1.compartment.oc1..example",
		AvailabilityDomain: "AD-1",
		SubnetID:           "ocid1.subnet.oc1..example",
		ImageID:            "ocid1.image.oc1..example",
		Shape:              "VM.Standard2.1",
		TailscaleAuthKey:   "env:TS_KEY",
	}, Options{
		WorkerID: "oci-fixed",
		HubURL:   "http://hub.example.internal:7878",
		Resolve: func(string) (string, error) {
			return "tskey-auth-fixed-1234", nil
		},
		WorkerToken: func() (string, error) {
			return "cpw_fixed_worker_token_1234", nil
		},
	})
	if err != nil {
		t.Fatalf("NewWith: %v", err)
	}
	ctrl := rawCtrl.(*ociEphemeralController)
	ctrl.bin = fakeOCI

	if err := ctrl.Wake(context.Background()); err != nil {
		t.Fatalf("Wake: %v", err)
	}
	argsRaw, err := os.ReadFile(launchArgsFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(argsRaw), "--shape-config") {
		t.Fatalf("non-Flex shape with zero OCPUs/MemoryGB should omit --shape-config, got:\n%s", string(argsRaw))
	}
}
