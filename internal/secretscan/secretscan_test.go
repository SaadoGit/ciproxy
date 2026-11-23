package secretscan

import (
	"fmt"
	"strings"
	"testing"
)

// Fixtures are built at runtime by concatenation, so no token or key shape
// appears in the source and the repository hygiene scan stays clean.

func body(n int) string { return strings.Repeat("Ab3", n)[:n] }

var shapes = map[string]string{
	"private-key":     "-----BEGIN " + "OPENSSH " + "PRIVATE KEY-----\n" + body(40) + "\n",
	"aws-access-key":  "key = " + "AK" + "IA" + strings.Repeat("Q7", 8),
	"github-token":    "token: " + "gh" + "p_" + body(36),
	"github-pat":      "github" + "_pat_" + body(82),
	"slack-token":     "xo" + "xb-" + "1234567890-abcdef",
	"slack-webhook":   "https://hooks.slack.com/services/" + "T0001/" + "B0001/" + body(24),
	"gitlab-token":    "gl" + "pat-" + body(20),
	"stripe-live-key": "s" + "k_live_" + body(24),
	"google-api-key":  "AI" + "za" + body(35),
	"npm-token":       "np" + "m_" + body(36),
}

func TestScanner_EachPatternHitsWithoutTheValue(t *testing.T) {
	s := New(nil)
	for rule, text := range shapes {
		hits := s.Content("dir/f.txt", []byte("prefix\n"+text+"\nsuffix"))
		if len(hits) != 1 || hits[0] != (Hit{Path: "dir/f.txt", Rule: rule}) {
			t.Errorf("%s: hits %+v", rule, hits)
		}
		if out := fmt.Sprintf("%+v", hits); strings.Contains(out, text) {
			t.Errorf("%s: a hit carries the matched value", rule)
		}
	}
	if hits := s.Content("ok.txt", []byte("AKIA is a prefix; ghp_ is too; BEGIN PUBLIC KEY")); len(hits) != 0 {
		t.Fatalf("plain text hits %+v", hits)
	}
}

func TestScanner_ConfiguredValuesExactAndBinary(t *testing.T) {
	secret := "nuget-" + body(20)
	s := New(map[string]string{"secrets.NUGET_KEY": secret, "empty": ""})
	bin := append([]byte{0, 1, 2, 0xff}, []byte(secret)...)
	bin = append(bin, 0, 0)
	hits := s.Content("lib.so", bin)
	if len(hits) != 1 || hits[0] != (Hit{Path: "lib.so", Rule: "configured-secret:secrets.NUGET_KEY"}) {
		t.Fatalf("hits %+v", hits)
	}
	if strings.Contains(fmt.Sprintf("%+v", hits), secret) {
		t.Fatal("a hit carries the configured value")
	}
	if hits := s.Content("x", []byte(secret[:len(secret)-1])); len(hits) != 0 {
		t.Fatalf("a prefix of the value hits %+v", hits)
	}
}

func TestFilename_Denylist(t *testing.T) {
	for _, p := range []string{".env", "app/.env", "certs/server.pem", "AuthKey.P8", "dist/cert.p12", "home/id_rsa", "id_rsa.pub"} {
		if h, ok := Filename(p); !ok || h != (Hit{Path: p, Rule: RuleDenylistedFile}) {
			t.Errorf("%s: %+v %v", p, h, ok)
		}
	}
	for _, p := range []string{".env.example", "environment.go", "pem/readme.md", "id_ed25519.md5"} {
		if _, ok := Filename(p); ok {
			t.Errorf("%s: denylisted", p)
		}
	}
}
