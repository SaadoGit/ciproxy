package sysload

import (
	"fmt"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// x/sys/windows wraps neither GetSystemTimes nor GlobalMemoryStatusEx.
var (
	kernel32                 = windows.NewLazySystemDLL("kernel32.dll")
	procGetSystemTimes       = kernel32.NewProc("GetSystemTimes")
	procGlobalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")
)

// cpuTimes is one GetSystemTimes reading, in 100ns units; kernel includes
// idle.
type cpuTimes struct{ idle, kernel, user uint64 }

var (
	cpuMu   sync.Mutex
	cpuPrev cpuTimes
)

// firstGap separates the two readings of the first call, which has no
// previous one.
const firstGap = 100 * time.Millisecond

func systemTimes() (cpuTimes, error) {
	var idle, kernel, user windows.Filetime
	r, _, err := procGetSystemTimes.Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user)))
	if r == 0 {
		return cpuTimes{}, fmt.Errorf("sysload: GetSystemTimes: %w", err)
	}
	ft := func(f windows.Filetime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }
	return cpuTimes{ft(idle), ft(kernel), ft(user)}, nil
}

// cpuFraction is the busy share of all CPUs since the previous call:
// 1 − Δidle / (Δkernel + Δuser).
func cpuFraction() (float64, error) {
	cpuMu.Lock()
	defer cpuMu.Unlock()
	if cpuPrev == (cpuTimes{}) {
		t, err := systemTimes()
		if err != nil {
			return 0, err
		}
		cpuPrev = t
		time.Sleep(firstGap)
	}
	now, err := systemTimes()
	if err != nil {
		return 0, err
	}
	total := (now.kernel - cpuPrev.kernel) + (now.user - cpuPrev.user)
	idle := now.idle - cpuPrev.idle
	cpuPrev = now
	if total == 0 {
		return 0, nil
	}
	return 1 - float64(idle)/float64(total), nil
}

// memoryStatusEx is MEMORYSTATUSEX.
type memoryStatusEx struct {
	Length                                    uint32
	MemoryLoad                                uint32
	TotalPhys, AvailPhys, TotalPageFile       uint64
	AvailPageFile, TotalVirtual, AvailVirtual uint64
	AvailExtendedVirtual                      uint64
}

// memAvailable is ullAvailPhys of GlobalMemoryStatusEx (standby cache counts
// as available).
func memAvailable() (uint64, error) {
	m := memoryStatusEx{Length: uint32(unsafe.Sizeof(memoryStatusEx{}))}
	if r, _, err := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&m))); r == 0 {
		return 0, fmt.Errorf("sysload: GlobalMemoryStatusEx: %w", err)
	}
	return m.AvailPhys, nil
}

// diskFree is the space available to the caller on the volume holding dir.
func diskFree(dir string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var avail, total, free uint64
	if err := windows.GetDiskFreeSpaceEx(p, &avail, &total, &free); err != nil {
		return 0, fmt.Errorf("sysload: GetDiskFreeSpaceEx %s: %w", dir, err)
	}
	return avail, nil
}
