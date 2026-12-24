package fsclient

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// Review, #509: while another node keeps changing the file and a process of this node keeps asking its attributes, a
// READ past the stored size looks at the purge entry again and again, and never ends.
func TestReviewAReadPastTheSizeEndsWhileAnotherNodeKeepsChangingTheFile(t *testing.T) {
	for _, planted := range []bool{true, false} {
		h, ino, fh := gapMount(t)
		h.ok(h.write(ino, fh, 4096, pattern(4096)))
		a := otherNode(h)
		askChmod(a, ino, 0)
		fh2 := h.open(ino).Fh
		h.m.plant.readPastPurge = planted
		h.held = true
		u := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh2, Offset: 4096, Size: 4096})
		const rounds = 200
		n := 0
		for ; n < rounds && !h.replied(u) && len(h.chunks) == 0; n++ {
			look := h.reads
			h.reads = nil
			askChmod(a, ino, uint64(n%2))
			g := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
			stat := h.reads
			h.reads = nil
			for _, rd := range stat {
				h.answerRead(rd)
			}
			h.serve()
			_ = g
			for _, rd := range look {
				h.answerRead(rd)
			}
			h.serve()
		}
		t.Logf("look left out %v: the READ went to the disks after %d rounds (of at most %d)", planted, n, rounds)
		if n == rounds {
			t.Errorf("look left out %v: the READ still asks for the purge entry after %d answers", planted, rounds)
		}
	}
}

// Review, #509: the entry of issue #501, which nobody can decode, is a settle's and cuts nothing.
func TestReviewANodeReadsItsOwnWriteBesideASettleOfNothing(t *testing.T) {
	for _, planted := range []bool{true, false} {
		h, ino, fh := gapMount(t)
		h.ok(h.write(ino, fh, 4096, pattern(4096)))
		h.m.plant.readPastPurge = planted
		key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
		v := make([]byte, meta.PurgeBytes+1)
		v[len(v)-1] = 1
		h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(key, v)}})
		askChmod(otherNode(h), ino, 0)
		if got := h.read(ino, h.open(ino).Fh, 4096, 4096); !bytes.Equal(got, pattern(4096)) {
			t.Errorf("look left out %v: the node reads %d bytes of the 4096 it wrote", planted, len(got))
		}
	}
}

// Review, #509: random orders of two nodes' cuts, writes, opens and purges, the looks answered late. A READ that starts
// after B took the attributes of the newest cut shows no cut byte, and one with no cut pending shows B's own bytes.
func TestReviewReadsUnderCutsInAnyOrder(t *testing.T) {
	first, _ := strconv.ParseUint(os.Getenv("REVIEW_FIRST"), 10, 64)
	const count = 300
	for seed := first; seed < first+count; seed++ {
		if err := reviewCuts(t, seed, false); err != "" {
			t.Fatalf("seed %d: %s", seed, err)
		}
	}
	bad := 0
	for seed := first; seed < first+count; seed++ {
		if reviewCuts(t, seed, true) != "" {
			bad++
		}
	}
	t.Logf("with the look left out %d of %d seeds show a cut byte", bad, count)
	if bad == 0 {
		t.Error("the order test catches nothing")
	}
}

func reviewCuts(t *testing.T, seed uint64, planted bool) string {
	x := seed*0x9E3779B97F4A7C15 + 1
	rnd := func(n uint64) uint64 { x ^= x << 13; x ^= x >> 7; x ^= x << 17; return x % n }
	cfg := Config{}
	if seed%2 == 1 {
		cfg = Config{Grants: granted(0, 1<<10), WriteBack: 1 << 20}
	}
	b := newMount(t, cfg)
	b.m.plant.readPastPurge = planted
	ino, bfh := b.create(meta.RootInode, "f")
	a := otherNode(b)
	b.peers = []*mount{b, a}
	old := bytes.Repeat([]byte{0xAA}, 7760)
	a.appendClose(ino, 0, string(old))
	b.open(ino)
	own := func(n uint64) []byte { return bytes.Repeat([]byte{0xBB}, int(n)) }
	pending := func() bool { _, ok := b.purgeOf(ino); return ok }
	cut := uint64(7760) // every byte of A's at or past it was cut
	b.ok(b.write(ino, bfh, 8328, own(2096)))
	log := ""
	for range 14 {
		switch k := rnd(8); k {
		case 0, 1:
			s := 512 * (1 + rnd(14))
			if s >= a.attr(ino).Size {
				continue
			}
			a.resize(ino, s)
			cut = min(cut, s)
			log += fmt.Sprintf(" cut(%d)", s)
		case 2:
			b.purgeRuns(ino)
			log += " purge"
		case 3:
			if pending() {
				continue
			}
			off := 8000 + rnd(3000)
			b.open(ino)
			b.ok(b.write(ino, bfh, off, own(500)))
			log += fmt.Sprintf(" write(%d)", off)
		case 4:
			askChmod(a, ino, rnd(2))
			log += " chmod"
		case 5:
			b.m.Reclaim(nil)
		default:
			fh := bfh
			if rnd(2) == 0 {
				fh = b.open(ino).Fh
			} else {
				b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
			}
			off := 512 * rnd(20)
			clean, held := cut, b.m.node(ino).attr
			b.held = true
			u := b.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Offset: off, Size: 4096})
			for i := 0; i < 40 && !b.replied(u); i++ {
				if len(b.reads) == 1 && rnd(3) == 0 {
					// The look is answered as it is now, and heard after more happened.
					rd := b.reads[0]
					b.reads = nil
					kvs := b.scanNow(rd)
					b.held = false
					if rnd(2) == 0 {
						b.purgeRuns(ino)
						log += " (purge meanwhile)"
					}
					if s := 512 * (1 + rnd(10)); s < a.attr(ino).Size {
						a.resize(ino, s)
						cut = min(cut, s)
						b.open(ino)
						log += fmt.Sprintf(" (cut(%d) meanwhile)", s)
					}
					b.held = true
					b.m.ReadDone(&b.ctx, rd.Token, kvs, &b.out)
					b.serve()
					continue
				}
				b.step()
			}
			b.held = false
			b.serve()
			got := b.ok(u)
			log += fmt.Sprintf(" read(%d)=%d", off, len(got))
			for i, c := range got {
				if c == 0xAA && off+uint64(i) >= clean {
					return fmt.Sprintf("%s: byte %d, cut at %d, shows; the node held size %d", log, off+uint64(i), clean, held.Size)
				}
			}
		}
	}
	return ""
}

// Review, #509: what a READ of the node's own write costs, and that it waits for the metadata shard, while the disks
// answer: none before another node changes the file, one look after a chmod, one for every READ while an entry is pending.
func TestReviewWhatALookCosts(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(h, a *mount, ino uint64)
		want   int
	}{
		{"no change", func(_, _ *mount, _ uint64) {}, 0},
		{"a chmod", func(_, a *mount, ino uint64) { askChmod(a, ino, 0) }, 1},
		{"a truncate pending", func(_, a *mount, ino uint64) { a.resize(ino, 2048) }, 10},
		{"a settle pending", func(h, _ *mount, ino uint64) {
			f, a := meta.FS{Volume: vol}, h.attr(ino)
			if err := f.Settle(ino, &a, a.Ctime+1); err != nil {
				t.Fatal(err)
			}
			h.apply(&f.Txn)
		}, 10},
	} {
		h, ino, fh := gapMount(t)
		h.ok(h.write(ino, fh, 4096, pattern(4096)))
		c.change(h, otherNode(h), ino)
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
		h.held = true
		looks, waited := 0, 0
		for range 10 {
			u := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Offset: 4096, Size: 4096})
			if len(h.reads) > 0 && len(h.chunks) == 0 && !h.replied(u) {
				waited++
			}
			for !h.replied(u) {
				looks += len(h.reads)
				h.step()
			}
		}
		t.Logf("%s: 10 READs sent %d reads to the shard and %d waited for it before any disk", c.name, looks, waited)
		if looks != c.want || waited != c.want {
			t.Errorf("%s: %d looks, %d waits, want %d", c.name, looks, waited, c.want)
		}
	}
}
