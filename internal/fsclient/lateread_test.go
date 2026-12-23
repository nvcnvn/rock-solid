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
		"sync(1), and an open since": {func(h *mount, ino, late uint64) {
			s := h.openAs(ino, rdonly).Fh
			h.errno(h.sync(fuseproto.OpFsync, ino, s), EIO)
			h.close(ino, s, 0)
			h.errno(h.sync(fuseproto.OpFlush, ino, late), 0)
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: late}))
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
			if h.m.handles[late] == nil {
				late = h.openAs(ino, rdwr).Fh
			}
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

// A writer its own fsync told reads on, though a reader that opened the file beside the loss, and never
// syncs, keeps it open: that one reads around the kernel's pages, so the writer's fill none for it.
func TestAToldWriterReadsBesideALateReader(t *testing.T) {
	h, ino, fh := losing(t)
	h.crash()
	late := h.openAs(ino, rdonly).Fh
	h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
	if e := h.readErrno(ino, fh); e != 0 {
		t.Fatalf("a read of the writer's handle answered errno %d", e)
	}
	if e := h.readErrno(ino, late); e != EIO {
		t.Fatalf("a read of the late handle, told nothing, answered errno %d", e)
	}
}

// The fsync that reports a loss tells its own handle only: PostgreSQL's checkpointer panics on it, and
// until that stopped the other backends, one of them could read the old page and log it. Each handle
// opened before the report fails its reads until its own fsync has, or the lost bytes are in the file
// no more, across another crash too; one opened after it reads, around the kernel's pages, which a
// cached handle not told would take the old bytes from with no READ to fail.
func TestAReportEndsNoReadsFailingOfTheOtherHandles(t *testing.T) {
	cut := func(h *mount, ino, _ uint64) {
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}}))
	}
	for name, c := range map[string]struct {
		after func(h *mount, ino, backend uint64)
		ends  bool
	}{
		"nothing":       {func(*mount, uint64, uint64) {}, false},
		"another crash": {func(h *mount, _, _ uint64) { h.crash() }, false},
		"the close of a copied descriptor": {func(h *mount, ino, backend uint64) {
			h.errno(h.sync(fuseproto.OpFlush, ino, backend), 0)
		}, false},
		"its own fsync": {func(h *mount, ino, backend uint64) { h.errno(h.sync(fuseproto.OpFsync, ino, backend), EIO) }, true},
		"a cut to 0":    {cut, true},
		"its last name's removal": {func(h *mount, _, _ uint64) {
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			h, ino, fh := losing(t)
			h.lookup(meta.RootInode, "f")
			h.crash()
			h.close(ino, fh, EIO)
			h.send(fuseproto.Request{Opcode: fuseproto.OpForget, NodeID: ino, NLookup: 1 << 40})
			h.lookup(meta.RootInode, "f")
			checkpointer, backend := h.openAs(ino, rdwr).Fh, h.openAs(ino, rdwr).Fh
			h.errno(h.sync(fuseproto.OpFsync, ino, checkpointer), EIO)
			c.after(h, ino, backend)
			if e := h.readErrno(ino, backend); (e == 0) != c.ends {
				t.Fatalf("a read of a handle opened before the report answered errno %d; it ends the failing: %v", e, c.ends)
			}
			size := fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, OpFlags: fuseproto.GetattrFh, Fh: backend}
			if errno, _ := h.reply(h.send(size)); (errno == 0) != c.ends {
				t.Fatalf("SEEK_END of a handle opened before the report answered errno %d; it ends the failing: %v", errno, c.ends)
			}
			if name == "its last name's removal" {
				return
			}
			valid, _, _, err := fuseproto.DecodeAttrOut(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})))
			if err != nil || !c.ends && valid != 0 {
				t.Fatalf("a stat gave attributes good for %d s, from which the kernel answers SEEK_END: %v", valid, err)
			}
			later := h.openAs(ino, rdwr)
			if !c.ends && later.Flags&fuseproto.OpenDirectIO == 0 {
				t.Fatal("a handle opened after the report fills the kernel's pages, which one not told reads")
			}
			for _, told := range []uint64{checkpointer, later.Fh} {
				if e := h.readErrno(ino, told); e != 0 {
					t.Fatalf("a read of a handle told, or opened after the report, answered errno %d", e)
				}
			}
		})
	}
}

// A cut to 0 that ends what a handle owes, another's fsync having reported the loss, is in the state the
// next reply waits for.
func TestTheEndOfWhatAHandleOwesIsWritten(t *testing.T) {
	h, ino, fh := losing(t)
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

// The open file whose copied descriptor a child's exit closed keeps failing its reads: nobody read the
// error that close returned.
func TestACopiedDescriptorsCloseEndsNoReadsFailing(t *testing.T) {
	h, ino, fh := losing(t)
	h.crash()
	h.errno(h.sync(fuseproto.OpFlush, ino, fh), EIO)
	h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh), EIO)
	if e := h.readErrno(ino, fh); e != EIO {
		t.Fatalf("a read of the writer's handle answered errno %d, want EIO", e)
	}
	h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
	if got := h.read(ino, h.openAs(ino, rdwr).Fh, 0, 8); string(got) != "old" {
		t.Fatalf("read %q once every handle was told, want the stored bytes", got)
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

// Planted, an fsync that tells every handle of the file of a loss, not its own alone, fails the mounts' run.
func TestAReportThatTellsEveryHandleFailsTheMountsRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	if !seeds.Catch(t, &budget, 20, seeds.For(20, 80), func(seed uint64) (bool, error) {
		r := newFSRun(t, seed, plants{reportTellsAll: true})
		r.writeBack, r.adopting = true, true
		r.inv.Only(invLossUnread)
		return breaks(r.run(), invLossUnread)
	}) {
		t.Errorf("the scan from seed 20 broke no %q", invLossUnread)
	}
}

// Planted, a session's end that notes no loss, or a removal that ends one with a handle open, fails the mounts'
// runs: neither is excused by what the run knows of the fence or of the name.
func TestALossNotedByNobodyFailsTheMountsRuns(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, c := range []struct {
		name string
		seed uint64
		run  func(seed uint64) *fsRun
		inv  string
	}{
		{"a session's end", 3, func(seed uint64) *fsRun {
			r := newFSRun(t, seed, plants{leftForgetsLoss: true})
			r.writeBack, r.adopting = true, true
			return r
		}, invLossReported},
		{"a removal", 1, func(seed uint64) *fsRun {
			r := newTruncRun(t, seed, plants{removalEndsLoss: true})
			r.writeBack, r.restored = seed%2 == 1, seed%4 >= 2
			return r
		}, invLossUnread},
	} {
		if !seeds.Catch(t, &budget, c.seed, seeds.For(20, 80), func(seed uint64) (bool, error) {
			r := c.run(seed)
			r.inv.Only(c.inv)
			return breaks(r.run(), c.inv)
		}) {
			t.Errorf("%s: the scan from seed %d broke no %q", c.name, c.seed, c.inv)
		}
	}
}
