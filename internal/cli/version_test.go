package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// setVersion stamps Version for one test, as -ldflags -X does for a release.
func setVersion(t *testing.T, v string) {
	t.Helper()
	old := Version
	Version = v
	t.Cleanup(func() { Version = old })
}

func TestVersion_UnstampedBuildIsDev(t *testing.T) {
	if Version != "dev" {
		t.Errorf("Version = %q without -ldflags -X, want dev", Version)
	}
}

// The release build stamps the version with the exact flag scripts/dist uses:
// the binary must print it. A rename of the variable or its package fails here.
func TestVersion_LdflagsStampsTheBinary(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go toolchain on PATH")
	}
	bin := filepath.Join(t.TempDir(), "ciproxy")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command(goBin, "build", "-trimpath", "-buildvcs=false",
		"-ldflags", "-X github.com/SaadoGit/ciproxy/internal/cli.Version=v9.8.7-test", "-o", bin, "./cmd/ciproxy")
	build.Dir = filepath.Join("..", "..")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	out, err := exec.Command(bin, "version").Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != "ciproxy v9.8.7-test" {
		t.Errorf("ciproxy version = %q, want %q", got, "ciproxy v9.8.7-test")
	}
}
