package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// losing is a mount with a file of one committed block whose overwrite through fh, acknowledged, is
// still in the daemon's buffer.
func losing(t *testing.T) (h *mount, ino, fh uint64) {
	h = newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh = h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("old")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 0, []byte("new")))
	return h, ino, fh
}

func (h *mount) crash() { h.successor(h.m.Handles(nil), h.m.Locks(nil)) }

// openAs opens ino with open(2) flags.
func (h *mount) openAs(ino uint64, flags uint32) fuseproto.Open {
	h.t.Helper()
	o, err := fuseproto.DecodeOpen(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino, Flags: flags})))
	if err != nil {
		h.t.Fatal(err)
	}
	return o
}

func (h *mount) close(ino, fh uint64, want fuseproto.Errno) {
	h.t.Helper()
	h.errno(h.sync(fuseproto.OpFlush, ino, fh), want)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
}

const rdonly, rdwr = 0, 2

// An acknowledged write that a crash, a refused flush or a session's end took from the daemon fails
// the next fsync of its file on the node through any handle, one opened after the loss included,
// until an fsync reported it: PostgreSQL's checkpointer syncs a file another process wrote through a
// handle of its own, and drops the log that could repair the page once that returns 0.
func TestALossNoFsyncReportedFailsTheFsyncOfAHandleOpenedAfterIt(t *testing.T) {
	losses := map[string]struct {
		lose func(h *mount, ino, fh uint64)
		// errno is what fh's calls and late's fsync fail with.
		errno, late fuseproto.Errno
	}{
		"crash": {lose: func(h *mount, _, _ uint64) { h.crash() }, errno: EIO, late: EIO},
		"refused flush": {lose: func(h *mount, ino, fh uint64) {
			other := h.openAs(ino, rdonly).Fh
			h.errno(h.refused(fuseproto.OpFlush, ino, fh), ENOSPC)
			h.close(ino, other, ENOSPC)
		}, errno: 0, late: ENOSPC},
		"new session": {lose: func(h *mount, _, _ uint64) { h.m.SetSession(9, &h.out); h.serve() }, errno: EIO, late: EIO},
		"two crashes": {lose: func(h *mount, _, _ uint64) { h.crash(); h.crash() }, errno: EIO, late: EIO},
		"crash, new session": {lose: func(h *mount, _, _ uint64) {
			h.crash()
			h.m.SetSession(9, &h.out)
			h.serve()
		}, errno: EIO, late: EIO},
	}
	for name, l := range losses {
		for what, then := range map[string]func(t *testing.T, h *mount, ino, fh uint64){
			"the first still open": func(t *testing.T, h *mount, ino, fh uint64) {
				late := h.openAs(ino, rdwr).Fh
				h.errno(h.sync(fuseproto.OpFsync, ino, late), l.late)
				h.ok(h.sync(fuseproto.OpFsync, ino, late))
				h.close(ino, late, 0)
			},
			"fdatasync": func(t *testing.T, h *mount, ino, fh uint64) {
				late := h.openAs(ino, rdwr).Fh
				h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: late, OpFlags: fuseproto.FsyncFdatasync}), l.late)
			},
			"read-only": func(t *testing.T, h *mount, ino, fh uint64) {
				h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdonly).Fh), l.late)
			},
			"the first closed": func(t *testing.T, h *mount, ino, fh uint64) {
				h.close(ino, fh, l.errno)
				h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh), l.late)
			},
			"the first released with no flush": func(t *testing.T, h *mount, ino, fh uint64) {
				h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
				h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh), l.late)
			},
			"forgotten by the kernel": func(t *testing.T, h *mount, ino, fh uint64) {
				h.close(ino, fh, l.errno)
				h.send(fuseproto.Request{Opcode: fuseproto.OpForget, NodeID: ino, NLookup: 1 << 40})
				h.lookup(meta.RootInode, "f")
				h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh), l.late)
			},
			"two later handles": func(t *testing.T, h *mount, ino, fh uint64) {
				a, b := h.openAs(ino, rdwr).Fh, h.openAs(ino, rdwr).Fh
				h.errno(h.sync(fuseproto.OpFsync, ino, a), l.late)
				h.errno(h.sync(fuseproto.OpFsync, ino, b), l.late)
				h.ok(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh))
			},
			"the first syncs first": func(t *testing.T, h *mount, ino, fh uint64) {
				late := h.openAs(ino, rdwr).Fh
				h.errno(h.sync(fuseproto.OpFsync, ino, fh), l.late)
				h.errno(h.sync(fuseproto.OpFsync, ino, late), l.late)
				h.ok(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh))
			},
			"opened once the first's fsync failed": func(t *testing.T, h *mount, ino, fh uint64) {
				h.errno(h.sync(fuseproto.OpFsync, ino, fh), l.late)
				h.ok(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh))
			},
			"the late one syncs first": func(t *testing.T, h *mount, ino, fh uint64) {
				h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh), l.late)
				h.errno(h.sync(fuseproto.OpFsync, ino, fh), l.late)
			},
			"a copied descriptor closed": func(t *testing.T, h *mount, ino, fh uint64) {
				h.errno(h.sync(fuseproto.OpFlush, ino, fh), l.errno)
				h.errno(h.sync(fuseproto.OpFsync, ino, fh), l.late)
			},
			"a later handle's close": func(t *testing.T, h *mount, ino, fh uint64) {
				h.close(ino, h.openAs(ino, rdwr).Fh, 0)
				h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh), l.late)
			},
			"a crash after the close": func(t *testing.T, h *mount, ino, fh uint64) {
				h.close(ino, fh, l.errno)
				h.crash()
				h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh), EIO)
			},
			"a crash after the late open": func(t *testing.T, h *mount, ino, fh uint64) {
				late := h.openAs(ino, rdwr).Fh
				h.crash()
				h.errno(h.sync(fuseproto.OpFsync, ino, late), EIO)
			},
			"a crash after the late open and another's fsync": func(t *testing.T, h *mount, ino, fh uint64) {
				late := h.openAs(ino, rdwr).Fh
				h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh), l.late)
				h.crash()
				h.errno(h.sync(fuseproto.OpFsync, ino, late), EIO)
			},
			"a fence after the close": func(t *testing.T, h *mount, ino, fh uint64) {
				h.close(ino, fh, l.errno)
				h.m.SetSession(10, &h.out)
				h.serve()
				h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh), l.late)
			},
			"another file": func(t *testing.T, h *mount, ino, fh uint64) {
				g, late := h.create(meta.RootInode, "g")
				h.ok(h.sync(fuseproto.OpFsync, g, late))
				h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh), l.late)
			},
		} {
			t.Run(name+"/"+what, func(t *testing.T) {
				h, ino, fh := losing(t)
				l.lose(h, ino, fh)
				b := otherNode(h)
				if got := b.read(ino, b.open(ino).Fh, 0, 3); string(got) != "old" {
					t.Fatalf("another node reads %q, so nothing was lost", got)
				}
				then(t, h, ino, fh)
			})
		}
	}
}

// A write through an O_SYNC handle is durable once acknowledged. The kernel syncs it with an FSYNC of
// its own only for a cached handle (fuse_cache_write_iter's generic_write_sync), so an open of one is
// not answered direct I/O while a loss is untold.
func TestAnOSyncHandleOpenedBesideALossIsCached(t *testing.T) {
	const dsync = 0x1000
	h, ino, _ := losing(t)
	h.crash()
	if o := h.openAs(ino, rdwr); o.Flags&fuseproto.OpenDirectIO == 0 {
		t.Fatalf("an open beside an untold loss answered flags %#x, want direct I/O", o.Flags)
	}
	if o := h.openAs(ino, rdwr|dsync); o.Flags&fuseproto.OpenDirectIO != 0 {
		t.Fatalf("an O_DSYNC open answered flags %#x: the kernel sends no FSYNC after its writes", o.Flags)
	}
}

// An fsync under way as the session ends, which takes the writes it was to flush, fails and is the report.
func TestAnFsyncTheSessionsEndFailsReportsTheLoss(t *testing.T) {
	h, ino, fh := losing(t)
	h.held = true
	sync := h.sync(fuseproto.OpFsync, ino, fh)
	h.held = false
	h.m.SetSession(9, &h.out)
	for _, c := range h.chunks {
		h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Status: chunkstore.StatusRefused, Buf: core.NoBuf}, &h.out)
	}
	h.serve()
	h.errno(sync, EIO)
	late := h.openAs(ino, rdwr).Fh
	h.ok(h.sync(fuseproto.OpFsync, ino, late))
}

// Another node gives the file a second name; this node, whose attributes of it are from before or
// fetched since, removes the first or renames over it. The file lives on, so its loss does too.
func TestALossOutlivesANameTheFileKeeps(t *testing.T) {
	for name, look := range map[string]bool{"attributes old": false, "looked up again": true} {
		for how, remove := range map[string]fuseproto.Request{
			"unlink": {Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")},
			"rename": {Opcode: fuseproto.OpRename, NodeID: meta.RootInode, NewDir: meta.RootInode, Name: []byte("over"), NewName: []byte("f")},
		} {
			t.Run(how+", "+name, func(t *testing.T) {
				h, ino, fh := losing(t)
				h.create(meta.RootInode, "over")
				h.crash()
				h.close(ino, fh, EIO)
				h.lookup(meta.RootInode, "f")
				b := otherNode(h)
				b.lookup(meta.RootInode, "f")
				b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte("g")}))
				if look {
					h.lookup(meta.RootInode, "f")
				}
				h.ok(h.send(remove))
				h.lookup(meta.RootInode, "g")
				h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh), EIO)
			})
		}
	}
}

// One crash can lose the writes of every file open. Opens, reads, writes, fsyncs and closes beside such
// losses go over none of them, and a state write over each once.
func TestCallsBesideManyLossesGoOverNone(t *testing.T) {
	const files = 6000
	h, ino, fh := losing(t)
	h.crash()
	h.close(ino, fh, EIO)
	for i := range uint64(files - 1) {
		lost := 1<<32 + i
		h.m.node(lost).lossy = true
		h.m.lose(lost, EIO)
		h.m.handles[lost] = &handle{ino: lost, file: true, session: h.m.cfg.Session, lost: EIO}
		h.m.files = append(h.m.files, lost)
	}
	walked := &h.m.unreported.walked
	*walked = 0
	late := h.openAs(ino, rdwr).Fh
	if e := h.readErrno(ino, late); e != EIO {
		t.Fatalf("a read beside the loss answered errno %d", e)
	}
	h.ok(h.write(ino, late, 0, []byte("x")))
	h.errno(h.sync(fuseproto.OpFsync, ino, late), EIO)
	h.close(ino, late, 0)
	if *walked != 0 {
		t.Errorf("an open, a read, a write, an fsync and a close went over %d losses", *walked)
	}
	if ls := h.m.Unreported(nil); len(ls) != files-1 || *walked != files-1 {
		t.Errorf("a state write named %d losses, going over %d; want each of %d once", len(ls), *walked, files-1)
	}
}

// A report, or a cut that ends the loss with no handle open, is in the state the next reply waits for:
// else a crash brings the loss back.
func TestTheEndOfALossIsWritten(t *testing.T) {
	h, ino, fh := losing(t)
	h.crash()
	h.close(ino, fh, EIO)
	h.m.changed = false
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}}))
	if ls := h.m.Unreported(nil); len(ls) != 0 || !h.m.changed {
		t.Fatalf("after a cut to 0 the machine holds losses %+v, a state to write: %v", ls, h.m.changed)
	}
}

// A loss is in the state the next reply waits for, and past MaxUnreported files the oldest is let go
// of, so losses of files deleted since fill neither the memory nor the state.
func TestTheLossesNoFsyncReportedAreBoundedAndWritten(t *testing.T) {
	m := New(Config{})
	for ino := range uint64(MaxUnreported + 1) {
		m.changed = false
		if m.lose(ino, EIO); !m.changed {
			t.Fatal("a loss left the state to write unchanged")
		}
	}
	if ls := m.Unreported(nil); len(ls) != MaxUnreported || ls[0].Ino != 1 || ls[len(ls)-1].Ino != MaxUnreported {
		t.Fatalf("%d losses kept, from inode %d on, want the newest %d", len(ls), ls[0].Ino, MaxUnreported)
	}
	var f ops.Mount
	if m.fact(0, &f); f.ForgottenLosses != 1 {
		t.Fatalf("the facts count %d losses let go of, want 1", f.ForgottenLosses)
	}
}

// A restart brings back no loss an fsync reported, though the writer has yet to hear of it: it tells
// the writer alone. What the writer wrote since, a crash loses anew.
func TestARestartBringsBackNoReportedLoss(t *testing.T) {
	for _, again := range []bool{false, true} {
		h, ino, fh := losing(t)
		h.crash()
		late := h.openAs(ino, rdwr).Fh
		h.errno(h.sync(fuseproto.OpFsync, ino, late), EIO)
		var want fuseproto.Errno
		if again {
			h.ok(h.write(ino, fh, 0, []byte("new")))
			want = EIO
		}
		h.crash()
		if again {
			h.close(ino, late, EIO)
		}
		late = h.openAs(ino, rdwr).Fh
		h.errno(h.sync(fuseproto.OpFsync, ino, late), want)
		h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
	}
}

// An fsync that fails since its commit found no room in the daemon's buffers loses nothing yet: a handle opened after it
// reads, and the next fsync commits. If the daemon crashes instead, however soon, the writes past the committed size are
// lost after that fsync's report of them: a handle opened then reads none of the file until an fsync fails with the loss.
func TestACrashAfterAnFsyncThatCouldNotCommitIsALossOfItsOwn(t *testing.T) {
	for _, crashes := range []bool{false, true} {
		h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, []byte("acked")))
		h.held = true
		u := h.sync(fuseproto.OpFsync, ino, fh)
		h.chunksLand()
		h.held = false
		h.refuse(core.ErrPoolExhausted, false)
		h.errno(u, EIO)
		want := fuseproto.Errno(0)
		if crashes {
			h.crash()
			want = EIO
		}
		late := h.openAs(ino, rdwr).Fh
		if got := h.readErrno(ino, late); got != want {
			t.Errorf("crashed %t: a read through a handle opened after the fsync failed with errno %d, want %d", crashes, got, want)
		}
		h.errno(h.sync(fuseproto.OpFsync, ino, late), want)
		if got := h.readErrno(ino, h.openAs(ino, rdwr).Fh); got != 0 {
			t.Errorf("crashed %t: a read after an fsync reported the loss failed with errno %d", crashes, got)
		}
	}
}
