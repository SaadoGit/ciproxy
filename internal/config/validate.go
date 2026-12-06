package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/SaadoGit/ciproxy/internal/manifest"
)

// ErrExternalReserved is returned (wrapped) for `type: external`.
var ErrExternalReserved = errors.New("external providers arrive in v0.2")

var (
	nameRE    = regexp.MustCompile(`^[a-z0-9-]+$`)             // provider ids, project names
	envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`) // secret names become job environment variables
	osArchRE  = regexp.MustCompile(`^[a-z0-9]+/[a-z0-9]+$`)
	osKeyRE   = regexp.MustCompile(`^[a-z0-9]+(/[a-z0-9]+)?$`)
)

type problems []error

func (p *problems) add(format string, a ...any) { *p = append(*p, fmt.Errorf(format, a...)) }

// Validate checks the config without touching the filesystem or any secret.
// Every problem found is reported, joined. See ValidateSecrets for values.
func (c *Config) Validate() error {
	var p problems
	p.hub(c.Hub, c.Client)
	p.tuning(c)
	p.secrets(c.Secrets)
	ids := p.providers(c.Providers)
	p.projects(c.Projects, ids)
	p.worker(c.Worker)
	return errors.Join(p...)
}

func (p *problems) ref(field, ref string, required bool) {
	switch {
	case ref == "":
		if required {
			p.add("%s: required", field)
		}
	case checkRefSyntax(ref) != nil:
		p.add("%s: %v", field, errBadRef)
	}
}

func (p *problems) trust(field string, t manifest.TrustLevel) {
	if TrustRank(t) == 0 {
		p.add("%s: unknown trust %q, want hosted-ci, private-vm or local", field, string(t))
	}
}

func (p *problems) hubURL(field, raw string) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		p.add("%s: want an http:// or https:// URL", field)
		return
	}
	if u.User != nil {
		p.add("%s: must not carry credentials", field)
	}
}

// isLoopback reports whether a host:port listen address binds loopback only.
// An empty host (":7878") binds every interface.
func isLoopback(listen string) (bool, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return false, err
	}
	if n, err := strconv.Atoi(port); err != nil || n < 0 || n > 65535 {
		return false, fmt.Errorf("invalid port %q", port)
	}
	if strings.EqualFold(host, "localhost") {
		return true, nil
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback(), nil
}

func (p *problems) hub(h Hub, cl Client) {
	p.hubURL("client.hub", cl.Hub)
	if cl.BackupHub != "" {
		p.hubURL("client.backup_hub", cl.BackupHub)
		if cl.BackupHub == cl.Hub {
			p.add("client.backup_hub: must differ from client.hub")
		}
	}
	p.ref("client.token", cl.Token, false)
	loop, err := isLoopback(h.Listen)
	if err != nil {
		p.add("hub.listen: %v", err)
	}
	if (h.TLS.Cert == "") != (h.TLS.Key == "") {
		p.add("hub.tls: cert and key must be set together")
	}
	if err == nil && !loop && !h.InsecureListen && (h.TLS.Cert == "" || h.TLS.Key == "") {
		p.add("hub.listen: non-loopback address needs hub.tls.cert and hub.tls.key, or insecure_listen: true")
	}
	seen := map[string]bool{}
	for i, c := range h.Clients {
		f := fmt.Sprintf("hub.clients[%d]", i)
		if c.Name == "" {
			p.add("%s.name: required", f)
		} else if seen[c.Name] {
			p.add("%s.name: duplicate %q", f, c.Name)
		}
		seen[c.Name] = true
		p.ref(f+".token", c.Token, true)
	}
}

func (p *problems) tuning(c *Config) {
	if t := c.Routing.SpillThreshold; t <= 0 || t > 1 {
		p.add("routing.spill_threshold: must be in (0, 1]")
	}
	if c.Routing.QueueTimeout <= 0 {
		p.add("routing.queue_timeout: must be positive")
	}
	for name, d := range map[string]Duration{"logs": c.Retention.Logs, "artifacts": c.Retention.Artifacts, "runs": c.Retention.Runs, "cache": c.Retention.Cache} {
		if d <= 0 {
			p.add("retention.%s: must be positive", name)
		}
	}
	if c.Limits.BundleMaxMB <= 0 || c.Limits.ArtifactMaxMB <= 0 {
		p.add("limits: bundle_max_mb and artifact_max_mb must be positive")
	}
}

func (p *problems) secrets(m map[string]Secret) {
	for _, n := range sortedKeys(m) {
		if !envNameRE.MatchString(n) {
			p.add("secrets.%s: name must be a valid environment variable name", n)
		}
		p.ref("secrets."+n+".source", m[n].Source, true)
		p.trust("secrets."+n+".min_trust", m[n].MinTrust)
	}
}

// providers validates every provider and returns the set of ids.
func (p *problems) providers(list []Provider) map[string]string {
	ids := map[string]string{} // id → type
	for i, pr := range list {
		f := fmt.Sprintf("providers[%d]", i)
		if pr.ID == "" {
			p.add("%s.id: required", f)
			continue
		}
		f = fmt.Sprintf("providers[%s]", pr.ID)
		switch {
		case !nameRE.MatchString(pr.ID):
			p.add("%s.id: want lowercase letters, digits and '-'", f)
		case dupID(ids, pr.ID):
			p.add("%s.id: duplicate provider id", f)
		}
		ids[pr.ID] = pr.Type
		switch pr.Type {
		case "external":
			p.add("%s.type: %w", f, ErrExternalReserved)
		case TypeWorker:
			p.trust(f+".trust", pr.Trust) // a worker never self-reports it: required here
			p.ref(f+".token", pr.Token, true)
			if pr.Power != nil {
				p.power(f+".power", pr.Power)
			}
		case TypeGitHubActions, TypeXcodeCloud, TypeCodemagic:
			if pr.Trust != "" && pr.Trust != manifest.TrustHostedCI {
				p.add("%s.trust: hosted provider type %s is capped at hosted-ci, got %q", f, pr.Type, string(pr.Trust))
			}
			if pr.Power != nil {
				p.add("%s.power: only supported on worker providers", f)
			}
			p.hosted(f, pr)
		default:
			p.add("%s.type: unknown type %q, want worker, github-actions, xcode-cloud or codemagic", f, pr.Type)
		}
	}
	return ids
}

func (p *problems) hosted(f string, pr Provider) {
	switch pr.Type {
	case TypeGitHubActions:
		p.ref(f+".token", pr.Token, true)
		if pr.MaxConcurrent < 1 {
			p.add("%s.max_concurrent: must be at least 1", f)
		}
		for _, k := range sortedKeys(pr.Projects) {
			g := pr.Projects[k]
			if g.Repo == "" || g.Workflow == "" || g.DefaultBranch == "" {
				p.add("%s.projects.%s: repo, workflow and default_branch are required", f, k)
			}
		}
		for _, k := range sortedKeys(pr.Runners) {
			if !osArchRE.MatchString(k) || pr.Runners[k] == "" {
				p.add("%s.runners.%s: want \"os/arch\": label", f, k)
			}
		}
	case TypeXcodeCloud:
		p.ref(f+".key_id", pr.KeyID, true)
		p.ref(f+".issuer_id", pr.IssuerID, true)
		p.ref(f+".private_key", pr.PrivateKey, true)
		if pr.RefSyncTimeout <= 0 {
			p.add("%s.ref_sync_timeout: must be positive", f)
		}
		for _, k := range sortedKeys(pr.Workflows) {
			if proj, job, ok := strings.Cut(k, "/"); !ok || !nameRE.MatchString(proj) || job == "" || strings.Contains(job, "/") {
				p.add("%s.workflows.%s: key must be project/job", f, k)
			}
			if pr.Workflows[k].ID == "" {
				p.add("%s.workflows.%s.id: required", f, k)
			}
		}
	case TypeCodemagic:
		p.ref(f+".token", pr.Token, true)
		for _, k := range sortedKeys(pr.Projects) {
			g := pr.Projects[k]
			if g.AppID == "" {
				p.add("%s.projects.%s.app_id: required", f, k)
			}
			for _, wk := range sortedKeys(g.Workflows) {
				if !osArchRE.MatchString(wk) || g.Workflows[wk] == "" {
					p.add("%s.projects.%s.workflows.%s: want \"os/arch\": workflow id", f, k, wk)
				}
			}
		}
	}
	if q := pr.Quota; q != nil {
		if q.MonthlyMinutes <= 0 {
			p.add("%s.quota.monthly_minutes: must be positive", f)
		}
		if q.ResetDay < 1 || q.ResetDay > 28 {
			p.add("%s.quota.reset_day: must be 1-28", f)
		}
		for _, k := range sortedKeys(q.Weights) {
			if !osKeyRE.MatchString(k) || q.Weights[k] < 0 {
				p.add("%s.quota.weights.%s: want os or os/arch with a non-negative weight", f, k)
			}
		}
	}
}

func dupID(ids map[string]string, id string) bool { _, ok := ids[id]; return ok }

// ValidatePower checks a Power block (with defaults already applied) and
// returns a joined error naming each invalid field (R6-8).
func ValidatePower(pw *Power) error {
	if pw == nil {
		return nil
	}
	var p problems
	p.power("power", pw)
	return errors.Join(p...)
}

// ValidProviderID reports whether id is a valid provider ID ([a-z0-9-]+).
func ValidProviderID(id string) bool { return nameRE.MatchString(id) }

func (p *problems) power(f string, pw *Power) {
	mode := pw.Mode
	if mode == "" {
		mode = PowerModeStop
	}
	if mode != PowerModeStop && mode != PowerModeEphemeral {
		p.add("%s.mode: want stop or ephemeral, got %q", f, pw.Mode)
	}
	if pw.IdleTimeout <= 0 {
		p.add("%s.idle_timeout: must be positive", f)
	}
	if pw.WakeTimeout <= 0 {
		p.add("%s.wake_timeout: must be positive", f)
	}
	if pw.WakePenalty < 0 {
		p.add("%s.wake_penalty: must be non-negative", f)
	}
	if pw.MaxUptime < 0 {
		p.add("%s.max_uptime: must not be negative", f)
	}
	if pw.WorkerSlots < 0 {
		p.add("%s.worker_slots: must not be negative", f)
	}
	if pw.WorkerMaxWorkGB < 0 {
		p.add("%s.worker_max_work_gb: must not be negative", f)
	}
	if pw.WorkerMinFreeDiskGB < 0 {
		p.add("%s.worker_min_free_disk_gb: must not be negative", f)
	}
	for i, pl := range pw.Platforms {
		if !osArchRE.MatchString(pl) {
			p.add("%s.platforms[%d]: want \"os/arch\", got %q", f, i, pl)
		}
	}
	if pw.HubURL != "" {
		p.hubURL(f+".hub_url", pw.HubURL)
	}
	if pw.BackupHubURL != "" {
		p.hubURL(f+".backup_hub_url", pw.BackupHubURL)
		if pw.HubURL != "" && pw.BackupHubURL == pw.HubURL {
			p.add("%s.backup_hub_url: must differ from %s.hub_url", f, f)
		}
	}
	if pw.WorkerBinaryURL != "" {
		p.hubURL(f+".worker_binary_url", pw.WorkerBinaryURL)
	}
	if pw.WorkerTokenRef != "" {
		p.ref(f+".worker_token_ref", pw.WorkerTokenRef, false)
	}
	if mode == PowerModeEphemeral {
		p.ref(f+".tailscale_auth_key", pw.TailscaleAuthKey, true)
	} else if pw.TailscaleAuthKey != "" {
		p.ref(f+".tailscale_auth_key", pw.TailscaleAuthKey, false)
	}
	switch pw.Driver {
	case PowerDriverOCI:
		if pw.Auth != "" && pw.Auth != "config" && pw.Auth != "instance_principal" {
			p.add("%s.auth: want config or instance_principal, got %q", f, pw.Auth)
		}
		if mode == PowerModeEphemeral {
			if pw.CompartmentID == "" {
				p.add("%s.compartment_id: required for oci ephemeral mode", f)
			}
			if pw.AvailabilityDomain == "" {
				p.add("%s.availability_domain: required for oci ephemeral mode", f)
			}
			if pw.SubnetID == "" {
				p.add("%s.subnet_id: required for oci ephemeral mode", f)
			}
			if pw.ImageID == "" {
				p.add("%s.image_id: required for oci ephemeral mode", f)
			}
			if pw.Shape == "" {
				p.add("%s.shape: required for oci ephemeral mode", f)
			}
			if pw.OCPUs < 0 {
				p.add("%s.ocpus: must not be negative", f)
			}
			if pw.MemoryGB < 0 {
				p.add("%s.memory_gb: must not be negative", f)
			}
			if pw.BootVolumeGB < 0 {
				p.add("%s.boot_volume_gb: must not be negative", f)
			}
		} else if pw.InstanceID == "" {
			p.add("%s.instance_id: required for oci driver", f)
		}
	case PowerDriverHetzner:
		p.ref(f+".api_token", pw.APIToken, true)
		if pw.APIURL != "" {
			p.hubURL(f+".api_url", pw.APIURL)
		}
		if mode == PowerModeEphemeral {
			if pw.ServerType == "" {
				p.add("%s.server_type: required for hetzner ephemeral mode", f)
			}
			if pw.Location == "" {
				p.add("%s.location: required for hetzner ephemeral mode", f)
			}
		} else if pw.ServerID == "" {
			p.add("%s.server_id: required for hetzner stop mode", f)
		}
	case PowerDriverAzure:
		if mode == PowerModeEphemeral {
			p.add("%s.mode: ephemeral mode is only supported on oci and hetzner drivers", f)
		}
		if pw.ResourceGroup == "" {
			p.add("%s.resource_group: required for azure driver", f)
		}
		if pw.VMName == "" {
			p.add("%s.vm_name: required for azure driver", f)
		}
	case PowerDriverCommand:
		if mode == PowerModeEphemeral {
			p.add("%s.mode: ephemeral mode is only supported on oci and hetzner drivers", f)
		}
		if len(pw.WakeCmd) == 0 || pw.WakeCmd[0] == "" {
			p.add("%s.wake_cmd: required for command driver", f)
		}
		if len(pw.SleepCmd) == 0 || pw.SleepCmd[0] == "" {
			p.add("%s.sleep_cmd: required for command driver", f)
		}
		if len(pw.StateCmd) > 0 && pw.StateCmd[0] == "" {
			p.add("%s.state_cmd: executable name must be non-empty", f)
		}
	default:
		p.add("%s.driver: unknown driver %q, want oci, hetzner, azure or command", f, pw.Driver)
	}
}

func (p *problems) projects(m map[string]Project, ids map[string]string) {
	for _, n := range sortedKeys(m) {
		pr, f := m[n], "projects."+n
		if !nameRE.MatchString(n) {
			p.add("%s: project name want lowercase letters, digits and '-'", f)
		}
		p.trust(f+".min_trust", pr.MinTrust)
		p.ref(f+".remote.token", pr.Remote.Token, pr.Remote.URL != "")
		if pr.Remote.URL == "" && (pr.Remote.Token != "" || pr.Remote.EphemeralRefs) {
			p.add("%s.remote.url: required when the remote is configured", f)
		}
		if u, err := url.Parse(pr.Remote.URL); pr.Remote.URL != "" && err != nil {
			p.add("%s.remote.url: not a URL", f) // the parse error would echo the value
		} else if pr.Remote.URL != "" && u.User != nil {
			p.add("%s.remote.url: must not carry credentials; the token goes in remote.token (I8)", f)
		}
		if cs := pr.CommitStatus.Provider; cs != "" {
			if typ, ok := ids[cs]; !ok {
				p.add("%s.commit_status.provider: %q is not a configured provider", f, cs)
			} else if typ != TypeGitHubActions {
				// Only a github-actions provider holds a token that can post GitHub statuses (§7.2).
				p.add("%s.commit_status.provider: %q is not a github-actions provider", f, cs)
			}
		}
	}
}

func (p *problems) worker(w *Worker) {
	if w == nil {
		return
	}
	if w.ID == "" {
		p.add("worker.id: required")
	}
	p.hubURL("worker.hub", w.Hub)
	if w.BackupHub != "" {
		p.hubURL("worker.backup_hub", w.BackupHub)
		if w.BackupHub == w.Hub {
			p.add("worker.backup_hub: must differ from worker.hub")
		}
	}
	p.ref("worker.token", w.Token, true)
	if w.Slots < 1 {
		p.add("worker.slots: must be at least 1")
	}
	if w.MaxCPU <= 0 || w.MaxCPU > 1 {
		p.add("worker.max_cpu: must be in (0, 1]")
	}
	if w.MinFreeMemMB < 0 {
		p.add("worker.min_free_mem_mb: must not be negative")
	}
	if w.MaxWorkGB < 0 {
		p.add("worker.max_work_gb: must not be negative")
	}
	if w.MinFreeDiskGB < 0 {
		p.add("worker.min_free_disk_gb: must not be negative")
	}
	if w.WSTTL < 0 {
		p.add("worker.ws_ttl: must not be negative")
	}
	if w.DockerMaxGB < 0 {
		p.add("worker.docker_max_gb: must not be negative")
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
