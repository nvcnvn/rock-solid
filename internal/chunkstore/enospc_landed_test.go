package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A write's first copy is ordered and waits for a member; the mount sends it again after 2 s, when the pool is full.
// The program must not be told ENOSPC for a write that then lands.
func TestNoENOSPCForAWriteThatLands(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	c.setSessions(SessionTable{Version: 1, Next: 3, Live: []uint64{1, 2}}, 0, 1, 2)
	m := newMountClient(c, 1, clientPlants{})
	ch := chunkIn(pg0, 4, 0)
	full := func(blocks uint64) {
		for d := range c.reps {
			c.call(d, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
				r.SetPool(testPool, Pool{WriteLimit: 90})
				for k := range uint32(3) {
					r.SetDisk(k+1, 1<<20, 0)
				}
				r.SetGrants(testPool, blocks, 0)
			})
		}
	}
	full(0)
	sends := 0
	m.sent = func(*core.Context, *core.Action) { sends++ }
	c.s.Partition(0, 2, false)
	m.write(ch)
	c.runFor(ClientResendAfter / 2)
	full(4 << 20)
	for end := c.s.Time() + 10*sec; len(m.ends) == 0 && c.s.Time() < end; {
		c.runFor(1000)
	}
	st, told := m.ends[1]
	c.s.Heal(0, 2)
	c.runFor(5 * sec)
	if got := c.readNow(pg0, ch, 0, 1); told && st == StatusNoSpace && got[0] == 1 {
		t.Fatalf("after %d sends the program was told ENOSPC, and the chunk then reads its data", sends)
	}
	t.Logf("%d sends, ended %v %v", sends, told, st)
}
