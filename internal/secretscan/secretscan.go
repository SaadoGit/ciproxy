// Package secretscan is the publication preflight's filter (DESIGN §5.4,
// §6.3): exact values of configured credentials, a few high-signal key and
// token shapes, and a filename denylist. It is a high-signal filter, not a
// secret scanner. A hit names a path and a rule, never the matched value. It
// is a leaf: it reads no files and runs no git.
package secretscan

import (
	"bytes"
	"path"
	"regexp"
	"sort"
	"strings"
)

// Hit is one finding. Rule is a rule name or "configured-secret:<name>"
// (the configuration name of the value, never the value).
type Hit struct {
	Path string
	Rule string
}

// RuleDenylistedFile is the rule of a Filename hit.
const RuleDenylistedFile = "denylisted-file"

// patterns are the high-signal shapes: a match is almost never a false alarm.
var patterns = []struct {
	rule string
	re   *regexp.Regexp
}{
	{"private-key", regexp.MustCompile(`-----BEGIN (RSA |EC |DSA |OPENSSH |ENCRYPTED |PGP )?PRIVATE KEY( BLOCK)?-----`)},
	{"aws-access-key", regexp.MustCompile(`\b(AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{"github-token", regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{36,}\b`)},
	{"github-pat", regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{80,}`)},
	{"slack-token", regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}`)},
	{"slack-webhook", regexp.MustCompile(`https://hooks\.slack\.com/services/T[A-Za-z0-9_]+/B[A-Za-z0-9_]+/[A-Za-z0-9_]+`)},
	{"gitlab-token", regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}`)},
	{"stripe-live-key", regexp.MustCompile(`\b[rs]k_live_[A-Za-z0-9]{24,}`)},
	{"google-api-key", regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`)},
	{"npm-token", regexp.MustCompile(`\bnpm_[A-Za-z0-9]{36}\b`)},
}

// Scanner holds the exact values to look for.
type Scanner struct {
	names  []string
	values [][]byte
}

// New builds a Scanner for the given configured values, keyed by their
// configuration name. Empty values are ignored.
func New(values map[string]string) *Scanner {
	s := &Scanner{}
	for name := range values {
		s.names = append(s.names, name)
	}
	sort.Strings(s.names)
	kept := s.names[:0]
	for _, name := range s.names {
		if v := values[name]; v != "" {
			kept = append(kept, name)
			s.values = append(s.values, []byte(v))
		}
	}
	s.names = kept
	return s
}

// Content scans one blob's bytes (text or binary) and returns at most one hit
// per rule, in a stable order.
func (s *Scanner) Content(blobPath string, data []byte) []Hit {
	var hits []Hit
	for i, v := range s.values {
		if bytes.Contains(data, v) {
			hits = append(hits, Hit{Path: blobPath, Rule: "configured-secret:" + s.names[i]})
		}
	}
	for _, p := range patterns {
		if p.re.Match(data) {
			hits = append(hits, Hit{Path: blobPath, Rule: p.rule})
		}
	}
	return hits
}

// Filename reports whether a path's file name is on the denylist: .env, *.pem,
// *.p8, *.p12, id_rsa* (case-insensitive).
func Filename(p string) (Hit, bool) {
	base := strings.ToLower(path.Base(p))
	switch {
	case base == ".env",
		strings.HasSuffix(base, ".pem"), strings.HasSuffix(base, ".p8"), strings.HasSuffix(base, ".p12"),
		strings.HasPrefix(base, "id_rsa"):
		return Hit{Path: p, Rule: RuleDenylistedFile}, true
	}
	return Hit{}, false
}
