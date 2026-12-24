package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A program that lost its writes writes them again: state in, a write sent through past the size, its session left, the file opened anew;
// state out, the same write's entry, set before its answer as the first one's was. A successor would else find no claim on the
// size, and no mark that there was one, though the write was answered.
func TestAWriteMadeAgainAfterALossHasItsEntry(t *testing.T) {
	h, a := keptMount(t, 64, 16)
	ino, fh := h.create(meta.RootInode, "f")
	h.m.cfg.WriteBack = 0
	const want = "write [0,100), entry end 100, answer"
	a.want("the first write", want, func() { h.write(ino, fh, 0, pattern(100)) })
	h.m.SetSession(8, &h.out)
	h.serve()
	fh = h.open(ino).Fh
	a.want("the same write under the next session", want, func() { h.write(ino, fh, 0, pattern(100)) })
}

// A drain that cuts answers, and its reply finds the file gone: state in, 100 bytes written and no commit; state out, an
// entry that says what the machine still claims.
func TestADrainRefusedLeavesTheEntryAsTheMachinesClaim(t *testing.T) {
	h, a := keptMount(t, 64, 16)
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(100)))
	ask := h.ask(ino)
	ask.Cuts, ask.Ctime = true, h.m.nodes[ino].wctime+1
	h.free(ino)
	h.m.Drain(&h.ctx, ask, &h.out)
	h.serve()
	n := h.m.nodes[ino]
	if e := a.entries[n.entry.Index]; uncommitted(n) != (e.End != 0) {
		t.Errorf("after the refused drain the machine owes %t up to %d, its entry is %+v", uncommitted(n), n.written, e)
	}
}

// The spec's entry (Ent) holds the end of the writes whenever it holds bytes; the code's leaves out one inside the
// committed size.
func TestAnEntryOfBytesHoldsTheirEnd(t *testing.T) {
	h, a := keptMount(t, 64, 16)
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(200)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 0, pattern(50)))
	if e := a.entries[h.m.nodes[ino].entry.Index]; e.Buf == core.NoBuf || e.End != 50 {
		t.Errorf("the entry of [0, 50) has end %d", e.End)
	}
}

// A commit ends the entry before the state is written that no longer calls the handle lost: a kill between leaves a state
// that says lost and no entry, though nothing was lost.
func TestTheStateBesideAnEndedEntryCallsNothingLost(t *testing.T) {
	h, a := keptMount(t, 64, 16)
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(100)))
	saved := h.m.Handles(nil) // the state as the pass of the write left it
	h.m.changed = false
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	if len(a.entries) != 0 || !h.m.changed {
		t.Fatal("the fsync left an entry, or a state that is current")
	}
	if slices.ContainsFunc(saved, func(d Handle) bool { return d.Lost && !d.Untold && !d.Unkept }) {
		t.Errorf("a kill before the next state write leaves %+v and no entry", saved)
	}
}
