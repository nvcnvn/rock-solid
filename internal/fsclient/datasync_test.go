package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

func (h *mount) datasync(ino, fh uint64) uint64 {
	return h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh, OpFlags: fuseproto.FsyncFdatasync})
}

// dsyncWrite is a write through an O_DIRECT|O_DSYNC file by a ring or by libaio.
func (h *mount) dsyncWrite(ino, fh, off uint64, data []byte) uint64 {
	return h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: off, Size: uint32(len(data)), Data: data, Flags: 0o40000 | openDsync})
}

// dies ends the session of node 8, the only one with a node beside h's.
func (h *mount) dies() {
	h.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{7, 9}, Incs: []uint64{1, 1}})
}

// syncers are the calls that promise a write another node must see once they returned.
var syncers = map[string]func(h *mount, ino, fh uint64, data []byte){
	"fdatasync": func(h *mount, ino, fh uint64, data []byte) {
		h.ok(h.write(ino, fh, 0, data))
		h.ok(h.datasync(ino, fh))
	},
	"O_DSYNC": func(h *mount, ino, fh uint64, data []byte) { h.ok(h.dsyncWrite(ino, fh, 0, data)) },
}

// What a lock's holder wrote and an fdatasync answered is there for the lock's next holder, though
// the holder's machine died before it let go: a node that cached the file before reads it.
func TestALockCarriesAnFdatasyncedWriteOfAHolderThatDied(t *testing.T) {
	for name, syncs := range syncers {
		for _, p := range []plants{{}, {datasyncUnstamped: true}} {
			h, k, _, r := markedFile(t, 2)
			ino := h.m.handles[r.Fh()].ino
			r.Read(0, 8)
			h.kernel(k, -1)

			dead := otherNode(h)
			dead.m.plant = p
			h.m.plant.lockKeepsPages = p.datasyncUnstamped
			fh := dead.open(ino).Fh
			dead.ok(dead.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
			syncs(dead, ino, fh, words(9, 0, 8))
			h.dies()

			want := words(9, 0, 8)
			if p.datasyncUnstamped && name == "fdatasync" {
				want = words(1, 0, 8)
			}
			if got := underLock(h, k, r); !bytes.Equal(got, want) {
				t.Errorf("%s, %+v: the read under the lock returned %x, not %x", name, p.datasyncUnstamped, got, want)
			}
		}
	}
}

// What an fdatasync answered is there for whoever opens the file since, on a node that cached the
// file before too, whether its writer died or has it open still, and for a process that has had the
// file open all along once its attributes ran out.
func TestAnotherNodeSeesAnFdatasyncedWrite(t *testing.T) {
	for name, syncs := range syncers {
		for i := range 8 {
			dies, reopens := i&1 != 0, i&2 != 0
			p := plants{datasyncUnstamped: i&4 != 0}
			var now core.Tick
			h := newMount(t, Config{})
			ino, _ := h.create(meta.RootInode, "f")
			h.data[ino] = words(1, 0, 2*sim.PageSize)
			a := h.attr(ino)
			a.Size, a.Mtime = 2*sim.PageSize, a.Mtime+1e9
			h.setAttr(ino, a)
			k := sim.NewMount(func() core.Tick { return now }, sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16))
			h.kernel(k, -1)
			r := k.Process(2)
			for _, p := range []*sim.Process{k.Process(1), r} {
				p.Open("f", 0)
				h.kernel(k, -1)
				p.Read(0, 8)
				h.kernel(k, -1)
			}

			other := otherNode(h)
			other.m.plant = p
			syncs(other, ino, other.open(ino).Fh, words(9, 0, 8))
			if dies {
				h.dies()
			}
			now += 1_500_000
			h.ctx.Now += 1_500_000
			if reopens {
				r = k.Process(9)
				r.Open("f", 0)
				h.kernel(k, -1)
			}
			r.Read(0, 8)
			h.kernel(k, -1)
			want := words(9, 0, 8)
			if p.datasyncUnstamped && name == "fdatasync" {
				want = words(1, 0, 8)
			}
			if !bytes.Equal(r.Data, want) {
				t.Errorf("%s, writer died %t, reader opened again %t, planted %t: read %x, not %x", name, dies, reopens, p.datasyncUnstamped, r.Data, want)
			}
		}
	}
}

// A WRITE through O_DSYNC that no FSYNC follows leaves nothing in the write-back buffer, its size
// and mtime committed, before it is answered, one that first raised the file's allocation too; any
// other stays buffered, as the kernel sends an FSYNC after it.
func TestAWriteThroughODsyncIsAnsweredOnceCommitted(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	for i, off := range []uint64{0, 4096, 5 * core.ChunkSize, 0} {
		data := words(uint64(i+1), int64(off), 4096)
		before := h.attr(ino)
		h.now += 1e9
		if n := h.ok(h.dsyncWrite(ino, fh, off, data)); len(n) < 4 || n[1] != 4096>>8 {
			t.Fatalf("write %d answered %x bytes", i, n)
		}
		if a := h.attr(ino); a.Size < off+4096 || a.Mtime <= before.Mtime || !bytes.Equal(h.data[ino][off:off+4096], data) {
			t.Fatalf("write %d answered with %+v stored", i, a)
		}
	}
	mtime := h.attr(ino).Mtime
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 8, Data: words(7, 0, 8), Flags: openDsync}))
	if h.attr(ino).Mtime != mtime || bytes.Equal(h.data[ino][:8], words(7, 0, 8)) {
		t.Fatal("a WRITE the kernel sends an FSYNC after was committed by itself")
	}
}

// A WRITE through O_DSYNC whose bytes the devices refuse fails, and what follows it does not: the
// program heard of the loss, and once there is space again its next such write succeeds.
func TestAWriteThroughODsyncThatIsLostFails(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.held = true
	u := h.dsyncWrite(ino, fh, 0, words(1, 0, 8))
	h.held = false
	h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: h.chunks[0].Token, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
	h.chunks = nil
	h.serve()
	h.errno(u, ENOSPC)
	h.ok(h.dsyncWrite(ino, fh, 0, words(2, 0, 8)))
	h.ok(h.datasync(ino, fh))
}
