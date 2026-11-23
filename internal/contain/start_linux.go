package contain

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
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

// procStart returns field 22 of /proc/<pid>/stat: start time in clock ticks
// since boot.
func procStart(pid int) (start int64, exists bool, err error) {
	f, err := statFields(pid)
	if f == nil || err != nil {
		return 0, false, err
	}
	start, err = strconv.ParseInt(string(f[19]), 10, 64)
	return start, err == nil, err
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
