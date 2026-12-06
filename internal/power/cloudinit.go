package power

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/SaadoGit/ciproxy/internal/config"
)

// workerLabelKey is the cloud label/tag key used by ephemeral drivers to find
// and clean up VMs across hub restarts and failover (R6-8).
const workerLabelKey = "ciproxy-worker"

var (
	workerIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,62}$`)
	tagRE      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
)

// cloudInitParams holds the validated parameters for rendering an ephemeral
// worker's cloud-init bootstrap script (R6-8).
type cloudInitParams struct {
	WorkerID         string
	HubURL           string
	BackupHubURL     string
	WorkerToken      string
	TailscaleAuthKey string
	WorkerBinaryURL  string
	Slots            int
	MaxWorkGB        int
	MinFreeDiskGB    int
	Tags             []string
	BlockOCIMetadata bool
}

// renderCloudInit validates all interpolated fields and returns a minimal bash
// cloud-init script that joins Tailscale, installs Docker + ciproxy, writes
// /var/lib/ciproxy-worker/config.yaml + 0600 token file, and starts systemd.
// Secret values are never echoed in returned errors (I8).
func renderCloudInit(p cloudInitParams) (string, error) {
	if err := validateCloudInitParams(p); err != nil {
		return "", err
	}
	slots := p.Slots
	if slots <= 0 {
		slots = 2
	}
	hubURL := strings.TrimRight(p.HubURL, "/")
	backupHubURL := strings.TrimRight(p.BackupHubURL, "/")

	pkgs := "curl ca-certificates git docker.io iptables"

	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("set -euo pipefail\n\n")
	b.WriteString("export DEBIAN_FRONTEND=noninteractive\n")
	b.WriteString("apt-get update -y\n")
	b.WriteString("apt-get install -y --no-install-recommends " + pkgs + "\n")
	b.WriteString("systemctl enable --now docker\n\n")

	b.WriteString("curl -fsSL https://tailscale.com/install.sh | sh\n")
	b.WriteString("systemctl enable --now tailscaled || true\n")
	b.WriteString("for _i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15; do\n")
	b.WriteString("  if (tailscale status --json 2>/dev/null || true) | grep -q '\"BackendState\"'; then break; fi\n")
	b.WriteString("  sleep 2\n")
	b.WriteString("done\n")
	b.WriteString("tailscale up --authkey=" + shSingleQuote(p.TailscaleAuthKey) +
		" --hostname=" + shSingleQuote("ciproxy-"+p.WorkerID) +
		" --accept-dns=false\n\n")

	b.WriteString("id -u ciproxy-worker >/dev/null 2>&1 || useradd --system --create-home --home-dir /var/lib/ciproxy-worker --shell /usr/sbin/nologin ciproxy-worker\n")
	b.WriteString("usermod -aG docker ciproxy-worker\n")
	// Block cloud IMDS (169.254.169.254) for BOTH Docker containers (FORWARD /
	// DOCKER-USER chain) and host ciproxy-worker processes (OUTPUT chain), so
	// container jobs on OCI and Hetzner cannot read cloud-init user_data
	// (containing Tailscale/worker secrets) or instance metadata (I8).
	// On OCI the same address is also the VCN DNS resolver, so port 53 stays
	// open. `iptables -I` inserts at position 1: the REJECT goes in first and
	// each ACCEPT lands above it; a re-run after a failure part-way through
	// keeps that order.
	b.WriteString("iptables -N DOCKER-USER 2>/dev/null || true\n")
	for _, chain := range []string{"DOCKER-USER", "OUTPUT -m owner --uid-owner ciproxy-worker"} {
		for _, rule := range []string{
			"-d 169.254.169.254 -j REJECT",
			"-d 169.254.169.254 -p tcp --dport 53 -j ACCEPT",
			"-d 169.254.169.254 -p udp --dport 53 -j ACCEPT",
		} {
			b.WriteString("iptables -C " + chain + " " + rule + " 2>/dev/null || iptables -I " + chain + " " + rule + "\n")
		}
	}
	b.WriteString("\n")

	b.WriteString("case \"$(uname -m)\" in\n")
	b.WriteString("  x86_64) ARCH=amd64 ;;\n")
	b.WriteString("  aarch64|arm64) ARCH=arm64 ;;\n")
	b.WriteString("  *) echo \"unsupported arch: $(uname -m)\" >&2; exit 1 ;;\n")
	b.WriteString("esac\n\n")

	if p.WorkerBinaryURL != "" {
		b.WriteString("curl -fsSL --retry 5 --retry-delay 2 --retry-all-errors " +
			shSingleQuote(p.WorkerBinaryURL) + " -o /usr/local/bin/ciproxy\n")
	} else {
		b.WriteString("HUB_URL=" + shSingleQuote(hubURL) + "\n")
		if backupHubURL != "" {
			b.WriteString("BACKUP_HUB_URL=" + shSingleQuote(backupHubURL) + "\n")
		}
		b.WriteString("WORKER_TOKEN=" + shSingleQuote(p.WorkerToken) + "\n")
		if backupHubURL != "" {
			b.WriteString("curl -fsSL --retry 5 --retry-delay 2 --retry-all-errors \\\n")
			b.WriteString("  -H \"Authorization: Bearer $WORKER_TOKEN\" \\\n")
			b.WriteString("  \"$HUB_URL/v1/worker-binary/linux/$ARCH\" \\\n")
			b.WriteString("  -o /usr/local/bin/ciproxy || \\\n")
			b.WriteString("curl -fsSL --retry 5 --retry-delay 2 --retry-all-errors \\\n")
			b.WriteString("  -H \"Authorization: Bearer $WORKER_TOKEN\" \\\n")
			b.WriteString("  \"$BACKUP_HUB_URL/v1/worker-binary/linux/$ARCH\" \\\n")
			b.WriteString("  -o /usr/local/bin/ciproxy\n")
		} else {
			b.WriteString("curl -fsSL --retry 5 --retry-delay 2 --retry-all-errors \\\n")
			b.WriteString("  -H \"Authorization: Bearer $WORKER_TOKEN\" \\\n")
			b.WriteString("  \"$HUB_URL/v1/worker-binary/linux/$ARCH\" \\\n")
			b.WriteString("  -o /usr/local/bin/ciproxy\n")
		}
	}
	b.WriteString("chmod 0755 /usr/local/bin/ciproxy\n\n")

	b.WriteString("install -d -m 0700 -o ciproxy-worker -g ciproxy-worker /var/lib/ciproxy-worker /var/lib/ciproxy-worker/secrets\n")
	b.WriteString("cat <<'CIPROXY_TOKEN_EOF' > /var/lib/ciproxy-worker/secrets/worker.token\n")
	b.WriteString(p.WorkerToken + "\n")
	b.WriteString("CIPROXY_TOKEN_EOF\n")
	b.WriteString("chown ciproxy-worker:ciproxy-worker /var/lib/ciproxy-worker/secrets/worker.token\n")
	b.WriteString("chmod 0600 /var/lib/ciproxy-worker/secrets/worker.token\n\n")

	b.WriteString("cat <<'CIPROXY_CONFIG_EOF' > /var/lib/ciproxy-worker/config.yaml\n")
	b.WriteString("worker:\n")
	b.WriteString("  id: " + strconv.Quote(p.WorkerID) + "\n")
	b.WriteString("  hub: " + strconv.Quote(hubURL) + "\n")
	if backupHubURL != "" {
		b.WriteString("  backup_hub: " + strconv.Quote(backupHubURL) + "\n")
	}
	b.WriteString("  token: file:secrets/worker.token\n")
	b.WriteString("  slots: " + strconv.Itoa(slots) + "\n")
	b.WriteString("  docker_only: true\n")
	if p.MaxWorkGB > 0 {
		b.WriteString("  max_work_gb: " + strconv.Itoa(p.MaxWorkGB) + "\n")
	}
	if p.MinFreeDiskGB > 0 {
		b.WriteString("  min_free_disk_gb: " + strconv.Itoa(p.MinFreeDiskGB) + "\n")
	}
	if len(p.Tags) > 0 {
		b.WriteString("  tags:\n")
		for _, tag := range p.Tags {
			b.WriteString("    - " + strconv.Quote(tag) + "\n")
		}
	}
	b.WriteString("CIPROXY_CONFIG_EOF\n")
	b.WriteString("chown ciproxy-worker:ciproxy-worker /var/lib/ciproxy-worker/config.yaml\n")
	b.WriteString("chmod 0600 /var/lib/ciproxy-worker/config.yaml\n\n")

	b.WriteString("cat <<'CIPROXY_UNIT_EOF' > /etc/systemd/system/ciproxy-worker.service\n")
	b.WriteString("[Unit]\n")
	b.WriteString("Description=ciproxy ephemeral worker\n")
	b.WriteString("After=network-online.target docker.service tailscaled.service\n")
	b.WriteString("Wants=network-online.target\n\n")
	b.WriteString("[Service]\n")
	b.WriteString("Type=simple\n")
	b.WriteString("User=ciproxy-worker\n")
	b.WriteString("Group=ciproxy-worker\n")
	b.WriteString("SupplementaryGroups=docker\n")
	b.WriteString("Environment=CIPROXY_HOME=/var/lib/ciproxy-worker\n")
	b.WriteString("ExecStart=/usr/local/bin/ciproxy worker\n")
	b.WriteString("Restart=on-failure\n")
	b.WriteString("RestartSec=5\n\n")
	b.WriteString("[Install]\n")
	b.WriteString("WantedBy=multi-user.target\n")
	b.WriteString("CIPROXY_UNIT_EOF\n")
	b.WriteString("systemctl daemon-reload\n")
	b.WriteString("systemctl enable --now ciproxy-worker\n")

	return b.String(), nil
}

func validateCloudInitParams(p cloudInitParams) error {
	if p.WorkerID == "" {
		return errors.New("power: cloud-init: worker_id is required")
	}
	if !workerIDRE.MatchString(p.WorkerID) {
		return fmt.Errorf("power: cloud-init: worker_id %q contains invalid characters", sanitizeForErr(p.WorkerID))
	}
	if p.HubURL == "" {
		return errors.New("power: cloud-init: hub_url is required")
	}
	if err := validateSafeURL("hub_url", p.HubURL); err != nil {
		return err
	}
	if p.BackupHubURL != "" {
		if err := validateSafeURL("backup_hub_url", p.BackupHubURL); err != nil {
			return err
		}
	}
	if p.WorkerBinaryURL != "" {
		if err := validateSafeURL("worker_binary_url", p.WorkerBinaryURL); err != nil {
			return err
		}
	}
	if err := validateSecretValue("worker_token", p.WorkerToken); err != nil {
		return err
	}
	if err := validateSecretValue("tailscale_auth_key", p.TailscaleAuthKey); err != nil {
		return err
	}
	if p.MaxWorkGB < 0 {
		return errors.New("power: cloud-init: max_work_gb must not be negative")
	}
	if p.MinFreeDiskGB < 0 {
		return errors.New("power: cloud-init: min_free_disk_gb must not be negative")
	}
	for i, tag := range p.Tags {
		if !tagRE.MatchString(tag) {
			return fmt.Errorf("power: cloud-init: tags[%d] contains invalid characters", i)
		}
	}
	return nil
}

// validateSafeURL rejects control characters, whitespace, shell-breaking
// characters, and non-http(s) URLs.
func validateSafeURL(field, raw string) error {
	if hasControlOrShellMeta(raw) {
		return fmt.Errorf("power: cloud-init: %s contains disallowed characters", field)
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("power: cloud-init: %s must be an http:// or https:// URL", field)
	}
	if u.User != nil {
		return fmt.Errorf("power: cloud-init: %s must not carry credentials", field)
	}
	return nil
}

// validateSecretValue refuses empty secrets, control characters (including
// newlines and NUL), whitespace, or heredoc sentinel collisions. Errors never
// include the secret value (I8).
func validateSecretValue(field, val string) error {
	if val == "" {
		return fmt.Errorf("power: cloud-init: %s is required", field)
	}
	for _, r := range val {
		if r < 0x20 || r == 0x7f || r == ' ' {
			return fmt.Errorf("power: cloud-init: %s contains disallowed control or whitespace characters", field)
		}
	}
	if strings.Contains(val, "CIPROXY_TOKEN_EOF") {
		return fmt.Errorf("power: cloud-init: %s contains reserved heredoc delimiter", field)
	}
	return nil
}

func hasControlOrShellMeta(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
		switch r {
		case ' ', '\'', '"', '`', '$', '\\', ';', '|', '&', '<', '>', '(', ')', '{', '}', '#':
			return true
		}
	}
	return false
}

func shSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func sanitizeForErr(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			b.WriteByte('?')
		} else {
			b.WriteRune(r)
		}
		if b.Len() >= 40 {
			break
		}
	}
	return b.String()
}

// resolveWorkerToken resolves the worker bearer token for ephemeral cloud-init
// without caching it on the controller (I8).
func resolveWorkerToken(cfg config.Power, opt Options) (string, error) {
	if cfg.WorkerTokenRef != "" {
		return resolveSecret(opt, "worker_token_ref", cfg.WorkerTokenRef)
	}
	if opt.WorkerToken != nil {
		tok, err := opt.WorkerToken()
		if err != nil {
			return "", fmt.Errorf("power: resolve worker token: %w", err)
		}
		if strings.TrimSpace(tok) == "" {
			return "", errors.New("power: worker token resolved to empty value")
		}
		return tok, nil
	}
	return "", errors.New("power: worker token resolver is required for ephemeral mode")
}

// resolveSecret resolves ref via opt.Resolve. Never echoes the secret value (I8).
func resolveSecret(opt Options, field, ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("power: %s is required", field)
	}
	if opt.Resolve == nil {
		return "", fmt.Errorf("power: secret resolver is required for %s", field)
	}
	v, err := opt.Resolve(ref)
	if err != nil {
		return "", fmt.Errorf("power: resolve %s: %w", field, err)
	}
	if strings.TrimSpace(v) == "" {
		return "", fmt.Errorf("power: %s resolved to empty value", field)
	}
	return v, nil
}

// effectiveHubURLs selects the hub and optional backup hub URL for cloud-init.
func effectiveHubURLs(cfg config.Power, opt Options) (hubURL, backupHubURL string) {
	hubURL = cfg.HubURL
	if hubURL == "" {
		hubURL = opt.HubURL
	}
	backupHubURL = cfg.BackupHubURL
	if backupHubURL == "" && opt.BackupHubURL != "" && opt.BackupHubURL != hubURL {
		backupHubURL = opt.BackupHubURL
	}
	return hubURL, backupHubURL
}

// aggregateState combines multiple VM states using the ephemeral precedence:
// StateRunning > StateStarting > StateStopping > StateUnknown > StateStopped.
func aggregateState(states []State) State {
	if len(states) == 0 {
		return StateStopped
	}
	best := StateStopped
	bestRank := stateRank(best)
	for _, st := range states {
		if r := stateRank(st); r > bestRank {
			best = st
			bestRank = r
		}
	}
	return best
}

func stateRank(s State) int {
	switch s {
	case StateRunning:
		return 4
	case StateStarting:
		return 3
	case StateStopping:
		return 2
	case StateUnknown:
		return 1
	case StateStopped:
		return 0
	default:
		return 1
	}
}

// randHex4 returns 4 lowercase hex characters from crypto/rand for VM display
// names (ciproxy-<id>-<rand4>).
func randHex4() string {
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "0000"
	}
	return hex.EncodeToString(b[:])
}

// scrubSecrets replaces any non-empty secret strings in s with "***" so errors
// from external APIs or CLIs never leak resolved credentials (I8).
func scrubSecrets(s string, secrets ...string) string {
	for _, sec := range secrets {
		if sec != "" {
			s = strings.ReplaceAll(s, sec, "***")
		}
	}
	return s
}
