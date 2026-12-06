package stubs

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// The release archives of install mode `release` (DESIGN §7.2): one per
// platform, named ciproxy_<version>_<platform>.tar.gz (tar.gz on Windows too,
// so one extraction command serves every runner), each verified against its
// SHA-256 before it is unpacked. `make dist` (scripts/dist) builds exactly the
// archives this file names, and `ciproxy init --install release` copies their
// checksums from the release's SHA256SUMS: a binary cannot contain the
// checksum of its own archive.
const (
	// ReleaseBaseURL is where release assets live: <base><tag>/<file>.
	ReleaseBaseURL = "https://github.com/SaadoGit/ciproxy/releases/download/"
	// SumsFile is the checksum list attached to every release, in `shasum -a 256 -c` format.
	SumsFile     = "SHA256SUMS"
	sourceModule = "github.com/SaadoGit/ciproxy/cmd/ciproxy"
)

// releasePlatforms are the five targets of DESIGN §1: the archive suffix
// (<os>_<arch>) and the `uname -s`-`uname -m` patterns a runner reports.
var releasePlatforms = []struct{ name, uname string }{
	{"linux_amd64", "Linux-x86_64"},
	{"linux_arm64", "Linux-aarch64|Linux-arm64"},
	{"darwin_amd64", "Darwin-x86_64"},
	{"darwin_arm64", "Darwin-arm64"},
	{"windows_amd64", "MINGW*-x86_64|MSYS*-x86_64"},
}

// ReleasePlatforms lists the platforms of a release as <os>_<arch>.
func ReleasePlatforms() []string {
	names := make([]string, len(releasePlatforms))
	for i, p := range releasePlatforms {
		names[i] = p.name
	}
	return names
}

// ArchiveName is the release archive of platform for the release tag
// (v0.1.0 → ciproxy_0.1.0_linux_amd64.tar.gz).
func ArchiveName(tag, platform string) string {
	return "ciproxy_" + strings.TrimPrefix(tag, "v") + "_" + platform + ".tar.gz"
}

// BinaryName is the file at the root of platform's archive.
func BinaryName(platform string) string {
	if strings.HasPrefix(platform, "windows_") {
		return "ciproxy.exe"
	}
	return "ciproxy"
}

// tagRe is a release tag: v<major>.<minor>.<patch> with an optional
// pre-release part. A tag is written into generated files and URLs.
var tagRe = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z][0-9A-Za-z.-]{0,63})?$`)

// ValidReleaseTag reports whether tag names a release (not "dev", not a branch).
func ValidReleaseTag(tag string) bool { return tagRe.MatchString(tag) }

var sumRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ParseReleaseSums reads the SHA256SUMS of release tag and returns the install
// that pins it: the checksum of every platform archive. It fails when a
// platform's archive is not listed or a checksum is malformed or contradicts
// another line. Entries for other files are ignored.
func ParseReleaseSums(tag string, data []byte) (Install, error) {
	if !ValidReleaseTag(tag) {
		return Install{}, fmt.Errorf("%q is not a release tag (want vMAJOR.MINOR.PATCH)", tag)
	}
	platformOf := map[string]string{}
	for _, p := range ReleasePlatforms() {
		platformOf[ArchiveName(tag, p)] = p
	}
	sums := map[string]string{}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		sum, name, ok := strings.Cut(line, " ")
		name = strings.TrimPrefix(strings.TrimPrefix(name, " "), "*") // text or binary mode of shasum
		if !ok || !sumRe.MatchString(sum) || name == "" {
			return Install{}, fmt.Errorf("%s line %d: want \"<sha256>  <file>\"", SumsFile, i+1)
		}
		platform, wanted := platformOf[name]
		switch {
		case !wanted:
		case sums[platform] != "" && sums[platform] != sum:
			return Install{}, fmt.Errorf("%s lists %s twice with different checksums", SumsFile, name)
		default:
			sums[platform] = sum
		}
	}
	in := Install{Mode: InstallRelease, Version: tag, Sums: sums}
	return in, checkRelease(in)
}

// checkRelease verifies that a release install pins a tag and a checksum for
// every platform: nothing else may reach a generated file.
func checkRelease(in Install) error {
	if !ValidReleaseTag(in.Version) {
		return fmt.Errorf("install release: %q is not a release tag (want vMAJOR.MINOR.PATCH)", in.Version)
	}
	var missing []string
	for _, p := range ReleasePlatforms() {
		switch sum, ok := in.Sums[p]; {
		case !ok:
			missing = append(missing, ArchiveName(in.Version, p))
		case !sumRe.MatchString(sum):
			return fmt.Errorf("install release: checksum of %s is not a lower-case SHA-256", ArchiveName(in.Version, p))
		}
	}
	if len(in.Sums) != len(releasePlatforms) && len(missing) == 0 {
		return fmt.Errorf("install release: checksums for platforms that have no release")
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Errorf("%s of %s lists no checksum for %s", SumsFile, in.Version, strings.Join(missing, ", "))
	}
	return nil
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
		if err := checkRelease(in); err != nil {
			return "", err
		}
		b.WriteString("case \"$(uname -s)-$(uname -m)\" in\n")
		for _, p := range releasePlatforms {
			fmt.Fprintf(&b, "  %s) platform=%s; want=%s ;;\n", p.uname, p.name, in.Sums[p.name])
		}
		b.WriteString("  *) echo \"no ciproxy release for $(uname -s)-$(uname -m)\" >&2; exit 1 ;;\nesac\n")
		b.WriteString("mkdir -p \"$CIPROXY_BIN\"\ncd \"$CIPROXY_BIN\"\n")
		fmt.Fprintf(&b, "curl -fsSL --retry 3 -o ciproxy.tar.gz \"%s%s/%s\"\n", ReleaseBaseURL, in.Version, ArchiveName(in.Version, "${platform}"))
		b.WriteString("if command -v sha256sum >/dev/null; then check=\"sha256sum -c -\"; else check=\"shasum -a 256 -c -\"; fi\n")
		b.WriteString("echo \"$want  ciproxy.tar.gz\" | $check\ntar -xzf ciproxy.tar.gz\nrm ciproxy.tar.gz\n")
	default:
		return "", fmt.Errorf("install mode %q: want release or source@REV", in.Mode)
	}
	return b.String(), nil
}

// checkInstall re-validates an Install built without ParseInstall: its
// revision or release is written into a generated file.
func checkInstall(in Install) error {
	if in.Mode == "" {
		return fmt.Errorf("no install mode: want release or source@REV")
	}
	if _, err := ParseInstall(in.String()); err != nil {
		return err
	}
	if in.Mode == InstallRelease {
		return checkRelease(in)
	}
	return nil
}
