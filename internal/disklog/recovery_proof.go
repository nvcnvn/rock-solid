package disklog

import (
	"encoding/binary"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// keptSlots is a record the log keeps that writes slots, at blocks block to before end of seg, which no kept record names durable yet.
type keptSlots struct {
	lsn             uint64
	seg, block, end uint32
	checked         int
}

// keep notes what a record the log keeps, at a block of seg, proves durable, and what of it a later start has to find proven.
func (r *Recovery) keep(d *DecodedRecord, seg, block uint32) {
	r.keepRebuilt(seg, block)
	r.keptDurable = max(r.keptDurable, d.Record.Durable)
	r.slotted = slices.DeleteFunc(r.slotted, func(k keptSlots) bool { return k.lsn <= r.keptDurable })
	switch {
	case d.rot:
		r.keptRot = max(r.keptRot, d.Record.LSN)
	case d.Layout.SlotBlocks > 0:
		r.slotted = append(r.slotted, keptSlots{lsn: d.Record.LSN, seg: seg, block: block, end: block + uint32(d.Layout.Blocks())})
	}
}

// proven is the newest LSN that the manifest, a record the log keeps or a mark an earlier start left proves durable at the next start too.
func (r *Recovery) proven() uint64 {
	return max(r.keptDurable, r.markDurable, r.manifestPos.LSN)
}

// checkKept reads the slots of the records kept only on the word of a header past the end, as a vouched record is kept with
// its slots unread, and notes the newest with a bad block in keptRot. It reports false while a read is on its way.
func (r *Recovery) checkKept(ctx *core.Context, out *Output) bool {
	for len(r.slotted) > 0 {
		k := &r.slotted[len(r.slotted)-1]
		if k.lsn > max(r.proven(), r.keptRot) && (r.maxDurable >= k.lsn || r.maxKnown >= k.lsn+uint64(r.cfg.CommitDepth)) {
			d, st := r.readRecord(ctx, k.seg, k.block, out)
			if st == readOK {
				h := heldRecord{d: d, checked: k.checked}
				st = r.checkSlots(ctx, &h, out)
				k.checked = h.checked
			}
			if st == readPending || r.phase == recFailed {
				return false
			}
			unread := r.unreadIn(k.seg, k.block, k.end)
			for i := range d.Entries {
				if e := &d.Entries[i]; e.Kind == EntrySlot {
					pos := uint32(e.Slot) * core.BlocksPerChunk
					unread = r.unreadIn(e.Segment, pos, pos+core.BlocksPerChunk) || unread
				}
			}
			if st == readBad || unread {
				r.keptRot = k.lsn
			}
		}
		r.slotted = r.slotted[:len(r.slotted)-1]
	}
	return true
}

// proveKept has a header past the end marked in doubt in place of its erasure when it alone proves durable a record kept with a rotted
// block. Without it the next start takes that record for a torn round in flight, ends the log before it and says nothing of what
// this start replayed or called lost behind it. The LSN a mark names was durable when its header went out, so the log never
// gives it out again, and no start calls one lost that never was; the next start finds the mark and makes no other.
func (r *Recovery) proveKept() {
	if r.keptRot > r.proven() && !r.forgetKept {
		r.markProof(r.keptRot)
	}
}

// unprovenLost is the newest lost LSN that only a header past the end proves durable, 0 for none: recovery
// erases that header, so the next start would find the LSN missing with nothing to prove it, and end the log there.
// The dead header of a later one proves it too (gaveUp).
func (r *Recovery) unprovenLost() (lsn uint64) {
	for _, l := range slices.Backward(r.lost) {
		if r.rotted(l.LSN) {
			break
		}
		if r.proven() < l.LSN {
			return l.LSN
		}
	}
	return 0
}

// markProof has a header past the end that names LSN l durable marked in doubt in place of its erasure, a mark
// the next start keeps (passMark), one that is marked anyway if there is one; it reports false for none. A header that proves l by its
// LSN, commit_depth past, names it too, as a round goes out only once the one commit_depth before it is durable.
func (r *Recovery) markProof(l uint64) bool {
	proves := func(f foundHeader) bool {
		return f.lsn >= r.expected && f.proof != nil && binary.LittleEndian.Uint64(f.proof[recDurable:]) >= l
	}
	if slices.ContainsFunc(r.found, func(f foundHeader) bool { return f.mark != nil && proves(f) }) {
		return true
	}
	i := slices.IndexFunc(r.found, proves)
	if i < 0 {
		return false
	}
	f := &r.found[i]
	r.doubted = append(r.doubted, f.ents...)
	f.mark = f.proof
	return true
}
