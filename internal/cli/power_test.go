package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ciproxy/ciproxy/internal/wire"
)

func TestProvidersWakeAndSleepFlags(t *testing.T) {
	var actions []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/providers/vm-1/power" {
			http.NotFound(w, r)
			return
		}
		var req wire.PowerRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		actions = append(actions, req.Action)
		state := "starting"
		if req.Action == "sleep" {
			state = "stopping"
		}
		_ = json.NewEncoder(w).Encode(wire.ProviderStatus{
			ID:       "vm-1",
			Type:     "worker",
			Trust:    "private-vm",
			Priority: 110,
			Healthy:  true,
			Power: &wire.PowerStatus{
				Driver:       "oci",
				State:        state,
				IdleTimeoutS: 900,
			},
		})
	}))
	defer srv.Close()

	t.Setenv("CIPROXY_HOME", t.TempDir())
	t.Setenv("CIPROXY_HUB_URL", srv.URL)
	t.Setenv("CIPROXY_TOKEN", "test-token-0")

	var out, errBuf bytes.Buffer
	if code := Providers([]string{"--wake", "vm-1"}, &out, &errBuf); code != exitOK {
		t.Fatalf("wake exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "power starting (oci)") {
		t.Fatalf("unexpected wake output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := Providers([]string{"--sleep", "vm-1", "--json"}, &out, &errBuf); code != exitOK {
		t.Fatalf("sleep exit %d: %s", code, errBuf.String())
	}
	var got []wire.ProviderStatus
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("json decode: %v (%q)", err, out.String())
	}
	if len(got) != 1 || got[0].Power == nil || got[0].Power.State != "stopping" {
		t.Fatalf("got %+v, want stopping", got)
	}
	if strings.Join(actions, ",") != "wake,sleep" {
		t.Fatalf("actions = %v, want [wake sleep]", actions)
	}
}
