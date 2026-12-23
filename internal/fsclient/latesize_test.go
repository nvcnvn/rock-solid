package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// PostgreSQL's case: committed rows are in blocks a write added at the file's end, which the mount
// lost. A backend that opens the file then asks its size by lseek(SEEK_END), a GETATTR that names the
// handle, and at the size from before would start a new block over them, and log it so. The size
// fails instead, as the reads do, until an fsync reported the loss; no answer leaves the kernel
// attributes it would take the size from unasked. An open, its permission check and a stat, whose
// GETATTR names no handle and so cannot be told from that check's, still work: fsync needs a handle.
func TestNoHandleLearnsTheSizeFromBeforeALoss(t *testing.T) {
	for name, lose := range map[string]func(h *mount){
		"crash":         func(h *mount) { h.crash() },
		"two crashes":   func(h *mount) { h.crash(); h.crash() },
		"a new session": func(h *mount) { h.m.SetSession(9, &h.out); h.serve() },
	} {
		t.Run(name, func(t *testing.T) {
			h, ino, fh := losing(t)
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			h.ok(h.write(ino, fh, 3, pattern(2*8192)))
			lose(h)
			timeless := func(what string, valid uint64, nsec uint32) {
				t.Helper()
				if valid != 0 || nsec != 0 {
					t.Fatalf("%s gave attributes good for %d s %d ns: lseek takes the size from them", what, valid, nsec)
				}
			}
			getattr := fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}
			ask := func(fh uint64) map[string]fuseproto.Request {
				return map[string]fuseproto.Request{
					"SEEK_END":            {Opcode: fuseproto.OpGetattr, NodeID: ino, OpFlags: fuseproto.GetattrFh, Fh: fh},
					"SEEK_END by a STATX": {Opcode: fuseproto.OpStatx, NodeID: ino, OpFlags: fuseproto.GetattrFh, Fh: fh},
					"SEEK_DATA":           {Opcode: fuseproto.OpLseek, NodeID: ino, Fh: fh, OpFlags: fuseproto.SeekData},
					"SEEK_HOLE":           {Opcode: fuseproto.OpLseek, NodeID: ino, Fh: fh, OpFlags: fuseproto.SeekHole},
				}
			}
			e := h.entry(h.lookup(meta.RootInode, "f"))
			timeless("LOOKUP", e.AttrValid, e.AttrValidNsec)
			valid, nsec, _, _ := fuseproto.DecodeAttrOut(h.ok(h.send(getattr)))
			timeless("the open's permission check", valid, nsec)
			b := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Flags: rdwr, Mode: uint32(meta.ModeFile | 0o644)}))
			e, _ = fuseproto.DecodeEntry(b[:128])
			timeless("CREATE", e.AttrValid, e.AttrValidNsec)
			late := h.openAs(ino, rdwr).Fh
			for what, r := range ask(late) {
				if errno, b := h.reply(h.send(r)); errno != int32(EIO) {
					t.Fatalf("%s beside the loss answered errno %d, % x: the size from before it", what, errno, b)
				}
			}
			h.ok(h.write(ino, late, 40000, []byte("appended")))
			if errno, _ := h.reply(h.send(ask(late)["SEEK_END"])); errno != int32(EIO) {
				t.Fatalf("SEEK_END after a write past the loss answered errno %d", errno)
			}
			s := h.openAs(ino, rdonly).Fh
			h.errno(h.sync(fuseproto.OpFsync, ino, s), EIO)
			for _, r := range ask(h.openAs(ino, rdwr).Fh) {
				h.ok(h.send(r))
			}
			_, _, a, _ := fuseproto.DecodeAttrOut(h.ok(h.send(getattr)))
			if a.Size != 40008 {
				t.Fatalf("size %d once the loss was reported, want the later write's end", a.Size)
			}
		})
	}
}

// With every handle of the loss closed too, a LOOKUP and a stat leave the kernel no attributes that the
// next open's lseek would take the size from.
func TestAStatBesideALossWithNoHandleOpenIsNotCached(t *testing.T) {
	h, ino, fh := losing(t)
	h.lookup(meta.RootInode, "f")
	h.crash()
	h.close(ino, fh, EIO)
	if e := h.entry(h.lookup(meta.RootInode, "f")); e.AttrValid != 0 || e.AttrValidNsec != 0 {
		t.Fatalf("LOOKUP gave attributes good for %d s %d ns", e.AttrValid, e.AttrValidNsec)
	}
	if valid, nsec, _, _ := fuseproto.DecodeAttrOut(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))); valid != 0 || nsec != 0 {
		t.Fatalf("GETATTR gave attributes good for %d s %d ns", valid, nsec)
	}
}

// The writer's own handle gets no size once another handle's fsync reported the loss, until its own did.
func TestAnothersReportGivesTheWriterNoSize(t *testing.T) {
	h, ino, fh := losing(t)
	h.crash()
	size := fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, OpFlags: fuseproto.GetattrFh, Fh: fh}
	h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdonly).Fh), EIO)
	h.errno(h.send(size), EIO)
	h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
	h.ok(h.send(size))
}

// A program that asks a file's size alone, as PostgreSQL planning a query, has the operator told too.
func TestARefusedSizeNamesTheFile(t *testing.T) {
	h, ino, _ := losing(t)
	h.crash()
	h.m.losses = nil
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, OpFlags: fuseproto.GetattrFh, Fh: h.openAs(ino, rdwr).Fh}), EIO)
	if len(h.m.losses) != 1 || !h.m.losses[0].Unread {
		t.Fatalf("%+v to log, want the file", h.m.losses)
	}
	if got := h.m.unreadableFiles(h.ctx.Now, nil); len(got) != 1 || got[0] != ino {
		t.Fatalf("the facts name %d, want the file", got)
	}
}
