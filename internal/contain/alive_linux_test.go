package contain

// alive: the process exists and is not a zombie (an orphan reparented to a
// PID 1 that never reaps stays a zombie forever).
func alive(pid int) bool {
	f, _ := statFields(pid)
	return f != nil && f[0][0] != 'Z' && f[0][0] != 'X'
}

// otherBoot restamps a start time as if it came from another boot.
func otherBoot(start int64) int64 { return start ^ 1<<tickBits }
