package disklog

import "fmt"

// OpenState is what an unopened log would open into.
func OpenState(l *Log) string {
	seg, ok := l.firstFree()
	n := 0
	for w, set := range l.look.left {
		for b := range 64 {
			if set>>b&1 != 0 {
				n++
				_ = w
			}
		}
	}
	s := fmt.Sprintf("opened %v want %v seen-free %d,%v left %d free %d reserve %d unnamed %v", l.opened, l.look.want, seg, ok, n, l.freeCount(), l.reserve, l.unnamed)
	for i := range l.lanes {
		s += fmt.Sprintf(" [%d:%d+%d]", i, l.lanes[i].asm.segment, l.lanes[i].asm.next)
	}
	return s
}

// LooksLeft is how many segments still need a second look.
func LooksLeft(l *Log) (n int) {
	for _, set := range l.look.left {
		for ; set != 0; set &= set - 1 {
			n++
		}
	}
	return n
}

// ForceOpenState gives a log not begun yet a state it could open into: lanes full, some blank segments seen (a stale header), a reserve, no header naming the manifest.
func ForceOpenState(l *Log, full uint32, seen uint64, reserve int, unnamed bool) {
	for i := range l.lanes {
		if full>>i&1 != 0 && l.lanes[i].asm.segment != 0 {
			l.lanes[i].asm.next = l.sb.SegmentBlocks
		}
	}
	if l.look.left != nil {
		l.look.left[0] &^= seen
		if LooksLeft(l) == 0 {
			l.look.left = nil
		}
	}
	if reserve >= 0 {
		l.reserve = uint32(reserve)
		l.relend()
	}
	l.unnamed = l.unnamed || unnamed && !l.manifest.IsNone()
}
