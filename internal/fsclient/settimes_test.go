package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A truncate to the size the daemon last read still truncates what another node appended and
// closed since.
func TestATruncateToTheSizeHeldCutsAnotherNodesClosedAppend(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.sync(fuseproto.OpFlush, ino, fh))
	other := otherNode(h)
	other.entry(other.lookup(meta.RootInode, "f"))
	ofh := other.open(ino).Fh
	other.ok(other.write(ino, ofh, 64, words(2, 64, 64)))
	other.ok(other.sync(fuseproto.OpFlush, ino, ofh))

	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Fh: fh,
		Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: fh, Size: 64}}))
	if got := other.getattrSize(ino); got != 64 {
		t.Errorf("the file is %d bytes after a truncate to 64 returned", got)
	}
}

// utimes sets ino's mtime by path, as utimensat does.
func utimes(ino uint64, nsec uint32) fuseproto.Request {
	return fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMtime, MtimeNsec: nsec}}
}

// The times a call sets after the last write stay through the close, whatever process set them and
// however the write is kept, and the size the write reached is there for other nodes by then.
func TestACloseAfterUtimesKeepsItsMtime(t *testing.T) {
	restart := func(h *mount) { h.successor(h.m.Handles(nil), h.m.Locks(nil)) }
	for _, c := range []struct {
		name          string
		cfg           Config
		before, after func(h *mount)
	}{
		{name: "written through"},
		{name: "buffered", cfg: Config{Grants: granted(0, 16), WriteBack: 1 << 20}},
		{name: "a restart before the close", after: restart},
		{name: "a restart before the utimes", before: func(h *mount) {
			h.ok(h.sync(fuseproto.OpFsync, h.m.held[0], h.m.files[0]))
			h.ok(h.write(h.m.held[0], h.m.files[0], 0, words(2, 0, 64)))
			restart(h)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newMount(t, c.cfg)
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
			if c.before != nil {
				c.before(h)
			}
			h.ok(h.send(utimes(ino, 500)))
			if a := h.attr(ino); a.Size != 64 || a.Mtime != 500 {
				t.Errorf("size %d mtime %d after the utimes, 64 and 500 wanted", a.Size, a.Mtime)
			}
			if c.after != nil {
				c.after(h)
			}
			h.ok(h.sync(fuseproto.OpFlush, ino, fh))
			h.ok(h.sync(fuseproto.OpRelease, ino, fh))
			if a := h.attr(ino); a.Size != 64 || a.Mtime != 500 {
				t.Errorf("size %d mtime %d after the close, 64 and 500 wanted", a.Size, a.Mtime)
			}
			if !bytes.Equal(h.data[ino][:8], words(1, 0, 8)) && !bytes.Equal(h.data[ino][:8], words(2, 0, 8)) {
				t.Errorf("the store holds %x", h.data[ino][:8])
			}
		})
	}
}

// A write after the utimes moves the mtime to its own time at the close, one acknowledged while the
// utimes was in flight too.
func TestAWriteAfterUtimesMovesTheMtime(t *testing.T) {
	for _, during := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
		if during {
			h.held = true
			u := h.send(utimes(ino, 500))
			for _, rd := range h.take() {
				h.answerRead(rd)
			}
			h.serve()
			w := h.write(ino, fh, 0, words(2, 0, 64))
			h.chunksLand()
			h.ok(w)
			s := h.takeSent()[0]
			h.held = false
			h.answerTxn(s)
			h.serve()
			h.ok(u)
		} else {
			h.ok(h.send(utimes(ino, 500)))
			h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
		}
		h.ok(h.sync(fuseproto.OpFlush, ino, fh))
		if a := h.attr(ino); a.Mtime < 1e9 {
			t.Errorf("mtime %d after a write behind the utimes and its close (in flight: %v)", a.Mtime, during)
		}
	}
}

// A SETATTR of the mtime, alone or with a size, whose answer a crash lost, resent to the successor,
// still commits the writes before it: the close leaves its time, and the size it cut to.
func TestAResentUtimesKeepsItsMtime(t *testing.T) {
	for _, size := range []uint64{64, 32} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
		handles := h.m.Handles(nil)
		r := utimes(ino, 500)
		if size != 64 {
			r.Setattr.Valid |= fuseproto.AttrSize
			r.Setattr.Size = size
		}
		r.Unique = h.send(r)
		h.ok(r.Unique)
		h.successor(handles, nil)
		h.ok(h.resend(r))
		h.ok(h.sync(fuseproto.OpFlush, ino, fh))
		if a := h.attr(ino); a.Mtime != 500 || a.Size != size {
			t.Errorf("mtime %d and size %d after the close, 500 and %d set", a.Mtime, a.Size, size)
		}
	}
}

// A truncate by path whose answer a crash lost, resent to the successor, cuts nothing another
// node wrote since it took effect: that node saw the empty file and appended to it.
func TestAResentTruncateCutsNoRecordWrittenSinceItTookEffect(t *testing.T) {
	for _, wrote := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		if wrote {
			h.ok(h.write(ino, fh, 0, words(2, 0, 64)))
		}
		handles := h.m.Handles(nil)
		r := fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino,
			Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrMtime | fuseproto.AttrMtimeNow}}
		r.Unique = h.send(r)
		h.ok(r.Unique)
		h.purgeNow(ino)

		other := otherNode(h)
		other.entry(other.lookup(meta.RootInode, "f"))
		ofh := other.open(ino).Fh
		if got := other.getattrSize(ino); got != 0 {
			t.Fatalf("size %d after the truncate", got)
		}
		other.ok(other.write(ino, ofh, 0, words(3, 0, 64)))
		other.ok(other.sync(fuseproto.OpFsync, ino, ofh))

		h.successor(handles, nil)
		h.ok(h.resend(r))
		if got := other.getattrSize(ino); got != 64 {
			t.Errorf("uncommitted write before the truncate %v: the file is %d bytes, the record fsynced after the truncate was 64", wrote, got)
		}
	}
}
