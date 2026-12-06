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

func TestClientFailoverToBackupHub(t *testing.T) {
	// Primary is stopped (refuses connections).
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	// Backup is alive and serving status.
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/status" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(wire.Status{
			Providers: []wire.ProviderStatus{{ID: "standby-ok", Type: "worker", Trust: "private-vm", Healthy: true}},
		})
	}))
	defer backup.Close()

	t.Setenv("CIPROXY_HOME", t.TempDir())
	t.Setenv("CIPROXY_HUB_URL", deadURL)
	t.Setenv("CIPROXY_BACKUP_HUB_URL", backup.URL)
	t.Setenv("CIPROXY_TOKEN", "test-token-0")

	var out, errBuf bytes.Buffer
	if code := Providers(nil, &out, &errBuf); code != exitOK {
		t.Fatalf("Providers exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "standby-ok") {
		t.Fatalf("expected backup provider in output, got: %q", out.String())
	}
}
