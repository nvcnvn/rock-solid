package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// ask is the owner's ask to drain ino as it begins now, for the purge entry pending, or that of a
// truncate whose purge ran.
func (h *mount) ask(ino uint64) *meta.DrainAsk {
	h.t.Helper()
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	a := &meta.DrainAsk{Term: 1, ID: 1, Volume: vol, Inode: ino, Ctime: h.attr(ino).Ctime, Cuts: true}
	for _, kv := range h.scanNow(Read{Start: key, End: append(key, 0), Limit: 1}) {
		p, err := meta.DecodePurge(kv.Value)
		if err != nil {
			h.t.Fatal(err)
		}
		a.Cuts = !p.Settles
	}
	return a
}

// writtenPast is a file of 4096 bytes that h writes 4096 more of, uncommitted, and another node has open.
func writtenPast(t *testing.T) (h, other *mount, ino, fh uint64) {
	h = newMount(t, Config{})
	ino, fh = h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(4096)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 4096, pattern(4096)))
	other = otherNode(h)
	other.entry(other.lookup(meta.RootInode, "f"))
	other.open(ino)
	return h, other, ino, fh
}

// drainLosing has h take a and send its answer, whose reply comes only once the purge ran when lost.
func (h *mount) drainLosing(a *meta.DrainAsk, lost bool) {
	h.t.Helper()
	h.held, h.reads = true, nil
	h.m.Drain(&h.ctx, a, &h.out)
	h.serve()
	if len(h.reads) != 1 || h.reads[0].Reg != meta.RegDrained {
		h.t.Fatalf("the mount sent %+v for a drain", h.reads)
	}
	rd := h.reads[0]
	h.reads, h.held = nil, false
	if !lost {
		h.answerRead(rd)
	}
	clear(h.data[a.Inode][min(h.attr(a.Inode).Size, uint64(len(h.data[a.Inode]))):])
	h.purgeEnds(a.Inode)
	if lost {
		h.answerRead(rd)
	}
	h.serve()
}

// A node wrote past the size another node then truncated the file to. The owner counts the node's
// drain answer, but its reply is lost with their connection, and the router sends the read again once
// the purge ran. The write came before the truncate, so the node's next fsync leaves the size be. Planted
// (replyCuts), the node goes by the purge entry the reply shows, and grows the file again.
func TestATruncateHoldsThoughTheReplyToADrainAnswerIsLost(t *testing.T) {
	for _, c := range []struct {
		name  string
		lost  bool
		plant bool
		size  uint64
	}{
		{"heard", false, false, 1024},
		{"lost", true, false, 1024},
		{"lost, planted", true, true, 8192},
	} {
		h, other, ino, fh := writtenPast(t)
		h.m.plant.replyCuts = c.plant
		other.resize(ino, 1024)
		h.drainLosing(h.ask(ino), c.lost)
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		if a := h.attr(ino); a.Size != c.size {
			t.Errorf("%s: the file is %d bytes long after truncate(1024) and an fsync of a write before it, want %d", c.name, a.Size, c.size)
		}
	}
}

// A truncate's ctime is past every one the file had, whatever the truncating node's clock says, as a
// drain cuts by it. Planted (clockCtime), it is the clock's alone, and a write before the truncate
// grows the file again.
func TestATruncateCutsEarlierWritesWhateverItsClockSays(t *testing.T) {
	for _, plant := range []bool{false, true} {
		for _, c := range []struct {
			name  string
			clock int64
			mtime int64
		}{
			{"in the tick of the last change", 0, 0},
			{"on a clock that stepped back", -1000, 0},
			{"after an mtime set in the future", 0, 1e12},
		} {
			h := newMount(t, Config{})
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, pattern(4096)))
			if c.mtime != 0 {
				h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMtime, Mtime: uint64(c.mtime) / 1e9}}))
			}
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}}))
			h.ok(h.write(ino, fh, 4096, pattern(4096)))
			before := h.attr(ino)

			other := otherNode(h)
			other.m.plant.clockCtime = plant
			other.entry(other.lookup(meta.RootInode, "f"))
			other.open(ino)
			if c.mtime == 0 {
				other.now = before.Ctime + c.clock - 1 // Each request moves the clock by 1.
			}
			other.resize(ino, 1024)
			h.drainLosing(h.ask(ino), true)
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			if a := h.attr(ino); (a.Size != 1024) != plant {
				t.Errorf("planted %v, a truncate %s: the file is %d bytes long after an fsync of a write before it", plant, c.name, a.Size)
			}
		}
	}
}

// An ask that first reaches a node after it closed the file, the purge ran without its answer, and it
// opened the file again and wrote, cuts nothing: the write is acknowledged and came after the
// truncate. Planted (lateAskCuts), it cuts the write.
func TestAnAskOfADrainThatEndedCutsNoWriteSince(t *testing.T) {
	for _, plant := range []bool{false, true} {
		h, other, ino, fh := writtenPast(t)
		h.m.plant.lateAskCuts = plant
		h.ok(h.sync(fuseproto.OpFsync, ino, fh)) // A close with a write to commit waits for the purge.
		other.resize(ino, 1024)
		late := h.ask(ino)
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
		clear(h.data[ino][1024:])
		h.purgeEnds(ino)
		fh = h.open(ino).Fh
		h.ok(h.write(ino, fh, 1024, pattern(1024)))
		h.m.Drain(&h.ctx, late, &h.out)
		h.serve()
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		if a := h.attr(ino); (a.Size != 2048) != plant {
			t.Errorf("planted %v: the file is %d bytes long after an fsync of a write to 2048 since the truncate", plant, a.Size)
		}
	}
}
