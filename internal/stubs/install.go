package stubs

import (
	"fmt"
	"strings"
)

// The release archives of install mode `release` (DESIGN §7.2): one per
// platform, named ciproxy_<version>_<platform>.tar.gz (tar.gz on Windows too,
// so one extraction command serves every runner), each verified against its
// SHA-256 before it is unpacked.
//
// No release exists yet. The table below holds all-zero placeholder checksums,
// which no archive can match, so a stub generated before M4 fails closed at
// verification instead of running an unverified binary. M4 U4.1 replaces
// releaseVersion and the checksums with the first release's SHA256SUMS and
// regenerates the golden files with -update.
const (
	releaseVersion = "0.1.0"
	releaseURL     = "https://github.com/ciproxy/ciproxy/releases/download/v" + releaseVersion + "/ciproxy_" + releaseVersion + "_"
	sourceModule   = "github.com/ciproxy/ciproxy/cmd/ciproxy"
	placeholderSum = "0000000000000000000000000000000000000000000000000000000000000000"
)

var releasePlatforms = []struct{ name, uname, sha256 string }{
	{"linux_amd64", "Linux-x86_64", placeholderSum},
	{"linux_arm64", "Linux-aarch64|Linux-arm64", placeholderSum},
	{"darwin_amd64", "Darwin-x86_64", placeholderSum},
	{"darwin_arm64", "Darwin-arm64", placeholderSum},
	{"windows_amd64", "MINGW*-x86_64|MSYS*-x86_64", placeholderSum},
}

// HasPlaceholderChecksums reports that install mode `release` still carries
// the pre-release placeholder checksums: such a stub cannot install anything.
func HasPlaceholderChecksums() bool {
	for _, p := range releasePlatforms {
		if p.sha256 == placeholderSum {
			return true
		}
	}
	return false
}

// installScript is the bash that puts the ciproxy binary into $CIPROXY_BIN
// (an absolute directory the caller sets); the caller adds it to PATH. It
// runs under bash on every runner, including Git Bash on Windows.
func installScript(in Install) (string, error) {
	var b strings.Builder
	b.WriteString("set -euo pipefail\n")
	switch in.Mode {
	case InstallSource:
		b.WriteString("mkdir -p \"$CIPROXY_BIN\"\n")
		fmt.Fprintf(&b, "GOBIN=\"$CIPROXY_BIN\" CGO_ENABLED=0 go install %s@%s\n", sourceModule, in.Rev)
	case InstallRelease:
		b.WriteString("case \"$(uname -s)-$(uname -m)\" in\n")
		for _, p := range releasePlatforms {
			fmt.Fprintf(&b, "  %s) platform=%s; want=%s ;;\n", p.uname, p.name, p.sha256)
		}
		b.WriteString("  *) echo \"no ciproxy release for $(uname -s)-$(uname -m)\" >&2; exit 1 ;;\nesac\n")
		b.WriteString("mkdir -p \"$CIPROXY_BIN\"\ncd \"$CIPROXY_BIN\"\n")
		fmt.Fprintf(&b, "curl -fsSL --retry 3 -o ciproxy.tar.gz \"%s${platform}.tar.gz\"\n", releaseURL)
		b.WriteString("if command -v sha256sum >/dev/null; then check=\"sha256sum -c -\"; else check=\"shasum -a 256 -c -\"; fi\n")
		b.WriteString("echo \"$want  ciproxy.tar.gz\" | $check\ntar -xzf ciproxy.tar.gz\nrm ciproxy.tar.gz\n")
	default:
		return "", fmt.Errorf("install mode %q: want release or source@REV", in.Mode)
	}
	return b.String(), nil
}

// checkInstall re-validates an Install built without ParseInstall: its
// revision is written into a generated file.
func checkInstall(in Install) error {
	if in.Mode == "" {
		return fmt.Errorf("no install mode: want release or source@REV")
	}
	_, err := ParseInstall(in.String())
	return err
}
