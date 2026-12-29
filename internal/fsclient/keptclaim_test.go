package fsclient

import (
	"slices"
	"strings"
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

// An entry of bytes holds the end of the writes also where the committed size covers it, as the spec's does (Ent).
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

// A commit ends the entry before the state is written that no longer calls the handle lost, so a kill between leaves a state
// that says lost and no entry, though nothing was lost. Only a mark tells of a loss (docs/design/kept-buffers.md, "Which entries
// count"): state in, 100 bytes written over committed ones; state out, a handle called lost with no entry, unmarked after a commit and
// marked after a refused flush.
func TestAHandleCalledLostWithNoEntryLostSomethingOnlyIfMarked(t *testing.T) {
	for _, refused := range []bool{false, true} {
		h, a := keptMount(t, 64, 16)
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, pattern(100)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		h.ok(h.write(ino, fh, 0, pattern(100)))
		saved := h.m.Handles(nil)
		h.m.changed = false
		if refused {
			h.held = true
			h.m.Drain(&h.ctx, h.ask(ino), &h.out)
			h.serve()
			h.flushRefused()
			saved = a.told[0]
		} else {
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		}
		if len(a.entries) != 0 || !h.m.changed || len(saved) != 1 || !saved[0].Lost {
			t.Fatalf("refused %t: %d entries are left, a state is to be written: %t, and the last one names %+v", refused, len(a.entries), h.m.changed, saved)
		}
		if marked := saved[0].Untold || saved[0].Unkept; marked != refused {
			t.Errorf("refused %t: a kill before the next state write leaves %+v and no entry", refused, saved)
		}
	}
}

// State in, a file that owes 100 bytes, its lock held, and the session lost; out, what the state written before the entry goes says
// of the file and its locks.
func TestALeftSessionsStateNamesItsLocksAsLeft(t *testing.T) {
	h, a := keptMount(t, 64, 16)
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.write(ino, fh, 0, pattern(100)))
	var locks []Lock
	h.m.cfg.Kept = spy{a, func() { locks = h.m.Locks(nil) }}
	h.m.SetSession(8, &h.out)
	h.serve()
	if !slices.ContainsFunc(locks, func(l Lock) bool { return l.Left }) || slices.ContainsFunc(locks, func(l Lock) bool { return l.Owner != 0 && !l.Left }) {
		t.Errorf("the state names the locks %+v", locks)
	}
}

type spy struct {
	*area
	f func()
}

func (s spy) WriteState() error { s.f(); return s.area.WriteState() }

// A raise of the allocation commits the size written so far, which ends the claim the entry holds before the next write is sent.
func TestARaiseThatCommitsTheSizeEndsItsClaim(t *testing.T) {
	h, a := keptMount(t, 1<<12, 16)
	ino, fh := h.create(meta.RootInode, "f")
	h.m.cfg.WriteBack = 0
	h.ok(h.write(ino, fh, 0, pattern(100)))
	got := a.steps(func() { h.write(ino, fh, core.ChunkSize, pattern(100)) })
	if want := "txn, clear, write [4194304,4194404), entry end 4194404, answer"; !strings.HasSuffix(got, want) {
		t.Errorf("got %s, want it to end %s", got, want)
	}
}

// Another node wrote past what this one owes: the drain that brings the size back ends the claim that size covers.
func TestADrainsReplyEndsAClaimTheSizeCovers(t *testing.T) {
	h, a := keptMount(t, 64, 16)
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(100)))
	b := otherNode(h)
	bfh := b.open(ino).Fh
	b.ok(b.write(ino, bfh, 200, pattern(100)))
	b.ok(b.sync(fuseproto.OpFsync, ino, bfh))
	ask := h.ask(ino)
	ask.Cuts = false
	a.want("the drain", "flush [0,100), entry end 100, free, drained, clear", func() {
		h.m.Drain(&h.ctx, ask, &h.out)
		h.serve()
	})
}

// A file whose handle the kernel let go of while its writes wait for their commit, with no place in the index: the state
// says that nothing keeps them.
func TestAReleasedHandlesFilePastTheIndexIsNamedAsNotKept(t *testing.T) {
	h, _ := keptMount(t, 64, 0)
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(100)))
	h.held = true
	h.ok(h.release(ino, fh))
	if hs := h.m.Handles(nil); len(hs) != 1 || !hs[0].Unheld || !hs[0].Lost || !hs[0].Unkept {
		t.Errorf("the state names %+v", hs)
	}
}

// A file past the index's bound takes the place another file gave back also with a write that changes nothing of what it owes.
func TestAWriteOverItselfTakesAFreedPlace(t *testing.T) {
	h, a := keptMount(t, 64, 1)
	f, fh := h.create(meta.RootInode, "f")
	g, gh := h.create(meta.RootInode, "g")
	h.ok(h.write(f, fh, 0, pattern(100)))
	h.ok(h.write(g, gh, 0, pattern(100)))
	h.ok(h.sync(fuseproto.OpFsync, f, fh))
	a.want("the same write", "entry [0,100) end 100, answer", func() { h.write(g, gh, 0, pattern(100)) })
}

// An append placed past the kernel's own offset is listed first though its file has no lock any more, as when another node
// appended under the lock before this one took it and let it go: a successor would take the kernel's offset. One the state lists
// already, as a predecessor's sent again, costs no state write.
func TestTheStateListsAMovedAppendUnderNoLock(t *testing.T) {
	h, a := keptMount(t, 64, 16)
	ino, fh := h.create(meta.RootInode, "log")
	h.ok(h.write(ino, fh, 0, pattern(100)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	b := otherNode(h)
	bfh := b.open(ino).Fh
	b.ok(b.write(ino, bfh, 100, pattern(8)))
	b.ok(b.sync(fuseproto.OpFsync, ino, bfh))
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false)))
	if len(h.m.Locks(nil)) != 0 {
		t.Fatal("the file has a lock left")
	}
	r := fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: 100, Size: 4, Data: []byte("bbbb"), Flags: openAppend}
	h.m.changed = false
	a.want("an append moved by 8 bytes", "state, entry [108,112) end 112, answer", func() { r.Unique = h.send(r) })
	r.Unique |= fuseproto.UniqueResend
	h.m.changed = true
	a.want("the same sent again", "answer", func() {
		h.m.Request(&h.ctx, h.now, &r, &h.out)
		h.serve()
	})
}

// A release ends whatever its file still claims before the owner hears of the close, so the entry never outlives the file's open.
// Nothing is left by then unless the release dropped the writes, as releaseDropsWrites has it.
func TestAReleaseLeavesNoEntryBehind(t *testing.T) {
	h, a := keptMount(t, 64, 16)
	h.m.plant.releaseDropsWrites = true
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(100)))
	a.want("the release", "flush [0,100), entry end 100, free, clear, closed, answer", func() { h.release(ino, fh) })
}

// A successor that finds its predecessor's session over, and can't write the state that tells of the losses, leaves the entries as they are: the
// next successor drops them, and tells of the loss.
func TestAFailedStateAtADropLeavesTheEntries(t *testing.T) {
	h, a := keptMount(t, 64, 16)
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(16)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 16, pattern(16)))
	st := a.stateNow()
	a.failing = true
	h.takeOver(st, 9)
	if !a.failed {
		t.Fatal("the drop wrote no state")
	}
	if es := a.kept(st); len(es) != 1 {
		t.Fatalf("the state before still counts, and its entries are %+v", es)
	}
	a.failing, a.failed = false, false
	h.takeOver(st, 9)
	h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
}
