package sysload

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"sync"
	"time"
)

const (
	cgroupCPUStatPath = "/sys/fs/cgroup/cpu.stat"
	cgroupCPUMaxPath  = "/sys/fs/cgroup/cpu.max"
	cgroupFirstGap    = 100 * time.Millisecond
)

type cgroupSample struct {
	usageUsec uint64
	at        time.Time
}

var (
	cgroupMu   sync.Mutex
	cgroupPrev cgroupSample
)

// cpuFraction returns the machine's CPU usage fraction (0..1 before clamping).
//
// Inside a Linux container (Proxmox LXC, Docker, Podman, Kubernetes),
// /sys/fs/cgroup/cpu.max exists because the container's /sys/fs/cgroup is a
// non-root cgroup. In those environments /proc/loadavg often reflects the
// physical host's global load average rather than the container's own CPU,
// which would permanently pin a quiet container to 100%. When cgroup v2
// cpu.max and cpu.stat (usage_usec) are both present, we measure the
// container's own CPU delta normalized by its effective CPU limit.
//
// On bare-metal Linux and KVM VMs, /sys/fs/cgroup/cpu.max does not exist, so
// we keep the 1-minute /proc/loadavg divided by runtime.NumCPU().
func cpuFraction() (float64, error) {
	if frac, ok := cgroupCPUFraction(cgroupCPUMaxPath, cgroupCPUStatPath, runtime.NumCPU()); ok {
		return frac, nil
	}
	return loadavgCPUFraction()
}

func loadavgCPUFraction() (float64, error) {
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

func cgroupCPUFraction(maxPath, statPath string, numCPU int) (float64, bool) {
	maxBytes, err := os.ReadFile(maxPath)
	if err != nil {
		return 0, false
	}
	cpus := effectiveCgroupCPUs(maxBytes, numCPU)
	if cpus <= 0 {
		return 0, false
	}

	readNow := func() (cgroupSample, bool) {
		b, err := os.ReadFile(statPath)
		if err != nil {
			return cgroupSample{}, false
		}
		usec, ok := parseCgroupUsageUsec(b)
		if !ok {
			return cgroupSample{}, false
		}
		return cgroupSample{usageUsec: usec, at: time.Now()}, true
	}

	cgroupMu.Lock()
	defer cgroupMu.Unlock()
	if cgroupPrev.at.IsZero() {
		first, ok := readNow()
		if !ok {
			return 0, false
		}
		cgroupPrev = first
		time.Sleep(cgroupFirstGap)
	}
	cur, ok := readNow()
	if !ok {
		return 0, false
	}
	prev := cgroupPrev
	cgroupPrev = cur

	dt := cur.at.Sub(prev.at)
	if dt <= 0 || cur.usageUsec < prev.usageUsec {
		return 0, true
	}
	usedSec := float64(cur.usageUsec-prev.usageUsec) / 1e6
	return usedSec / (dt.Seconds() * cpus), true
}

func parseCgroupUsageUsec(b []byte) (uint64, bool) {
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		f := bytes.Fields(line)
		if len(f) >= 2 && string(f[0]) == "usage_usec" {
			v, err := strconv.ParseUint(string(f[1]), 10, 64)
			if err != nil {
				return 0, false
			}
			return v, true
		}
	}
	return 0, false
}

// effectiveCgroupCPUs parses cgroup v2 cpu.max ("<quota> <period>" or
// "max <period>") and returns min(quota/period, numCPU), or numCPU when
// unlimited.
func effectiveCgroupCPUs(b []byte, numCPU int) float64 {
	cpus := float64(numCPU)
	if cpus <= 0 {
		cpus = 1
	}
	f := bytes.Fields(b)
	if len(f) < 2 || string(f[0]) == "max" {
		return cpus
	}
	quota, err1 := strconv.ParseFloat(string(f[0]), 64)
	period, err2 := strconv.ParseFloat(string(f[1]), 64)
	if err1 != nil || err2 != nil || quota <= 0 || period <= 0 {
		return cpus
	}
	if q := quota / period; q < cpus {
		return q
	}
	return cpus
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
