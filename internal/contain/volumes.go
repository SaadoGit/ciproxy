package contain

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// CacheVolumePrefix starts the name of every Docker volume that holds a
// worker cache path (R6-10). Nothing else of the worker's uses the prefix, so
// the janitor may size and remove any volume that carries it.
const CacheVolumePrefix = "ciproxy-cache-"

// CacheVolumeSizes lists the Docker volumes named with CacheVolumePrefix and
// their sizes in bytes, from `docker system df -v`.
func CacheVolumeSizes(ctx context.Context) (map[string]int64, error) {
	bin, err := exec.LookPath("docker")
	if err != nil {
		return nil, fmt.Errorf("contain: cache volumes: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 4*dockerCallTimeout) // sizing walks every volume
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "system", "df", "-v").Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("contain: docker system df -v: %w", err)
	}
	return parseVolumeSizes(string(out), CacheVolumePrefix)
}

// parseVolumeSizes reads the "Local Volumes space usage" table of
// `docker system df -v` (columns VOLUME NAME, LINKS, SIZE) and keeps the
// volumes whose name starts with prefix.
func parseVolumeSizes(out, prefix string) (map[string]int64, error) {
	sizes := map[string]int64{}
	in, header := false, false
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		switch {
		case strings.HasPrefix(line, "Local Volumes space usage"):
			in, header = true, false
			continue
		case !in:
			continue
		case strings.TrimSpace(line) == "":
			if header {
				in = false // the blank line after the table ends the section
			}
			continue
		case strings.HasPrefix(line, "VOLUME NAME"):
			header = true
			continue
		case strings.HasSuffix(line, "space usage:"):
			in = false
			continue
		}
		f := strings.Fields(line)
		if len(f) < 3 || !strings.HasPrefix(f[0], prefix) {
			continue
		}
		n, err := parseDockerSize(f[len(f)-1])
		if err != nil {
			return nil, fmt.Errorf("contain: volume %s: %w", f[0], err)
		}
		sizes[f[0]] = n
	}
	if !header {
		return nil, errors.New("contain: docker system df -v printed no volume table")
	}
	return sizes, nil
}

// RemoveCacheVolumes deletes the named cache volumes. A volume a container
// still uses is refused by Docker; the error says which.
func RemoveCacheVolumes(ctx context.Context, names []string) error {
	if len(names) == 0 {
		return nil
	}
	for _, n := range names {
		if !strings.HasPrefix(n, CacheVolumePrefix) {
			return fmt.Errorf("contain: %q is not a cache volume", n)
		}
	}
	bin, err := exec.LookPath("docker")
	if err != nil {
		return fmt.Errorf("contain: remove cache volumes: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, dockerCallTimeout)
	defer cancel()
	if out, err := exec.CommandContext(ctx, bin, append([]string{"volume", "rm"}, names...)...).CombinedOutput(); err != nil {
		return fmt.Errorf("contain: docker volume rm: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
