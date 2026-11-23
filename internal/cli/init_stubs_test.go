package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ciproxy/ciproxy/internal/stubs"
)

const stubManifest = `version: 1
project: example-app
jobs:
  fast: {run: [./build.sh]}
  publish: {secrets: [NUGET_KEY], run: [./publish.sh]}
`

// stubRepo is a git repository holding a manifest, with the working directory in it.
func stubRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, manifestFile), []byte(stubManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	return dir
}

func TestInit_DoesNotOverwriteWithoutForce(t *testing.T) {
	dir := stubRepo(t)
	t.Setenv("NUGET_KEY", "planted-secret-value-123")
	gh, cm := filepath.Join(dir, ".github", "workflows", "ciproxy.yml"), filepath.Join(dir, "codemagic.yaml")
	var out, errOut strings.Builder
	if err := InitStubsFlags("github-actions,codemagic", "source@0123456789abcdef0123456789abcdef01234567", false, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{gh, cm} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("stub not written: %v", err)
		}
	}
	for _, want := range []string{"_ciproxy/**", "NUGET_KEY", "default branch"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String()+errOut.String(), "planted-secret-value") {
		t.Error("a secret value was printed")
	}

	// A user's own file is never replaced without --force, and nothing is written half-way.
	if err := os.WriteFile(gh, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cm); err != nil {
		t.Fatal(err)
	}
	err := InitStubsFlags("github-actions,codemagic", "source@0123456789abcdef0123456789abcdef01234567", false, &out, &errOut)
	if _, ok := err.(*usageError); !ok || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("second init: %v, want a usage error naming --force", err)
	}
	if got, _ := os.ReadFile(gh); string(got) != "mine\n" {
		t.Errorf("init overwrote the workflow: %q", got)
	}
	if _, err := os.Stat(cm); err == nil {
		t.Error("codemagic.yaml written although the run was refused")
	}
	if err := InitStubsFlags("github-actions,codemagic", "source@0123456789abcdef0123456789abcdef01234567", true, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(gh); string(got) == "mine\n" {
		t.Error("--force did not overwrite")
	}
	if _, err := os.Stat(cm); err != nil {
		t.Errorf("--force did not write codemagic.yaml: %v", err)
	}
}

func TestInit_StubFlagErrors(t *testing.T) {
	stubRepo(t)
	rev := "source@0123456789abcdef0123456789abcdef01234567"
	for name, c := range map[string][3]string{
		"no install":      {"github-actions", "", "--install"},
		"install only":    {"", "release", "--stub"},
		"unknown stub":    {"circleci", rev, "circleci"},
		"xcode cloud":     {"xcode-cloud", rev, "App Store Connect"},
		"bad install":     {"github-actions", "latest", "release or source@REV"},
		"unsafe revision": {"github-actions", "source@x;rm", "REV"},
	} {
		err := InitStubsFlags(c[0], c[1], false, &strings.Builder{}, &strings.Builder{})
		if _, ok := err.(*usageError); !ok || !strings.Contains(err.Error(), c[2]) {
			t.Errorf("%s: %v, want a usage error mentioning %q", name, err, c[2])
		}
	}
	// No manifest: nothing to generate from.
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	t.Chdir(dir)
	if err := InitStubsFlags("github-actions", rev, false, &strings.Builder{}, &strings.Builder{}); err == nil || !strings.Contains(err.Error(), "ciproxy init") {
		t.Errorf("no manifest: %v", err)
	}
}

func TestInit_ReleaseModeWarnsWhileChecksumsArePlaceholders(t *testing.T) {
	stubRepo(t)
	var out, errOut strings.Builder
	if err := InitStubsFlags("codemagic", "release", false, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if got := strings.Contains(errOut.String(), "placeholders"); got != stubs.HasPlaceholderChecksums() {
		t.Errorf("warning shown = %v with placeholder checksums = %v", got, stubs.HasPlaceholderChecksums())
	}
}
