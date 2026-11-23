package config

import (
	"strings"
	"testing"
)

// remote.url is checked for shape only: it must parse and carry no userinfo
// (I8: the publication token travels in remote.token, never in a URL).
func TestConfig_RemoteURL(t *testing.T) {
	remote := func(u string) string {
		return "projects: {p: {remote: {url: \"" + u + "\", token: \"env:T\"}}}\n"
	}
	for u, want := range map[string]string{
		"https://user:pass@git.example.internal/x.git": "must not carry credentials",
		"https://user@git.example.internal/x.git":      "must not carry credentials",
		"git@git.example.internal:example-org/x.git":   "not a URL",
		"https://git.example.internal/%zz.git":         "not a URL",
	} {
		_, err := load(t, remote(u), nil)
		wantErr(t, err, want)
		if err != nil && strings.Contains(err.Error(), "pass@") {
			t.Fatalf("%s: the error echoes the URL", u)
		}
	}
	mustLoad(t, remote("https://git.example.internal/example-org/example-app.git"))
}
