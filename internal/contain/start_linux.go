package contain

import (
	"bytes"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"strconv"
	"sync"
	"syscall"
)

// sysProcAttr: a new group, and SIGKILL to the leader if the worker dies.
// Pdeathsig fires when the thread that forked exits; Go only ends threads of
// goroutines that exit while locked to one, so Start must not be called from
// such a goroutine.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}

// statFields returns the fields of /proc/<pid>/stat after the command name
// (index 0 is field 3, the state), or nil when the process does not exist.
func statFields(pid int) ([][]byte, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return nil, fmt.Errorf("contain: malformed /proc/%d/stat", pid)
	}
	f := bytes.Fields(b[i+1:])
	if len(f) < 20 {
		return nil, fmt.Errorf("contain: short /proc/%d/stat", pid)
	}
	return f, nil
}

// Linux start times are boot-scoped: ticks since boot (field 22 of
// /proc/<pid>/stat) in the low tickBits, a hash of the boot ID above them.
// At 100 ticks a second, 40 bits last over 300 years of uptime.
const (
	tickBits = 40
	tickMask = 1<<tickBits - 1
)

// bootTag is 23 bits of an FNV hash of /proc/sys/kernel/random/boot_id,
// never 0, so a stamped start is never 0 ("unknown").
var bootTag = sync.OnceValues(func() (int64, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return 0, fmt.Errorf("contain: boot id: %w", err)
	}
	h := fnv.New64a()
	h.Write(bytes.TrimSpace(b))
	return int64(h.Sum64()>>41) | 1, nil
})

// procStart returns the boot-stamped start time of pid.
func procStart(pid int) (start int64, exists bool, err error) {
	f, err := statFields(pid)
	if f == nil || err != nil {
		return 0, false, err
	}
	ticks, err := strconv.ParseInt(string(f[19]), 10, 64)
	if err != nil {
		return 0, false, err
	}
	tag, err := bootTag()
	if err != nil {
		return 0, false, err
	}
	return tag<<tickBits | ticks&tickMask, true, nil
}

// thisBoot reports whether a stamped start belongs to the current boot.
func thisBoot(start int64) (bool, error) {
	tag, err := bootTag()
	return err == nil && start>>tickBits == tag, err
}

// groupAlive scans /proc for a non-zombie process whose group is pgid.
func groupAlive(pgid int) bool {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return syscall.Kill(-pgid, 0) == nil
	}
	want := []byte(strconv.Itoa(pgid))
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		f, _ := statFields(pid)
		if f != nil && bytes.Equal(f[2], want) && f[0][0] != 'Z' && f[0][0] != 'X' {
			return true
		}
	}
	return false
}
