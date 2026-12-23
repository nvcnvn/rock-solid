package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

func (h *mount) readErrno(ino, fh uint64) fuseproto.Errno {
	h.t.Helper()
	errno, _ := h.reply(h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 8}))
	return fuseproto.Errno(errno)
}

// PostgreSQL's case: a committed row is in a page the mount lost. A backend that opens the table's
// file then, reads the page, adds a row and writes it back would leave a page, and a log of it, with
// no trace of the committed row. Its read fails instead, until the checkpointer's fsync has.
func TestAProgramNeverBuildsOnTheBytesFromBeforeALoss(t *testing.T) {
	for name, lose := range map[string]func(h *mount, ino, fh uint64){
		"crash":       func(h *mount, _, _ uint64) { h.crash() },
		"new session": func(h *mount, _, _ uint64) { h.m.SetSession(9, &h.out); h.serve() },
		"crash, the writer's exit": func(h *mount, ino, fh uint64) {
			h.crash()
			h.close(ino, fh, EIO)
		},
		"refused flush, the writer's exit, crash": func(h *mount, ino, fh uint64) {
			h.errno(h.refused(fuseproto.OpFlush, ino, fh), ENOSPC)
			h.close(ino, fh, 0)
			h.crash()
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, ino, fh := losing(t)
			lose(h, ino, fh)
			backend := h.openAs(ino, rdwr).Fh
			if errno, page := h.reply(h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: backend, Size: 8})); errno == 0 {
				h.ok(h.write(ino, backend, 0, append(page, " row 2"...)))
				h.ok(h.sync(fuseproto.OpFlush, ino, backend))
				b := otherNode(h)
				t.Fatalf("the page became %q, built on the bytes from before the lost %q", b.read(ino, b.open(ino).Fh, 0, 16), "new")
			}
			h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh), EIO)
			if got := h.read(ino, h.openAs(ino, rdwr).Fh, 0, 8); string(got) != "old" {
				t.Fatalf("once an fsync reported the loss a new handle reads %q, want the stored bytes", got)
			}
		})
	}
}

// A read of a file that lost writes fails through every handle until an fsync reported the loss, as
// sync(1)'s on a read-only descriptor does, or a cut to 0 bytes took the lost ones from the file. The mount
// logs the first one, and names the file in its facts while reads of it fail.
func TestWhatEndsTheReadsALossFails(t *testing.T) {
	for name, c := range map[string]struct {
		end  func(h *mount, ino, late uint64)
		ends bool
	}{
		"sync(1)": {func(h *mount, ino, _ uint64) {
			s := h.openAs(ino, rdonly).Fh
			h.errno(h.sync(fuseproto.OpFsync, ino, s), EIO)
			h.close(ino, s, 0)
		}, true},
		"a cut to 0": {func(h *mount, ino, _ uint64) {
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}}))
		}, true},
		"its last name's removal, with a handle open": {func(h *mount, _, _ uint64) {
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
		}, false},
		"a rename over it, with a handle open": {func(h *mount, _, _ uint64) {
			h.create(meta.RootInode, "g")
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRename, NodeID: meta.RootInode, NewDir: meta.RootInode, Name: []byte("g"), NewName: []byte("f")}))
		}, false},
		"a cut to 1": {func(h *mount, ino, _ uint64) {
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 1}}))
		}, false},
		"a close": {func(h *mount, ino, _ uint64) { h.close(ino, h.openAs(ino, rdwr).Fh, 0) }, false},
		"a write": {func(h *mount, ino, late uint64) { h.ok(h.write(ino, late, 0, []byte("x"))) }, false},
		"a crash": {func(h *mount, _, _ uint64) { h.crash() }, false},
		"another file's removal": {func(h *mount, _, _ uint64) {
			h.create(meta.RootInode, "g")
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("g")}))
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			h, ino, fh := losing(t)
			h.lookup(meta.RootInode, "f")
			h.crash()
			h.close(ino, fh, EIO)
			h.lookup(meta.RootInode, "f")
			late := h.openAs(ino, rdwr).Fh
			h.m.losses = nil
			for range 2 {
				if e := h.readErrno(ino, late); e != EIO {
					t.Fatalf("a read beside the loss answered errno %d, want EIO", e)
				}
			}
			if want := []Loss{{Ino: ino, Errno: EIO, Unread: true}}; !slices.Equal(h.m.losses, want) {
				t.Fatalf("two failed reads left %+v to log, want %+v", h.m.losses, want)
			}
			facts := func(now core.Tick) []uint64 {
				var f ops.Mount
				h.m.fact(h.ctx.Now+now, &f)
				return f.UnreadableFiles
			}
			if got := facts(0); !slices.Equal(got, []uint64{ino}) {
				t.Fatalf("the facts name %d as unread, want the file", got)
			}
			if got := facts(unreadFor + 1); len(got) != 0 {
				t.Fatalf("the facts name %d long after its last failed read", got)
			}
			c.end(h, ino, late)
			if e := h.readErrno(ino, late); (e == 0) != c.ends {
				t.Fatalf("a read after it answered errno %d; it ends the failing: %v", e, c.ends)
			}
			if e := h.readErrno(ino, h.openAs(ino, rdwr).Fh); (e == 0) != c.ends {
				t.Fatalf("a read of a handle opened after it, as by /proc/self/fd, answered errno %d; it ends the failing: %v", e, c.ends)
			}
			if got := facts(0); c.ends && len(got) != 0 {
				t.Fatalf("the facts still name %d", got)
			}
		})
	}
}

// The removal of a file's last name lets go of its loss once no handle can read the file, so that those
// of deleted files do not add up.
func TestARemovedFilesLossIsLetGoOf(t *testing.T) {
	for name, remove := range map[string]fuseproto.Request{
		"unlink": {Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")},
		"rename": {Opcode: fuseproto.OpRename, NodeID: meta.RootInode, NewDir: meta.RootInode, Name: []byte("over"), NewName: []byte("f")},
	} {
		t.Run(name, func(t *testing.T) {
			h, ino, fh := losing(t)
			h.create(meta.RootInode, "over")
			h.crash()
			h.close(ino, fh, EIO)
			h.lookup(meta.RootInode, "f")
			h.ok(h.send(remove))
			if ls := h.m.Unreported(nil); len(ls) != 0 {
				t.Fatalf("the mount still holds %+v", ls)
			}
		})
	}
}

// A failed read waiting to be logged hides no later loss of the file from the log or the count.
func TestAFailedReadHidesNoLossNobodyHeard(t *testing.T) {
	h, ino, fh := losing(t)
	h.crash()
	h.close(ino, fh, EIO)
	h.m.losses, h.m.lostFiles = nil, 0
	if e := h.readErrno(ino, h.openAs(ino, rdonly).Fh); e != EIO {
		t.Fatalf("a read beside the loss answered errno %d, want EIO", e)
	}
	h.m.unheard(ino, EIO)
	if want := []Loss{{Ino: ino, Errno: EIO, Unread: true}, {Ino: ino, Errno: EIO}}; !slices.Equal(h.m.losses, want) || h.m.lostFiles != 1 {
		t.Fatalf("%+v to log and %d files counted, want %+v and 1", h.m.losses, h.m.lostFiles, want)
	}
}

// Planted, a read served from before a loss no fsync reported fails the mounts' run.
func TestALateReadOfTheBytesBeforeALossFailsTheMountsRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	if !seeds.Catch(t, &budget, 0, seeds.For(40, 59), func(seed uint64) (bool, error) {
		r := newFSRun(t, seed, plants{lateReadServed: true})
		r.writeBack, r.adopting = true, true
		r.inv.Only(invLossUnread)
		return breaks(r.run(), invLossUnread)
	}) {
		t.Errorf("the scan from seed 0 broke no %q", invLossUnread)
	}
}
