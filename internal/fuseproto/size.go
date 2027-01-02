package fuseproto

// SizeTaken tells when the kernel holds the size a daemon answered its attribute requests with, or one a write of its own node
// has moved on since. The kernel discards an answer once a write of the file ended after the request left, or while one past the
// size runs, and keeps the size it had. The zero value is a file not asked about yet.
type SizeTaken struct {
	passed uint64
	some   bool
}

// Answered takes an attribute request's answer and the size the kernel held before the request and after it, and reports whether
// the kernel's size is good. Beside a process that keeps writing at the end no answer may ever be taken. The kernel's size
// then passes each one answered, from below; a size left by another node stays short of it, or above, but where that process
// appends with no lock: its writes start at the old size and move that on.
func (s *SizeTaken) Answered(before, answer, after uint64) bool {
	if before <= answer && (!s.some || answer < s.passed) {
		s.passed, s.some = answer, true
	}
	return after == answer || s.some && after >= s.passed
}
