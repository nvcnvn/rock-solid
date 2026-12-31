package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// readBesideAWrite has process a write page 0 of a file, whose bytes land last, while b reads that page
// and c page 2, on a kernel playing adversary adv, nil for none. Before it, a wrote page 1 and synced it,
// a new mtime the kernel has not asked for. It returns what b then reads of page 0 once the write
// returned, and what a wrote there.
func readBesideAWrite(t *testing.T, planted bool, adv *core.Rand) (got, wrote []byte) {
	h := newMount(t, Config{})
	h.m.plant.readPastWrite = planted
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, bytes.Repeat([]byte{1}, 3*sim.PageSize)))
	var now core.Tick
	k := sim.NewMount(func() core.Tick { return now }, sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16))
	h.kernel(k, -1)
	a, b, c := k.Process(0), k.Process(1), k.Process(2)
	for _, p := range []*sim.Process{a, b, c} {
		p.Open("f", 2)
		h.kernel(k, -1)
	}
	a.Write(sim.PageSize, bytes.Repeat([]byte{3}, sim.PageSize))
	h.kernel(k, -1)
	b.Read(0, 2*sim.PageSize)
	h.kernel(k, -1)
	h.now += 1e9
	a.Fsync()
	h.kernel(k, -1)
	if a.Busy() || b.Busy() || !k.Trusts(ino) {
		t.Fatal("the kernel does not hold the attributes from before the fsync")
	}
	if adv != nil {
		k.Adversary(adv)
	}

	h.held = true
	// answer lands every call but the write, until the kernel asks nothing more.
	var write []ChunkCall
	answer := func() {
		for more := true; more; {
			h.kernel(k, -1)
			reads, txns, chunks := h.reads, h.sent, h.chunks
			h.reads, h.sent, h.chunks = nil, nil, nil
			for _, rd := range reads {
				h.answerRead(rd)
			}
			for _, s := range txns {
				h.answerTxn(s)
			}
			for _, call := range chunks {
				if call.Read {
					h.answerChunk(call)
				} else {
					write = append(write, call)
				}
			}
			h.serve()
			more = len(reads)+len(txns)+len(chunks)+len(h.replies) > 0
			h.deliver(k)
		}
	}
	wrote = bytes.Repeat([]byte{2}, sim.PageSize)
	a.Write(0, wrote)
	answer()
	h.ctx.Now += keepsFor // Until then a read keeps the mtime the kernel holds (keeps).
	c.Read(2*sim.PageSize, sim.PageSize)
	answer()
	b.Read(0, sim.PageSize)
	answer()
	if len(write) != 1 || !a.Busy() {
		t.Fatalf("%d chunk writes wait and the write call is out: %v", len(write), a.Busy())
	}
	h.answerChunk(write[0])
	h.serve()
	h.deliver(k)
	answer()
	if a.Busy() || b.Busy() || c.Busy() || a.Errno != 0 {
		t.Fatalf("calls still out: %v %v %v, the write's errno %d", a.Busy(), b.Busy(), c.Busy(), a.Errno)
	}
	b.Read(0, sim.PageSize)
	answer()
	return b.Data, wrote
}

// A daemon that answers a READ before the WRITEs of its bytes the kernel sent first leaves the old bytes
// in the page cache over an acknowledged write, once the page a write filled left the cache with its
// WRITE out. Linux serves the page from its cache while it trusts the attributes it holds. The adversary
// may let them go stale with the WRITE out: a new mtime then drops the page. It shows the bug, and shows
// none without it.
func TestTheAdversaryCatchesAReadPastAWrite(t *testing.T) {
	const draws = 60
	caught := 0
	for _, planted := range []bool{false, true} {
		if got, wrote := readBesideAWrite(t, planted, nil); !bytes.Equal(got, wrote) {
			t.Fatalf("planted %v: with no adversary a read after the write returned its old bytes", planted)
		}
		for seed := range uint64(draws) {
			got, wrote := readBesideAWrite(t, planted, core.NewRand(seed))
			switch {
			case bytes.Equal(got, wrote):
			case !planted:
				t.Fatalf("draw %d: a read after the write returned its old bytes", seed)
			default:
				caught++
			}
		}
	}
	if caught == 0 {
		t.Fatalf("none of the adversary's %d draws showed the planted bug", draws)
	}
	t.Logf("%d of the adversary's %d draws show the planted bug", caught, draws)
}
