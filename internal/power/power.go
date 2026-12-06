// Package power implements on-demand wake and idle sleep controllers for
// worker providers (R6-4). Controllers start no goroutines, hold no job state,
// and invoke external CLIs through internal/contain so timeouts kill the whole
// process tree (B7, W1, W5).
package power

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/contain"
)

// State is the cloud-side power state of a managed worker machine.
type State string

const (
	StateUnknown  State = "unknown"
	StateStopped  State = "stopped"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateStopping State = "stopping"
)

// Controller wakes, sleeps, and queries one managed worker machine.
type Controller interface {
	Driver() string
	Wake(ctx context.Context) error
	Sleep(ctx context.Context) error
	State(ctx context.Context) (State, error)
}

// commandTimeout bounds any single power CLI invocation when ctx carries no
// shorter deadline.
const commandTimeout = 60 * time.Second

// Options configures cloud API access and ephemeral cloud-init rendering for
// NewWith (R6-8). All fields are optional for `mode: stop` OCI/Azure/Command.
type Options struct {
	WorkerID     string                           // label/tag value for ciproxy-worker=<id>
	Resolve      func(ref string) (string, error) // resolves api_token, tailscale_auth_key, worker_token_ref
	WorkerToken  func() (string, error)           // fallback worker bearer token resolver for ephemeral cloud-init
	HubURL       string                           // default hub URL when cfg.HubURL is empty
	BackupHubURL string                           // optional default backup hub URL
	HTTPClient   *http.Client                     // optional HTTP client for REST drivers (tests)
}

// New constructs a Controller from validated config.Power.
func New(cfg config.Power) (Controller, error) {
	return NewWith(cfg, Options{})
}

// NewWith constructs a Controller with secret-resolution and ephemeral options (R6-8).
func NewWith(cfg config.Power, opt Options) (Controller, error) {
	mode := cfg.Mode
	if mode == "" {
		mode = config.PowerModeStop
	}
	if mode != config.PowerModeStop && mode != config.PowerModeEphemeral {
		return nil, fmt.Errorf("power: unknown mode %q", cfg.Mode)
	}
	switch cfg.Driver {
	case config.PowerDriverOCI:
		if mode == config.PowerModeEphemeral {
			return newOCIEphemeralController(cfg, opt)
		}
		if cfg.InstanceID == "" {
			return nil, errors.New("power: oci: instance_id is required")
		}
		return &ociController{
			bin:        "oci",
			instanceID: cfg.InstanceID,
			auth:       cfg.Auth,
			profile:    cfg.Profile,
			configFile: cfg.ConfigFile,
		}, nil
	case config.PowerDriverHetzner:
		return newHetznerController(cfg, opt)
	case config.PowerDriverAzure:
		if mode == config.PowerModeEphemeral {
			return nil, errors.New("power: azure: ephemeral mode is not supported")
		}
		if cfg.ResourceGroup == "" || cfg.VMName == "" {
			return nil, errors.New("power: azure: resource_group and vm_name are required")
		}
		return &azureController{
			bin:           "az",
			subscription:  cfg.Subscription,
			resourceGroup: cfg.ResourceGroup,
			vmName:        cfg.VMName,
		}, nil
	case config.PowerDriverCommand:
		if mode == config.PowerModeEphemeral {
			return nil, errors.New("power: command: ephemeral mode is not supported")
		}
		if len(cfg.WakeCmd) == 0 || cfg.WakeCmd[0] == "" || len(cfg.SleepCmd) == 0 || cfg.SleepCmd[0] == "" {
			return nil, errors.New("power: command: wake_cmd and sleep_cmd are required")
		}
		return &commandController{
			wake:  append([]string(nil), cfg.WakeCmd...),
			sleep: append([]string(nil), cfg.SleepCmd...),
			state: append([]string(nil), cfg.StateCmd...),
		}, nil
	default:
		return nil, fmt.Errorf("power: unknown driver %q", cfg.Driver)
	}
}

// runContained executes argv via contain so context cancellation or timeout
// fences the entire process tree.
func runContained(ctx context.Context, argv []string, extraEnv ...string) ([]byte, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, errors.New("power: empty command")
	}
	tctx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		tctx, cancel = context.WithTimeout(ctx, commandTimeout)
		defer cancel()
	}
	env := append(os.Environ(), extraEnv...)
	var stdout, stderr bytes.Buffer
	p, err := contain.Start(contain.Cmd{
		Path:   argv[0],
		Args:   argv,
		Env:    env,
		Output: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		return nil, fmt.Errorf("power: start %s: %w", argv[0], err)
	}
	stop := context.AfterFunc(tctx, func() { _ = p.Fence() })
	exit, err := p.Wait()
	stop()
	if err == nil && exit.Code == 0 {
		return stdout.Bytes(), nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if tctx.Err() != nil {
		return nil, fmt.Errorf("power: %s timed out", argv[0])
	}
	msg := strings.TrimSpace(stderr.String())
	if msg == "" {
		msg = strings.TrimSpace(stdout.String())
	}
	if len(msg) > 300 {
		msg = msg[len(msg)-300:]
	}
	if err != nil {
		return nil, fmt.Errorf("power: %s: %w", argv[0], err)
	}
	if msg != "" {
		return nil, fmt.Errorf("power: %s exited %d: %s", argv[0], exit.Code, msg)
	}
	return nil, fmt.Errorf("power: %s exited %d", argv[0], exit.Code)
}

// --- OCI driver ---

type ociController struct {
	bin        string
	instanceID string
	auth       string
	profile    string
	configFile string
}

func (c *ociController) Driver() string { return config.PowerDriverOCI }

func (c *ociController) authArgs() []string {
	if c.auth == "instance_principal" {
		return []string{"--auth", "instance_principal"}
	}
	var out []string
	if c.configFile != "" {
		out = append(out, "--config-file", c.configFile)
	}
	if c.profile != "" {
		out = append(out, "--profile", c.profile)
	}
	return out
}

func (c *ociController) Wake(ctx context.Context) error {
	if st, err := c.State(ctx); err == nil && (st == StateRunning || st == StateStarting) {
		return nil
	}
	args := []string{c.bin, "compute", "instance", "action", "--instance-id", c.instanceID, "--action", "START"}
	args = append(args, c.authArgs()...)
	_, err := runContained(ctx, args, "PYTHONWARNINGS=ignore", "SUPPRESS_LABEL_WARNING=True")
	return err
}

func (c *ociController) Sleep(ctx context.Context) error {
	if st, err := c.State(ctx); err == nil && (st == StateStopped || st == StateStopping) {
		return nil
	}
	args := []string{c.bin, "compute", "instance", "action", "--instance-id", c.instanceID, "--action", "SOFTSTOP"}
	args = append(args, c.authArgs()...)
	_, err := runContained(ctx, args, "PYTHONWARNINGS=ignore", "SUPPRESS_LABEL_WARNING=True")
	return err
}

func (c *ociController) State(ctx context.Context) (State, error) {
	args := []string{c.bin, "compute", "instance", "get", "--instance-id", c.instanceID}
	args = append(args, c.authArgs()...)
	out, err := runContained(ctx, args, "PYTHONWARNINGS=ignore", "SUPPRESS_LABEL_WARNING=True")
	if err != nil {
		return StateUnknown, err
	}
	var resp struct {
		Data struct {
			LifecycleState string `json:"lifecycle-state"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return StateUnknown, fmt.Errorf("power: oci: parse state: %w", err)
	}
	return parseOCIState(resp.Data.LifecycleState), nil
}

func parseOCIState(s string) State {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "RUNNING":
		return StateRunning
	case "PROVISIONING", "STARTING":
		return StateStarting
	case "STOPPING", "TERMINATING":
		return StateStopping
	case "STOPPED":
		return StateStopped
	default:
		return StateUnknown
	}
}

// --- Azure driver ---

type azureController struct {
	bin           string
	subscription  string
	resourceGroup string
	vmName        string
}

func (c *azureController) Driver() string { return config.PowerDriverAzure }

func (c *azureController) subArgs() []string {
	if c.subscription == "" {
		return nil
	}
	return []string{"--subscription", c.subscription}
}

func (c *azureController) Wake(ctx context.Context) error {
	if st, err := c.State(ctx); err == nil && (st == StateRunning || st == StateStarting) {
		return nil
	}
	args := []string{c.bin, "vm", "start", "--resource-group", c.resourceGroup, "--name", c.vmName, "--no-wait"}
	args = append(args, c.subArgs()...)
	_, err := runContained(ctx, args)
	return err
}

func (c *azureController) Sleep(ctx context.Context) error {
	if st, err := c.State(ctx); err == nil && (st == StateStopped || st == StateStopping) {
		return nil
	}
	// Deallocate (not stop) stops compute billing on Azure while preserving the OS disk.
	args := []string{c.bin, "vm", "deallocate", "--resource-group", c.resourceGroup, "--name", c.vmName, "--no-wait"}
	args = append(args, c.subArgs()...)
	_, err := runContained(ctx, args)
	return err
}

func (c *azureController) State(ctx context.Context) (State, error) {
	args := []string{c.bin, "vm", "get-instance-view", "--resource-group", c.resourceGroup, "--name", c.vmName,
		"--query", "instanceView.statuses[?starts_with(code, 'PowerState/')].code | [0]", "-o", "tsv"}
	args = append(args, c.subArgs()...)
	out, err := runContained(ctx, args)
	if err != nil {
		return StateUnknown, err
	}
	return parseAzureState(string(out)), nil
}

func parseAzureState(s string) State {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimPrefix(s, "powerstate/")
	switch s {
	case "running":
		return StateRunning
	case "starting":
		return StateStarting
	case "stopping", "deallocating":
		return StateStopping
	case "stopped", "deallocated":
		return StateStopped
	default:
		return StateUnknown
	}
}

// --- Command driver ---

type commandController struct {
	wake  []string
	sleep []string
	state []string
}

func (c *commandController) Driver() string { return config.PowerDriverCommand }

func (c *commandController) Wake(ctx context.Context) error {
	_, err := runContained(ctx, c.wake)
	return err
}

func (c *commandController) Sleep(ctx context.Context) error {
	_, err := runContained(ctx, c.sleep)
	return err
}

func (c *commandController) State(ctx context.Context) (State, error) {
	if len(c.state) == 0 {
		return StateUnknown, nil
	}
	out, err := runContained(ctx, c.state)
	if err != nil {
		return StateUnknown, err
	}
	return parseGenericState(string(out)), nil
}

func parseGenericState(s string) State {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "running":
		return StateRunning
	case "starting", "provisioning":
		return StateStarting
	case "stopping", "deallocating":
		return StateStopping
	case "stopped", "deallocated":
		return StateStopped
	default:
		return StateUnknown
	}
}
