package power

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/config"
)

func TestRenderCloudInit_FullAndParseableConfig(t *testing.T) {
	script, err := renderCloudInit(cloudInitParams{
		WorkerID:         "oci-burst-1",
		HubURL:           "http://hub.example.internal:7878/",
		BackupHubURL:     "http://standby.example.internal:7878",
		WorkerToken:      "cpw_example_worker_token_012345",
		TailscaleAuthKey: "tskey-auth-example-ephemeral-key",
		Slots:            4,
		MaxWorkGB:        30,
		MinFreeDiskGB:    8,
		Tags:             []string{"arm64", "ephemeral"},
		BlockOCIMetadata: true,
	})
	if err != nil {
		t.Fatalf("renderCloudInit: %v", err)
	}

	wants := []string{
		"#!/usr/bin/env bash",
		"set -euo pipefail",
		"apt-get install -y --no-install-recommends curl ca-certificates git docker.io iptables",
		"systemctl enable --now docker",
		"curl -fsSL https://tailscale.com/install.sh | sh",
		"systemctl enable --now tailscaled || true",
		`if (tailscale status --json 2>/dev/null || true) | grep -q '"BackendState"'; then break; fi`,
		"tailscale up --authkey='tskey-auth-example-ephemeral-key' --hostname='ciproxy-oci-burst-1' --accept-dns=false",
		"usermod -aG docker ciproxy-worker",
		"iptables -I DOCKER-USER -d 169.254.169.254 -j REJECT",
		"iptables -I OUTPUT -m owner --uid-owner ciproxy-worker -d 169.254.169.254 -j REJECT",
		"\"$HUB_URL/v1/worker-binary/linux/$ARCH\"",
		"\"$BACKUP_HUB_URL/v1/worker-binary/linux/$ARCH\"",
		"-H \"Authorization: Bearer $WORKER_TOKEN\"",
		"chmod 0755 /usr/local/bin/ciproxy",
		"chmod 0600 /var/lib/ciproxy-worker/secrets/worker.token",
		"chmod 0600 /var/lib/ciproxy-worker/config.yaml",
		"User=ciproxy-worker",
		"SupplementaryGroups=docker",
		"Environment=CIPROXY_HOME=/var/lib/ciproxy-worker",
		"ExecStart=/usr/local/bin/ciproxy worker",
		"systemctl daemon-reload",
		"systemctl enable --now ciproxy-worker",
	}
	for _, w := range wants {
		if !strings.Contains(script, w) {
			t.Errorf("cloud-init missing expected snippet %q\nscript:\n%s", w, script)
		}
	}

	// Extract the embedded config.yaml heredoc and verify config.LoadWith accepts it.
	_, afterStart, ok := strings.Cut(script, "cat <<'CIPROXY_CONFIG_EOF' > /var/lib/ciproxy-worker/config.yaml\n")
	if !ok {
		t.Fatal("missing config.yaml heredoc in script")
	}
	yamlBody, _, ok := strings.Cut(afterStart, "\nCIPROXY_CONFIG_EOF\n")
	if !ok {
		t.Fatal("unterminated config.yaml heredoc")
	}
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(yamlBody+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.LoadWith(cfgPath, func(k string) string {
		if k == "CIPROXY_HOME" {
			return dir
		}
		return ""
	})
	if err != nil {
		t.Fatalf("embedded config.yaml failed config.LoadWith: %v\nyaml:\n%s", err, yamlBody)
	}
	if loaded.Worker == nil {
		t.Fatal("loaded.Worker is nil")
	}
	w := loaded.Worker
	if w.ID != "oci-burst-1" ||
		w.Hub != "http://hub.example.internal:7878" ||
		w.BackupHub != "http://standby.example.internal:7878" ||
		w.Token != "file:secrets/worker.token" ||
		w.Slots != 4 ||
		!w.DockerOnly ||
		w.MaxWorkGB != 30 ||
		w.MinFreeDiskGB != 8 ||
		len(w.Tags) != 2 || w.Tags[0] != "arm64" || w.Tags[1] != "ephemeral" {
		t.Fatalf("unexpected parsed worker config: %+v", w)
	}
}

func TestRenderCloudInit_CustomBinaryURLAndIMDSBlockOnAllClouds(t *testing.T) {
	script, err := renderCloudInit(cloudInitParams{
		WorkerID:         "hz-burst-1",
		HubURL:           "https://hub.example.internal",
		WorkerToken:      "cpw_example_token_999999",
		TailscaleAuthKey: "tskey-auth-example-key",
		WorkerBinaryURL:  "https://releases.example.com/ciproxy-linux-arm64",
		BlockOCIMetadata: false,
	})
	if err != nil {
		t.Fatalf("renderCloudInit: %v", err)
	}
	for _, rule := range []string{
		"iptables -I DOCKER-USER -d 169.254.169.254 -j REJECT",
		"iptables -I OUTPUT -m owner --uid-owner ciproxy-worker -d 169.254.169.254 -j REJECT",
	} {
		if !strings.Contains(script, rule) {
			t.Fatalf("expected IMDS block rule %q on all ephemeral clouds:\n%s", rule, script)
		}
	}
	if !strings.Contains(script, "'https://releases.example.com/ciproxy-linux-arm64'") {
		t.Fatalf("expected custom binary URL in script:\n%s", script)
	}
	if strings.Contains(script, "/v1/worker-binary/linux/") {
		t.Fatalf("custom binary URL should not use hub binary path")
	}
	if !strings.Contains(script, "  slots: 2\n") {
		t.Fatalf("expected default slots=2 in config.yaml")
	}
	if strings.Contains(script, "backup_hub:") {
		t.Fatalf("unexpected backup_hub when unset")
	}
}

func TestRenderCloudInit_RejectsInjectionAndInvalidInputs(t *testing.T) {
	base := cloudInitParams{
		WorkerID:         "hz-1",
		HubURL:           "http://hub.example.internal:7878",
		WorkerToken:      "cpw_secret_token_abcdef",
		TailscaleAuthKey: "tskey-auth-secret-abcdef",
	}

	cases := []struct {
		name   string
		mutate func(*cloudInitParams)
		secret string // must never appear in error output (I8)
	}{
		{"empty worker_id", func(p *cloudInitParams) { p.WorkerID = "" }, ""},
		{"empty hub_url", func(p *cloudInitParams) { p.HubURL = "" }, ""},
		{"empty worker_token", func(p *cloudInitParams) { p.WorkerToken = "" }, ""},
		{"empty tailscale_auth_key", func(p *cloudInitParams) { p.TailscaleAuthKey = "" }, ""},
		{"worker_id newline", func(p *cloudInitParams) { p.WorkerID = "hz-1\nrm -rf /" }, ""},
		{"worker_id shell subshell", func(p *cloudInitParams) { p.WorkerID = "hz-$(id)" }, ""},
		{"worker_id quote", func(p *cloudInitParams) { p.WorkerID = "hz'1" }, ""},
		{"hub_url newline", func(p *cloudInitParams) { p.HubURL = "http://hub.example.internal\necho pwn" }, ""},
		{"hub_url NUL", func(p *cloudInitParams) { p.HubURL = "http://hub.example.internal/\x00x" }, ""},
		{"hub_url backtick", func(p *cloudInitParams) { p.HubURL = "http://hub.example.internal/`id`" }, ""},
		{"hub_url semicolon", func(p *cloudInitParams) { p.HubURL = "http://hub.example.internal;id" }, ""},
		{"backup_hub_url dollar", func(p *cloudInitParams) { p.BackupHubURL = "http://hub.example.internal/$(whoami)" }, ""},
		{"worker_binary_url single quote", func(p *cloudInitParams) { p.WorkerBinaryURL = "https://example.com/a'b" }, ""},
		{"hub_url userinfo credentials", func(p *cloudInitParams) { p.HubURL = "http://user:pass@hub.example.internal:7878" }, ""},
		{"tag newline", func(p *cloudInitParams) { p.Tags = []string{"good", "bad\ntag"} }, ""},
		{"tag shell meta", func(p *cloudInitParams) { p.Tags = []string{"bad;rm"} }, ""},
		{
			"worker_token newline without secret leak",
			func(p *cloudInitParams) { p.WorkerToken = "cpw_topsecret_line1\ncpw_line2" },
			"cpw_topsecret_line1",
		},
		{
			"tailscale_auth_key control char without secret leak",
			func(p *cloudInitParams) { p.TailscaleAuthKey = "tskey-supersecret\x00tail" },
			"tskey-supersecret",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := base
			tc.mutate(&p)
			_, err := renderCloudInit(p)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Fatalf("error leaked secret %q: %v", tc.secret, err)
			}
		})
	}
}

func TestResolveWorkerToken_Precedence(t *testing.T) {
	cfg := config.Power{WorkerTokenRef: "env:W_TOK"}
	opt := Options{
		Resolve: func(ref string) (string, error) {
			if ref == "env:W_TOK" {
				return "from-ref-token", nil
			}
			return "", os.ErrNotExist
		},
		WorkerToken: func() (string, error) {
			return "from-fallback-token", nil
		},
	}
	got, err := resolveWorkerToken(cfg, opt)
	if err != nil || got != "from-ref-token" {
		t.Fatalf("resolveWorkerToken(with ref) = (%q, %v), want from-ref-token", got, err)
	}

	cfg.WorkerTokenRef = ""
	got, err = resolveWorkerToken(cfg, opt)
	if err != nil || got != "from-fallback-token" {
		t.Fatalf("resolveWorkerToken(fallback) = (%q, %v), want from-fallback-token", got, err)
	}
}

// imdsChains are the two chains that guard cloud IMDS: Docker containers
// (DOCKER-USER) and host processes of the worker user (OUTPUT, owner match).
var imdsChains = []string{"DOCKER-USER", "OUTPUT"}

// iptablesLine is one rendered `iptables -C <spec> || iptables -I <spec>` line.
type iptablesLine struct{ chain, rule string }

// renderedIMDSLines returns the idempotent IMDS rule lines in script order and
// checks that each -C probes exactly the rule its -I inserts.
func renderedIMDSLines(t *testing.T, script string) []iptablesLine {
	t.Helper()
	var lines []iptablesLine
	for _, l := range strings.Split(script, "\n") {
		if !strings.HasPrefix(l, "iptables -C ") {
			continue
		}
		check, insert, ok := strings.Cut(strings.TrimPrefix(l, "iptables -C "), " 2>/dev/null || iptables -I ")
		if !ok || check != insert {
			t.Fatalf("iptables line is not an idempotent check-or-insert of one rule: %q", l)
		}
		chain, rule, _ := strings.Cut(insert, " ")
		lines = append(lines, iptablesLine{chain, rule})
	}
	return lines
}

// applyIptables runs lines with real `-C || -I` semantics: a rule already in
// the chain is skipped, a new one is inserted at position 1.
func applyIptables(chains map[string][]string, lines []iptablesLine) {
	for _, l := range lines {
		if slices.Contains(chains[l.chain], l.rule) {
			continue
		}
		chains[l.chain] = append([]string{l.rule}, chains[l.chain]...)
	}
}

// verdict returns the target of the first rule in chain matching a packet to
// dst, or "" when none matches. It understands only -d, -p, --dport and the
// owner match, and fails on any other token so the oracle cannot silently
// ignore part of a rule.
func verdict(t *testing.T, chain []string, uid, dst, proto string, dport int) string {
	t.Helper()
	for _, rule := range chain {
		f := strings.Fields(rule)
		match, target := true, ""
		for i := 0; i < len(f); i += 2 {
			if i+1 >= len(f) {
				t.Fatalf("odd token count in rule %q", rule)
			}
			k, v := f[i], f[i+1]
			switch k {
			case "-m":
				if v != "owner" {
					t.Fatalf("unknown match %q in rule %q", v, rule)
				}
			case "--uid-owner":
				match = match && v == uid
			case "-d":
				match = match && v == dst
			case "-p":
				match = match && v == proto
			case "--dport":
				match = match && v == strconv.Itoa(dport)
			case "-j":
				target = v
			default:
				t.Fatalf("unknown token %q in rule %q", k, rule)
			}
		}
		if match {
			return target
		}
	}
	return ""
}

func TestRenderCloudInit_IMDSBlockedButOCIDNSAllowed(t *testing.T) {
	script, err := renderCloudInit(cloudInitParams{
		WorkerID:         "oci-burst-1",
		HubURL:           "http://hub.example.internal:7878",
		WorkerToken:      "cpw_example_worker_token_012345",
		TailscaleAuthKey: "tskey-auth-example-ephemeral-key",
		BlockOCIMetadata: true,
	})
	if err != nil {
		t.Fatalf("renderCloudInit: %v", err)
	}
	lines := renderedIMDSLines(t, script)
	if len(lines) != 6 {
		t.Fatalf("got %d IMDS iptables lines, want 6 (REJECT + tcp/53 + udp/53 per chain): %+v", len(lines), lines)
	}

	// The REJECT must be emitted before both ACCEPTs in each chain, because
	// -I puts each later line above the earlier ones.
	for _, chain := range imdsChains {
		rejectAt, acceptAt := -1, []int{}
		for i, l := range lines {
			if l.chain != chain {
				continue
			}
			switch {
			case strings.HasSuffix(l.rule, "-j REJECT"):
				rejectAt = i
			case strings.HasSuffix(l.rule, "--dport 53 -j ACCEPT"):
				acceptAt = append(acceptAt, i)
			}
		}
		if rejectAt < 0 || len(acceptAt) != 2 {
			t.Fatalf("%s: want one REJECT and two port-53 ACCEPT lines, got %+v", chain, lines)
		}
		for _, a := range acceptAt {
			if a < rejectAt {
				t.Fatalf("%s: ACCEPT line %d is emitted before REJECT line %d, so -I would put REJECT above it", chain, a, rejectAt)
			}
		}
	}

	type pkt struct {
		proto string
		dport int
		want  string
	}
	pkts := []pkt{
		{"udp", 53, "ACCEPT"},
		{"tcp", 53, "ACCEPT"},
		{"tcp", 80, "REJECT"},
		{"tcp", 443, "REJECT"},
		{"udp", 123, "REJECT"},
		{"udp", 5353, "REJECT"},
		{"icmp", 0, "REJECT"},
	}
	check := func(t *testing.T, chains map[string][]string) {
		t.Helper()
		for _, chain := range imdsChains {
			if n := len(chains[chain]); n != 3 {
				t.Fatalf("%s holds %d IMDS rules, want 3 (no duplicates): %q", chain, n, chains[chain])
			}
			if !strings.HasSuffix(chains[chain][2], "-j REJECT") {
				t.Fatalf("%s: REJECT is not below both ACCEPTs: %q", chain, chains[chain])
			}
			for _, p := range pkts {
				if got := verdict(t, chains[chain], "ciproxy-worker", "169.254.169.254", p.proto, p.dport); got != p.want {
					t.Errorf("%s: %s/%d to 169.254.169.254 from ciproxy-worker = %q, want %q", chain, p.proto, p.dport, got, p.want)
				}
				// Other destinations are untouched.
				if got := verdict(t, chains[chain], "ciproxy-worker", "192.0.2.1", p.proto, p.dport); got != "" {
					t.Errorf("%s: %s/%d to 192.0.2.1 matched %q, want no IMDS rule", chain, p.proto, p.dport, got)
				}
			}
		}
		// The OUTPUT rules apply only to the worker user.
		if got := verdict(t, chains["OUTPUT"], "root", "169.254.169.254", "tcp", 80); got != "" {
			t.Errorf("OUTPUT: root tcp/80 to IMDS matched %q, want no rule (owner match)", got)
		}
	}

	t.Run("fresh boot", func(t *testing.T) {
		chains := map[string][]string{}
		applyIptables(chains, lines)
		check(t, chains)
	})
	t.Run("re-run is a no-op", func(t *testing.T) {
		chains := map[string][]string{}
		applyIptables(chains, lines)
		before := map[string][]string{}
		for k, v := range chains {
			before[k] = slices.Clone(v)
		}
		applyIptables(chains, lines)
		for _, chain := range imdsChains {
			if !slices.Equal(before[chain], chains[chain]) {
				t.Fatalf("%s changed on re-run: %q -> %q", chain, before[chain], chains[chain])
			}
		}
		check(t, chains)
	})
	t.Run("re-run after failing part-way", func(t *testing.T) {
		for stop := range len(lines) {
			chains := map[string][]string{}
			applyIptables(chains, lines[:stop])
			applyIptables(chains, lines)
			check(t, chains)
		}
	})
}
