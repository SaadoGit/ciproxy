package power

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
)

const (
	defaultHetznerAPIURL = "https://api.hetzner.cloud/v1"
	defaultHetznerImage  = "ubuntu-24.04"
	hetznerHTTPTimeout   = 30 * time.Second
	hetznerMaxRespBytes  = 1 << 20
)

// hetznerController drives Hetzner Cloud VMs over the REST API using Go stdlib
// net/http (W1, R6-8).
//
// In mode: stop (the default), Wake powers on and Sleep gracefully shuts down a
// pre-existing server_id. Note: Hetzner Cloud still bills stopped VMs for their
// allocated resources; use mode: ephemeral to delete VMs on idle and eliminate
// idle cost.
//
// In mode: ephemeral, State/Wake/Sleep operate by the label selector
// ciproxy-worker=<WorkerID>: Wake is strictly idempotent (never creates a
// second server if one is already running, starting, or initializing) and Sleep
// deletes every matching server.
//
// Resolved credentials (api_token, tailscale_auth_key, worker token) are never
// stored on the struct and are resolved fresh per call (I8).
type hetznerController struct {
	cfg    config.Power
	opt    Options
	mode   string
	apiURL string
	client *http.Client
}

func newHetznerController(cfg config.Power, opt Options) (*hetznerController, error) {
	mode := cfg.Mode
	if mode == "" {
		mode = config.PowerModeStop
	}
	if cfg.APIToken == "" {
		return nil, errors.New("power: hetzner: api_token is required")
	}
	if opt.Resolve == nil {
		return nil, errors.New("power: hetzner: secret resolver is required")
	}
	switch mode {
	case config.PowerModeStop:
		if cfg.ServerID == "" {
			return nil, errors.New("power: hetzner: server_id is required for stop mode")
		}
	case config.PowerModeEphemeral:
		if opt.WorkerID == "" {
			return nil, errors.New("power: hetzner: worker_id is required for ephemeral mode")
		}
		if !workerIDRE.MatchString(opt.WorkerID) {
			return nil, fmt.Errorf("power: hetzner: worker_id %q contains invalid characters", sanitizeForErr(opt.WorkerID))
		}
		if cfg.ServerType == "" {
			return nil, errors.New("power: hetzner: server_type is required for ephemeral mode")
		}
		if cfg.Location == "" {
			return nil, errors.New("power: hetzner: location is required for ephemeral mode")
		}
		if cfg.TailscaleAuthKey == "" {
			return nil, errors.New("power: hetzner: tailscale_auth_key is required for ephemeral mode")
		}
		hubURL, _ := effectiveHubURLs(cfg, opt)
		if hubURL == "" {
			return nil, errors.New("power: hetzner: hub_url is required for ephemeral mode")
		}
		if cfg.WorkerTokenRef == "" && opt.WorkerToken == nil {
			return nil, errors.New("power: hetzner: worker token resolver is required for ephemeral mode")
		}
	default:
		return nil, fmt.Errorf("power: hetzner: unsupported mode %q", cfg.Mode)
	}

	apiURL := strings.TrimRight(cfg.APIURL, "/")
	if apiURL == "" {
		apiURL = defaultHetznerAPIURL
	}

	// Refuse redirects so the Hetzner API bearer token never leaves the
	// configured API host (I8).
	var client http.Client
	if opt.HTTPClient != nil {
		client = *opt.HTTPClient
	}
	if client.Timeout == 0 {
		client.Timeout = hetznerHTTPTimeout
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	return &hetznerController{
		cfg:    cfg,
		opt:    opt,
		mode:   mode,
		apiURL: apiURL,
		client: &client,
	}, nil
}

func (c *hetznerController) Driver() string { return config.PowerDriverHetzner }

func (c *hetznerController) State(ctx context.Context) (State, error) {
	if c.mode == config.PowerModeEphemeral {
		return c.ephemeralState(ctx)
	}
	return c.stopState(ctx)
}

func (c *hetznerController) Wake(ctx context.Context) error {
	if c.mode == config.PowerModeEphemeral {
		return c.ephemeralWake(ctx)
	}
	return c.stopWake(ctx)
}

func (c *hetznerController) Sleep(ctx context.Context) error {
	if c.mode == config.PowerModeEphemeral {
		return c.ephemeralSleep(ctx)
	}
	return c.stopSleep(ctx)
}

type hetznerServer struct {
	ID     int64             `json:"id"`
	Name   string            `json:"name"`
	Status string            `json:"status"`
	Labels map[string]string `json:"labels"`
}

func parseHetznerState(status string) State {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "running":
		return StateRunning
	case "initializing", "starting":
		return StateStarting
	case "stopping", "deleting":
		return StateStopping
	case "off":
		return StateStopped
	default:
		return StateUnknown
	}
}

// --- mode: stop ---

func (c *hetznerController) stopState(ctx context.Context) (State, error) {
	path := "/servers/" + url.PathEscape(c.cfg.ServerID)
	body, status, err := c.doJSON(ctx, http.MethodGet, path, nil, true)
	if err != nil {
		return StateUnknown, err
	}
	if status == http.StatusNotFound {
		return StateStopped, nil
	}
	var resp struct {
		Server hetznerServer `json:"server"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return StateUnknown, fmt.Errorf("power: hetzner: parse server state: %w", err)
	}
	return parseHetznerState(resp.Server.Status), nil
}

func (c *hetznerController) stopWake(ctx context.Context) error {
	if st, err := c.stopState(ctx); err == nil && (st == StateRunning || st == StateStarting) {
		return nil
	}
	path := "/servers/" + url.PathEscape(c.cfg.ServerID) + "/actions/poweron"
	_, _, err := c.doJSON(ctx, http.MethodPost, path, nil, false)
	return err
}

func (c *hetznerController) stopSleep(ctx context.Context) error {
	if st, err := c.stopState(ctx); err == nil && (st == StateStopped || st == StateStopping) {
		return nil
	}
	path := "/servers/" + url.PathEscape(c.cfg.ServerID) + "/actions/shutdown"
	_, _, err := c.doJSON(ctx, http.MethodPost, path, nil, false)
	return err
}

// --- mode: ephemeral ---

func (c *hetznerController) listLabeledServers(ctx context.Context) ([]hetznerServer, error) {
	selector := workerLabelKey + "=" + c.opt.WorkerID
	path := "/servers?label_selector=" + url.QueryEscape(selector)
	body, _, err := c.doJSON(ctx, http.MethodGet, path, nil, false)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Servers []hetznerServer `json:"servers"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("power: hetzner: parse servers list: %w", err)
	}
	return resp.Servers, nil
}

func (c *hetznerController) ephemeralState(ctx context.Context) (State, error) {
	servers, err := c.listLabeledServers(ctx)
	if err != nil {
		return StateUnknown, err
	}
	states := make([]State, 0, len(servers))
	for _, s := range servers {
		states = append(states, parseHetznerState(s.Status))
	}
	return aggregateState(states), nil
}

func (c *hetznerController) ephemeralWake(ctx context.Context) error {
	servers, err := c.listLabeledServers(ctx)
	if err != nil {
		return err
	}
	// Strictly idempotent: never spawn a duplicate VM if any labeled server is
	// already running, starting, or initializing.
	for _, s := range servers {
		st := parseHetznerState(s.Status)
		if st == StateRunning || st == StateStarting {
			return nil
		}
	}

	workerToken, err := resolveWorkerToken(c.cfg, c.opt)
	if err != nil {
		return err
	}
	tsKey, err := resolveSecret(c.opt, "tailscale_auth_key", c.cfg.TailscaleAuthKey)
	if err != nil {
		return err
	}
	hubURL, backupHubURL := effectiveHubURLs(c.cfg, c.opt)
	userData, err := renderCloudInit(cloudInitParams{
		WorkerID:         c.opt.WorkerID,
		HubURL:           hubURL,
		BackupHubURL:     backupHubURL,
		WorkerToken:      workerToken,
		TailscaleAuthKey: tsKey,
		WorkerBinaryURL:  c.cfg.WorkerBinaryURL,
		Slots:            c.cfg.WorkerSlots,
		MaxWorkGB:        c.cfg.WorkerMaxWorkGB,
		MinFreeDiskGB:    c.cfg.WorkerMinFreeDiskGB,
		Tags:             c.cfg.Tags,
		BlockOCIMetadata: false,
	})
	if err != nil {
		return err
	}

	image := c.cfg.Image
	if image == "" {
		image = defaultHetznerImage
	}
	payload := struct {
		Name       string            `json:"name"`
		ServerType string            `json:"server_type"`
		Location   string            `json:"location"`
		Image      string            `json:"image"`
		Labels     map[string]string `json:"labels"`
		UserData   string            `json:"user_data"`
		SSHKeys    []string          `json:"ssh_keys,omitempty"`
	}{
		Name:       fmt.Sprintf("ciproxy-%s-%s", c.opt.WorkerID, randHex4()),
		ServerType: c.cfg.ServerType,
		Location:   c.cfg.Location,
		Image:      image,
		Labels:     map[string]string{workerLabelKey: c.opt.WorkerID},
		UserData:   userData,
		SSHKeys:    c.cfg.SSHKeys,
	}

	_, _, err = c.doJSON(ctx, http.MethodPost, "/servers", payload, false, workerToken, tsKey)
	return err
}

func (c *hetznerController) ephemeralSleep(ctx context.Context) error {
	servers, err := c.listLabeledServers(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, s := range servers {
		path := "/servers/" + strconv.FormatInt(s.ID, 10)
		_, status, err := c.doJSON(ctx, http.MethodDelete, path, nil, true)
		if err != nil && status != http.StatusNotFound {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// doJSON sends one authenticated request to the Hetzner Cloud API. The API
// token is resolved fresh on every call and scrubbed from any returned error
// along with extraSecrets (I8). When allowNotFound is true, HTTP 404 is
// returned with a nil error so callers can treat missing servers as already
// stopped or deleted.
func (c *hetznerController) doJSON(ctx context.Context, method, path string, body any, allowNotFound bool, extraSecrets ...string) ([]byte, int, error) {
	token, err := resolveSecret(c.opt, "api_token", c.cfg.APIToken)
	if err != nil {
		return nil, 0, err
	}
	secrets := append([]string{token}, extraSecrets...)

	var reqBody io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, 0, fmt.Errorf("power: hetzner: encode request: %w", err)
		}
		reqBody = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.apiURL+path, reqBody)
	if err != nil {
		return nil, 0, fmt.Errorf("power: hetzner: build request: %s", scrubSecrets(err.Error(), secrets...))
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("power: hetzner: %s %s: %s", method, path, scrubSecrets(err.Error(), secrets...))
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, hetznerMaxRespBytes))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("power: hetzner: read response: %s", scrubSecrets(err.Error(), secrets...))
	}

	if allowNotFound && resp.StatusCode == http.StatusNotFound {
		return respBytes, resp.StatusCode, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := parseHetznerError(respBytes)
		msg = scrubSecrets(msg, secrets...)
		if msg != "" {
			return nil, resp.StatusCode, fmt.Errorf("power: hetzner: %s %s: HTTP %d: %s", method, path, resp.StatusCode, msg)
		}
		return nil, resp.StatusCode, fmt.Errorf("power: hetzner: %s %s: HTTP %d", method, path, resp.StatusCode)
	}
	return respBytes, resp.StatusCode, nil
}

func parseHetznerError(body []byte) string {
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && (env.Error.Code != "" || env.Error.Message != "") {
		if env.Error.Code != "" && env.Error.Message != "" {
			return env.Error.Code + ": " + env.Error.Message
		}
		if env.Error.Message != "" {
			return env.Error.Message
		}
		return env.Error.Code
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
