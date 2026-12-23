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
