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
	procStatPath      = "/proc/stat"
	procStatFirstGap  = 100 * time.Millisecond
)

type cgroupSample struct {
	usageUsec uint64
	at        time.Time
}

type procStatSample struct {
	total uint64
	idle  uint64
	valid bool
}

var (
	cgroupMu     sync.Mutex
	cgroupPrev   cgroupSample
	procStatMu   sync.Mutex
	procStatPrev procStatSample
)

// cpuFraction returns the machine's CPU usage fraction (0..1 before clamping).
//
// Inside a Linux container (Proxmox LXC, Docker, Podman, Kubernetes),
// /sys/fs/cgroup/cpu.max exists because the container's /sys/fs/cgroup is a
// non-root cgroup. In those environments /proc/stat and /proc/loadavg often
// reflect the physical host rather than the container's own CPU, which would
// permanently pin a quiet container to 100%. When cgroup v2 cpu.max and
// cpu.stat (usage_usec) are both present, we measure the container's own CPU
// delta normalized by its effective CPU limit.
//
// On bare-metal Linux and KVM VMs, /sys/fs/cgroup/cpu.max does not exist, so
// we measure the real CPU busy share since the previous call from /proc/stat
// (1 - Δ(idle+iowait) / Δtotal), matching Windows GetSystemTimes and cgroup
// deltas without /proc/loadavg's runnable-thread bursts or 60s decay lag.
func cpuFraction() (float64, error) {
	if frac, ok := cgroupCPUFraction(cgroupCPUMaxPath, cgroupCPUStatPath, runtime.NumCPU()); ok {
		return frac, nil
	}
	return procStatCPUFraction(procStatPath)
}

func procStatCPUFraction(path string) (float64, error) {
	readNow := func() (procStatSample, error) {
		b, err := os.ReadFile(path)
		if err != nil {
			return procStatSample{}, fmt.Errorf("sysload: %w", err)
		}
		s, ok := parseProcStatCPU(b)
		if !ok {
			return procStatSample{}, fmt.Errorf("sysload: %s: missing cpu line", path)
		}
		return s, nil
	}

	procStatMu.Lock()
	defer procStatMu.Unlock()
	if !procStatPrev.valid {
		first, err := readNow()
		if err != nil {
			return 0, err
		}
		procStatPrev = first
		time.Sleep(procStatFirstGap)
	}
	cur, err := readNow()
	if err != nil {
		return 0, err
	}
	prev := procStatPrev
	procStatPrev = cur

	if cur.total <= prev.total {
		return 0, nil
	}
	dTotal := cur.total - prev.total
	if cur.idle < prev.idle {
		return 0, nil
	}
	dIdle := cur.idle - prev.idle
	if dIdle >= dTotal {
		return 0, nil
	}
	return 1 - float64(dIdle)/float64(dTotal), nil
}

// parseProcStatCPU parses the aggregate "cpu ..." line from /proc/stat.
// Fields: user nice system idle [iowait [irq [softirq [steal [guest [guest_nice]]]]]].
// Linux already counts guest and guest_nice inside user and nice, so only the
// first 8 counters contribute to total; idle + iowait are non-busy time.
func parseProcStatCPU(b []byte) (procStatSample, bool) {
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		f := bytes.Fields(line)
		if len(f) < 5 || string(f[0]) != "cpu" {
			continue
		}
		limit := min(len(f)-1, 8)
		var total, idle uint64
		for i := range limit {
			v, err := strconv.ParseUint(string(f[i+1]), 10, 64)
			if err != nil {
				return procStatSample{}, false
			}
			total += v
			if i == 3 || i == 4 { // idle, iowait
				idle += v
			}
		}
		return procStatSample{total: total, idle: idle, valid: true}, true
	}
	return procStatSample{}, false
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
