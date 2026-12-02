package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// putRecord puts volume vol's record, in pool.
func putRecord(vol uint32, pool core.PoolID) Op {
	return Put(mustKey(&Key{Space: SpaceVolume, Volume: vol, Tag: VolumeRecord}), AppendVolume(nil, &Volume{Pool: pool, Size: 1 << 30}))
}

// A volume with no record in the shard punches nothing, and the purger goes on to the other
// volumes' entries: volume 1, which has none, holds more entries in one slot than a run reads,
// ahead of volume 2's one entry.
func TestAPurgerPassesOverAVolumeWithNoRecord(t *testing.T) {
	c := newGroup(t, 3, false)
	c.renewLeases()
	l := c.elect()
	c.heartbeat()
	slot := uint64(1) << SeqBits
	key := func(vol uint32, ino uint64) []byte {
		return mustKey(&Key{Space: SpaceFS, Volume: vol, Inode: slot, Tag: SlotPurge, ID: slot | ino})
	}
	ops := []Op{
		putRecord(2, 2),
		Put(key(2, 1), AppendPurge(nil, Purge{Start: 0, End: 1})),
	}
	for ino := range uint64(PurgeRun + 1) {
		ops = append(ops, Put(key(1, ino+1), AppendPurge(nil, Purge{Start: 0, End: 1})))
	}
	c.txn(l, Txn{Ops: ops}, 1)
	c.settle()
	sv := NewServer()
	for range 20 {
		var ps []PurgePunch
		c.call(l, func(ctx *core.Context, out *Output) { ps = sv.Purge(ctx, c.n[l].s, out, nil) })
		for _, p := range ps {
			if p.Volume == 2 {
				if p.Pool != 2 {
					t.Fatalf("volume 2's punch names pool %d, its record pool 2", p.Pool)
				}
				return
			}
			if p.Pool != 0 {
				t.Fatalf("a punch of volume %d, which has no record, names pool %d", p.Volume, p.Pool)
			}
			sv.Punched(p.Token, false)
		}
		c.now += PurgeIdle
		c.renewLeases()
		c.settle()
	}
	t.Fatal("the purger never reached volume 2's entry past volume 1's, which has no record")
}
