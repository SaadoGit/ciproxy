package workerd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

func TestWorkerFailoverToBackupHub(t *testing.T) {
	// Primary is down (closed listener).
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	var synced atomic.Int32
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/worker/sync" {
			http.NotFound(w, r)
			return
		}
		synced.Add(1)
		_ = json.NewEncoder(w).Encode(wire.SyncResponse{
			Session:   1,
			LeaseTTLS: 45,
		})
	}))
	defer backup.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{
			Hub:       deadURL,
			BackupHub: backup.URL,
			Token:     "worker-token-0",
			ID:        "w-failover",
			Slots:     1,
			WorkDir:   t.TempDir(),
		})
	}()

	deadline := time.Now().Add(5 * time.Second)
	for synced.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if synced.Load() == 0 {
		t.Fatal("worker never failed over to backup hub")
	}
}
