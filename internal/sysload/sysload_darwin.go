package sysload

import (
	"encoding/binary"
	"fmt"

	"golang.org/x/sys/unix"
)

// cpuFraction is the 1-minute load average (sysctl vm.loadavg, a
// struct loadavg {fixpt_t ldavg[3]; long fscale}) divided by hw.ncpu.
func cpuFraction() (float64, error) {
	b, err := unix.SysctlRaw("vm.loadavg")
	if err != nil {
		return 0, fmt.Errorf("sysload: vm.loadavg: %w", err)
	}
	if len(b) < 24 { // 3 × uint32, padding, int64 fscale (64-bit darwin)
		return 0, fmt.Errorf("sysload: vm.loadavg: %d bytes", len(b))
	}
	ld := binary.LittleEndian.Uint32(b[0:4])
	scale := int64(binary.LittleEndian.Uint64(b[16:24]))
	ncpu, err := unix.SysctlUint32("hw.ncpu")
	if err != nil || scale <= 0 || ncpu == 0 {
		return 0, fmt.Errorf("sysload: hw.ncpu %d, fscale %d: %v", ncpu, scale, err)
	}
	return float64(ld) / float64(scale) / float64(ncpu), nil
}

// memAvailable approximates Linux's MemAvailable without cgo (no
// host_statistics64): free + speculative + purgeable + file-backed pageable
// pages, all reclaimable without swapping or compressing, × page size. It is
// conservative: compressible anonymous memory is not counted.
func memAvailable() (uint64, error) {
	page, err := unix.SysctlUint32("vm.pagesize")
	if err != nil {
		return 0, fmt.Errorf("sysload: vm.pagesize: %w", err)
	}
	var pages uint64
	for _, name := range []string{"vm.page_free_count", "vm.page_speculative_count",
		"vm.page_purgeable_count", "vm.page_pageable_external_count"} {
		n, err := sysctlCount(name)
		if err != nil {
			return 0, err
		}
		pages += n
	}
	return pages * uint64(page), nil
}

// sysctlCount reads an unsigned counter that is 32-bit or 64-bit depending
// on the name and the OS release.
func sysctlCount(name string) (uint64, error) {
	b, err := unix.SysctlRaw(name)
	switch {
	case err != nil:
		return 0, fmt.Errorf("sysload: %s: %w", name, err)
	case len(b) == 4:
		return uint64(binary.LittleEndian.Uint32(b)), nil
	case len(b) == 8:
		return binary.LittleEndian.Uint64(b), nil
	}
	return 0, fmt.Errorf("sysload: %s: %d bytes", name, len(b))
}
