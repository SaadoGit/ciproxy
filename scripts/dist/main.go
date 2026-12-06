// Command dist builds the release archives of `make dist VERSION=vX.Y.Z`:
// one reproducible ciproxy_<version>_<os>_<arch>.tar.gz per platform and a
// SHA256SUMS in `shasum -a 256 -c` format. Names, platforms and the binary's
// file name come from internal/stubs, the same definition that generated
// stubs download by, so the two cannot drift. Run it from the module root.
package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/SaadoGit/ciproxy/internal/stubs"
)

// versionVar is the variable `ciproxy version` reads (internal/cli/version.go).
const versionVar = "github.com/SaadoGit/ciproxy/internal/cli.Version"

func main() {
	version := flag.String("version", "", "release tag, vMAJOR.MINOR.PATCH[-pre]")
	out := flag.String("out", "dist", "directory the archives and "+stubs.SumsFile+" are written to")
	flag.Parse()
	if err := run(*version, *out); err != nil {
		fmt.Fprintf(os.Stderr, "dist: %v\n", err)
		os.Exit(1)
	}
}

func run(version, out string) error {
	if !stubs.ValidReleaseTag(version) {
		return fmt.Errorf("version %q: want a release tag such as v0.1.0 (make dist VERSION=v0.1.0)", version)
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "ciproxy-dist-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)

	var sums bytes.Buffer
	for _, platform := range stubs.ReleasePlatforms() {
		bin, err := build(version, platform, tmp)
		if err != nil {
			return err
		}
		tgz, err := archive(stubs.BinaryName(platform), bin)
		if err != nil {
			return err
		}
		name := stubs.ArchiveName(version, platform)
		if err := os.WriteFile(filepath.Join(out, name), tgz, 0o644); err != nil {
			return err
		}
		fmt.Fprintf(&sums, "%x  %s\n", sha256.Sum256(tgz), name)
		fmt.Printf("dist: %s\n", name)
	}
	return os.WriteFile(filepath.Join(out, stubs.SumsFile), sums.Bytes(), 0o644)
}

// build cross-compiles ciproxy for platform (<os>_<arch>) with the version
// stamped and returns the binary. -trimpath and -buildvcs=false keep the path
// of the checkout and its git state out of the binary.
func build(version, platform, tmp string) ([]byte, error) {
	goos, goarch, _ := strings.Cut(platform, "_")
	file := filepath.Join(tmp, platform+"-"+stubs.BinaryName(platform))
	cmd := exec.Command("go", "build", "-trimpath", "-buildvcs=false",
		"-ldflags", "-s -w -X "+versionVar+"="+version, "-o", file, "./cmd/ciproxy")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("build %s: %w", platform, err)
	}
	return os.ReadFile(file)
}

// archive is a gzip-compressed tar holding one executable file at its root.
// The same input gives the same bytes: no modification time, owner or group
// goes in, and gzip records none.
func archive(name string, binary []byte) ([]byte, error) {
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o755, Size: int64(len(binary)), ModTime: time.Unix(0, 0), Format: tar.FormatUSTAR}
	if err := tw.WriteHeader(hdr); err != nil {
		return nil, err
	}
	if _, err := tw.Write(binary); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
