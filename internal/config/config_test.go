package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/manifest"
)

// env returns an injectable environment lookup.
func env(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

// load writes body to a temp config.yaml and loads it with the given environment.
func load(t *testing.T, body string, kv map[string]string) (*Config, error) {
	t.Helper()
	if kv == nil {
		kv = map[string]string{}
	}
	if kv["CIPROXY_HOME"] == "" {
		kv["CIPROXY_HOME"] = t.TempDir()
	}
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadWith(p, env(kv))
}

func mustLoad(t *testing.T, body string) *Config {
	t.Helper()
	c, err := load(t, body, nil)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return c
}

func wantErr(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want error containing %q, got nil", substr)
	}
	if !strings.Contains(err.Error(), substr) {
		t.Fatalf("want error containing %q, got: %v", substr, err)
	}
}

func TestExampleConfigLoads(t *testing.T) {
	c, err := LoadWith("../../ciproxy.example.yaml", env(map[string]string{"CIPROXY_HOME": t.TempDir()}))
	if err != nil {
		t.Fatalf("example config: %v", err)
	}
	if len(c.Providers) != 5 || c.Providers[2].MaxConcurrent != 4 || c.Providers[1].Trust != manifest.TrustPrivateVM {
		t.Fatalf("unexpected providers: %+v", c.Providers)
	}
	if got := c.Providers[4].Quota.Weights["macos"]; got != 1 {
		t.Fatalf("codemagic weight = %d", got)
	}
	if c.Retention.Logs.Std() != 14*24*time.Hour || c.Routing.SpillAfter.Std() != 60*time.Second {
		t.Fatalf("durations: %+v %+v", c.Retention, c.Routing)
	}
	if c.Providers[2].Trust != manifest.TrustHostedCI || c.Secrets["NUGET_KEY"].MinTrust != manifest.TrustLocal {
		t.Fatal("trust defaults not applied")
	}
	if c.Worker == nil || c.Worker.Slots != 2 || c.Worker.WorkDir != "work" {
		t.Fatalf("worker: %+v", c.Worker)
	}
}

func TestConfig_Defaults(t *testing.T) {
	c := mustLoad(t, `
providers:
  - {id: gha, type: github-actions, token: "env:T"}
  - {id: xcc, type: xcode-cloud, key_id: "env:K", issuer_id: "env:I", private_key: "file:k.p8"}
`)
	if c.Providers[0].MaxConcurrent != 2 {
		t.Fatalf("max_concurrent = %d, want 2", c.Providers[0].MaxConcurrent)
	}
	if c.Providers[1].RefSyncTimeout.Std() != 3*time.Minute {
		t.Fatalf("ref_sync_timeout = %v, want 3m", c.Providers[1].RefSyncTimeout.Std())
	}
	if c.Hub.Listen != "127.0.0.1:7878" || c.Routing.SpillThreshold != 0.85 || c.Routing.QueueTimeout.Std() != 30*time.Minute {
		t.Fatalf("hub/routing defaults: %+v %+v", c.Hub, c.Routing)
	}
}

func TestConfig_EmptyFileIsDefaults(t *testing.T) {
	if _, err := load(t, "", nil); err != nil {
		t.Fatal(err)
	}
}

func TestConfig_HostedTrustCapped(t *testing.T) {
	for _, typ := range []string{"github-actions", "xcode-cloud", "codemagic"} {
		for _, trust := range []string{"private-vm", "local"} {
			body := "providers:\n  - {id: h, type: " + typ + ", trust: " + trust +
				", token: \"env:T\", key_id: \"env:K\", issuer_id: \"env:I\", private_key: \"env:P\"}\n"
			_, err := load(t, body, nil)
			wantErr(t, err, "capped at hosted-ci")
		}
		// explicit hosted-ci is fine, and unset becomes hosted-ci
		for _, trust := range []string{", trust: hosted-ci", ""} {
			c := mustLoad(t, "providers:\n  - {id: h, type: "+typ+trust+
				", token: \"env:T\", key_id: \"env:K\", issuer_id: \"env:I\", private_key: \"env:P\"}\n")
			if c.Providers[0].Trust != manifest.TrustHostedCI {
				t.Fatalf("%s: trust = %q, want hosted-ci", typ, c.Providers[0].Trust)
			}
		}
	}
}

func TestConfig_WorkerTrust(t *testing.T) {
	_, err := load(t, "providers:\n  - {id: w, type: worker, token: \"env:T\"}\n", nil)
	wantErr(t, err, "unknown trust")
	_, err = load(t, "providers:\n  - {id: w, type: worker, trust: root, token: \"env:T\"}\n", nil)
	wantErr(t, err, "unknown trust")
	c := mustLoad(t, "providers:\n  - {id: w, type: worker, trust: private-vm, token: \"env:T\"}\n")
	if TrustRank(c.Providers[0].Trust) != 2 {
		t.Fatal("rank")
	}
}

func TestTrustRank(t *testing.T) {
	if TrustRank(manifest.TrustHostedCI) != 1 || TrustRank(manifest.TrustPrivateVM) != 2 || TrustRank(manifest.TrustLocal) != 3 || TrustRank("x") != 0 {
		t.Fatal("TrustRank does not order hosted-ci < private-vm < local")
	}
}

func TestConfig_NonLoopbackNeedsTLS(t *testing.T) {
	for _, listen := range []string{"0.0.0.0:7878", ":7878", "192.0.2.10:7878", "[2001:db8::1]:7878", "hub.example.internal:7878"} {
		_, err := load(t, "hub: {listen: \""+listen+"\"}\n", nil)
		wantErr(t, err, "non-loopback")
		if _, err := load(t, "hub: {listen: \""+listen+"\", insecure_listen: true}\n", nil); err != nil {
			t.Errorf("%s with insecure_listen: %v", listen, err)
		}
		if _, err := load(t, "hub: {listen: \""+listen+"\", tls: {cert: c.pem, key: k.pem}}\n", nil); err != nil {
			t.Errorf("%s with tls: %v", listen, err)
		}
	}
	for _, listen := range []string{"127.0.0.1:7878", "127.5.5.5:1", "[::1]:7878", "localhost:7878"} {
		if _, err := load(t, "hub: {listen: \""+listen+"\"}\n", nil); err != nil {
			t.Errorf("%s: %v", listen, err)
		}
	}
	_, err := load(t, "hub: {listen: \"127.0.0.1:7878\", tls: {cert: c.pem}}\n", nil)
	wantErr(t, err, "set together")
}

func TestConfig_ExternalTypeReserved(t *testing.T) {
	_, err := load(t, "providers:\n  - {id: x, type: external}\n", nil)
	wantErr(t, err, "external providers arrive in v0.2")
	if !errors.Is(err, ErrExternalReserved) {
		t.Fatal("error does not wrap ErrExternalReserved")
	}
	_, err = load(t, "providers:\n  - {id: x, type: azure-vm}\n", nil)
	wantErr(t, err, "unknown type")
}

func TestConfig_ShortSecretRefused(t *testing.T) {
	const five, six = "ab#de", "ab#def"
	body := "secrets:\n  S: {source: \"env:S\"}\n"
	c, err := load(t, body, map[string]string{"S": five})
	if err != nil {
		t.Fatalf("Load must not resolve secrets: %v", err)
	}
	err = c.ValidateSecrets()
	wantErr(t, err, "shorter than 6 bytes")
	if strings.Contains(err.Error(), five) {
		t.Fatalf("error leaks the value: %v", err)
	}
	c, _ = load(t, body, map[string]string{"S": six})
	if err := c.ValidateSecrets(); err != nil {
		t.Fatalf("6 bytes must be accepted: %v", err)
	}
	// a config validates with the secret absent; resolution then fails by name only
	c, err = load(t, body, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantErr(t, c.ValidateSecrets(), "environment variable S is unset")
}

func TestConfig_UnknownKeyRejected(t *testing.T) {
	_, err := load(t, "hub: {listen: \"127.0.0.1:1\", bogus: 1}\n", nil)
	wantErr(t, err, "bogus")
	_, err = load(t, "nope: 1\n", nil)
	wantErr(t, err, "nope")
}

func TestConfig_LiteralCredentialRefusedWithoutEcho(t *testing.T) {
	const lit = "ghp_notARef0123456789"
	_, err := load(t, "providers:\n  - {id: g, type: github-actions, token: "+lit+"}\n", nil)
	wantErr(t, err, "not a secret reference")
	if strings.Contains(err.Error(), lit) {
		t.Fatalf("error echoes the literal: %v", err)
	}
	c := mustLoad(t, "")
	_, err = c.Resolve(lit)
	if err == nil || strings.Contains(err.Error(), lit) {
		t.Fatalf("Resolve of a literal: %v", err)
	}
}

func TestConfig_DurationDays(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"14d": 14 * 24 * time.Hour, "1d12h": 36 * time.Hour, "90s": 90 * time.Second, "30m": 30 * time.Minute,
	} {
		got, err := ParseDuration(in)
		if err != nil || got != want {
			t.Errorf("ParseDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "d", "-1d", "1.5d", "0d", "5x", "-5s"} {
		if _, err := ParseDuration(bad); err == nil {
			t.Errorf("ParseDuration(%q) accepted", bad)
		}
	}
	c := mustLoad(t, "retention: {logs: 14d}\n")
	if c.Retention.Logs.Std() != 14*24*time.Hour || c.Retention.Runs.Std() != 90*24*time.Hour {
		t.Fatalf("retention = %+v", c.Retention)
	}
}

func TestConfig_Validation(t *testing.T) {
	gha := `{id: gha, type: github-actions, token: "env:T"}`
	for name, tc := range map[string]struct{ body, want string }{
		"duplicate id":       {"providers:\n  - " + gha + "\n  - " + gha + "\n", "duplicate provider id"},
		"bad reset day":      {"providers:\n  - {id: g, type: github-actions, token: \"env:T\", quota: {monthly_minutes: 10, reset_day: 29}}\n", "reset_day: must be 1-28"},
		"zero reset day":     {"providers:\n  - {id: g, type: github-actions, token: \"env:T\", quota: {monthly_minutes: 10}}\n", "reset_day: must be 1-28"},
		"workflow key":       {"providers:\n  - {id: x, type: xcode-cloud, key_id: \"env:K\", issuer_id: \"env:I\", private_key: \"env:P\", workflows: {ios: {id: a}}}\n", "must be project/job"},
		"commit status":      {"projects: {p: {commit_status: {provider: nope}}}\n", "not a configured provider"},
		"commit status type": {"projects: {p: {commit_status: {provider: w}}}\nproviders:\n  - {id: w, type: worker, trust: local, token: \"env:T\"}\n", "not a github-actions provider"},
		"unknown min_trust":  {"projects: {p: {min_trust: root}}\n", "unknown trust"},
		"secret trust":       {"secrets: {S: {source: \"env:S\", min_trust: root}}\n", "unknown trust"},
		"secret name":        {"secrets: {\"A-B\": {source: \"env:S\"}}\n", "environment variable name"},
		"remote no token":    {"projects: {p: {remote: {url: \"https://git.example.internal/x.git\"}}}\n", "remote.token: required"},
		"worker no hub":      {"worker: {id: mac-1, token: \"env:T\"}\n", "worker.hub"},
		"max_concurrent":     {"providers:\n  - {id: g, type: github-actions, token: \"env:T\", max_concurrent: -1}\n", "max_concurrent"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := load(t, tc.body, nil)
			wantErr(t, err, tc.want)
		})
	}
	// commit_status naming a configured provider is accepted
	mustLoad(t, "projects: {p: {commit_status: {provider: gha}}}\nproviders:\n  - "+gha+"\n")
}

func TestConfig_EnvOverridesClient(t *testing.T) {
	c, err := load(t, "client: {hub: \"http://127.0.0.1:1\", token: \"file:t\"}\n",
		map[string]string{"CIPROXY_HUB_URL": "https://hub.example.internal:7878", "CIPROXY_TOKEN": "tok-from-env"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Client.Hub != "https://hub.example.internal:7878" {
		t.Fatalf("hub = %q", c.Client.Hub)
	}
	if v, err := c.Resolve(c.Client.Token); err != nil || v != "tok-from-env" {
		t.Fatalf("token resolve = %q, %v", v, err)
	}
}

func TestResolve_Env(t *testing.T) {
	c := mustLoad(t, "")
	c.getenv = env(map[string]string{"A": " value-a \n", "SHORT": "abcde"})
	if v, err := c.Resolve("env:A"); err != nil || v != "value-a" {
		t.Fatalf("got %q, %v", v, err)
	}
	wantErr(t, func() error { _, err := c.Resolve("env:MISSING"); return err }(), "MISSING")
	// Every credential is redacted from logs, so any value under 6 bytes is refused,
	// and the error never carries it.
	_, err := c.Resolve("env:SHORT")
	wantErr(t, err, "shorter than 6 bytes")
	if strings.Contains(err.Error(), "abcde") {
		t.Fatalf("error leaks the value: %v", err)
	}
}

func TestResolve_File(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "k"), []byte("s3cret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := load(t, "", map[string]string{"CIPROXY_HOME": home})
	if err != nil {
		t.Fatal(err)
	}
	if v, err := c.Resolve("file:k"); err != nil || v != "s3cret-value" {
		t.Fatalf("relative: %q, %v", v, err)
	}
	if v, err := c.Resolve("file:" + filepath.Join(home, "k")); err != nil || v != "s3cret-value" {
		t.Fatalf("absolute: %q, %v", v, err)
	}
	if _, err := c.Resolve("file:missing"); err == nil {
		t.Fatal("missing file accepted")
	}
	if runtime.GOOS == "windows" {
		t.Skip("unix permission bits only")
	}
	if err := os.Chmod(filepath.Join(home, "k"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = c.Resolve("file:k")
	wantErr(t, err, "too open")
	if strings.Contains(err.Error(), "s3cret-value") {
		t.Fatal("error leaks the value")
	}
	if err := CheckPrivateFile(filepath.Join(home, "k")); err == nil {
		t.Fatal("CheckPrivateFile accepted 0644")
	}
}

func TestResolve_Cmd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell syntax")
	}
	c := mustLoad(t, "")
	if v, err := c.Resolve(`cmd:printf '  token-1  \n\n'`); err != nil || v != "token-1" {
		t.Fatalf("got %q, %v", v, err)
	}
	_, err := c.Resolve(`cmd:echo leaked-value >&2; exit 3`)
	if err == nil || strings.Contains(err.Error(), "leaked-value") {
		t.Fatalf("failing command: %v", err)
	}
	if _, err := c.Resolve(`cmd:true`); err == nil {
		t.Fatal("empty output accepted")
	}
}
