package meta

import (
	"bytes"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/trace"
)

// tracer takes the records of a group's purges, its files' owner and the Txns on its files, nil for none.
type tracer func(trace.Record)

func (t tracer) note(ino uint64, step trace.PurgeStep, a, b, c uint64) {
	if t != nil {
		t(trace.Record{Name: trace.OutPurge, Fields: [trace.MaxFields]uint64{ino, uint64(step), a, b, c}})
	}
}

// SetTrace has the server record the steps of its registry and its purgers to t.
func (sv *Server) SetTrace(t func(trace.Record)) { sv.reg.trace = t }

// SetTrace has the replica record the Txns it applies to t.
func (s *Shard) SetTrace(t func(trace.Record)) { s.trace = t }

func bit(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

// traceTxn records what s.txn, the i-th of the entry of term at index, left of each file it names the
// attributes or the purge entry of, or whose entry a range it removed may have held; one whose check failed left them
// as they were.
func (s *Shard) traceTxn(index uint64, i int, term uint64) {
	if s.trace == nil {
		return
	}
	var k Key
	var of uint64
	if DecodeKey(s.txn.Replay, &k) == nil {
		of = k.Session | k.ID<<32
	}
	told := false
	for j := range s.txn.Ops {
		key := s.txn.Ops[j].Key
		again := func(o Op) bool { return bytes.Equal(o.Key, key) }
		if slices.ContainsFunc(s.txn.Ops[j+1:], again) || DecodeKey(key, &k) != nil || k.Space != SpaceFS || k.Tag != InodeAttr && k.Tag != SlotPurge {
			continue
		}
		var sc ScanResult
		if s.state.Scan(key, after(key), 1, &sc) != nil {
			continue
		}
		var a Attr
		if k.Tag == InodeAttr && len(sc.KVs) > 0 && (DecodeAttr(sc.KVs[0].Value, &a) != nil || a.Mode&ModeType != ModeFile) {
			continue
		}
		if !told {
			told = true
			s.trace.note(0, trace.PurgeTxn, index, uint64(i)|term<<32, of)
		}
		switch {
		case k.Tag == InodeAttr && len(sc.KVs) == 0:
			s.trace.note(k.Inode, trace.PurgeGone, 0, 0, 0)
		case k.Tag == InodeAttr:
			s.trace.note(k.Inode, trace.PurgeSize, a.Size, a.Nlink, uint64(a.Ctime))
			s.trace.note(k.Inode, trace.PurgeAlloc, a.AllocEnd, a.HoleLo, a.HoleHi)
		case len(sc.KVs) == 0:
			s.trace.note(k.ID, trace.PurgeNoEntry, 0, 0, 0)
		default:
			if p, err := DecodePurge(sc.KVs[0].Value); err == nil {
				s.trace.note(k.ID, trace.PurgeEntry, p.Start, p.End, bit(p.Settles))
				s.trace.note(k.ID, trace.PurgeEntryHole, p.HoleLo, p.HoleHi, 0)
			}
		}
	}
	for _, o := range s.txn.Ops {
		if o.Kind == OpDeleteRange && DecodeKey(o.Key, &k) == nil && k.Tag == SlotPurge && !bytes.Equal(after(o.Key), o.End) {
			s.traceRange(o.Key, o.End)
		}
	}
}

// traceRange records that no purge entry is in the range from start up to the end after its last one, unless one is, as
// after a removal whose check failed.
func (s *Shard) traceRange(start, end []byte) {
	var sc ScanResult
	if last := end[:len(end)-1]; bytes.Equal(after(last), end) && len(last) == len(start) && s.state.Scan(start, end, 1, &sc) == nil && len(sc.KVs) == 0 {
		s.trace.note(0, trace.PurgeNoEntries, purgeInode(start), purgeInode(last), 0)
	}
}

// traceRun records the run p took from the lists.
func (sv *Server) traceRun(p *purger) {
	if sv.reg.trace == nil {
		return
	}
	for i := range p.run {
		sv.reg.trace.note(purgeInode(p.run[i].key), trace.PurgeRun, uint64(i), uint64(len(p.run)), p.run[i].work.Start)
	}
}
