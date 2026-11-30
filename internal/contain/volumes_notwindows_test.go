//go:build !windows

package contain

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestCacheVolumeSizesAndRemove_CallDocker(t *testing.T) {
	sample := filepath.Join(t.TempDir(), "df.txt")
	if err := os.WriteFile(sample, []byte(dfVerbose), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := fakeDocker(t, `case "$1 $2" in
"system df") while IFS= read -r l; do printf '%s\n' "$l"; done < "`+sample+`" ;;
"volume rm") ;;
esac`)
	t.Setenv("PATH", bin)
	got, err := CacheVolumeSizes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got["ciproxy-cache-0123456789abcdef-01234567"] != 1_500_000_000 {
		t.Fatalf("sizes = %v", got)
	}
	names := []string{"ciproxy-cache-0123456789abcdef-01234567", "ciproxy-cache-0123456789abcdef-89abcdef"}
	if err := RemoveCacheVolumes(context.Background(), names); err != nil {
		t.Fatal(err)
	}
	log := fakeLog(t, bin)
	if len(log) != 2 || log[0] != "system df -v" || log[1] != "volume rm "+names[0]+" "+names[1] {
		t.Fatalf("docker calls: %q", log)
	}
}
