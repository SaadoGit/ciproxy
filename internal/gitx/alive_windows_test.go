package gitx

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// helperAlive: pid is a stall helper that has not exited. Windows reuses pids
// quickly, so the image name is checked too.
func helperAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	if ev, err := windows.WaitForSingleObject(h, 0); err != nil || ev != uint32(windows.WAIT_TIMEOUT) {
		return false
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err != nil {
		return true // alive, name unknown: count it, the test must not pass on doubt
	}
	return strings.HasPrefix(filepath.Base(windows.UTF16ToString(buf[:n])), helperComm)
}
