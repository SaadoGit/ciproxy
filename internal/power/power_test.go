package power

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
)

func writeFakeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake script test runs on unix")
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\nset -eu\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestOCIController(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "calls.log")
	stateFile := filepath.Join(dir, "state")
	if err := os.WriteFile(stateFile, []byte("STOPPED"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeOCI := writeFakeScript(t, dir, "oci", `
echo "$@" >> "`+logFile+`"
case "$3" in
  get)
    st=$(cat "`+stateFile+`")
    printf '{"data":{"lifecycle-state":"%s"}}\n' "$st"
    ;;
  action)
    for a in "$@"; do
      case "$a" in
        START) echo "RUNNING" > "`+stateFile+`" ;;
        SOFTSTOP) echo "STOPPED" > "`+stateFile+`" ;;
      esac
    done
    printf '{"data":{"lifecycle-state":"OK"}}\n'
    ;;
esac
`)

	ctrl := &ociController{
		bin:        fakeOCI,
		instanceID: "ocid1.instance.oc1.example.aaaa",
		auth:       "instance_principal",
	}
	ctx := context.Background()

	st, err := ctrl.State(ctx)
	if err != nil || st != StateStopped {
		t.Fatalf("initial State = (%q, %v), want stopped", st, err)
	}
	if err := ctrl.Wake(ctx); err != nil {
		t.Fatalf("Wake: %v", err)
	}
	// Second Wake is idempotent when already RUNNING: must not issue another START.
	if err := ctrl.Wake(ctx); err != nil {
		t.Fatalf("second Wake: %v", err)
	}
	st, err = ctrl.State(ctx)
	if err != nil || st != StateRunning {
		t.Fatalf("after Wake State = (%q, %v), want running", st, err)
	}
	if err := ctrl.Sleep(ctx); err != nil {
		t.Fatalf("Sleep: %v", err)
	}
	st, err = ctrl.State(ctx)
	if err != nil || st != StateStopped {
		t.Fatalf("after Sleep State = (%q, %v), want stopped", st, err)
	}

	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	calls := string(raw)
	if strings.Count(calls, "--action START") != 1 {
		t.Fatalf("expected exactly 1 START call, got:\n%s", calls)
	}
	if !strings.Contains(calls, "--action SOFTSTOP --auth instance_principal") {
		t.Fatalf("expected SOFTSTOP with instance_principal, got:\n%s", calls)
	}
}

func TestAzureController(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "calls.log")
	stateFile := filepath.Join(dir, "state")
	if err := os.WriteFile(stateFile, []byte("PowerState/deallocated"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeAZ := writeFakeScript(t, dir, "az", `
echo "$@" >> "`+logFile+`"
case "$2" in
  get-instance-view)
    cat "`+stateFile+`"
    echo ""
    ;;
  start)
    echo "PowerState/running" > "`+stateFile+`"
    ;;
  deallocate)
    echo "PowerState/deallocated" > "`+stateFile+`"
    ;;
esac
`)

	ctrl := &azureController{
		bin:           fakeAZ,
		subscription:  "00000000-0000-0000-0000-000000000000",
		resourceGroup: "example-rg",
		vmName:        "example-vm",
	}
	ctx := context.Background()

	st, err := ctrl.State(ctx)
	if err != nil || st != StateStopped {
		t.Fatalf("initial State = (%q, %v), want stopped", st, err)
	}
	if err := ctrl.Wake(ctx); err != nil {
		t.Fatalf("Wake: %v", err)
	}
	if err := ctrl.Sleep(ctx); err != nil {
		t.Fatalf("Sleep: %v", err)
	}
	st, err = ctrl.State(ctx)
	if err != nil || st != StateStopped {
		t.Fatalf("after Sleep State = (%q, %v), want stopped", st, err)
	}

	raw, _ := os.ReadFile(logFile)
	calls := string(raw)
	if !strings.Contains(calls, "vm start --resource-group example-rg --name example-vm --no-wait --subscription 00000000-0000-0000-0000-000000000000") {
		t.Fatalf("unexpected start argv:\n%s", calls)
	}
	if !strings.Contains(calls, "vm deallocate --resource-group example-rg --name example-vm --no-wait --subscription 00000000-0000-0000-0000-000000000000") {
		t.Fatalf("unexpected deallocate argv:\n%s", calls)
	}
}

func TestCommandControllerAndTimeout(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "vm.state")
	if err := os.WriteFile(stateFile, []byte("stopped"), 0o600); err != nil {
		t.Fatal(err)
	}
	wake := writeFakeScript(t, dir, "wake", `echo running > "`+stateFile+`"`)
	sleep := writeFakeScript(t, dir, "sleep", `echo stopped > "`+stateFile+`"`)
	state := writeFakeScript(t, dir, "state", `cat "`+stateFile+`"`)
	hang := writeFakeScript(t, dir, "hang", `sleep 10`)

	ctrl, err := New(config.Power{
		Driver:   config.PowerDriverCommand,
		WakeCmd:  []string{wake},
		SleepCmd: []string{sleep},
		StateCmd: []string{state},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if err := ctrl.Wake(ctx); err != nil {
		t.Fatalf("Wake: %v", err)
	}
	if st, err := ctrl.State(ctx); err != nil || st != StateRunning {
		t.Fatalf("State = (%q, %v), want running", st, err)
	}
	if err := ctrl.Sleep(ctx); err != nil {
		t.Fatalf("Sleep: %v", err)
	}
	if st, err := ctrl.State(ctx); err != nil || st != StateStopped {
		t.Fatalf("State = (%q, %v), want stopped", st, err)
	}

	hangCtrl, err := New(config.Power{
		Driver:   config.PowerDriverCommand,
		WakeCmd:  []string{hang},
		SleepCmd: []string{sleep},
	})
	if err != nil {
		t.Fatal(err)
	}
	tctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if err := hangCtrl.Wake(tctx); err == nil {
		t.Fatal("expected timeout error from hanging wake_cmd")
	}
}
