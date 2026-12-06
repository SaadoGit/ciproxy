package execjob

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/manifest"
)

func planJob(caches ...manifest.CacheDir) manifest.Job {
	return manifest.Job{Name: "fast", Cache: caches}
}

func TestPlan_KeyRestoreKeyAndPaths(t *testing.T) {
	repo := t.TempDir()
	lock := filepath.Join(repo, "Cargo.lock")
	if err := os.WriteFile(lock, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	job := planJob(
		manifest.CacheDir{Key: `cargo-{{os}}-{{ arch }}-{{hash "Cargo.lock"}}`, Paths: []string{"target", "~/.cargo/registry"}},
		manifest.CacheDir{Key: "tools", Paths: []string{"~/.cargo/registry", "bin"}},
	)
	key, restore, paths, err := Plan(job, "linux", "arm64", repo)
	if err != nil {
		t.Fatal(err)
	}
	if restore != "ciproxy-fast-linux-arm64-" {
		t.Errorf("restore key %q", restore)
	}
	if !regexp.MustCompile(`^ciproxy-fast-linux-arm64-[0-9a-f]{64}$`).MatchString(key) {
		t.Errorf("key %q", key)
	}
	if want := []string{"target", "~/.cargo/registry", "bin"}; !slices.Equal(paths, want) {
		t.Errorf("paths %v, want %v", paths, want)
	}
	again, _, _, _ := Plan(job, "linux", "arm64", repo)
	if again != key {
		t.Error("the key is not stable")
	}
	if other, _, _, _ := Plan(job, "linux", "amd64", repo); other == key {
		t.Error("the key ignores the architecture")
	}

	// A lockfile bump misses the key but keeps the restore key.
	if err := os.WriteFile(lock, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	bumped, restore2, _, err := Plan(job, "linux", "arm64", repo)
	if err != nil || bumped == key || restore2 != restore {
		t.Fatalf("after a bump: key %q (was %q), restore %q, %v", bumped, key, restore2, err)
	}
}

func TestPlan_NoCacheMeansNoStep(t *testing.T) {
	key, restore, paths, err := Plan(planJob(), "linux", "amd64", t.TempDir())
	if err != nil || key != "" || restore != "" || paths != nil {
		t.Fatalf("%q %q %v %v", key, restore, paths, err)
	}
}

func TestPlan_RejectsWhatItCannotRender(t *testing.T) {
	repo := t.TempDir()
	outside := filepath.Join(filepath.Dir(repo), "outside.lock")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(outside) })
	for _, key := range []string{
		`k-{{env "HOME"}}`, `k-{{OS}}`, `k-{{os`, `k-{{hash "missing.lock"}}`,
		`k-{{hash "../outside.lock"}}`, `k-{{hash "/etc/hosts"}}`, `k-{{hash "."}}`,
	} {
		if _, _, _, err := Plan(planJob(manifest.CacheDir{Key: key, Paths: []string{"p"}}), "linux", "amd64", repo); err == nil {
			t.Errorf("key %q: want an error", key)
		}
	}
}
