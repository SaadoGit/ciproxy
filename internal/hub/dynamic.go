package hub

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/power"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// resolveSecret resolves a secret reference relative to h.opt.Home for
// relative file: paths so hubs created without config.Load still locate
// <home>/secrets/... cleanly.
func (h *Hub) resolveSecret(ref string) (string, error) {
	if p, ok := strings.CutPrefix(ref, "file:"); ok && p != "" && !filepath.IsAbs(p) {
		abs := filepath.Join(h.opt.Home, p)
		if a, err := filepath.Abs(abs); err == nil {
			abs = a
		}
		return h.cfg.Resolve("file:" + abs)
	}
	return h.cfg.Resolve(ref)
}

func (h *Hub) buildPowerController(id string, pw config.Power) (power.Controller, error) {
	if h.opt.PowerFactory != nil {
		return h.opt.PowerFactory(id, pw)
	}
	opt := power.Options{
		WorkerID:     id,
		Resolve:      h.resolveSecret,
		HubURL:       h.cfg.Client.Hub,
		BackupHubURL: h.cfg.Client.BackupHub,
	}
	if pw.WorkerTokenRef != "" {
		ref := pw.WorkerTokenRef
		opt.WorkerToken = func() (string, error) { return h.resolveSecret(ref) }
	}
	return power.NewWith(pw, opt)
}

// loadDynamicProviders reloads persisted dynamic workers from SQLite during
// Hub.Start so restarts and standby snapshot failovers restore them (R6-8).
func (h *Hub) loadDynamicProviders(ctx context.Context) error {
	rows, err := h.db.ListDynamicProviders(ctx)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	if h.opt.WorkerServer == nil {
		h.logf("hub: %d dynamic provider(s) in database, but WorkerServer is nil; skipping", len(rows))
		return nil
	}
	for _, dp := range rows {
		if h.provider(dp.ID) != nil {
			h.logf("hub: dynamic provider %s collides with static config; keeping static", dp.ID)
			continue
		}
		rawHash, err := hex.DecodeString(dp.TokenHash)
		if err != nil || len(rawHash) != sha256.Size {
			h.logf("hub: dynamic provider %s has invalid token_hash; skipping", dp.ID)
			continue
		}
		var sum [sha256.Size]byte
		copy(sum[:], rawHash)

		var pw *config.Power
		var ctrl power.Controller
		if len(bytes.TrimSpace(dp.PowerJSON)) > 0 {
			var p config.Power
			if err := json.Unmarshal(dp.PowerJSON, &p); err != nil {
				h.logf("hub: dynamic provider %s: decode power_json: %v", dp.ID, err)
			} else {
				config.ApplyPowerDefaults(&p)
				pw = &p
				ctrl, err = h.buildPowerController(dp.ID, p)
				if err != nil {
					h.logf("hub: dynamic provider %s: power controller: %s", dp.ID, h.scrubText(err.Error()))
					ctrl = nil
				}
			}
		}

		cfgEntry := config.Provider{
			ID:       dp.ID,
			Type:     config.TypeWorker,
			Trust:    dp.Trust,
			Priority: dp.Priority,
			Power:    pw,
		}
		adapter := h.opt.WorkerServer.Provider(cfgEntry)
		h.opt.WorkerServer.AddWorkerTokenHash(dp.ID, sum)
		if ctrl != nil {
			h.powerMu.Lock()
			h.power[dp.ID] = newPowerRuntime(ctrl, pw)
			h.powerMu.Unlock()
		}
		h.provMu.Lock()
		h.providers[dp.ID] = adapter
		h.infos[dp.ID] = adapter.Info()
		h.order = append(h.order, dp.ID)
		h.pcfg[dp.ID] = &cfgEntry
		h.dynamic[dp.ID] = true
		if ctrl != nil {
			h.powerCtrls[dp.ID] = ctrl
		}
		h.provMu.Unlock()
	}
	return nil
}

// handleCreateProvider is POST /v1/providers (R6-8): validates and registers a
// dynamic worker provider live without restarting the hub.
func (h *Hub) handleCreateProvider(w http.ResponseWriter, r *http.Request) error {
	var in wire.CreateProviderRequest
	if err := decode(r, &in); err != nil {
		return err
	}
	if !config.ValidProviderID(in.ID) {
		return errorf(http.StatusBadRequest, wire.CodeInvalid, "id: want lowercase letters, digits and '-'")
	}
	trust := in.Trust
	if trust == "" {
		trust = manifest.TrustPrivateVM
	}
	if trust != manifest.TrustPrivateVM && trust != manifest.TrustLocal {
		return errorf(http.StatusBadRequest, wire.CodeInvalid, "trust: want private-vm or local, got %q", string(trust))
	}
	prio := in.Priority
	if prio == 0 {
		prio = 90
	}

	var pw *config.Power
	if raw := bytes.TrimSpace(in.Power); len(raw) > 0 && string(raw) != "null" {
		var p config.Power
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			return errorf(http.StatusBadRequest, wire.CodeInvalid, "power: %v", err)
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			return errorf(http.StatusBadRequest, wire.CodeInvalid, "power: trailing data")
		}
		config.ApplyPowerDefaults(&p)
		if err := config.ValidatePower(&p); err != nil {
			return errorf(http.StatusBadRequest, wire.CodeInvalid, "%v", err)
		}
		pw = &p
	}

	if h.opt.WorkerServer == nil {
		return errorf(http.StatusInternalServerError, wire.CodeInternal, "worker server is not configured")
	}

	h.adminMu.Lock()
	defer h.adminMu.Unlock()

	if h.provider(in.ID) != nil {
		return errorf(http.StatusConflict, wire.CodeStale, "provider %q already exists", in.ID)
	}

	var rawTok [32]byte
	if _, err := rand.Read(rawTok[:]); err != nil {
		return err
	}
	tok := "cpw_" + hex.EncodeToString(rawTok[:])
	sum := sha256.Sum256([]byte(tok))
	hashHex := hex.EncodeToString(sum[:])

	var secretFile string
	cleanupSecret := func() {
		if secretFile != "" {
			_ = os.Remove(secretFile)
		}
	}

	var ctrl power.Controller
	var powerJSON json.RawMessage
	if pw != nil {
		if pw.Mode == config.PowerModeEphemeral {
			secretsDir := filepath.Join(h.opt.Home, "secrets")
			if err := os.MkdirAll(secretsDir, 0o700); err != nil {
				return err
			}
			secretFile = filepath.Join(secretsDir, "dyn-"+in.ID+".token")
			if err := os.WriteFile(secretFile, []byte(tok+"\n"), 0o600); err != nil {
				return err
			}
			if err := os.Chmod(secretFile, 0o600); err != nil {
				cleanupSecret()
				return err
			}
			pw.WorkerTokenRef = "file:secrets/dyn-" + in.ID + ".token"
		}
		var err error
		ctrl, err = h.buildPowerController(in.ID, *pw)
		if err != nil {
			cleanupSecret()
			return errorf(http.StatusBadRequest, wire.CodeInvalid, "power: %s", h.scrubText(err.Error()))
		}
		b, err := json.Marshal(pw)
		if err != nil {
			cleanupSecret()
			return err
		}
		powerJSON = b
	}

	err := h.db.CreateDynamicProvider(r.Context(), store.DynamicProvider{
		ID:        in.ID,
		Trust:     trust,
		Priority:  prio,
		TokenHash: hashHex,
		PowerJSON: powerJSON,
		CreatedAt: h.clock.Now(),
	})
	if err != nil {
		cleanupSecret()
		if errors.Is(err, store.ErrStale) {
			return errorf(http.StatusConflict, wire.CodeStale, "provider %q already exists", in.ID)
		}
		return err
	}

	cfgEntry := config.Provider{
		ID:       in.ID,
		Type:     config.TypeWorker,
		Trust:    trust,
		Priority: prio,
		Power:    pw,
	}
	adapter := h.opt.WorkerServer.Provider(cfgEntry)
	h.opt.WorkerServer.AddWorkerTokenHash(in.ID, sum)
	if ctrl != nil {
		h.powerMu.Lock()
		h.power[in.ID] = newPowerRuntime(ctrl, pw)
		h.powerMu.Unlock()
	}
	h.provMu.Lock()
	h.providers[in.ID] = adapter
	h.infos[in.ID] = adapter.Info()
	h.order = append(h.order, in.ID)
	h.pcfg[in.ID] = &cfgEntry
	h.dynamic[in.ID] = true
	if ctrl != nil {
		h.powerCtrls[in.ID] = ctrl
	}
	h.provMu.Unlock()

	if ctrl != nil {
		h.startPowerOne(in.ID, ctrl)
	}
	h.notify()

	v, err := h.loadView(r.Context(), h.clock.Now())
	if err != nil {
		return err
	}
	p := v.byID[in.ID]
	if p == nil {
		return errorf(http.StatusInternalServerError, wire.CodeInternal, "provider %q missing after registration", in.ID)
	}
	writeJSON(w, http.StatusCreated, wire.CreateProviderResponse{
		Provider: providerView(p),
		Token:    tok,
	})
	return nil
}

// handleDeleteProvider is DELETE /v1/providers/{id} (R6-8): removes a dynamic
// worker provider when idle, revokes its token, cleans up ephemeral VMs and
// secret files.
func (h *Hub) handleDeleteProvider(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")

	h.adminMu.Lock()
	defer h.adminMu.Unlock()

	h.provMu.RLock()
	adapter := h.providers[id]
	info := h.infos[id]
	isDyn := h.dynamic[id]
	ctrl := h.powerCtrls[id]
	cfgEntry := h.pcfg[id]
	h.provMu.RUnlock()

	if adapter == nil {
		return errorf(http.StatusNotFound, wire.CodeNotFound, "no provider %q", id)
	}
	if !isDyn {
		return errorf(http.StatusBadRequest, wire.CodeInvalid, "static provider cannot be deleted via API")
	}

	// Refuse deletion while a cloud Wake/Sleep is in flight so a late Wake
	// completion can never orphan a newly created VM (R6-8).
	h.powerMu.Lock()
	inFlight := h.power[id] != nil && h.power[id].inFlight
	h.powerMu.Unlock()
	if inFlight {
		return errorf(http.StatusConflict, wire.CodeStale, "provider has a power operation in flight")
	}

	// Fence the provider out of scheduling before DeleteDynamicProvider so the
	// scheduler cannot claim a new leg in the window before DB deletion.
	h.provMu.Lock()
	idx := slices.Index(h.order, id)
	delete(h.providers, id)
	delete(h.infos, id)
	delete(h.pcfg, id)
	delete(h.powerCtrls, id)
	delete(h.dynamic, id)
	if idx >= 0 {
		h.order = slices.Delete(h.order, idx, idx+1)
	}
	h.provMu.Unlock()

	restore := func() {
		h.provMu.Lock()
		h.providers[id] = adapter
		h.infos[id] = info
		h.pcfg[id] = cfgEntry
		h.dynamic[id] = true
		if ctrl != nil {
			h.powerCtrls[id] = ctrl
		}
		if !slices.Contains(h.order, id) {
			h.order = append(h.order, id)
		}
		h.provMu.Unlock()
	}

	err := h.db.DeleteDynamicProvider(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		return errorf(http.StatusNotFound, wire.CodeNotFound, "no provider %q", id)
	}
	if errors.Is(err, store.ErrStale) {
		restore()
		return errorf(http.StatusConflict, wire.CodeStale, "provider has live attempts")
	}
	if err != nil {
		restore()
		return err
	}

	if h.opt.WorkerServer != nil {
		h.opt.WorkerServer.RemoveWorker(id)
	}

	h.powerMu.Lock()
	delete(h.power, id)
	h.powerMu.Unlock()

	// Derive cleanup context from h.ctx (not r.Context()) so a client
	// disconnect cannot abort ephemeral VM deletion and leak cloud billing.
	isEphemeral := cfgEntry != nil && cfgEntry.Power != nil && cfgEntry.Power.Mode == config.PowerModeEphemeral
	if ctrl != nil && isEphemeral {
		sctx, cancel := context.WithTimeout(h.ctx, 30*time.Second)
		if serr := ctrl.Sleep(sctx); serr != nil && h.ctx.Err() == nil {
			h.logf("hub: delete provider %s: ephemeral sleep: %s", id, h.scrubText(serr.Error()))
		}
		cancel()
	}

	secretFile := filepath.Join(h.opt.Home, "secrets", "dyn-"+id+".token")
	if rerr := os.Remove(secretFile); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		h.logf("hub: delete provider %s: remove secret file: %v", id, rerr)
	}

	h.notify()
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// handleWorkerBinary is GET /v1/worker-binary/{os}/{arch} (R6-8). It accepts
// either a client bearer token or a worker bearer token and streams the staged
// ciproxy binary (or the hub's own executable when os/arch match the host).
func (h *Hub) handleWorkerBinary(w http.ResponseWriter, r *http.Request) {
	_, okClient := h.authClient(r)
	okWorker := false
	if !okClient && h.opt.WorkerServer != nil {
		_, okWorker = h.opt.WorkerServer.AuthRequest(r)
	}
	if !okClient && !okWorker {
		writeErr(w, http.StatusUnauthorized, wire.CodeUnauthorized, "missing or wrong token")
		return
	}

	osName := r.PathValue("os")
	archName := r.PathValue("arch")
	switch osName {
	case "linux", "darwin", "windows":
	default:
		writeErr(w, http.StatusBadRequest, wire.CodeInvalid, "unsupported os")
		return
	}
	switch archName {
	case "amd64", "arm64":
	default:
		writeErr(w, http.StatusBadRequest, wire.CodeInvalid, "unsupported arch")
		return
	}

	f, fi, err := h.openWorkerBinary(osName, archName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeErr(w, http.StatusNotFound, wire.CodeNotFound, "worker binary not found")
			return
		}
		h.logf("hub: worker binary %s/%s: %v", osName, archName, err)
		writeErr(w, http.StatusInternalServerError, wire.CodeInternal, "internal error")
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, f); err != nil && r.Context().Err() == nil {
		h.logf("hub: worker binary %s/%s stream: %v", osName, archName, err)
	}
}

// openWorkerBinary opens a staged binary strictly confined inside
// <home>/binaries/ via os.OpenRoot (refusing symlinks that escape the
// directory and avoiding stat-then-open races). Only when no staged file
// exists does it fall back to the running hub executable for matching os/arch.
func (h *Hub) openWorkerBinary(osName, archName string) (*os.File, os.FileInfo, error) {
	names := []string{"ciproxy-" + osName + "-" + archName}
	if osName == "windows" {
		names = append(names, names[0]+".exe")
	}
	binDir := filepath.Join(h.opt.Home, "binaries")
	if root, err := os.OpenRoot(binDir); err == nil {
		defer root.Close()
		for _, name := range names {
			lfi, lerr := root.Lstat(name)
			if lerr != nil {
				continue
			}
			// Refuse symlinks directly (even internal ones) and non-regular files.
			if !lfi.Mode().IsRegular() {
				return nil, nil, os.ErrNotExist
			}
			f, oerr := root.Open(name)
			if oerr != nil {
				return nil, nil, os.ErrNotExist
			}
			fi, serr := f.Stat()
			if serr != nil || !fi.Mode().IsRegular() {
				_ = f.Close()
				return nil, nil, os.ErrNotExist
			}
			return f, fi, nil
		}
	}
	if osName == runtime.GOOS && archName == runtime.GOARCH {
		if exe, err := os.Executable(); err == nil && exe != "" {
			f, oerr := os.Open(exe)
			if oerr == nil {
				fi, serr := f.Stat()
				if serr == nil && fi.Mode().IsRegular() {
					return f, fi, nil
				}
				_ = f.Close()
			}
		}
	}
	return nil, nil, os.ErrNotExist
}
