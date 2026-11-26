// Package config loads and validates `config.yaml` (DESIGN §2.2) and resolves
// the secret references it holds. Trust comes only from this file: a worker
// never self-reports it, so Validate is a security boundary.
//
// Load never resolves a secret reference; the hub and the worker call
// Config.Resolve when they need a value, so a config validates without its
// secrets present. No error, log line or String output carries a secret value (I8).
package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/ciproxy/ciproxy/internal/manifest"
)

// Provider types of §2.2. `external` is reserved for v0.2 and never accepted.
const (
	TypeWorker        = "worker"
	TypeGitHubActions = "github-actions"
	TypeXcodeCloud    = "xcode-cloud"
	TypeCodemagic     = "codemagic"
)

// Power drivers for worker on-demand wake and idle sleep (R6-4).
const (
	PowerDriverOCI     = "oci"
	PowerDriverAzure   = "azure"
	PowerDriverCommand = "command"
)

// Config is `config.yaml` as loaded, defaults applied.
type Config struct {
	Client    Client             `yaml:"client"`
	Hub       Hub                `yaml:"hub"`
	Routing   Routing            `yaml:"routing"`
	Retention Retention          `yaml:"retention"`
	Limits    Limits             `yaml:"limits"`
	Secrets   map[string]Secret  `yaml:"secrets"`
	Projects  map[string]Project `yaml:"projects"`
	Providers []Provider         `yaml:"providers"`
	Worker    *Worker            `yaml:"worker"` // nil on a machine that does not run `ciproxy worker`

	home   string
	getenv func(string) string
}

// Client is read by run, status, cancel and providers. Token is a secret ref.
type Client struct {
	Hub       string `yaml:"hub"`
	BackupHub string `yaml:"backup_hub"` // optional standby hub URL for active/standby failover (R6-5)
	Token     string `yaml:"token"`
	CA        string `yaml:"ca"` // optional PEM path for a private hub certificate
}

// Hub is the control plane's own settings. Client tokens are secret refs.
type Hub struct {
	Listen         string      `yaml:"listen"`
	Clients        []HubClient `yaml:"clients"`
	TLS            TLS         `yaml:"tls"`
	InsecureListen bool        `yaml:"insecure_listen"` // allows a non-loopback listen without TLS
	RequireTitle   bool        `yaml:"require_title"`   // refuses a submission without a title (R6-3)
}

// HubClient is one client token; every client is an administrator (§6.1).
type HubClient struct {
	Name  string `yaml:"name"`
	Token string `yaml:"token"`
}

// TLS holds certificate and key paths, used as written (not config-home relative).
type TLS struct {
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
}

// Routing carries the scheduler knobs of §4.3.
type Routing struct {
	SpillThreshold float64  `yaml:"spill_threshold"`
	SpillAfter     Duration `yaml:"spill_after"`
	QueueTimeout   Duration `yaml:"queue_timeout"`
}

// Retention is how long each kind of data is kept.
type Retention struct {
	Logs      Duration `yaml:"logs"`
	Artifacts Duration `yaml:"artifacts"`
	Runs      Duration `yaml:"runs"`
	Cache     Duration `yaml:"cache"`
}

// Limits caps uploads.
type Limits struct {
	BundleMaxMB   int `yaml:"bundle_max_mb"`
	ArtifactMaxMB int `yaml:"artifact_max_mb"`
}

// Secret is a hub-held secret: Source is a secret ref, MinTrust the lowest zone that may receive it.
type Secret struct {
	Source   string              `yaml:"source"`
	MinTrust manifest.TrustLevel `yaml:"min_trust"`
}

// Project is the hub's per-project policy.
type Project struct {
	MinTrust     manifest.TrustLevel `yaml:"min_trust"` // floor for every job of the project
	Remote       Remote              `yaml:"remote"`
	CommitStatus CommitStatus        `yaml:"commit_status"`
}

// Remote is the publication credential for hosted providers (§5.4).
type Remote struct {
	URL           string `yaml:"url"`
	Token         string `yaml:"token"` // secret ref
	EphemeralRefs bool   `yaml:"ephemeral_refs"`
}

// CommitStatus names the provider whose token reports ciproxy/<job> statuses.
type CommitStatus struct {
	Provider string `yaml:"provider"`
}

// Provider is one provider entry: the union of every type's keys. Which keys
// apply depends on Type; Validate enforces the required ones. Credential
// fields (Token, KeyID, IssuerID, PrivateKey) are secret refs.
type Provider struct {
	ID       string              `yaml:"id"`
	Type     string              `yaml:"type"`
	Trust    manifest.TrustLevel `yaml:"trust"`
	Priority int                 `yaml:"priority"`

	Token string `yaml:"token"` // worker, github-actions, codemagic

	// github-actions and codemagic
	MaxConcurrent int                        `yaml:"max_concurrent"` // github-actions; default 2
	Projects      map[string]ProviderProject `yaml:"projects"`
	Runners       map[string]string          `yaml:"runners"` // github-actions: "os/arch" -> runner label

	// xcode-cloud
	KeyID          string                    `yaml:"key_id"`
	IssuerID       string                    `yaml:"issuer_id"`
	PrivateKey     string                    `yaml:"private_key"`
	Workflows      map[string]XcodeCloudFlow `yaml:"workflows"` // "project/job" -> workflow
	RefSyncTimeout Duration                  `yaml:"ref_sync_timeout"`

	Quota *Quota `yaml:"quota"` // nil = unmetered
	Power *Power `yaml:"power"` // worker only: wake on demand and sleep on idle (R6-4)
}

// Power configures on-demand wake and idle sleep for a worker provider (R6-4).
// Auth uses host-side credentials (instance principal, CLI config, or env),
// never credentials in argv.
type Power struct {
	Driver      string   `yaml:"driver"`       // oci | azure | command
	IdleTimeout Duration `yaml:"idle_timeout"` // default 15m
	WakeTimeout Duration `yaml:"wake_timeout"` // default 3m
	WakePenalty int      `yaml:"wake_penalty"` // priority penalty while asleep or waking; >= 0

	// Optional static capabilities used only before the worker's first sync
	// (once synced, the worker's own persisted capabilities win).
	Platforms  []string `yaml:"platforms"` // "os/arch"
	Docker     bool     `yaml:"docker"`
	DockerOnly bool     `yaml:"docker_only"` // only accept jobs with container != nil (R6-7)
	Tags       []string `yaml:"tags"`

	// oci driver
	InstanceID string `yaml:"instance_id"`
	Auth       string `yaml:"auth"`        // config (default) | instance_principal
	Profile    string `yaml:"profile"`     // optional OCI CLI profile
	ConfigFile string `yaml:"config_file"` // optional OCI CLI config file path

	// azure driver
	Subscription  string `yaml:"subscription"`   // optional Azure subscription
	ResourceGroup string `yaml:"resource_group"` // required for azure
	VMName        string `yaml:"vm_name"`        // required for azure

	// command driver
	WakeCmd  []string `yaml:"wake_cmd"`  // required for command
	SleepCmd []string `yaml:"sleep_cmd"` // required for command
	StateCmd []string `yaml:"state_cmd"` // optional for command
}

// ProviderProject is the union of github-actions and codemagic per-project keys.
type ProviderProject struct {
	Repo          string            `yaml:"repo"`           // github-actions: owner/name
	Workflow      string            `yaml:"workflow"`       // github-actions: workflow file
	DefaultBranch string            `yaml:"default_branch"` // github-actions
	AppID         string            `yaml:"app_id"`         // codemagic
	Workflows     map[string]string `yaml:"workflows"`      // codemagic: "os/arch" -> workflow id
}

// XcodeCloudFlow maps one `project/job` to an Xcode Cloud workflow.
type XcodeCloudFlow struct {
	ID         string `yaml:"id"`
	Equivalent bool   `yaml:"equivalent"`
}

// Quota is a hosted provider's monthly allowance (§4.4).
type Quota struct {
	MonthlyMinutes int            `yaml:"monthly_minutes"`
	ResetDay       int            `yaml:"reset_day"` // 1-28
	HardStop       bool           `yaml:"hard_stop"`
	Weights        map[string]int `yaml:"weights"` // "os" or "os/arch" -> minute multiplier
}

// Worker is read by `ciproxy worker` on that machine only. Token is a secret ref.
type Worker struct {
	ID            string   `yaml:"id"`
	Hub           string   `yaml:"hub"`
	BackupHub     string   `yaml:"backup_hub"` // optional standby hub URL for active/standby failover (R6-5)
	Token         string   `yaml:"token"`
	CA            string   `yaml:"ca"`
	Slots         int      `yaml:"slots"`
	Tags          []string `yaml:"tags"`
	WorkDir       string   `yaml:"work_dir"` // relative to the config home
	MaxCPU        float64  `yaml:"max_cpu"`
	MinFreeMemMB  int      `yaml:"min_free_mem_mb"`
	MaxWorkGB     int      `yaml:"max_work_gb"`      // optional GiB cap on work/ws + work/cache (R6-6)
	MinFreeDiskGB int      `yaml:"min_free_disk_gb"` // optional free-disk floor in GiB (R6-6)
	WSTTL         Duration `yaml:"ws_ttl"`           // optional max idle age for worktrees (R6-6)
	DockerMaxGB   int      `yaml:"docker_max_gb"`    // optional GiB cap for Docker images + build cache (R6-6)
	DockerOnly    bool     `yaml:"docker_only"`      // only accept jobs with container != nil (R6-7)
}

// Duration is a time.Duration written as a Go duration with an optional
// leading day count: "60s", "30m", "14d", "1d12h".
type Duration time.Duration

// Std returns the value as a time.Duration.
func (d Duration) Std() time.Duration { return time.Duration(d) }

// ParseDuration parses a Go duration, optionally prefixed by whole days ("14d").
func ParseDuration(s string) (time.Duration, error) {
	var days time.Duration
	rest := s
	if n, r, ok := strings.Cut(s, "d"); ok {
		v, err := strconv.ParseUint(n, 10, 16)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		days, rest = time.Duration(v)*24*time.Hour, r
	}
	if rest == "" && days > 0 {
		return days, nil
	}
	d, err := time.ParseDuration(rest)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	return days + d, nil
}

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	v, err := ParseDuration(s)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*d = Duration(v)
	return nil
}

// TrustRank orders trust zones: hosted-ci 1 < private-vm 2 < local 3, the same
// numbers as provider.Trust. An unknown level is 0.
func TrustRank(t manifest.TrustLevel) int {
	switch t {
	case manifest.TrustHostedCI:
		return 1
	case manifest.TrustPrivateVM:
		return 2
	case manifest.TrustLocal:
		return 3
	}
	return 0
}

// Home is the config home: $CIPROXY_HOME, else ~/.ciproxy.
func Home() string { return homeFrom(os.Getenv) }

func homeFrom(getenv func(string) string) string {
	if h := getenv("CIPROXY_HOME"); h != "" {
		return h
	}
	if u, err := os.UserHomeDir(); err == nil {
		return filepath.Join(u, ".ciproxy")
	}
	return ".ciproxy"
}

// Load reads path strictly (unknown keys are errors), applies defaults and the
// CIPROXY_HUB_URL / CIPROXY_TOKEN client overrides, and validates.
func Load(path string) (*Config, error) { return LoadWith(path, os.Getenv) }

// LoadWith is Load with an injectable environment lookup. The same lookup
// serves `env:` secret refs and CIPROXY_HOME for `file:` refs.
func LoadWith(path string, getenv func(string) string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	c := defaults()
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) { // io.EOF: an empty file is all defaults
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	c.home, c.getenv = homeFrom(getenv), getenv
	c.applyDefaults()
	if v := getenv("CIPROXY_HUB_URL"); v != "" {
		c.Client.Hub = v
	}
	if v := getenv("CIPROXY_BACKUP_HUB_URL"); v != "" {
		c.Client.BackupHub = v
	}
	if getenv("CIPROXY_TOKEN") != "" {
		c.Client.Token = "env:CIPROXY_TOKEN" // resolves through the same lookup
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return &c, nil
}

// defaults seeds the single blocks before decoding, so an explicit zero in the
// file stays visible to Validate instead of being replaced.
func defaults() Config {
	day := 24 * time.Hour
	return Config{
		Client:    Client{Hub: "http://127.0.0.1:7878"},
		Hub:       Hub{Listen: "127.0.0.1:7878"},
		Routing:   Routing{SpillThreshold: 0.85, SpillAfter: Duration(60 * time.Second), QueueTimeout: Duration(30 * time.Minute)},
		Retention: Retention{Logs: Duration(14 * day), Artifacts: Duration(7 * day), Runs: Duration(90 * day), Cache: Duration(14 * day)},
		Limits:    Limits{BundleMaxMB: 2048, ArtifactMaxMB: 500},
	}
}

// applyDefaults fills what decoding into list and map elements cannot pre-seed.
func (c *Config) applyDefaults() {
	for n, s := range c.Secrets {
		if s.MinTrust == "" {
			s.MinTrust = manifest.TrustLocal
		}
		c.Secrets[n] = s
	}
	for n, p := range c.Projects {
		if p.MinTrust == "" {
			p.MinTrust = manifest.TrustHostedCI
		}
		c.Projects[n] = p
	}
	for i := range c.Providers {
		p := &c.Providers[i]
		if p.Type == TypeWorker {
			if pw := p.Power; pw != nil {
				if pw.IdleTimeout == 0 {
					pw.IdleTimeout = Duration(15 * time.Minute)
				}
				if pw.WakeTimeout == 0 {
					pw.WakeTimeout = Duration(3 * time.Minute)
				}
				if pw.Driver == PowerDriverOCI && pw.Auth == "" {
					pw.Auth = "config"
				}
				if pw.DockerOnly {
					pw.Docker = true
				}
			}
			continue
		}
		if p.Trust == "" {
			p.Trust = manifest.TrustHostedCI
		}
		if p.Type == TypeGitHubActions && p.MaxConcurrent == 0 {
			p.MaxConcurrent = 2
		}
		if p.Type == TypeXcodeCloud && p.RefSyncTimeout == 0 {
			p.RefSyncTimeout = Duration(3 * time.Minute)
		}
	}
	if w := c.Worker; w != nil {
		if w.Slots == 0 {
			w.Slots = 1
		}
		if w.WorkDir == "" {
			w.WorkDir = "work"
		}
		if w.MaxCPU == 0 {
			w.MaxCPU = 0.85
		}
		if w.MinFreeMemMB == 0 {
			w.MinFreeMemMB = 2048
		}
	}
}
