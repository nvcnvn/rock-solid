package disklog

// Strays is what a log just recovered holds against itself, for inspect: each lane, with its
// segment, whose open segment the free bitmap marks free, as issue #76 left one; and each free
// segment whose first block, as block0 reads it, still decodes as this log's header for it at the
// loaded manifest's NextSeq or more, which the next recovery would take for a used segment.
func (l *Log) Strays(block0 func(segment uint32) []byte) (lanes [][2]uint32, segments []uint32) {
	free := func(s uint32) bool { return l.free[s/64]&(1<<(s%64)) != 0 }
	for i := range l.lanes {
		if s := l.lanes[i].asm.segment; s != 0 && free(s) {
			lanes = append(lanes, [2]uint32{uint32(i), s})
		}
	}
	for s := uint32(1); s < l.sb.SegmentCount; s++ {
		if !free(s) {
			continue
		}
		if h, err := DecodeSegmentHeader(block0(s)); err == nil && h.LogID == l.sb.LogID && h.Index == s && h.Seq >= l.recoveredSeq {
			segments = append(segments, s)
		}
	}
	return lanes, segments
}
