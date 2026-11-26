package worker

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func authReq(tok string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/v1/worker-binary/linux/amd64", nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	return req
}

func TestDynamicWorkerTokenLifecycleAndRemoveReleasesHeldSync(t *testing.T) {
	e := newEnv(t, waitLimit)

	const (
		dynID = "dyn-1"
		tok1  = "cpw_dynamic_token_one_000000"
		tok2  = "cpw_dynamic_token_two_000000"
	)

	// Unregistered token is rejected.
	if _, ok := e.srv.AuthRequest(authReq(tok1)); ok {
		t.Fatal("unregistered token unexpectedly authenticated")
	}

	// Register tok1 live.
	e.srv.AddWorkerTokenHash(dynID, sha256.Sum256([]byte(tok1)))
	if got, ok := e.srv.AuthRequest(authReq(tok1)); !ok || got != dynID {
		t.Fatalf("AuthRequest(tok1) = (%q, %v), want (%q, true)", got, ok, dynID)
	}

	// Replace with tok2: tok1 is revoked, tok2 authenticates.
	e.srv.AddWorkerTokenHash(dynID, sha256.Sum256([]byte(tok2)))
	if _, ok := e.srv.AuthRequest(authReq(tok1)); ok {
		t.Fatal("replaced tok1 still authenticated")
	}
	if got, ok := e.srv.AuthRequest(authReq(tok2)); !ok || got != dynID {
		t.Fatalf("AuthRequest(tok2) = (%q, %v), want (%q, true)", got, ok, dynID)
	}

	// Start a real session and hold a sync, then RemoveWorker: the held sync
	// must release immediately and subsequent calls must answer 401.
	w := e.worker(tok2, t0)
	w.hello()
	heldCh := w.syncAsync(w.session)
	e.heldWaiter(dynID, nil)

	e.srv.RemoveWorker(dynID)

	// Held sync completes promptly instead of waiting for hold timeout.
	_ = await(t, heldCh, "held sync release on RemoveWorker")

	if _, ok := e.srv.AuthRequest(authReq(tok2)); ok {
		t.Fatal("removed worker token still authenticated")
	}
	wantStatus(t, w.rawSync(w.session), http.StatusUnauthorized, "sync after RemoveWorker")
}

func TestDynamicWorkerTokenConcurrency(t *testing.T) {
	e := newEnv(t, waitLimit)

	const workers = 8
	const iters = 60

	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(2)
		id := fmt.Sprintf("dyn-%d", i)
		tokA := fmt.Sprintf("cpw_tok_a_%02d_000000", i)
		tokB := fmt.Sprintf("cpw_tok_b_%02d_000000", i)
		sumA := sha256.Sum256([]byte(tokA))
		sumB := sha256.Sum256([]byte(tokB))

		go func() {
			defer wg.Done()
			for j := range iters {
				if j%2 == 0 {
					e.srv.AddWorkerTokenHash(id, sumA)
				} else {
					e.srv.AddWorkerTokenHash(id, sumB)
				}
				if j%5 == 0 {
					e.srv.RemoveWorker(id)
				}
			}
			e.srv.AddWorkerTokenHash(id, sumB)
		}()

		go func() {
			defer wg.Done()
			for j := range iters {
				req := authReq(tokA)
				if j%2 == 1 {
					req = authReq(tokB)
				}
				if pid, ok := e.srv.AuthRequest(req); ok && pid != id {
					t.Errorf("AuthRequest returned wrong provider %q, want %q", pid, id)
				}
			}
		}()
	}
	wg.Wait()

	for i := range workers {
		id := fmt.Sprintf("dyn-%d", i)
		tokB := fmt.Sprintf("cpw_tok_b_%02d_000000", i)
		if got, ok := e.srv.AuthRequest(authReq(tokB)); !ok || got != id {
			t.Fatalf("final AuthRequest(%s) = (%q, %v), want (%q, true)", id, got, ok, id)
		}
	}
}
