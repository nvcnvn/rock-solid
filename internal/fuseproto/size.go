package fuseproto

import (
	"bytes"
	"strconv"
)

const grantXattr = "user.rock-solid.grant."

// GrantXattr is the attribute of the mount's root that a thread reads before it asks for the attributes of ino for the lock's grant that waits
// for drop token, by which the daemon learns the PID its requests carry. No file has it: a daemon that grants answers ENODATA.
func GrantXattr(ino, token uint64) string {
	return grantXattr + strconv.FormatUint(ino, 16) + "." + strconv.FormatUint(token, 16)
}

// GrantOf is the inode and the token GrantXattr's name carries, false for another name.
func GrantOf(name []byte) (ino, token uint64, ok bool) {
	s, ok := bytes.CutPrefix(name, []byte(grantXattr))
	a, b, dot := bytes.Cut(s, []byte("."))
	ino, err := strconv.ParseUint(string(a), 16, 64)
	token, err2 := strconv.ParseUint(string(b), 16, 64)
	return ino, token, ok && dot && err == nil && err2 == nil
}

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
