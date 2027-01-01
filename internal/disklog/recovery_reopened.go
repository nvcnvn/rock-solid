package disklog

// doubtReopened puts in doubt each record the log ends before in a slot segment opened again for records whose segment header is damaged
// (segInfo.damaged), and each record dropped after one: all may have been acknowledged. It returns the LSN of one that holds more than
// chunk writes, which no doubt covers, 0 for none.
func (r *Recovery) doubtReopened() uint64 {
	first := uint64(0)
	for _, f := range r.found {
		if info := &r.segs[f.segment]; info.state == segSlot && info.damaged && f.lsn > r.durable && (first == 0 || f.lsn < first) {
			first = f.lsn
		}
	}
	if first == 0 {
		return 0
	}
	for i := range r.found {
		f := &r.found[i]
		if f.lsn < first {
			continue
		}
		raw := f.mark
		if raw == nil {
			raw = f.proof
		}
		if raw == nil {
			return f.lsn
		}
		b := (&RecordHeader{raw: raw}).marked(recordMagic)
		h, err := DecodeHeader(b, placeOf(b), r.sb.SegmentBlocks-f.block, nil)
		if err != nil || len(appendDoubt(nil, h.Entries)) != len(h.Entries) {
			return f.lsn
		}
		if f.mark == nil || f.headerless {
			r.doubted = append(r.doubted, h.Entries...)
			f.mark, f.headerless = h.marked(doubtMagic), false
		}
	}
	return 0
}
