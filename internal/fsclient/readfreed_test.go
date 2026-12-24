package fsclient

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// removedUnderAWrite is a file of size bytes whose last link another node took once h had written 4096 more past
// the end, acknowledged and not committed. h holds the attributes the removal left.
func removedUnderAWrite(t *testing.T, cfg Config, size int) (h *mount, ino, fh uint64) {
	h = newMount(t, cfg)
	ino, fh = h.create(meta.RootInode, "f")
	if size > 0 {
		h.ok(h.write(ino, fh, 0, pattern(size)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	}
	h.ok(h.write(ino, fh, uint64(size), pattern(4096)))
	a := otherNode(h)
	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
	return h, ino, fh
}

// freeNow has ino's owner free it, as it does once it counts every session that had it open as fenced.
func (h *mount) freeNow(ino uint64) {
	h.t.Helper()
	f, a := meta.FS{Volume: vol}, h.attr(ino)
	if err := f.Free(ino, &a, nil); err != nil {
		h.t.Fatal(err)
	}
	if r := h.apply(&f.Txn); r.FailedCheck != -1 {
		h.t.Fatal(r)
	}
}

// The owner frees a file while a node that has not heard of its session's fence reads what it wrote past the
// size, at any step of the read. The program gets its bytes or an error, never a short read that says the file
// ends before them. A read that began after the free fails EIO.
func TestAReadOfAFileFreedUnderItGivesItsNodesWriteOrFails(t *testing.T) {
	calls := []struct {
		name string
		call func(h *mount, ino, fh, to, tfh, off uint64) fuseproto.Request
	}{
		{"read", func(_ *mount, ino, fh, _, _, off uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Offset: off, Size: 4096}
		}},
		{"copy", func(_ *mount, ino, fh, to, tfh, off uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpCopyFileRange, NodeID: ino, Fh: fh, Offset: off, OutNodeID: to, OutFh: tfh, Length: 4096}
		}},
	}
	for _, size := range []int{0, 4096} {
		for _, writeBack := range []bool{false, true} {
			for _, c := range calls {
				t.Run(fmt.Sprintf("%s, size %d, writing back %t", c.name, size, writeBack), func(t *testing.T) {
					for free, more := 0, true; more; free++ {
						cfg := Config{}
						if writeBack {
							cfg = Config{Grants: granted(0, 1<<10), WriteBack: 1 << 20}
						}
						h, ino, fh := removedUnderAWrite(t, cfg, size)
						to, tfh := h.create(meta.RootInode, "to")
						h.held = true
						if free == 0 {
							h.freeNow(ino)
						}
						u := h.send(c.call(h, ino, fh, to, tfh, uint64(size)))
						for at := 1; !h.replied(u); at++ {
							if at == free {
								h.freeNow(ino)
							}
							h.step()
						}
						more = h.freed(ino)
						h.lookup(meta.RootInode, "to") // Takes the ended call's memory, which nothing may have changed since.
						errno, got := h.reply(u)
						switch {
						case errno == int32(EIO):
						case errno != 0:
							t.Errorf("freed before step %d: errno %d, want EIO", free, errno)
						case free == 0:
							t.Errorf("a call after the free is answered with %d bytes", len(got))
						case c.name == "read" && !bytes.Equal(got, pattern(4096)):
							t.Errorf("freed before step %d: %d bytes of the 4096 the node wrote, and no error", free, len(got))
						case c.name == "copy" && le.Uint32(got) != 4096:
							t.Errorf("freed before step %d: a copy took %d bytes of the 4096 the node wrote, and no error", free, le.Uint32(got))
						}
						if free > 100 {
							t.Fatal("the call never ends before the free")
						}
					}
				})
			}
		}
	}
}

// freed reports that the store holds no attributes of ino.
func (h *mount) freed(ino uint64) bool {
	key := h.m.key(nil, ino, meta.InodeAttr, nil)
	return len(h.scanNow(Read{Start: key, End: append(key, 0), Limit: 1})) == 0
}

// What a read past the size costs in reads of the metadata: one of the purge entry after another node changed the
// file, none from then on, and a second, of the attributes, only while an entry a cut may have left is there.
func TestAReadPastTheSizeReadsTheAttributesOnlyBesideAPurge(t *testing.T) {
	h, ino, fh := gapMount(t)
	h.ok(h.write(ino, fh, 4096, pattern(4096)))
	cost := func() (n int) {
		h.held = true
		u := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Offset: 4096, Size: 4096})
		for !h.replied(u) {
			n += len(h.reads)
			h.step()
		}
		h.held = false
		return n
	}
	if n := cost(); n != 0 {
		t.Errorf("a read under no change of another node's reads the metadata %d times", n)
	}
	a := otherNode(h)
	askChmod(a, ino, 0)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
	if n := cost(); n != 1 {
		t.Errorf("the first read after another node's chmod reads the metadata %d times, want once", n)
	}
	if n := cost(); n != 0 {
		t.Errorf("the next read reads the metadata %d times", n)
	}
	a.resize(ino, 1000)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
	if n := cost(); n != 2 {
		t.Errorf("a read beside a cut's purge reads the metadata %d times, want twice", n)
	}
}
