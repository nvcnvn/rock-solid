package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// A node has a file open that is truncated by more than PurgeProgress chunks, and answers each drain of it at once. While
// other files of its directory go on being deleted, its purge entry, which a write that extends it waits for, still goes.
func TestALongEntryGoesWhileFilesBeforeItAreDeleted(t *testing.T) {
	for _, chunks := range []uint64{PurgeProgress, PurgeProgress + 1} {
		o := newOwner(t, regPlants{})
		o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 2, Live: []uint64{1}, Nodes: []uint32{3}})
		o.reg(RegOpen, 1)
		entry := func(ino uint64) *Key {
			return &Key{Space: SpaceFS, Volume: 1, Inode: ino >> SeqBits << SeqBits, Tag: SlotPurge, ID: ino}
		}
		put := func(ino, id, n uint64) {
			o.c.txn(o.l, Txn{Ops: []Op{Put(mustKey(entry(ino)), AppendPurge(nil, Purge{End: n}))}}, id)
			o.c.settle()
			o.sv.hint(inodeAt{o.c.n[o.l].s.group, 1, ino})
		}
		put(regFile, 100, chunks)
		var ps []PurgePunch
		answered, turn, deleted := 0, uint64(0), uint64(0)
		for ; turn < 2000 && o.has(entry(regFile)); turn++ {
			// A file deleted a turn, each turn a round trip long.
			if !o.has(entry(regFile - 1)) {
				put(regFile-1, 1000+turn, 1)
				deleted++
			}
			o.c.call(o.l, func(ctx *core.Context, out *Output) {
				for _, p := range ps {
					o.sv.Punched(p.Token, true)
				}
				o.sent, ps = o.sv.Purge(ctx, o.c.n[o.l].s, out, o.sent[:0], nil)
			})
			asked := len(o.drains()) > 0
			o.c.settle()
			for _, pt := range slices.Clone(o.sv.pending) {
				if a, ok := o.c.n[o.l].answers[pt.token]; ok {
					o.sv.purgeAnswered(&a)
				}
			}
			if asked {
				o.reg(RegDrained, 1)
				answered++
			}
			o.c.now += 200
			o.c.renewLeases()
		}
		t.Logf("%d chunks: %d turns, %d files deleted, %d drains begun, %d answered", chunks, turn, deleted, o.sv.reg.lastDrain, answered)
		if o.has(entry(regFile)) {
			t.Errorf("%d chunks: after %d deletions and %d answered drains the entry is still pending", chunks, deleted, answered)
		}
	}
}
