package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A file's last name goes, but a handle opened after its loss still reads its old bytes: with no
// report made, that read must fail, and the handle's fsync must report the loss.
func TestReviewARemovedFilesOpenHandleReadsNoOldBytes(t *testing.T) {
	for name, remove := range map[string]func(h *mount){
		"unlink": func(h *mount) {
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
		},
		"rename over": func(h *mount) {
			h.create(meta.RootInode, "g")
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRename, NodeID: meta.RootInode, NewDir: meta.RootInode, Name: []byte("g"), NewName: []byte("f")}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, ino, _ := losing(t)
			h.lookup(meta.RootInode, "f")
			h.crash()
			h.lookup(meta.RootInode, "f")
			late := h.openAs(ino, rdwr).Fh
			if e := h.readErrno(ino, late); e != EIO {
				t.Fatalf("before the removal a read answered errno %d", e)
			}
			remove(h)
			if errno, b := h.reply(h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: late, Size: 3})); errno == 0 {
				t.Errorf("the handle reads %q, from before the lost write, with nothing reported", b)
			}
			h.errno(h.sync(fuseproto.OpFsync, ino, late), EIO)
		})
	}
}

// Another node gave the file a second name, which this node's cached link count does not show: the
// removal of the first here leaves the file, and its loss.
func TestReviewANameRemovedOfTwoKeepsTheLoss(t *testing.T) {
	h, ino, _ := losing(t)
	h.lookup(meta.RootInode, "f")
	h.crash()
	h.lookup(meta.RootInode, "f")
	b := otherNode(h)
	b.lookup(meta.RootInode, "f")
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, NewName: []byte("g"), Name: []byte("g")}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
	h.lookup(meta.RootInode, "g")
	late := h.openAs(ino, rdwr).Fh
	if errno, b := h.reply(h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: late, Size: 3})); errno == 0 {
		t.Errorf("a handle opened by the other name reads %q with nothing reported", b)
	}
	h.errno(h.sync(fuseproto.OpFsync, ino, late), EIO)
}

func (h *mount) sizeErrno(ino, fh uint64) fuseproto.Errno {
	h.t.Helper()
	errno, _ := h.reply(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, OpFlags: fuseproto.GetattrFh, Fh: fh}))
	return fuseproto.Errno(errno)
}

// With every handle of the loss closed, a stat before the next open leaves the kernel no attributes
// that open's lseek would take the size from.
func TestReviewAStatWithNoHandleOpenLeavesNoSizeToLseek(t *testing.T) {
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

// A program that only asks the size, as PostgreSQL planning a query, has the operator told too.
func TestReviewARefusedSizeNamesTheFile(t *testing.T) {
	h, ino, _ := losing(t)
	h.lookup(meta.RootInode, "f")
	h.crash()
	h.m.losses = nil
	if e := h.sizeErrno(ino, h.openAs(ino, rdwr).Fh); e != EIO {
		t.Fatalf("SEEK_END beside the loss answered errno %d", e)
	}
	if len(h.m.losses) != 1 || !h.m.losses[0].Unread {
		t.Fatalf("%+v to log, want the file", h.m.losses)
	}
	if got := h.m.unreadFiles(h.ctx.Now, nil); len(got) != 1 || got[0] != ino {
		t.Fatalf("the facts name %d, want the file", got)
	}
}

// The writer's own handle, not told yet, gets no size once another handle's fsync reported the loss.
func TestReviewAnothersReportGivesTheWriterNoSize(t *testing.T) {
	h, ino, fh := losing(t)
	h.lookup(meta.RootInode, "f")
	h.crash()
	h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdonly).Fh), EIO)
	if e := h.sizeErrno(ino, fh); e != EIO {
		t.Fatalf("SEEK_END of the writer's handle answered errno %d", e)
	}
	h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
	if e := h.sizeErrno(ino, fh); e != 0 {
		t.Fatalf("SEEK_END once told answered errno %d", e)
	}
}

// A cut to 0 that ends what a handle owes is in the state a successor takes.
func TestReviewACutToZeroOutlivesACrash(t *testing.T) {
	h, ino, fh := losing(t)
	h.lookup(meta.RootInode, "f")
	h.crash()
	h.close(ino, fh, EIO)
	late, other := h.openAs(ino, rdwr).Fh, h.openAs(ino, rdwr).Fh
	h.errno(h.sync(fuseproto.OpFsync, ino, other), EIO)
	h.m.changed = false
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}}))
	if !h.m.changed {
		t.Fatal("the cut left the state to write unchanged")
	}
	h.ok(h.sync(fuseproto.OpFsync, ino, late))
}

// A writer told by its own fsync reads on, though a reader that opened the file beside the loss, and
// never syncs, keeps it open. The operator's guide promises it: "until its own fsync has failed too".
func TestReviewAToldWriterReadsBesideALateReader(t *testing.T) {
	h, ino, fh := losing(t)
	h.lookup(meta.RootInode, "f")
	h.crash()
	h.openAs(ino, rdonly)
	h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
	if e := h.readErrno(ino, fh); e != 0 {
		t.Fatalf("a read of the writer's handle, told by its own fsync, answered errno %d", e)
	}
}
