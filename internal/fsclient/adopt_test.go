package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// The machine lists each file handle the kernel holds, a directory's not, with whether the file
// has writes no commit carried, until the reply to its RELEASE: a successor that took a list
// without it would never deregister a file whose release the predecessor sent but did not answer.
func TestAMachinesHandlesNameEachOpenFileAndItsUncommittedWrites(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpendir, NodeID: meta.RootInode}))
	want := func(changed bool, hs ...Handle) {
		t.Helper()
		if got := h.m.Handles(nil); !slices.Equal(got, hs) {
			t.Fatalf("handles %+v, want %+v", got, hs)
		}
		if c := h.m.changed; c != changed {
			t.Fatalf("changed %v, want %v", c, changed)
		}
		h.m.changed = false
	}
	want(true, Handle{Fh: fh, Ino: ino})
	h.ok(h.write(ino, fh, 0, []byte("unflushed")))
	want(true, Handle{Fh: fh, Ino: ino, Lost: true})
	h.ok(h.write(ino, fh, 9, []byte("more")))
	want(false, Handle{Fh: fh, Ino: ino, Lost: true})
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	want(true, Handle{Fh: fh, Ino: ino})
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})
	h.m.changed = false
	want(false, Handle{Fh: fh, Ino: ino})
	h.held = false
	for _, rd := range h.reads {
		h.answerRead(rd)
	}
	h.serve()
	want(true)
}

// A successor's machine takes its predecessor's handles: the owner's re-registration names their
// files, a handle whose file had writes no commit carried fails its next WRITE, FLUSH or FSYNC
// with EIO, once, and the last RELEASE deregisters the file.
func TestAnAdoptedHandleIsReregisteredFailsOnceIfItLostWritesAndIsReleased(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.regs = nil
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt([]Handle{{Fh: fh, Ino: ino, Lost: true}, {Fh: fh + 1, Ino: ino}})
	if got := h.m.Reclaim(nil); !slices.Equal(got, []uint64{ino}) {
		t.Fatalf("re-registers %v, want %d", got, ino)
	}
	h.errno(h.write(ino, fh, 0, []byte("x")), EIO)
	if got := h.m.Handles(nil); !slices.Equal(got, []Handle{{Fh: fh, Ino: ino}, {Fh: fh + 1, Ino: ino}}) {
		t.Fatalf("after the EIO the handles are %+v", got)
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh + 1}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.wantRegs()
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh + 1}))
	h.wantRegs(meta.RegRelease)
}

// A resumed mount takes the handles its predecessor listed, and once settled re-registers their
// files when a new owner asks.
func TestAResumedMountReregistersItsPredecessorsOpensOnceSettled(t *testing.T) {
	ctx, g, out, _ := resumedMount(t, plants{}, Handle{Fh: 3, Ino: 6})
	g.Settled()
	g.SetSession(ctx, 7, meta.SessionLease, out)
	var m core.Msg
	if err := meta.EncodeReclaim(ctx.Pool, runGroup, 7, 2, &m); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	g.OnEvent(ctx, &core.Event{Kind: core.EvNetRecv, Msg: m}, out)
	attr, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: 6, Tag: meta.InodeAttr})
	if err != nil {
		t.Fatal(err)
	}
	var rd meta.Read
	for _, a := range out.Actions {
		if a.Kind == core.ActNetSend && meta.DecodeRead(ctx.Pool, &a.Msg, &rd) == nil && rd.Reg == meta.RegReopen && string(rd.Start) == string(attr) {
			return
		}
	}
	t.Fatalf("no re-registration of inode 6 in %+v", out.Actions)
}

// A READ through an adopted handle of a file the successor has not looked up reads the file's
// data, not an end of file: the kernel sends no LOOKUP before reading an open file, and cuts its
// size at a short answer.
func TestAReadThroughAnAdoptedHandleReadsTheFilesData(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("hello")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt([]Handle{{Fh: fh, Ino: ino}})
	if got := h.read(ino, fh, 0, 5); string(got) != "hello" {
		t.Fatalf("a READ through the adopted handle answered %q, want %q", got, "hello")
	}
}

// Every handle a reply gives the kernel is in the state the daemon wrote before that reply, as
// the daemon does it: Handles when HandlesChanged, then Flush. A CREATE that opens an existing
// file is answered once Flush hands it its opener's credentials.
func TestAHandleACreateGivesOnItsOpenersCredentialsIsListedBeforeItsReply(t *testing.T) {
	h := newMount(t, Config{})
	other := *h
	other.m, other.out, other.replies = New(Config{Volume: vol, Session: 8, Mount: 1, SlotLimit: 1 << 20}), Output{}, nil
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("p"), Mode: uint32(meta.ModeFile | 0o644)}))
	h.keepOpeners = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("p"), Mode: uint32(meta.ModeFile | 0o644), PID: 1})
	if len(h.openers) != 1 {
		t.Fatalf("the CREATE asked for %d openers", len(h.openers))
	}
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	g.m = h.m
	out := &MountOutput{Openers: h.openers}
	var listed []Handle
	if g.HandlesChanged() {
		listed = g.Handles(nil)
	}
	n := 0
	g.Flush(&h.ctx, out, func(uint32) *Creds { return &Creds{} }, func(frame []byte) {
		_, body, err := fuseproto.DecodeReply(frame)
		if err != nil || len(body) < 128 {
			t.Fatalf("reply %x, %v", frame, err)
		}
		o, err := fuseproto.DecodeOpen(body[128:])
		if err != nil {
			t.Fatal(err)
		}
		n++
		if !slices.ContainsFunc(listed, func(l Handle) bool { return l.Fh == o.Fh }) {
			t.Fatalf("the CREATE's reply gives handle %d, the state written before it lists %+v", o.Fh, listed)
		}
	})
	if n != 1 {
		t.Fatalf("%d replies", n)
	}
}

// A handle of a session the mount left, whose acknowledged writes that session's end dropped, fails
// its FLUSH with EIO at a successor too, as it did at its predecessor.
func TestAHandleOfALeftSessionFailsAtASuccessor(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("unflushed")))
	h.m.SetSession(9, &h.out)
	h.serve()
	listed := h.m.Handles(nil)
	cfg := h.m.cfg
	h.m = New(cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(listed)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}), EIO)
}
