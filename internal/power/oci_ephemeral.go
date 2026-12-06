package power

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/SaadoGit/ciproxy/internal/config"
)

// ociEphemeralController manages ephemeral OCI Compute VMs via the `oci` CLI
// invoked through internal/contain (B7, W1, W5, R6-8).
//
// Instances are tracked purely via the freeform tag ciproxy-worker=<WorkerID>
// so hub restarts and standby failover never leak VMs. Wake is strictly
// idempotent and passes cloud-init (with OCI metadata 169.254.169.254 blocked
// for ciproxy-worker) through a 0600 temp file deleted immediately on return.
type ociEphemeralController struct {
	bin string
	cfg config.Power
	opt Options
}

func newOCIEphemeralController(cfg config.Power, opt Options) (*ociEphemeralController, error) {
	if opt.WorkerID == "" {
		return nil, errors.New("power: oci: worker_id is required for ephemeral mode")
	}
	if !workerIDRE.MatchString(opt.WorkerID) {
		return nil, fmt.Errorf("power: oci: worker_id %q contains invalid characters", sanitizeForErr(opt.WorkerID))
	}
	if cfg.CompartmentID == "" {
		return nil, errors.New("power: oci: compartment_id is required for ephemeral mode")
	}
	if cfg.AvailabilityDomain == "" {
		return nil, errors.New("power: oci: availability_domain is required for ephemeral mode")
	}
	if cfg.SubnetID == "" {
		return nil, errors.New("power: oci: subnet_id is required for ephemeral mode")
	}
	if cfg.ImageID == "" {
		return nil, errors.New("power: oci: image_id is required for ephemeral mode")
	}
	if cfg.Shape == "" {
		return nil, errors.New("power: oci: shape is required for ephemeral mode")
	}
	if cfg.TailscaleAuthKey == "" {
		return nil, errors.New("power: oci: tailscale_auth_key is required for ephemeral mode")
	}
	if opt.Resolve == nil {
		return nil, errors.New("power: oci: secret resolver is required for ephemeral mode")
	}
	hubURL, _ := effectiveHubURLs(cfg, opt)
	if hubURL == "" {
		return nil, errors.New("power: oci: hub_url is required for ephemeral mode")
	}
	if cfg.WorkerTokenRef == "" && opt.WorkerToken == nil {
		return nil, errors.New("power: oci: worker token resolver is required for ephemeral mode")
	}
	return &ociEphemeralController{
		bin: "oci",
		cfg: cfg,
		opt: opt,
	}, nil
}

func (c *ociEphemeralController) Driver() string { return config.PowerDriverOCI }

func (c *ociEphemeralController) authArgs() []string {
	if c.cfg.Auth == "instance_principal" {
		return []string{"--auth", "instance_principal"}
	}
	var out []string
	if c.cfg.ConfigFile != "" {
		out = append(out, "--config-file", c.cfg.ConfigFile)
	}
	if c.cfg.Profile != "" {
		out = append(out, "--profile", c.cfg.Profile)
	}
	return out
}

type ociInstance struct {
	ID             string            `json:"id"`
	LifecycleState string            `json:"lifecycle-state"`
	FreeformTags   map[string]string `json:"freeform-tags"`
}

func (c *ociEphemeralController) listMatching(ctx context.Context) ([]ociInstance, error) {
	args := []string{
		c.bin, "compute", "instance", "list",
		"--compartment-id", c.cfg.CompartmentID,
		"--all",
	}
	args = append(args, c.authArgs()...)
	out, err := runContained(ctx, args, "PYTHONWARNINGS=ignore", "SUPPRESS_LABEL_WARNING=True")
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, nil
	}
	var resp struct {
		Data []ociInstance `json:"data"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("power: oci: parse instance list: %w", err)
	}
	var matched []ociInstance
	for _, inst := range resp.Data {
		if inst.FreeformTags[workerLabelKey] != c.opt.WorkerID {
			continue
		}
		if strings.ToUpper(strings.TrimSpace(inst.LifecycleState)) == "TERMINATED" {
			continue
		}
		matched = append(matched, inst)
	}
	return matched, nil
}

func (c *ociEphemeralController) State(ctx context.Context) (State, error) {
	instances, err := c.listMatching(ctx)
	if err != nil {
		return StateUnknown, err
	}
	states := make([]State, 0, len(instances))
	for _, inst := range instances {
		states = append(states, parseOCIState(inst.LifecycleState))
	}
	return aggregateState(states), nil
}

func (c *ociEphemeralController) Wake(ctx context.Context) error {
	instances, err := c.listMatching(ctx)
	if err != nil {
		return err
	}
	// Strictly idempotent: never launch a second instance if one is already
	// RUNNING, PROVISIONING, or STARTING.
	for _, inst := range instances {
		st := parseOCIState(inst.LifecycleState)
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
		BlockOCIMetadata: true,
	})
	if err != nil {
		return err
	}

	// Write cloud-init to a 0600 temp file so secrets never appear in argv and
	// remove it as soon as `oci compute instance launch` exits (I8).
	tmp, err := os.CreateTemp("", "ciproxy-cloudinit-*")
	if err != nil {
		return fmt.Errorf("power: oci: create user-data temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("power: oci: chmod user-data temp file: %w", err)
	}
	if _, err := tmp.WriteString(userData); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("power: oci: write user-data temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("power: oci: close user-data temp file: %w", err)
	}

	tagsJSON, err := json.Marshal(map[string]string{workerLabelKey: c.opt.WorkerID})
	if err != nil {
		return fmt.Errorf("power: oci: encode freeform tags: %w", err)
	}

	args := []string{
		c.bin, "compute", "instance", "launch",
		"--compartment-id", c.cfg.CompartmentID,
		"--availability-domain", c.cfg.AvailabilityDomain,
		"--subnet-id", c.cfg.SubnetID,
		"--image-id", c.cfg.ImageID,
		"--shape", c.cfg.Shape,
	}

	isFlex := strings.HasSuffix(c.cfg.Shape, ".Flex")
	if isFlex || c.cfg.OCPUs > 0 || c.cfg.MemoryGB > 0 {
		ocpus := c.cfg.OCPUs
		memGB := c.cfg.MemoryGB
		if isFlex {
			if ocpus <= 0 {
				ocpus = 4
			}
			if memGB <= 0 {
				memGB = 24
			}
		}
		shapeCfg, err := json.Marshal(struct {
			OCPUs       float64 `json:"ocpus,omitempty"`
			MemoryInGBs float64 `json:"memoryInGBs,omitempty"`
		}{
			OCPUs:       ocpus,
			MemoryInGBs: memGB,
		})
		if err != nil {
			return fmt.Errorf("power: oci: encode shape config: %w", err)
		}
		args = append(args, "--shape-config", string(shapeCfg))
	}

	if c.cfg.BootVolumeGB > 0 {
		args = append(args, "--boot-volume-size-in-gbs", strconv.Itoa(c.cfg.BootVolumeGB))
	}

	args = append(args,
		"--display-name", fmt.Sprintf("ciproxy-%s-%s", c.opt.WorkerID, randHex4()),
		"--freeform-tags", string(tagsJSON),
		"--user-data-file", tmpPath,
	)
	args = append(args, c.authArgs()...)

	_, err = runContained(ctx, args, "PYTHONWARNINGS=ignore", "SUPPRESS_LABEL_WARNING=True")
	if err != nil {
		return errors.New(scrubSecrets(err.Error(), workerToken, tsKey))
	}
	return nil
}

func (c *ociEphemeralController) Sleep(ctx context.Context) error {
	instances, err := c.listMatching(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, inst := range instances {
		if strings.EqualFold(inst.LifecycleState, "TERMINATING") {
			continue
		}
		args := []string{
			c.bin, "compute", "instance", "terminate",
			"--instance-id", inst.ID,
			"--force",
		}
		args = append(args, c.authArgs()...)
		if _, err := runContained(ctx, args, "PYTHONWARNINGS=ignore", "SUPPRESS_LABEL_WARNING=True"); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
