package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// syncedAt sends a WRITE of data with flags beside O_DSYNC.
func (h *mount) syncedAt(ino, fh, off uint64, data []byte, flags uint32) uint64 {
	return h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: off, Size: uint32(len(data)), Data: data, Flags: openDsync | flags})
}

const direct = 0o40000

// A loss of the file nobody was told of fails the next synced WRITE no FSYNC follows, once, as ext4 has a
// direct O_DSYNC write report it: its own bytes are stored and committed all the same. A handle opened
// since the loss is direct also when opened with O_DSYNC, whose buffered write then sends no FSYNC.
func TestASyncedWriteReportsALossNobodyWasToldOf(t *testing.T) {
	for name, tc := range map[string]struct{ open, flags uint32 }{
		"O_DSYNC, buffered":              {rdwr | openDsync, 0},
		"O_DSYNC, O_DIRECT by a ring":    {rdwr | openDsync | direct, direct},
		"RWF_DSYNC through a plain open": {rdwr, 0},
	} {
		h, ino, fh := losing(t)
		h.crash()
		o := h.openAs(ino, tc.open)
		if o.Flags&fuseproto.OpenDirectIO == 0 {
			t.Errorf("%s: the open beside a loss answered flags %#x, want direct I/O", name, o.Flags)
		}
		h.errno(h.syncedAt(ino, o.Fh, 3, []byte("one"), tc.flags), EIO)
		if a := h.attr(ino); a.Size != 6 || string(h.data[ino][:6]) != "oldone" {
			t.Errorf("%s: the WRITE that reported left %q in %d bytes", name, h.data[ino], a.Size)
		}
		h.ok(h.syncedAt(ino, o.Fh, 6, []byte("two"), tc.flags))
		if got := h.read(ino, o.Fh, 0, 9); string(got) != "oldonetwo" {
			t.Errorf("%s: read %q through the handle that was told", name, got)
		}
		h.ok(h.sync(fuseproto.OpFsync, ino, o.Fh))
		h.ok(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh))
		h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
		h.crash()
		if got := h.read(ino, h.openAs(ino, rdwr).Fh, 0, 9); string(got) != "oldonetwo" {
			t.Errorf("%s: read %q after a crash", name, got)
		}
	}
}

// So does one through a cached handle that was open at the loss, whose call the kernel fails when any WRITE
// of it does: that is the report, for the file and the handle.
func TestASyncedWriteThroughTheHandleOpenAtTheLossReportsIt(t *testing.T) {
	h, ino, fh := losing(t)
	h.crash()
	h.errno(h.dsyncWrite(ino, fh, 0, []byte("one")), EIO)
	h.ok(h.dsyncWrite(ino, fh, 0, []byte("two")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh))
}

// Through a direct handle the kernel sends a call's WRITEs one by one, and one that fails after others
// gives the program the bytes before it and no error. So a loss that came since the open is not reported
// by the first WRITE it fails: the program's next, of the bytes left, fails too, and that ends it.
func TestALossBetweenTwoWritesOfADirectCallIsHeard(t *testing.T) {
	for _, resent := range []bool{false, true} {
		h, ino, fh := losing(t)
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		h.m.handles[fh].direct = true
		h.ok(h.syncedAt(ino, fh, 0, []byte("part"), 0))
		h.ok(h.write(ino, fh, 0, []byte("lost")))
		h.crash()
		r := fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: 4, Size: 4, Data: []byte("part"), Flags: openDsync}
		r.Unique = h.send(r)
		h.errno(r.Unique, EIO)
		if resent {
			h.crash()
			errno, _ := h.reply(h.resend(r))
			if errno != int32(EIO) {
				t.Errorf("the WRITE sent again after a crash that may have cut its answer got errno %d", errno)
			}
		}
		late := h.openAs(ino, rdwr).Fh
		h.errno(h.syncedAt(ino, fh, 4, []byte("rest"), 0), EIO)
		h.ok(h.syncedAt(ino, fh, 4, []byte("rest"), 0))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		h.errno(h.sync(fuseproto.OpFsync, ino, late), EIO)
		h.ok(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh))
	}
}

// A synced WRITE through a handle whose session ended, whose bytes are in hand or not yet sent, is the
// report of what that session lost, but for a direct handle, whose error may go unheard.
func TestASyncedWriteOfAnEndedSessionReportsItsLoss(t *testing.T) {
	for _, late := range []bool{false, true} {
		for _, uncached := range []bool{false, true} {
			h, ino, fh := losing(t)
			h.m.handles[fh].direct = uncached
			var u uint64
			fence := func() { h.m.SetSession(9, &h.out); h.serve() }
			if late {
				fence()
				u = h.dsyncWrite(ino, fh, 4096, words(2, 4096, 8))
			} else {
				h.held = true
				u = h.dsyncWrite(ino, fh, 4096, words(2, 4096, 8))
				fence()
				h.held = false
				for _, c := range h.chunks {
					h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Status: chunkstore.StatusRefused, Buf: core.NoBuf}, &h.out)
				}
				h.serve()
			}
			h.errno(u, EIO)
			var want fuseproto.Errno
			if uncached {
				want = EIO
			}
			h.errno(h.sync(fuseproto.OpFsync, ino, h.openAs(ino, rdwr).Fh), want)
		}
	}
}

// A synced WRITE whose commit takes another write's buffered bytes along reports what those lose, as an
// fsync would: its own bytes are stored, and the next fdatasync has nothing to say. Through a direct handle
// the kernel may drop that error, so the next fdatasync fails as well.
func TestASyncedWriteReportsTheBufferItsCommitLoses(t *testing.T) {
	for i := range 4 {
		late, uncached := i%2 == 1, i >= 2
		h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, make([]byte, 16384)))
		h.ok(h.datasync(ino, fh))
		h.m.handles[fh].direct = uncached
		var plain, u uint64
		if !late {
			plain = h.write(ino, fh, 0, words(3, 0, 4096))
		}
		h.held = true
		u = h.dsyncWrite(ino, fh, 8192, words(4, 8192, 4096))
		if late {
			plain = h.write(ino, fh, 0, words(3, 0, 4096))
		}
		for i := 0; i < 50 && h.m.Pending() > 0; i++ {
			for len(h.chunks) > 0 {
				c := h.chunks[0]
				h.chunks = h.chunks[1:]
				if c.Granted {
					h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
				} else {
					h.answerChunk(c)
				}
				h.serve()
			}
			h.settle()
		}
		h.held = false
		h.ok(plain)
		h.errno(u, ENOSPC)
		if !bytes.Equal(h.data[ino][8192:12288], words(4, 8192, 4096)) {
			t.Errorf("late %t, direct handle %t: the synced WRITE's bytes are not stored", late, uncached)
		}
		if uncached {
			h.errno(h.datasync(ino, fh), ENOSPC)
		}
		h.ok(h.datasync(ino, fh))
	}
}

// One past the end that reports a loss is a failed call to the kernel, which truncates the file after it:
// a truncate whose caller can't be told answers EIO and cuts nothing.
func TestASyncedWriteThatReportsALossIsAFailedDirectWrite(t *testing.T) {
	h, ino, fh := losing(t)
	h.crash()
	h.errno(h.dsyncWrite(ino, fh, 3, []byte("grown")), EIO)
	h.m.nodes[ino].told = 8
	if errno, size := h.cut(ino, fh, 3, CallUnknown); errno != int32(EIO) || size != 8 {
		t.Errorf("the truncate answered %d and left %d bytes, want EIO and 8", errno, size)
	}
}

// A cut of the file to no bytes ends a loss, also for a handle still to be told: the error it then takes, at
// the close of a copy of its descriptor or at a synced WRITE through a direct handle, leaves no other to its
// next fsync, and its reads work.
func TestALossTheFileWasCutOfIsToldOnce(t *testing.T) {
	for _, write := range []bool{false, true} {
		h, ino, fh := losing(t)
		h.crash()
		h.m.handles[fh].direct = write
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}}))
		h.purgeEnds(ino)
		if write {
			h.errno(h.syncedAt(ino, fh, 0, []byte("anew"), 0), EIO)
		} else {
			h.errno(h.sync(fuseproto.OpFlush, ino, fh), EIO)
		}
		if e := h.readErrno(ino, fh); e != 0 {
			t.Errorf("told by a WRITE %t: a read then answered errno %d", write, e)
		}
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	}
}
