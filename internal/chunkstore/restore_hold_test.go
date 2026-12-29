package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// endedLogged reports whether replica r holds, gated, a punch of chunk ch whose purger its session table ended.
func endedLogged(r *Replica, ch core.ChunkID) bool {
	s := r.Store()
	ci, ok := s.chunkOf[PoolChunk{testPool, ch}]
	return ok && slices.ContainsFunc(s.chunks[ci].pending, func(oi int32) bool {
		o := &s.ops[oi]
		w := o.items[0].entry
		return o.kind == opPunch && o.req.Gated && !o.dropped && w.Kind == disklog.EntryWriter && s.purgeEnded(&Request{Session: w.Session})
	})
}

// An ordinary restore: a purge freed a chunk and was answered, every node stopped, and all but one came back after the
// restore. Each holds the punch back, logged, with its purger ended, as a restart holds every write since the last
// checkpoint. A hold on what every answering disk logged would stop the placement group there; it must serve.
func TestAnOrdinaryRestoreWithANodeMissingHoldsNoPlacementGroup(t *testing.T) {
	t.Parallel()
	const replicas = 3
	c := clusterOf(t, replicas, 2)
	ch := chunkIn(pg0, 1, 0)
	c.handUp(func(t *Table) { setInterval(t, pg0, 2) })
	c.writeWhole(pg0, ch, 0, 1, 0x11)
	c.setSessions(SessionTable{Version: 5, Next: 2, Live: []uint64{1}, Purgers: 3}, 0, 1, 2)
	c.until(c.update(c.pgFields(pg0), ch, 0, nil, core.ChunkSize, func(u *Update) { u.Session, u.Shard, u.Term = PurgerSession(3), 3, u.Incarnation }))
	c.s.CrashFor(replicas-1, awayFor)
	for d := range replicas - 1 {
		c.s.CrashFor(uint32(d), 1000)
	}
	c.runFor(1_000_000)
	c.setSessions(SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}, 0, 1)
	for d := range replicas - 1 {
		if !endedLogged(c.reps[d], ch) {
			t.Errorf("disk %d does not hold the ended purger's punch back: the case is not the one meant", d+1)
		}
	}
	c.handUp(func(t *Table) {
		_, e := t.entry(pg0)
		setInterval(t, pg0, e.Interval+1)
		mark(t, pg0, replicas, MarkDown)
	})
	if got := c.readNow(pg0, ch, 0, core.BlockSize); got[0] != 0 {
		t.Errorf("the freed chunk reads %#x", got[0])
	}
}
