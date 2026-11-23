package contain

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// alive: the process exists and has not exited.
func alive(pid int) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	ev, err := windows.WaitForSingleObject(h, 0)
	return err == nil && ev == uint32(windows.WAIT_TIMEOUT)
}

func TestContain_AssignFailureFailsClosed(t *testing.T) {
	old := assignProcess
	assignProcess = func(windows.Handle, windows.Handle) error { return errors.New("forced assignment failure") }
	t.Cleanup(func() { assignProcess = old })

	marker := filepath.Join(t.TempDir(), "marker")
	c := helperCmd(t, "marker", "HELPER_FILE="+marker)
	var pid int
	c.Journal = func(e Entry) error { pid = e.PGID; return nil }
	p, err := Start(c)
	if err == nil {
		_, _ = p.Wait()
		t.Fatal("Start succeeded although the Job Object assignment failed")
	}
	if pid != 0 {
		t.Fatalf("journaled pid %d: the process was recorded as contained", pid)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the process ran although it was never contained")
	}
}
