package contain

import (
	"context"
	"maps"
	"strings"
	"testing"
)

// dfVerbose is `docker system df -v` as Docker 27 prints it: the volume table
// sits between the containers table and the build cache section, and a blank
// line ends it.
const dfVerbose = `Images space usage:

REPOSITORY                 TAG       IMAGE ID       CREATED       SIZE      SHARED SIZE   UNIQUE SIZE   CONTAINERS
ghcr.io/example-org/base   34        0123456789ab   2 weeks ago   1.21GB    0B            1.21GB        1

Containers space usage:

CONTAINER ID   IMAGE                          COMMAND                  LOCAL VOLUMES   SIZE      CREATED       STATUS                   NAMES
89abcdef0123   ghcr.io/example-org/base:34    "sh -ec 'gradle bu…"     2               0B        3 hours ago   Exited (0) 3 hours ago   quiet_turing

Local Volumes space usage:

VOLUME NAME                                       LINKS     SIZE
ciproxy-cache-0123456789abcdef-01234567           1         1.5GB
ciproxy-cache-0123456789abcdef-89abcdef           0         512kB
ciproxy-cache-fedcba9876543210-00000000           0         0B
example-app_db                                    1         48MB

Build cache usage: 0B

CACHE ID       CACHE TYPE     SIZE      CREATED       LAST USED     USAGE     SHARED
ciproxy-cache-ffffffffffffffff-ffffffff   regular   9GB   1 day ago   1 day ago   1   false
`

func TestParseVolumeSizes_KeepsOnlyCacheVolumesOfTheVolumeTable(t *testing.T) {
	want := map[string]int64{
		"ciproxy-cache-0123456789abcdef-01234567": 1_500_000_000,
		"ciproxy-cache-0123456789abcdef-89abcdef": 512_000,
		"ciproxy-cache-fedcba9876543210-00000000": 0,
	}
	for name, out := range map[string]string{"LF": dfVerbose, "CRLF": strings.ReplaceAll(dfVerbose, "\n", "\r\n")} {
		got, err := parseVolumeSizes(out, CacheVolumePrefix)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s: sizes = %v, want %v", name, got, want)
		}
	}
}

func TestParseVolumeSizes_EmptyAndMissingTable(t *testing.T) {
	empty := "Local Volumes space usage:\n\nVOLUME NAME   LINKS     SIZE\n\nBuild cache usage: 0B\n"
	if got, err := parseVolumeSizes(empty, CacheVolumePrefix); err != nil || len(got) != 0 {
		t.Errorf("no volumes: %v, %v; want an empty map", got, err)
	}
	// The table may also be the last thing printed, with no blank line after it.
	last := "Local Volumes space usage:\n\nVOLUME NAME   LINKS     SIZE\nciproxy-cache-0123456789abcdef-01234567   1   2GB"
	if got, err := parseVolumeSizes(last, CacheVolumePrefix); err != nil || got["ciproxy-cache-0123456789abcdef-01234567"] != 2e9 {
		t.Errorf("table at the end: %v, %v", got, err)
	}
	// Without the table (an error page, a changed format) nothing is guessed:
	// an empty map would make every volume look reclaimable.
	if got, err := parseVolumeSizes("Images space usage:\n\nREPOSITORY   TAG\n", CacheVolumePrefix); err == nil {
		t.Errorf("no volume table accepted: %v", got)
	}
	bad := "Local Volumes space usage:\n\nVOLUME NAME   LINKS     SIZE\nciproxy-cache-0123456789abcdef-01234567   1   lots\n"
	if got, err := parseVolumeSizes(bad, CacheVolumePrefix); err == nil {
		t.Errorf("unreadable size accepted: %v", got)
	}
}

func TestRemoveCacheVolumes_RefusesOtherVolumes(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no docker: a refusal must come before any call
	err := RemoveCacheVolumes(context.Background(), []string{"ciproxy-cache-0123456789abcdef-01234567", "example-app_db"})
	if err == nil || !strings.Contains(err.Error(), "example-app_db") {
		t.Fatalf("err = %v, want a refusal naming example-app_db", err)
	}
	if err := RemoveCacheVolumes(context.Background(), nil); err != nil {
		t.Fatalf("no names: %v", err)
	}
}
