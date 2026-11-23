package sysload

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"strconv"
)

// cpuFraction is the 1-minute load average of /proc/loadavg divided by the
// CPUs this process may use (runtime.NumCPU honours the affinity mask, so a
// worker pinned to some cores is judged against those). Load average counts
// runnable and uninterruptible tasks; it lags a burst by about a minute,
// which suits backpressure and needs no state between calls.
func cpuFraction() (float64, error) {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0, fmt.Errorf("sysload: %w", err)
	}
	f := bytes.Fields(b)
	if len(f) == 0 {
		return 0, fmt.Errorf("sysload: empty /proc/loadavg")
	}
	load, err := strconv.ParseFloat(string(f[0]), 64)
	if err != nil {
		return 0, fmt.Errorf("sysload: /proc/loadavg: %w", err)
	}
	return load / float64(runtime.NumCPU()), nil
}

// memAvailable is MemAvailable of /proc/meminfo: the kernel's estimate of
// memory usable without swapping, reclaimable cache included.
func memAvailable() (uint64, error) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, fmt.Errorf("sysload: %w", err)
	}
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		f := bytes.Fields(line)
		if len(f) >= 2 && string(f[0]) == "MemAvailable:" {
			kb, err := strconv.ParseUint(string(f[1]), 10, 64)
			if err != nil {
				return 0, fmt.Errorf("sysload: MemAvailable: %w", err)
			}
			return kb * 1024, nil
		}
	}
	return 0, fmt.Errorf("sysload: no MemAvailable in /proc/meminfo")
}
