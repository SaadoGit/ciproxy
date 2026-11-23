package gitx

import (
	"bytes"
	"os"
	"strconv"
)

// processAlive: the process exists and is not a zombie (an orphan reparented
// to a PID 1 that never reaps, as in a container without an init, stays a
// zombie forever).
func processAlive(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	i := bytes.LastIndexByte(b, ')')
	if i < 0 || i+2 >= len(b) {
		return false
	}
	state := b[i+2]
	return state != 'Z' && state != 'X'
}
