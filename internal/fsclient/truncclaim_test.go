package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// ownSizeThenCut has a node write past the end of a file of 4096 bytes, set its size by set, and another node then cut it to
// 1000. It returns the size a process of the first is shown before the node is asked to drain, by an open and a stat.
func ownSizeThenCut(t *testing.T, cfg Config, p plants, set func(h *mount, ino, fh uint64)) (h *mount, ino, fh, size uint64) {
	h = newMount(t, cfg)
	h.m.plant = p
	ino, fh = h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(4096)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.ok(h.write(ino, fh, 4096, pattern(4096)))
	set(h, ino, fh)
	otherNode(h).resize(ino, 1000)
	h.open(ino)
	return h, ino, fh, h.sizeAnswered(ino)
}

// A truncate or an fallocate that returned stored the size, so the node that called it has no size of its own to show over the
// one another node set since: a program that opens the file there finds the other's, with the drain still to come.
func TestANodeShowsALowerCutAfterItsOwnTruncate(t *testing.T) {
	resize := func(to uint64) func(h *mount, ino, fh uint64) {
		return func(h *mount, ino, _ uint64) { h.resize(ino, to) }
	}
	for _, c := range []struct {
		name string
		set  func(h *mount, ino, fh uint64)
	}{
		{"below its writes", resize(6000)},
		{"to the end of its writes", resize(8192)},
		{"past its writes", resize(9000)},
		{"below them, then to that size", func(h *mount, ino, _ uint64) { h.resize(ino, 6000); h.resize(ino, 6000) }},
		{"an fallocate past them", func(h *mount, ino, fh uint64) {
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFallocate, NodeID: ino, Fh: fh, Offset: 0, Length: 9000}))
		}},
	} {
		for _, writeBack := range []bool{false, true} {
			for _, planted := range []bool{false, true} {
				cfg := Config{}
				if writeBack {
					cfg = Config{Grants: granted(0, 1<<10), WriteBack: 1 << 20}
				}
				h, ino, fh, size := ownSizeThenCut(t, cfg, plants{truncKeepsClaim: planted}, c.set)
				if (size == 1000) == planted {
					t.Errorf("%s, writing back %v, planted %v: the node shows size %d after another cut the file to 1000", c.name, writeBack, planted, size)
				}
				if planted {
					continue // Its fsync waits for the purge, to store the size it shows.
				}
				h.ok(h.write(ino, fh, 500, pattern(100)))
				h.ok(h.sync(fuseproto.OpFsync, ino, fh))
				if s := h.attr(ino).Size; s != 1000 {
					t.Errorf("%s, writing back %v: an fsync before the drain makes the file %d bytes, not the 1000 it was cut to", c.name, writeBack, s)
				}
			}
		}
	}
}

// A write acknowledged after the node's truncate is still its own to show, commit and find its mtime for.
func TestAWriteAfterTheNodesOwnTruncateKeepsItsClaim(t *testing.T) {
	h, ino, fh := gapMount(t)
	h.ok(h.write(ino, fh, 4096, pattern(4096)))
	h.resize(ino, 6000)
	n := h.m.node(ino)
	if !n.wrote {
		t.Error("the truncate took the mtime the node's writes owe for committed")
	}
	h.purgeRuns(ino)
	h.ok(h.write(ino, fh, 6000, pattern(1000)))
	if s := h.sizeAnswered(ino); s != 7000 {
		t.Errorf("the node shows size %d after its write to 7000", s)
	}
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	if s := h.attr(ino).Size; s != 7000 {
		t.Errorf("the file is %d bytes after the write's fsync, not 7000", s)
	}
}

// A WRITE acknowledged while the node's truncate is on its way may lie past the size stored, so its claim stays.
func TestAWriteDuringTheNodesOwnTruncateKeepsItsClaim(t *testing.T) {
	h, ino, _ := gapMount(t)
	h.ok(h.write(ino, h.open(ino).Fh, 4096, pattern(4096)))
	n := h.m.node(ino)
	o := &op{writes: n.writes, attr: meta.Attr{Size: 2 * core.ChunkSize}}
	n.writes++
	if h.m.sizeStored(o, n); n.written != 8192 {
		t.Errorf("the claim is %d, not the 8192 the writes reach", n.written)
	}
}
