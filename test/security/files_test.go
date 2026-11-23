//go:build e2e

package security

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// hubOnce starts `ciproxy hub` in home and returns it once it has either
// exited or printed its address.
func hubOnce(t *testing.T, home string) *proc {
	t.Helper()
	p := startProc(t, "hub", home, append(baseEnv(), "CIPROXY_HOME="+home), "hub")
	t.Cleanup(func() { p.stop(20 * time.Second) })
	waitFor(t, 20*time.Second, "the hub to exit or listen", func() bool {
		return p.exited() || strings.Contains(p.stdout.String(), "listening on")
	})
	return p
}

// TestListen_NonLoopbackRefusedWithoutTLS is claim N1: a listen address that
// is not loopback-only is refused (exit 64) unless TLS is configured or
// insecure_listen is set. The allowed case uses a documentation address
// (192.0.2.1, TEST-NET-1) that no machine holds: it passes the check and then
// fails to bind, so the test never opens a port beyond loopback.
func TestListen_NonLoopbackRefusedWithoutTLS(t *testing.T) {
	const refusal = "non-loopback address needs"
	_, home := newHome(t)
	cfg := filepath.Join(home, "config.yaml")
	o := withDefaults(hubOpts{})
	for _, listen := range []string{"0.0.0.0:0", ":0", "[::]:0", "192.0.2.1:0"} {
		writeFile(t, cfg, hubConfig(listen, o), 0o600)
		p := hubOnce(t, home)
		if !p.exited() || p.exitCode() != 64 || !strings.Contains(p.stderr.String(), refusal) {
			t.Errorf("listen %s without TLS: exited=%v code=%d stderr=%q, want exit 64 with %q",
				listen, p.exited(), p.exitCode(), p.stderr.String(), refusal)
		}
	}
	certPEM, keyPEM := selfSigned(t)
	writeFile(t, filepath.Join(home, "tls", "hub.crt"), string(certPEM), 0o600)
	writeFile(t, filepath.Join(home, "tls", "hub.key"), string(keyPEM), 0o600)
	for name, extra := range map[string]string{
		"insecure_listen: true": "  insecure_listen: true\n",
		"tls":                   "  tls: {cert: " + quoteYAML(filepath.Join(home, "tls", "hub.crt")) + ", key: " + quoteYAML(filepath.Join(home, "tls", "hub.key")) + "}\n",
	} {
		o := withDefaults(hubOpts{hubExtra: extra})
		writeFile(t, cfg, hubConfig("192.0.2.1:0", o), 0o600)
		p := hubOnce(t, home)
		if strings.Contains(p.stderr.String(), refusal) || (p.exited() && p.exitCode() == 64) {
			t.Errorf("listen 192.0.2.1:0 with %s was refused by the check: code=%d stderr=%q", name, p.exitCode(), p.stderr.String())
		}
	}
}

// selfSigned makes a certificate for 127.0.0.1 and its key, at runtime.
func selfSigned(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "hub.example.internal"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kd, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd})
}

// TestTLS_KeyMustBe0600AndServesTLS is claim F2: the hub refuses a tls.key
// that group or others can read, and with a 0600 key it serves TLS only; a
// client trusting the certificate through client.ca reaches it.
func TestTLS_KeyMustBe0600AndServesTLS(t *testing.T) {
	if !unixModes {
		t.Skip("windows: file modes carry no unix permission bits; the 0600 rule is not checked there (docs/security.md)")
	}
	_, home := newHome(t)
	certPEM, keyPEM := selfSigned(t)
	crt, key := filepath.Join(home, "tls", "hub.crt"), filepath.Join(home, "tls", "hub.key")
	writeFile(t, crt, string(certPEM), 0o644)
	writeFile(t, key, string(keyPEM), 0o644)
	o := withDefaults(hubOpts{hubExtra: "  tls: {cert: " + quoteYAML(crt) + ", key: " + quoteYAML(key) + "}\n"})
	cfg := hubConfig("127.0.0.1:0", o)
	cfg = strings.Replace(cfg, "client:\n", "client:\n  ca: "+quoteYAML(crt)+"\n", 1)
	writeFile(t, filepath.Join(home, "config.yaml"), cfg, 0o600)

	p := hubOnce(t, home)
	if !p.exited() || p.exitCode() == 0 || !strings.Contains(p.stderr.String(), "too open") {
		t.Fatalf("hub with a 0644 tls.key: exited=%v code=%d stderr=%q, want a refusal naming the mode",
			p.exited(), p.exitCode(), p.stderr.String())
	}

	if err := os.Chmod(key, 0o600); err != nil {
		t.Fatal(err)
	}
	p = hubOnce(t, home)
	if p.exited() {
		t.Fatalf("hub with a 0600 tls.key exited: %v\n%s", p.err, p.stderr.String())
	}
	addr := waitListening(t, p)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	tc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	resp, err := tc.Get("https://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("https /healthz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("https /healthz = %d, want 200", resp.StatusCode)
	}
	if resp, err := http.Get("http://" + addr + "/healthz"); err == nil {
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Errorf("plain http to the TLS hub answered 200")
		}
	}
	res := runCLI(t, home, append(baseEnv(), "CIPROXY_HOME="+home, "CIPROXY_HUB_URL=https://"+addr), 60*time.Second, "status", "--json")
	if res.code != 0 {
		t.Errorf("status over TLS with client.ca: exit %d\n%s", res.code, res.stderr)
	}
}

// TestSecretRef_FileMustBe0600 is claim F1: every file: secret ref must be
// 0600. The hub refuses a group-readable client token file, the worker its
// own token file, and the client its token file, each without printing the
// value.
func TestSecretRef_FileMustBe0600(t *testing.T) {
	if !unixModes {
		t.Skip("windows: file modes carry no unix permission bits; the 0600 rule is not checked there (docs/security.md)")
	}
	_, home := newHome(t)
	tokPath := filepath.Join(home, "secrets", "client.token")
	tok := readToken(t, tokPath)
	writeFile(t, filepath.Join(home, "config.yaml"), hubConfig("127.0.0.1:0", withDefaults(hubOpts{})), 0o600)
	for _, mode := range []os.FileMode{0o640, 0o604, 0o644} {
		if err := os.Chmod(tokPath, mode); err != nil {
			t.Fatal(err)
		}
		p := hubOnce(t, home)
		if !p.exited() || p.exitCode() != 64 || !strings.Contains(p.stderr.String(), "too open") {
			t.Errorf("hub with client token mode %04o: exited=%v code=%d stderr=%q, want exit 64 naming the mode",
				mode, p.exited(), p.exitCode(), p.stderr.String())
		}
		assertAbsent(t, "hub stderr", []byte(p.stderr.String()+p.stdout.String()), map[string]string{"client token": tok})

		res := runCLI(t, home, append(baseEnv(), "CIPROXY_HOME="+home), 30*time.Second, "status")
		if res.code == 0 || !strings.Contains(res.stderr, "too open") {
			t.Errorf("client with token mode %04o: exit %d stderr=%q, want a refusal naming the mode", mode, res.code, res.stderr)
		}
		assertAbsent(t, "client output", []byte(res.stdout+res.stderr), map[string]string{"client token": tok})
	}

	whome := t.TempDir()
	wtok := randHex(t, 16)
	writeFile(t, filepath.Join(whome, "secrets", "worker.token"), wtok+"\n", 0o644)
	writeFile(t, filepath.Join(whome, "config.yaml"),
		"worker:\n  {id: local, hub: \"http://127.0.0.1:9\", token: \"file:secrets/worker.token\", slots: 1}\n", 0o600)
	res := runCLI(t, whome, append(baseEnv(), "CIPROXY_HOME="+whome), 30*time.Second, "worker")
	if res.code == 0 || !strings.Contains(res.stderr, "too open") {
		t.Errorf("worker with a 0644 token file: exit %d stderr=%q, want a refusal naming the mode", res.code, res.stderr)
	}
	assertAbsent(t, "worker output", []byte(res.stdout+res.stderr), map[string]string{"worker token": wtok})
}

// TestInit_LocalWritesPrivateFiles is claim F3: `init --local` writes the
// config and both generated tokens 0600 in a 0700 directory, never prints a
// token, and never overwrites.
func TestInit_LocalWritesPrivateFiles(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	env := append(baseEnv(), "CIPROXY_HOME="+home)
	first := runCLI(t, t.TempDir(), env, 30*time.Second, "init", "--local")
	if first.code != 0 {
		t.Fatalf("init --local: exit %d\n%s", first.code, first.stderr)
	}
	toks := map[string]string{}
	for _, rel := range []string{"secrets/client.token", "secrets/worker.token"} {
		v := readToken(t, filepath.Join(home, filepath.FromSlash(rel)))
		if len(v) < 32 {
			t.Errorf("%s holds %d characters, want a generated token of at least 32", rel, len(v))
		}
		toks[rel] = v
	}
	assertAbsent(t, "init output", []byte(first.stdout+first.stderr), toks)
	cfg, err := os.ReadFile(filepath.Join(home, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	assertAbsent(t, "config.yaml", cfg, toks) // the config holds file: refs, not values
	if unixModes {
		for _, rel := range []string{"config.yaml", "secrets/client.token", "secrets/worker.token"} {
			fi, err := os.Stat(filepath.Join(home, filepath.FromSlash(rel)))
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != 0o600 {
				t.Errorf("%s mode %04o, want 0600", rel, fi.Mode().Perm())
			}
		}
		fi, err := os.Stat(filepath.Join(home, "secrets"))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("secrets/ mode %04o, want no group or other bits", fi.Mode().Perm())
		}
	}
	again := runCLI(t, t.TempDir(), env, 30*time.Second, "init", "--local")
	if again.code == 0 {
		t.Errorf("a second init --local succeeded, want a refusal")
	}
	for rel, v := range toks {
		if got := readToken(t, filepath.Join(home, filepath.FromSlash(rel))); got != v {
			t.Errorf("a second init --local changed %s", rel)
		}
	}
}
