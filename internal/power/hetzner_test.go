package power

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/config"
)

func TestHetznerController_StopMode(t *testing.T) {
	const apiToken = "hetzner-secret-token-stop-012345"

	var (
		mu          sync.Mutex
		status      = "off"
		exists      = true
		poweronCnt  int
		shutdownCnt int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+apiToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"bad token"}}`))
			return
		}
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/servers/42":
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"missing"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"server": map[string]any{"id": 42, "status": status},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/servers/42/actions/poweron":
			poweronCnt++
			status = "running"
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"action":{"id":1,"status":"running"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/servers/42/actions/shutdown":
			shutdownCnt++
			status = "off"
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"action":{"id":2,"status":"running"}}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	ctrl, err := NewWith(config.Power{
		Driver:   config.PowerDriverHetzner,
		Mode:     config.PowerModeStop,
		APIToken: "env:HZ_TOKEN",
		APIURL:   srv.URL,
		ServerID: "42",
	}, Options{
		Resolve: func(ref string) (string, error) {
			if ref == "env:HZ_TOKEN" {
				return apiToken, nil
			}
			t.Fatalf("unexpected ref %q", ref)
			return "", nil
		},
	})
	if err != nil {
		t.Fatalf("NewWith: %v", err)
	}
	if ctrl.Driver() != config.PowerDriverHetzner {
		t.Fatalf("Driver() = %q, want hetzner", ctrl.Driver())
	}

	ctx := context.Background()
	st, err := ctrl.State(ctx)
	if err != nil || st != StateStopped {
		t.Fatalf("initial State = (%q, %v), want stopped", st, err)
	}

	// Idempotent Sleep when already off must not call shutdown.
	if err := ctrl.Sleep(ctx); err != nil {
		t.Fatalf("Sleep(off): %v", err)
	}
	if shutdownCnt != 0 {
		t.Fatalf("shutdownCnt = %d, want 0 when already off", shutdownCnt)
	}

	// Wake transitions off -> running.
	if err := ctrl.Wake(ctx); err != nil {
		t.Fatalf("Wake: %v", err)
	}
	// Second Wake while running is a no-op.
	if err := ctrl.Wake(ctx); err != nil {
		t.Fatalf("second Wake: %v", err)
	}
	if poweronCnt != 1 {
		t.Fatalf("poweronCnt = %d, want 1", poweronCnt)
	}
	st, err = ctrl.State(ctx)
	if err != nil || st != StateRunning {
		t.Fatalf("State after Wake = (%q, %v), want running", st, err)
	}

	// Check initializing / stopping state mappings.
	mu.Lock()
	status = "initializing"
	mu.Unlock()
	if st, err := ctrl.State(ctx); err != nil || st != StateStarting {
		t.Fatalf("State(initializing) = (%q, %v), want starting", st, err)
	}
	mu.Lock()
	status = "deleting"
	mu.Unlock()
	if st, err := ctrl.State(ctx); err != nil || st != StateStopping {
		t.Fatalf("State(deleting) = (%q, %v), want stopping", st, err)
	}

	// Sleep transitions running -> off.
	mu.Lock()
	status = "running"
	mu.Unlock()
	if err := ctrl.Sleep(ctx); err != nil {
		t.Fatalf("Sleep: %v", err)
	}
	if shutdownCnt != 1 {
		t.Fatalf("shutdownCnt = %d, want 1", shutdownCnt)
	}
	st, err = ctrl.State(ctx)
	if err != nil || st != StateStopped {
		t.Fatalf("State after Sleep = (%q, %v), want stopped", st, err)
	}

	// 404 on State maps to StateStopped.
	mu.Lock()
	exists = false
	mu.Unlock()
	st, err = ctrl.State(ctx)
	if err != nil || st != StateStopped {
		t.Fatalf("State(404) = (%q, %v), want stopped", st, err)
	}
}

func TestHetznerController_EphemeralMode(t *testing.T) {
	const (
		apiToken = "hetzner-secret-token-eph-999999"
		tsKey    = "tskey-auth-example-ephemeral-123"
		wToken   = "cpw_ephemeral_worker_token_12345"
	)

	type fakeServer struct {
		ID         int64
		Name       string
		Status     string
		ServerType string
		Location   string
		Image      string
		Labels     map[string]string
		UserData   string
		SSHKeys    []string
	}

	var (
		mu          sync.Mutex
		nextID      int64 = 100
		servers           = map[int64]*fakeServer{}
		createCount int
		deleteIDs   []int64
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+apiToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/servers":
			sel := r.URL.Query().Get("label_selector")
			k, v, ok := strings.Cut(sel, "=")
			var out []hetznerServer
			for _, s := range servers {
				if !ok || s.Labels[k] == v {
					out = append(out, hetznerServer{
						ID:     s.ID,
						Name:   s.Name,
						Status: s.Status,
						Labels: s.Labels,
					})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"servers": out})

		case r.Method == http.MethodPost && r.URL.Path == "/servers":
			var req struct {
				Name       string            `json:"name"`
				ServerType string            `json:"server_type"`
				Location   string            `json:"location"`
				Image      string            `json:"image"`
				Labels     map[string]string `json:"labels"`
				UserData   string            `json:"user_data"`
				SSHKeys    []string          `json:"ssh_keys"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			nextID++
			createCount++
			servers[nextID] = &fakeServer{
				ID:         nextID,
				Name:       req.Name,
				Status:     "initializing",
				ServerType: req.ServerType,
				Location:   req.Location,
				Image:      req.Image,
				Labels:     req.Labels,
				UserData:   req.UserData,
				SSHKeys:    req.SSHKeys,
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"server": hetznerServer{ID: nextID, Name: req.Name, Status: "initializing", Labels: req.Labels},
			})

		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/servers/"):
			idStr := strings.TrimPrefix(r.URL.Path, "/servers/")
			id, err := strconv.ParseInt(idStr, 10, 64)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			deleteIDs = append(deleteIDs, id)
			if _, found := servers[id]; !found {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			delete(servers, id)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"action":{"id":9,"status":"success"}}`))

		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	// Seed an unrelated server that must never be touched by State/Wake/Sleep.
	servers[1] = &fakeServer{
		ID:     1,
		Name:   "unrelated-vm",
		Status: "running",
		Labels: map[string]string{"ciproxy-worker": "other-worker"},
	}

	ctrl, err := NewWith(config.Power{
		Driver:           config.PowerDriverHetzner,
		Mode:             config.PowerModeEphemeral,
		APIToken:         "env:HZ_TOKEN",
		APIURL:           srv.URL,
		ServerType:       "cax21",
		Location:         "fsn1",
		TailscaleAuthKey: "env:TS_KEY",
		SSHKeys:          []string{"ops-key"},
		Tags:             []string{"hetzner"},
	}, Options{
		WorkerID:     "hz-burst",
		HubURL:       "http://hub.example.internal:7878",
		BackupHubURL: "http://standby.example.internal:7878",
		Resolve: func(ref string) (string, error) {
			switch ref {
			case "env:HZ_TOKEN":
				return apiToken, nil
			case "env:TS_KEY":
				return tsKey, nil
			default:
				t.Fatalf("unexpected ref %q", ref)
				return "", nil
			}
		},
		WorkerToken: func() (string, error) { return wToken, nil },
	})
	if err != nil {
		t.Fatalf("NewWith: %v", err)
	}

	ctx := context.Background()

	// Empty label query -> StateStopped.
	st, err := ctrl.State(ctx)
	if err != nil || st != StateStopped {
		t.Fatalf("initial State = (%q, %v), want stopped", st, err)
	}

	// First Wake creates one server with label + cloud-init.
	if err := ctrl.Wake(ctx); err != nil {
		t.Fatalf("Wake: %v", err)
	}
	if createCount != 1 {
		t.Fatalf("createCount = %d, want 1", createCount)
	}

	// State while initializing -> StateStarting.
	st, err = ctrl.State(ctx)
	if err != nil || st != StateStarting {
		t.Fatalf("State(initializing) = (%q, %v), want starting", st, err)
	}

	// Second Wake while initializing MUST be a no-op (zero duplicates).
	if err := ctrl.Wake(ctx); err != nil {
		t.Fatalf("second Wake(initializing): %v", err)
	}
	if createCount != 1 {
		t.Fatalf("createCount after initializing Wake = %d, want 1", createCount)
	}

	// Transition to running -> StateRunning, and third Wake MUST still be a no-op.
	mu.Lock()
	created := servers[101]
	created.Status = "running"
	mu.Unlock()

	st, err = ctrl.State(ctx)
	if err != nil || st != StateRunning {
		t.Fatalf("State(running) = (%q, %v), want running", st, err)
	}
	if err := ctrl.Wake(ctx); err != nil {
		t.Fatalf("third Wake(running): %v", err)
	}
	if createCount != 1 {
		t.Fatalf("createCount after running Wake = %d, want 1", createCount)
	}

	// Inspect created server payload.
	if !strings.HasPrefix(created.Name, "ciproxy-hz-burst-") {
		t.Errorf("server name = %q, want prefix ciproxy-hz-burst-", created.Name)
	}
	if created.ServerType != "cax21" || created.Location != "fsn1" || created.Image != "ubuntu-24.04" {
		t.Errorf("unexpected server spec: %+v", created)
	}
	if created.Labels["ciproxy-worker"] != "hz-burst" {
		t.Errorf("labels = %v, want ciproxy-worker=hz-burst", created.Labels)
	}
	if len(created.SSHKeys) != 1 || created.SSHKeys[0] != "ops-key" {
		t.Errorf("ssh_keys = %v, want [ops-key]", created.SSHKeys)
	}
	if !strings.Contains(created.UserData, "docker_only: true") ||
		!strings.Contains(created.UserData, `backup_hub: "http://standby.example.internal:7878"`) ||
		!strings.Contains(created.UserData, "iptables -I DOCKER-USER -d 169.254.169.254 -j REJECT") ||
		!strings.Contains(created.UserData, "iptables -I OUTPUT -m owner --uid-owner ciproxy-worker -d 169.254.169.254 -j REJECT") ||
		!strings.Contains(created.UserData, wToken) ||
		!strings.Contains(created.UserData, tsKey) {
		t.Errorf("user_data missing expected cloud-init content:\n%s", created.UserData)
	}

	// Add a second stale matching server to prove Sleep deletes ALL matching servers.
	mu.Lock()
	servers[102] = &fakeServer{
		ID:     102,
		Name:   "ciproxy-hz-burst-old1",
		Status: "off",
		Labels: map[string]string{"ciproxy-worker": "hz-burst"},
	}
	mu.Unlock()

	if err := ctrl.Sleep(ctx); err != nil {
		t.Fatalf("Sleep: %v", err)
	}
	if len(deleteIDs) != 2 {
		t.Fatalf("deleted %v, want 2 servers deleted", deleteIDs)
	}
	st, err = ctrl.State(ctx)
	if err != nil || st != StateStopped {
		t.Fatalf("State after Sleep = (%q, %v), want stopped", st, err)
	}
	// Unrelated server must still exist.
	mu.Lock()
	_, unrelatedAlive := servers[1]
	mu.Unlock()
	if !unrelatedAlive {
		t.Fatal("Sleep deleted unrelated server!")
	}
}

func TestHetznerController_SecretNonLeakageAndNoRedirect(t *testing.T) {
	const secretToken = "hetzner-ultra-secret-token-do-not-leak"

	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "HTTP 401 echoing token",
			status: http.StatusUnauthorized,
			body:   `{"error":{"code":"unauthorized","message":"rejected bearer ` + secretToken + `"}}`,
		},
		{
			name:   "HTTP 500 echoing token",
			status: http.StatusInternalServerError,
			body:   "internal failure with " + secretToken,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			ctrl, err := NewWith(config.Power{
				Driver:   config.PowerDriverHetzner,
				Mode:     config.PowerModeStop,
				APIToken: "env:HZ_TOKEN",
				APIURL:   srv.URL,
				ServerID: "99",
			}, Options{
				Resolve: func(string) (string, error) { return secretToken, nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = ctrl.State(context.Background())
			if err == nil {
				t.Fatalf("expected error on HTTP %d", tc.status)
			}
			if strings.Contains(err.Error(), secretToken) {
				t.Fatalf("error leaked Hetzner API token: %v", err)
			}
		})
	}

	t.Run("redirect refused without leaking bearer token", func(t *testing.T) {
		var externalHit bool
		external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			externalHit = true
			w.WriteHeader(http.StatusOK)
		}))
		defer external.Close()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, external.URL+"/steal", http.StatusFound)
		}))
		defer srv.Close()

		ctrl, err := NewWith(config.Power{
			Driver:   config.PowerDriverHetzner,
			Mode:     config.PowerModeStop,
			APIToken: "env:HZ_TOKEN",
			APIURL:   srv.URL,
			ServerID: "99",
		}, Options{
			Resolve: func(string) (string, error) { return secretToken, nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = ctrl.State(context.Background())
		if err == nil {
			t.Fatal("expected error when Hetzner API redirects")
		}
		if externalHit {
			t.Fatal("Hetzner HTTP client followed redirect to external host (I8 violation)")
		}
		if strings.Contains(err.Error(), secretToken) {
			t.Fatalf("redirect error leaked token: %v", err)
		}
	})
}
