//go:build linux || darwin

package sysload

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// diskFree is the space available to unprivileged users (f_bavail) on the
// volume holding dir.
func diskFree(dir string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, fmt.Errorf("sysload: statfs %s: %w", dir, err)
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}
