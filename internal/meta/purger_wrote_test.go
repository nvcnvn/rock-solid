package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// A long truncate records progress, yields its turn, and its tail ends in one run behind another
// file's entry. The file then grows to the same allocation and is cut to exactly the byte that
// progress began at: the new entry equals the record, but is another truncate's, whose mounts must
// drain before the purger runs it. Planted, a removal that forgets its first entry's record alone
// (neg-forget-first-only) runs it undrained.
func TestATruncateEqualToAnOldProgressIsDrained(t *testing.T) {
	for _, p := range []purgePlants{{}, {forgetFirstOnly: true}} {
		if n := punchedUndrained(t, p); (n > 0) != p.forgetFirstOnly {
			t.Errorf("planted %+v: the second truncate's purge sent %d punches before either mount with the file open drained", p, n)
		}
	}
}

// punchedUndrained is the punches of the second truncate's purge sent before either mount drained.
func punchedUndrained(t *testing.T, plant purgePlants) int {
	const other, end, cut = regFile - 1, PurgeProgress + 2, PurgeProgress * core.ChunkSize
	key := func(ino uint64) *Key {
		return &Key{Space: SpaceFS, Volume: 1, Inode: ino >> SeqBits << SeqBits, Tag: SlotPurge, ID: ino}
	}
	o := newOwner(t, regPlants{})
	o.sv.pplant = plant
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
	o.reg(RegOpen, 1)
	o.reg(RegOpen, 2)
	truncate := func(size, token uint64) {
		var r ScanResult
		k := o.attrKey(regFile)
		if err := o.c.n[o.l].s.Scan(k, append(k, 0), 1, &r); err != nil {
			t.Fatal(err)
		}
		var a Attr
		if err := DecodeAttr(r.KVs[0].Value, &a); err != nil {
			t.Fatal(err)
		}
		b := a
		b.Size, b.AllocEnd = end*core.ChunkSize, end
		if err := o.fs.Extend(regFile, &a, &b); err != nil {
			t.Fatal(err)
		}
		o.c.txn(o.l, o.fs.Txn, token)
		o.c.settle()
		c := b
		c.Size = size
		if err := o.fs.Truncate(regFile, &b, &c, nil); err != nil {
			t.Fatal(err)
		}
		o.c.txn(o.l, o.fs.Txn, token+1)
		o.c.settle()
		if !o.has(key(regFile)) {
			t.Fatalf("the truncate to %d left no purge entry", size)
		}
	}
	run := func(ps []PurgePunch) {
		for range 400 {
			o.c.call(o.l, func(ctx *core.Context, out *Output) {
				for _, p := range ps {
					o.sv.Punched(p.Token, true)
				}
				o.sent, ps = o.sv.Purge(ctx, o.c.n[o.l].s, out, o.sent[:0], nil)
			})
			o.c.settle()
			for _, pt := range slices.Clone(o.sv.pending) {
				if a, ok := o.c.n[o.l].answers[pt.token]; ok {
					o.sv.purgeAnswered(&a)
				}
			}
			if !o.has(key(regFile)) {
				return
			}
		}
		t.Fatal("the entry is still pending")
	}
	truncate(10, 3)
	o.purge()
	o.reg(RegDrained, 1)
	o.reg(RegDrained, 2)
	begun := o.purge()
	o.c.txn(o.l, Txn{Ops: []Op{Put(mustKey(key(other)), AppendPurge(nil, Purge{Start: 0, End: 1}))}}, 5)
	o.c.settle()
	run(begun)
	truncate(cut, 6)
	for range 5 {
		o.later(PurgeIdle)
		if ps := o.purge(); len(ps) != 0 {
			return len(ps)
		}
	}
	if len(o.sv.reg.drains) != 1 {
		t.Fatalf("%d drains wait, want the second truncate's", len(o.sv.reg.drains))
	}
	return 0
}
