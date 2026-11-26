package contain

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
)

// DockerDiskUsage is the bytes Docker holds for images and build cache,
// from `docker system df`. No docker binary or a daemon that does not answer
// is an error.
func DockerDiskUsage(ctx context.Context) (int64, error) {
	bin, err := exec.LookPath("docker")
	if err != nil {
		return 0, fmt.Errorf("contain: docker disk usage: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, dockerCallTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "system", "df", "--format", `{{.Type}}\t{{.Size}}`)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return 0, fmt.Errorf("contain: docker system df: %w", err)
	}
	var total int64
	for line := range strings.SplitSeq(string(out), "\n") {
		typ, size, ok := strings.Cut(strings.TrimRight(line, "\r"), "\t")
		if !ok {
			continue
		}
		if t := strings.TrimSpace(typ); t != "Images" && t != "Build Cache" {
			continue
		}
		n, err := parseDockerSize(size)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// DockerPrune removes unused Docker build cache and dangling images, or every
// unused image and non-dangling BuildKit cache when aggressive. Both commands
// run; their errors are joined.
func DockerPrune(ctx context.Context, aggressive bool) error {
	bin, err := exec.LookPath("docker")
	if err != nil {
		return fmt.Errorf("contain: docker prune: %w", err)
	}
	flag := "-f"
	if aggressive {
		flag = "-af"
	}
	var errs []error
	for _, args := range [][]string{{"builder", "prune", flag}, {"image", "prune", flag}} {
		if out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput(); err != nil {
			errs = append(errs, fmt.Errorf("contain: docker %s prune: %w: %s", args[0], err, strings.TrimSpace(string(out))))
		}
	}
	return errors.Join(errs...)
}

// dockerUnits: Docker prints decimal units (kB, MB, GB, TB); the IEC spellings
// are binary.
var dockerUnits = map[string]float64{
	"B": 1, "KB": 1e3, "MB": 1e6, "GB": 1e9, "TB": 1e12,
	"KIB": 1 << 10, "MIB": 1 << 20, "GIB": 1 << 30, "TIB": 1 << 40,
}

// parseDockerSize reads "1.25GB", "512kB", "0B" or "1.2GB (50%)": the first
// field is the size, any parenthesised rest is ignored.
func parseDockerSize(s string) (int64, error) {
	f := strings.Fields(s)
	if len(f) == 0 {
		return 0, fmt.Errorf("contain: empty docker size")
	}
	v := f[0]
	if len(f) > 1 && !strings.HasPrefix(f[1], "(") { // "4.5 GB"
		v += f[1]
	}
	i := 0
	for i < len(v) && (v[i] == '.' || (v[i] >= '0' && v[i] <= '9')) {
		i++
	}
	num, err := strconv.ParseFloat(v[:i], 64)
	if err != nil {
		return 0, fmt.Errorf("contain: docker size %q: %w", s, err)
	}
	unit, ok := dockerUnits[strings.ToUpper(strings.TrimSpace(v[i:]))]
	if !ok {
		return 0, fmt.Errorf("contain: docker size %q: unknown unit", s)
	}
	return int64(math.Round(num * unit)), nil
}
