package fsclient

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// wantDropped checks that the writes kept for file ino of h went nowhere and that the node is told: nothing of them is in
// the store, which holds want, nor in the area or the counts of what is buffered; and whoever opens the file reads it only
// once an fsync has reported the loss.
func (h *mount) wantDropped(name string, ino uint64, want []byte) {
	h.t.Helper()
	a := h.m.cfg.Kept.(*area)
	if got := h.data[ino][:h.attr(ino).Size]; !bytes.Equal(got, want) {
		h.t.Fatalf("%s: the store holds %q, want %q", name, got, want)
	}
	if _, buffered, _ := h.m.cfg.Grants.Granted(0); len(a.entries) != 0 || buffered != 0 || h.m.wbBytes != 0 {
		h.t.Fatalf("%s: entries %+v, and %d blocks and %d bytes count as buffered", name, a.entries, buffered, h.m.wbBytes)
	}
	fh := h.openAs(ino, rdwr).Fh
	if e := h.readErrno(ino, fh); e != EIO {
		h.t.Fatalf("%s: a read answered %d before the loss was reported", name, e)
	}
	h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	if got := h.read(ino, fh, 0, 100); !bytes.Equal(got, want) {
		h.t.Fatalf("%s: then the file reads %q, want %q", name, got, want)
	}
}

// Once the session ended its files' locks and opens are free, and another node may have written: what was buffered under it
// is dropped and told, never flushed. State in, a write kept over a synced file and past its end, and the session's end, after
// which another node wrote the file; events, the daemon's successor comes under a new session, or the daemon itself takes one, with a crash
// at each step and a next successor; state out, the other node's bytes, the old handle failed, and the loss reported once. No
// state that names the new session leaves an entry that counts: planted leftKeepsGeneration, one does.
func TestAKeptBufferOfAnEndedSessionIsDroppedAndTold(t *testing.T) {
	const others = "theirs, longer than what was kept"
	for _, under := range []bool{false, true} {
		for _, planted := range []bool{false, true} {
			caught, points := 0, 0
			for k := 0; ; k++ {
				name := fmt.Sprintf("the session ends under the daemon %t, crash %d", under, k)
				h := newMount(t, keptConfig(t))
				h.m.plant.leftKeepsGeneration = planted
				a := h.m.cfg.Kept.(*area)
				ino, fh := h.create(meta.RootInode, "f")
				h.ok(h.write(ino, fh, 0, []byte("synced")))
				h.ok(h.sync(fuseproto.OpFsync, ino, fh))
				h.ok(h.write(ino, fh, 3, []byte("kept write")))
				h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("g"), Mode: uint32(meta.ModeFile | 0o644), Flags: 2}))
				other := otherNode(h)
				ofh := other.open(ino).Fh
				other.ok(other.write(ino, ofh, 0, []byte(others)))
				other.ok(other.sync(fuseproto.OpFsync, ino, ofh))
				c := crashAt(h, k)
				step := func() { h.takeOver(a.state, 9) }
				if under {
					step = func() { h.m.SetSession(9, &h.out); h.serve() }
				}
				for !c.lives(step) {
					if a.state.session == 9 && len(a.kept(a.state)) != 0 {
						caught++
					}
					step = func() { h.takeOver(a.state, 9) }
				}
				last := len(c.at) > 0
				c.at = nil
				if !planted {
					if a.state.session != 9 || a.state.gen == 0 {
						t.Fatalf("%s: the state names session %d, generation %d", name, a.state.session, a.state.gen)
					}
					h.errno(h.sync(fuseproto.OpFlush, ino, fh), EIO)
					h.wantDropped(name, ino, []byte(others))
				}
				if last {
					points = k
					break
				}
			}
			if points < 4 || (caught > 0) != planted {
				t.Errorf("under the daemon %t, planted %t: %d of %d crashes left an entry of the old session that counts under the new", under, planted, caught, points)
			}
		}
	}
}

// Under the session it was written in, a kept buffer is still dropped and told if the state lists no handle of its file, as nothing then
// keeps the file's chunks from being freed; so is one whose bytes the area no longer has, which its handle hears of. State in, two files with kept
// writes, the handle of the first in no state and the bytes of the second gone, and a third; state out, the first two
// as last synced, the third as written.
func TestAKeptBufferOfAFileNobodyHasOpenIsDropped(t *testing.T) {
	h := newMount(t, keptConfig(t))
	a := h.m.cfg.Kept.(*area)
	var inos, fhs [3]uint64
	for i := range inos {
		inos[i], fhs[i] = h.create(meta.RootInode, fmt.Sprint("f", i))
		h.ok(h.write(inos[i], fhs[i], 0, []byte("synced")))
		h.ok(h.sync(fuseproto.OpFsync, inos[i], fhs[i]))
		h.ok(h.write(inos[i], fhs[i], 3, []byte("kept write")))
	}
	a.current()
	a.state = a.stateNow()
	st := *a.state
	st.handles = slices.DeleteFunc(st.handles, func(x Handle) bool { return x.Ino == inos[0] })
	e := a.entries[h.m.nodes[inos[1]].entry.Index]
	a.BufPool.Free(e.Spans[0].Buf)
	a.entries[e.Index] = Entry{Index: e.Index, Ino: e.Ino}
	h.takeOver(&st, st.session)
	if a.state.gen != st.gen {
		t.Errorf("the state names generation %d, though the session goes on, not %d", a.state.gen, st.gen)
	}
	if ls := h.m.losses; len(ls) != 1 || ls[0] != (Loss{Ino: inos[0], Errno: EIO}) {
		t.Errorf("the losses nobody has a handle to hear of are %+v", ls)
	}
	h.errno(h.sync(fuseproto.OpFsync, inos[1], fhs[1]), EIO)
	h.ok(h.sync(fuseproto.OpFsync, inos[2], fhs[2]))
	if got := h.data[inos[2]]; string(got) != "synkept write" {
		t.Errorf("the third file holds %q", got)
	}
	for _, x := range a.entries {
		if x.Holds() {
			t.Errorf("entry %+v stays", x)
		}
	}
	h.wantDropped("no handle", inos[0], []byte("synced"))
	if got := h.data[inos[1]]; string(got) != "synced" {
		t.Errorf("the second file holds %q", got)
	}
}

// A mount whose predecessor's session ended writes one state before it touches what was kept: it names the new session, a new
// generation, the loss, the old handle as fenced and the old lock as left; only then do the entry and its buffer go.
func TestAMountOfAnEndedSessionTellsOfItAllInOneState(t *testing.T) {
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	a := newArea(t, 16<<20, 16)
	g := NewMount(Config{Volume: vol, Mount: 1, SlotLimit: 1 << 20, Kept: a}, 1)
	a.machine = func() *Machine { return g.m }
	a.state, a.gen = &keptState{gen: 40, session: 7}, 40
	buf, err := a.Alloc(4096)
	if err != nil {
		t.Fatal(err)
	}
	g.Resume(7, 9, fuseproto.Params{}, []Handle{{Fh: 1, Ino: 5, Lost: true}}, []Lock{{Ino: 5, Owner: 1, Fh: 1, End: wholeFile, Mode: meta.LockExclusive}}, 0)
	g.ResumeKept(1, []Entry{{Index: 1, Ino: 5, End: 100, Ctime: 1, Spans: [KeptSpans]Span{{Buf: buf, Size: 4096, Hi: 100}}}})
	grants := &meta.GrantClient{}
	g.SetGrants(grants, 1<<20)
	g.SetSession(ctx, 8, meta.SessionLease, &MountOutput{})
	if want := []string{"state", "clear", "free"}; !slices.Equal(a.log, want) {
		t.Errorf("the mount did %v, want %v", a.log, want)
	}
	st := a.state
	if st.session != 8 || st.gen != 41 || !slices.Equal(st.unreported, []Unreported{{Ino: 5}}) || len(st.handles) != 1 || !st.handles[0].Fenced || len(st.locks) != 1 || !st.locks[0].Left {
		t.Errorf("the one state is %+v", *st)
	}
	if _, n, _ := grants.Granted(1); n != 0 {
		t.Errorf("%d blocks still count as buffered", n)
	}
}
