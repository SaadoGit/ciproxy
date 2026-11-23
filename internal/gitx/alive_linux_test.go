package gitx

import (
	"bytes"
	"os"
	"strconv"
)

// helperAlive: pid is a live stall helper, not a zombie (an orphan reparented
// to a PID 1 that never reaps, as in a container without an init, stays a
// zombie forever). The name check keeps a reused pid from passing for it.
func helperAlive(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	open, i := bytes.IndexByte(b, '('), bytes.LastIndexByte(b, ')')
	if open < 0 || i < open || i+2 >= len(b) {
		return false
	}
	state := b[i+2]
	return state != 'Z' && state != 'X' && bytes.HasPrefix(b[open+1:i], []byte(helperComm))
}
