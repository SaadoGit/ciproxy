package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/wire"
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

func TestProvidersRemoveFlagAndDynamicOutput(t *testing.T) {
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/providers/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1/providers/")
			deleted = append(deleted, id)
			if id == "busy-1" {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(wire.ErrorBody{Code: wire.CodeStale, Message: "provider has live attempts"})
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/status":
			_ = json.NewEncoder(w).Encode(wire.Status{
				Providers: []wire.ProviderStatus{{
					ID:       "eph-1",
					Type:     "worker",
					Trust:    "private-vm",
					Priority: 90,
					Healthy:  true,
					Dynamic:  true,
					Power: &wire.PowerStatus{
						Driver:       "hetzner",
						Mode:         "ephemeral",
						State:        "stopped",
						IdleTimeoutS: 900,
					},
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("CIPROXY_HOME", t.TempDir())
	t.Setenv("CIPROXY_HUB_URL", srv.URL)
	t.Setenv("CIPROXY_TOKEN", "test-token-0")

	// Status list shows dynamic and ephemeral power mode.
	var out, errBuf bytes.Buffer
	if code := Providers(nil, &out, &errBuf); code != exitOK {
		t.Fatalf("providers list exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "dynamic") || !strings.Contains(out.String(), "power stopped (hetzner/ephemeral)") {
		t.Fatalf("unexpected providers output: %q", out.String())
	}

	// --remove calls DELETE /v1/providers/{id}.
	out.Reset()
	errBuf.Reset()
	if code := Providers([]string{"--remove", "eph-1"}, &out, &errBuf); code != exitOK {
		t.Fatalf("remove exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "removed provider eph-1") {
		t.Fatalf("unexpected remove output: %q", out.String())
	}

	// --remove with --json prints JSON.
	out.Reset()
	errBuf.Reset()
	if code := Providers([]string{"--remove", "eph-2", "--json"}, &out, &errBuf); code != exitOK {
		t.Fatalf("remove --json exit %d: %s", code, errBuf.String())
	}
	var rmOut map[string]string
	if err := json.Unmarshal(out.Bytes(), &rmOut); err != nil || rmOut["removed"] != "eph-2" {
		t.Fatalf("remove --json output = %q (err=%v)", out.String(), err)
	}

	// --remove on busy provider returns non-zero exit code.
	out.Reset()
	errBuf.Reset()
	if code := Providers([]string{"--remove", "busy-1"}, &out, &errBuf); code == exitOK {
		t.Fatalf("expected non-zero exit for 409 busy-1, got 0")
	}

	if strings.Join(deleted, ",") != "eph-1,eph-2,busy-1" {
		t.Fatalf("deleted = %v, want [eph-1 eph-2 busy-1]", deleted)
	}
}

func TestProvidersDisableAndEnableFlags(t *testing.T) {
	var calls []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/providers/vps-1/disabled" {
			http.NotFound(w, r)
			return
		}
		var req wire.ProviderDisabledRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		calls = append(calls, req.Disabled)
		_ = json.NewEncoder(w).Encode(wire.ProviderStatus{
			ID:       "vps-1",
			Type:     "worker",
			Trust:    "private-vm",
			Priority: 100,
			Healthy:  true,
			Disabled: req.Disabled,
		})
	}))
	defer srv.Close()

	t.Setenv("CIPROXY_HOME", t.TempDir())
	t.Setenv("CIPROXY_HUB_URL", srv.URL)
	t.Setenv("CIPROXY_TOKEN", "test-token-0")

	var out, errBuf bytes.Buffer
	if code := Providers([]string{"--disable", "vps-1"}, &out, &errBuf); code != exitOK {
		t.Fatalf("disable exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "disabled") {
		t.Fatalf("expected disabled status in output, got %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := Providers([]string{"--enable", "vps-1", "--json"}, &out, &errBuf); code != exitOK {
		t.Fatalf("enable exit %d: %s", code, errBuf.String())
	}
	var got []wire.ProviderStatus
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || len(got) != 1 || got[0].Disabled {
		t.Fatalf("enable --json got %+v (err=%v)", got, err)
	}

	out.Reset()
	errBuf.Reset()
	if code := Providers([]string{"--disable", "vps-1", "--enable", "vps-1"}, &out, &errBuf); code == exitOK {
		t.Fatalf("expected non-zero exit when both --disable and --enable name same provider")
	}

	if len(calls) != 2 || !calls[0] || calls[1] {
		t.Fatalf("calls = %v, want [true false]", calls)
	}
}
