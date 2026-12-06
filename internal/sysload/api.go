// Package sysload samples the machine's load for the worker's backpressure
// (DESIGN §5.2, §7.1). It is a leaf: it imports nothing from internal/ and
// pulls in no gopsutil. Sources: Linux cgroup v2 cpu.stat / /proc/stat and
// /proc/meminfo, macOS sysctl, Windows GetSystemTimes and
// GlobalMemoryStatusEx, via the standard library and golang.org/x/sys.
//
// The per-OS readers are sysload_linux.go, sysload_darwin.go and
// sysload_windows.go (cpuFraction, memAvailable, diskFree); sysload_unix.go
// holds the Statfs disk reader shared by Linux and macOS.
//
// Whether the worker is "accepting" (cpu < max_cpu, free memory >=
// min_free_mem_mb, with hysteresis) is decided by workerd from these numbers,
// never here: sysload only measures.
package sysload

const mib = 1 << 20

// Sample is one reading of the machine's load. The worker sends it as
// wire.WorkerLoad.
type Sample struct {
	// CPU is the fraction of total CPU capacity in use, clamped to 0..1.
	CPU float64
	// MemFreeMB is memory available to new work, in MiB (available, not merely
	// unused: reclaimable cache counts as available).
	MemFreeMB int64
	// DiskFreeMB is the free space, in MiB, of the volume holding workDir.
	DiskFreeMB int64
}

// Read samples the machine. workDir is the worker's work directory; it
// selects the volume whose free space is reported. A reader that needs two
// readings to compute CPU (Windows) keeps its previous reading in the package.
func Read(workDir string) (Sample, error) {
	cpu, err := cpuFraction()
	if err != nil {
		return Sample{}, err
	}
	mem, err := memAvailable()
	if err != nil {
		return Sample{}, err
	}
	disk, err := diskFree(workDir)
	if err != nil {
		return Sample{}, err
	}
	return Sample{CPU: min(max(cpu, 0), 1), MemFreeMB: int64(mem / mib), DiskFreeMB: int64(disk / mib)}, nil
}
