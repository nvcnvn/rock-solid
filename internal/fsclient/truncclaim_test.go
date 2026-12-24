package fsclient

import (
	"fmt"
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

// A WRITE acknowledged while a call that stores the size is on its way may lie past the size stored, so its claim stays, and
// so does that of a write the size does not cover.
func TestAWriteBesideAStoreOfTheSizeKeepsItsClaim(t *testing.T) {
	h, ino, _ := gapMount(t)
	fh, n := h.open(ino).Fh, h.m.node(ino)
	h.ok(h.write(ino, fh, 4096, pattern(4096)))
	n.carries(8192)
	h.ok(h.write(ino, fh, 8192, pattern(1000)))
	if h.m.sizeStored(n); n.written != 9192 {
		t.Errorf("the claim is %d, not the 9192 the write acknowledged since reaches", n.written)
	}
	n.carries(4096)
	if h.m.sizeStored(n); n.written != 9192 {
		t.Errorf("the claim is %d after a size of 4096 was stored, not 9192", n.written)
	}
}

// A WRITE inside the file, below the size set, is acknowledged while the node's own truncate up is on its way. The truncate
// stored a size past every write of the node, so an open after another node's lower truncate shows that one.
func TestASmallWriteBesideTheNodesOwnTruncateClaimsNoSize(t *testing.T) {
	for _, planted := range []bool{false, true} {
		h, ino, fh := gapMount(t)
		h.m.plant.truncKeepsClaim = planted
		h.ok(h.write(ino, fh, 4096, pattern(4096)))
		h.held = true
		u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 9000}})
		h.settleToTxn()
		txn := h.takeSent()[0]
		w := h.write(ino, fh, 0, pattern(500))
		h.chunksLand()
		h.ok(w)
		h.held = false
		h.answerTxn(txn)
		h.serve()
		h.ok(u)
		otherNode(h).resize(ino, 1000)
		h.open(ino)
		if size := h.sizeAnswered(ino); (size == 1000) == planted {
			t.Errorf("planted %v: after another node cut the file to 1000 an open shows %d", planted, size)
		}
	}
}

// cutToCut is a mount with uncommitted writes past the size another's truncate has just set, truncating the file to that size.
func cutToCut(t *testing.T) *fileTrace {
	f := &fileTrace{}
	h := newMount(t, Config{Trace: f.on(1)})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(20480)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	o := otherNode(h)
	o.m.cfg.Trace = f.on(2)
	o.entry(o.lookup(meta.RootInode, "f"))
	o.ok(o.write(ino, o.open(ino).Fh, 8192, pattern(4096)))
	h.resize(ino, 4096)
	o.resize(ino, 4096)
	return f
}

// cutPastCommit is a mount that writes past the end and commits that size, another write acknowledged before the commit's
// answer, then another mount cutting the file, and the first cutting it lower: it compares the size the other set.
func cutPastCommit(t *testing.T, p plants) *fileTrace {
	f := &fileTrace{}
	h := newMount(t, Config{Trace: f.on(1)})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(20480)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	o := otherNode(h)
	o.m.cfg.Trace, o.m.plant = f.on(2), p
	o.entry(o.lookup(meta.RootInode, "f"))
	ofh := o.open(ino).Fh
	o.ok(o.write(ino, ofh, 20480, pattern(4096)))
	o.fsyncsBeside(ino, ofh, 0)
	h.resize(ino, 16384)
	o.resize(ino, 8192)
	return f
}

// fsyncsBeside has a process fsync f, and another write 512 bytes at off, acknowledged before the commit's answer.
func (h *mount) fsyncsBeside(ino, fh, off uint64) {
	h.t.Helper()
	h.held = true
	sync := h.sync(fuseproto.OpFsync, ino, fh)
	h.settleToTxn()
	txn := h.takeSent()[0]
	w := h.write(ino, fh, off, pattern(512))
	h.chunksLand()
	h.ok(w)
	h.held = false
	h.answerTxn(txn)
	h.serve()
	h.ok(sync)
}

// A process writes past the end of f and calls fsync, or a write into the file's hole has the daemon store the size, and
// another write is acknowledged before the store's answer. The size is stored: another node's lower truncate since shows to a
// process that opens f here, with the drain still to come, but for what the later write itself reaches.
func TestANodeShowsALowerCutAfterACommitItWroteOnBeside(t *testing.T) {
	const far = 3*core.ChunkSize + 4096
	for _, c := range []struct {
		name string
		want uint64
		run  func(h *mount, ino, fh uint64)
	}{
		{"an fsync", 1000, func(h *mount, ino, fh uint64) {
			h.ok(h.write(ino, fh, 4096, pattern(4096)))
			h.fsyncsBeside(ino, fh, 0)
		}},
		{"a write into the hole", core.ChunkSize + 100, func(h *mount, ino, fh uint64) {
			h.ok(h.write(ino, fh, far-4096, pattern(4096)))
			h.ok(h.write(ino, fh, core.ChunkSize, pattern(100)))
		}},
	} {
		for _, planted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, planted %v", c.name, planted), func(t *testing.T) {
				h, ino, fh := gapMount(t)
				h.m.plant.commitKeepsClaim = planted
				c.run(h, ino, fh)
				if !h.m.node(ino).wrote {
					t.Fatal("the later write owes nothing")
				}
				stored := h.attr(ino).Size
				otherNode(h).resize(ino, 1000)
				h.open(ino)
				size := h.sizeAnswered(ino)
				if want := map[bool]uint64{false: c.want, true: stored}[planted]; size != want {
					t.Errorf("the node shows size %d after it stored %d and another cut the file to 1000, not %d", size, stored, want)
				}
			})
		}
	}
}

// A node truncates the file to 7000 bytes, writes inside it, and is asked to drain: the size it reads for its answer, with that
// write stored, covers the write. So once another node has cut the file lower, an open on the first shows the lower size, not the
// end of its write, with that cut's own drain still to come. The write still owes its mtime.
func TestANodeShowsALowerCutAfterADrainFoundItsWriteInsideTheSize(t *testing.T) {
	h, ino, fh := gapMount(t)
	h.ok(h.write(ino, fh, 4096, pattern(4096)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.resize(ino, 7000)
	h.ok(h.write(ino, fh, 6000, pattern(500)))
	h.drainLosing(h.ask(ino), false)
	if !h.m.node(ino).wrote {
		t.Error("the drain took the mtime the write owes for committed")
	}
	otherNode(h).resize(ino, 1000)
	h.open(ino)
	if size := h.sizeAnswered(ino); size != 1000 {
		t.Errorf("after another node cut the file to 1000 an open shows %d", size)
	}
}
