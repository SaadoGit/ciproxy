package hub

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/store"
)

func TestHandleSnapshotAuthAndReadableDB(t *testing.T) {
	h := newHarness(t)
	h.start()

	// Unauthenticated request is refused.
	resp, err := http.Get(h.srv.URL + "/v1/snapshot")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", resp.StatusCode)
	}

	// Seed a run so the snapshot has real rows to verify.
	sha := h.commit(map[string]string{".ciproxy.yaml": fastManifest})
	runID := h.submit(sha, "fast", "main")

	authResp := h.do(http.MethodGet, "/v1/snapshot", nil)
	defer authResp.Body.Close()
	if authResp.StatusCode != http.StatusOK {
		t.Fatalf("auth status = %d, want 200", authResp.StatusCode)
	}
	dst := filepath.Join(t.TempDir(), "replica.db")
	f, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(f, authResp.Body); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	replica, err := store.Open(dst)
	if err != nil {
		t.Fatalf("open streamed snapshot: %v", err)
	}
	defer replica.Close()
	got, err := replica.GetRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("GetRun from snapshot: %v", err)
	}
	if got.Run.ID != runID {
		t.Fatalf("snapshot run id = %q, want %q", got.Run.ID, runID)
	}
}
