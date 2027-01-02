package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A file past the index's bound that got a place before a state could say so lost nothing: state in, a full index and a file with
// writes in none, as the last state says; events, the other file's fsync and one more write, whose entry holds both, and a crash
// before the next state; state out, both writes, and no loss told.
func TestAFileThatGotAPlaceAfterTheLastStateLostNothing(t *testing.T) {
	cfg := keptConfig(t)
	cfg.Kept = newArea(t, 16<<20, 1)
	h := newMount(t, cfg)
	f, fh := h.create(meta.RootInode, "f")
	g, gh := h.create(meta.RootInode, "g")
	h.ok(h.write(f, fh, 0, pattern(100)))
	h.ok(h.write(g, gh, 0, pattern(100)))
	st := h.m.cfg.Kept.(*area).stateNow()
	h.ok(h.sync(fuseproto.OpFsync, f, fh))
	h.ok(h.write(g, gh, 100, pattern(50)))
	h.takeOver(st, st.session)
	h.ok(h.sync(fuseproto.OpFsync, g, gh))
	if a := h.attr(g); a.Size != 150 || !bytes.Equal(h.data[g][:150], append(pattern(100), pattern(50)...)) {
		t.Errorf("the file is %d bytes", a.Size)
	}
}

// A file past the index's bound whose last handle is being released as its daemon dies lost its writes, which the log names, as nobody
// has it open to be told: state in, that handle and one write; state out, the loss counted and the next open's fsync failed.
func TestAReleasedFilePastTheIndexIsNotLostInSilence(t *testing.T) {
	cfg := keptConfig(t)
	cfg.Kept = newArea(t, 16<<20, 1)
	h := newMount(t, cfg)
	f, fh := h.create(meta.RootInode, "f")
	g, gh := h.create(meta.RootInode, "g")
	h.ok(h.write(f, fh, 0, pattern(100)))
	h.ok(h.write(g, gh, 0, pattern(100)))
	h.held = true
	h.release(g, gh)
	st := h.m.cfg.Kept.(*area).stateNow()
	h.held = false
	h.takeOver(st, st.session)
	h.wantLost(g)
	h.errno(h.sync(fuseproto.OpFsync, g, h.openAs(g, rdwr).Fh), EIO)
}

// A handle of a session the mount left keeps no chunk of its file from being freed, so an entry of a file only such a one is open on is
// dropped and told, as one of a file no handle names.
func TestAFencedHandleKeepsNoBuffer(t *testing.T) {
	h := newMount(t, keptConfig(t))
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("synced")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 3, []byte("kept write")))
	st := h.m.cfg.Kept.(*area).stateNow()
	for i := range st.handles {
		st.handles[i].Fenced = true
	}
	h.takeOver(st, st.session)
	h.wantDropped("a fenced handle", ino, []byte("synced"))
}

// A mount whose state lists no handle at all, only an entry, still drops and tells of what the entry holds.
func TestAMountWithNoHandleDropsWhatWasKept(t *testing.T) {
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	a := newArea(t, 16<<20, 16)
	g := NewMount(Config{Volume: vol, Mount: 1, SlotLimit: 1 << 20, Kept: a}, 1)
	a.machine = func() *Machine { return g.m }
	buf, err := a.Alloc(4096)
	if err != nil {
		t.Fatal(err)
	}
	g.Resume(7, 9, fuseproto.Params{}, nil, nil, 0)
	g.ResumeKept(1, []Entry{{Index: 1, Ino: 5, End: 100, Ctime: 1, Spans: [KeptSpans]Span{{Buf: buf, Size: 4096, Hi: 100}}}})
	grants := &meta.GrantClient{}
	g.SetGrants(grants, 1<<20)
	g.SetSession(ctx, 7, meta.SessionLease, &MountOutput{})
	if _, n, _ := grants.Granted(1); n != 0 || len(g.Unreported(nil)) != 1 || len(g.Losses(nil)) != 1 {
		t.Errorf("%d blocks count as buffered, the state's losses are %+v; did %v", n, g.Unreported(nil), a.log)
	}
}

// The log names a dropped buffer's file once, and only if no process has it open to hear of the loss: state in, a kept write of a file that
// is open, or whose release the daemon had begun; the session ends, or the area can't give the bytes.
func TestADroppedBufferIsLoggedOnceWhereNobodyHearsOfIt(t *testing.T) {
	for _, ended := range []bool{false, true} {
		for _, unheld := range []bool{false, true} {
			h := newMount(t, keptConfig(t))
			a := h.m.cfg.Kept.(*area)
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, []byte("synced")))
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			h.ok(h.write(ino, fh, 3, []byte("kept write")))
			st := a.stateNow()
			st.handles[0].Unheld = unheld
			session := st.session
			if ended {
				session = 9
			} else {
				e := a.entries[h.m.nodes[ino].entry.Index]
				a.BufPool.Free(e.Spans[0].Buf)
				a.entries[e.Index] = Entry{Index: e.Index, Ino: ino}
			}
			h.takeOver(st, session)
			want := 0
			if unheld {
				want = 1
			}
			if len(h.m.losses) != want {
				t.Errorf("ended %t, being released %t: the log names %+v, want %d", ended, unheld, h.m.losses, want)
			}
		}
	}
}

// While a handle is still to be told of an older loss, a file opened again is read around the page cache, by a successor that goes on
// with a kept write of it as by the daemon before: the pages that handle's reads left there may be from before the loss.
func TestAnOpenBesideAnUntoldHandleIsDirectAfterACrashToo(t *testing.T) {
	for _, crash := range []bool{false, true} {
		h := newMount(t, keptConfig(t))
		ino, a := h.create(meta.RootInode, "f")
		b := h.openAs(ino, rdwr).Fh
		h.ok(h.write(ino, a, 0, pattern(64)))
		h.held = true
		u := h.sync(fuseproto.OpFsync, ino, b)
		h.held = false
		h.flushRefused()
		h.errno(u, ENOSPC)
		h.ok(h.write(ino, b, 0, pattern(64)))
		if crash {
			h.keptSuccessor(true)
		}
		if o := h.openAs(ino, rdwr); o.Flags&fuseproto.OpenDirectIO == 0 {
			t.Errorf("crash %t: the open answers flags %#x, not direct", crash, o.Flags)
		}
	}
}

// A handle that turns O_DIRECT after its open (fcntl) is so in the state written before its first direct WRITE's answer.
func TestAHandleThatTurnsDirectIsSoInTheNextState(t *testing.T) {
	h := newMount(t, keptConfig(t))
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, core.BlockSize)))
	h.m.changed = false
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: core.BlockSize, Data: make([]byte, core.BlockSize), Flags: openDirect}))
	if hs := h.m.Handles(nil); !h.m.changed || !hs[0].ODirect {
		t.Errorf("changed %t, the handle %+v", h.m.changed, hs[0])
	}
}
