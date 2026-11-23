//go:build !windows

package contain

import "testing"

func TestContain_AssignFailureFailsClosed(t *testing.T) {
	t.Skip("Windows only: Job Object assignment does not exist on this OS (Unix containment is Setpgid in the fork)")
}

// delayContainment: Unix joins the group inside the fork; there is no
// window to widen.
func delayContainment(*testing.T) {}
