package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// purgeHeld is sv.Purge once sv holds a session table fetched in the term.
func purgeHeld(ctx *core.Context, sv *Server, s *Shard, out *Output) []PurgePunch {
	sv.reg.own(s)
	if ask := sv.FetchSessions(); ask != 0 {
		sv.SetSessions(&chunkstore.SessionTable{Version: 1, Acked: 1, Next: 1}, ask)
	}
	_, ps := sv.Purge(ctx, s, out, nil, nil)
	return ps
}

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
		c.call(l, func(ctx *core.Context, out *Output) { ps = purgeHeld(ctx, sv, c.n[l].s, out) })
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

// A purge entry an earlier owner wrote may exist only because it acted on an acknowledgment that
// counted a store marked down, which still orders a fenced session's late write: the group's new
// purger sends no punch before it holds a session table fetched in its term, and each punch names
// that table's acknowledged version as its floor. Planted (noFloor), the purger punches at once
// under floor 0, which such a store orders ahead of the late write (the purge model's
// neg-punch-no-floor).
func TestAPurgersPunchNamesItsServersAcknowledgedVersion(t *testing.T) {
	for _, plant := range []bool{false, true} {
		c := newGroup(t, 3, false)
		c.renewLeases()
		l := c.elect()
		c.heartbeat()
		key := mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: 1 << SeqBits, Tag: SlotPurge, ID: 1<<SeqBits | 3})
		c.txn(l, Txn{Ops: []Op{putRecord(1, 1), Put(key, AppendPurge(nil, Purge{Start: 0, End: 1}))}}, 1)
		c.settle()
		sv := NewServer()
		sv.pplant.noFloor = plant
		var ps []PurgePunch
		c.call(l, func(ctx *core.Context, out *Output) { _, ps = sv.Purge(ctx, c.n[l].s, out, nil, nil) })
		if plant {
			if len(ps) != 1 || ps[0].Floor != 0 {
				t.Fatalf("planted, the purger sent %+v before its term's table", ps)
			}
			continue
		}
		ask := sv.FetchSessions()
		if len(ps) != 0 || ask == 0 {
			t.Fatalf("the purger sent %+v before its term's table, asking %d", ps, ask)
		}
		sv.SetSessions(&chunkstore.SessionTable{Version: 7, Acked: 6, Next: 1}, ask)
		c.call(l, func(ctx *core.Context, out *Output) { _, ps = sv.Purge(ctx, c.n[l].s, out, nil, nil) })
		if len(ps) != 1 || ps[0].Floor != 6 {
			t.Fatalf("with a table acknowledging version 6 the purger sent %+v", ps)
		}
	}
}

// A purger's punch carries its term as the incarnation of the purger's session, so a store that
// took a newer term's punch refuses an older term's still in flight, which would land after the
// chunk was written again. Planted (noTerm), every punch carries incarnation 1, whatever the term
// (the purge model's neg-purger-no-term).
func TestAPurgersPunchCarriesItsTerm(t *testing.T) {
	for _, plant := range []bool{false, true} {
		c := newGroup(t, 3, false)
		c.renewLeases()
		old := c.elect()
		c.cut[old] = true
		c.settle()
		l := c.elect()
		c.renewLeases()
		c.heartbeat()
		key := mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: 1 << SeqBits, Tag: SlotPurge, ID: 1<<SeqBits | 3})
		c.txn(l, Txn{Ops: []Op{putRecord(1, 1), Put(key, AppendPurge(nil, Purge{Start: 0, End: 1}))}}, 1)
		c.settle()
		sv := NewServer()
		sv.pplant.noTerm = plant
		var ps []PurgePunch
		c.call(l, func(ctx *core.Context, out *Output) { ps = purgeHeld(ctx, sv, c.n[l].s, out) })
		want := c.n[l].s.raft.Term()
		if plant {
			want = 1
		}
		if len(ps) != 1 || ps[0].Incarnation != want || c.n[l].s.raft.Term() < 2 {
			t.Fatalf("planted %v, the purger of term %d sent %+v, want incarnation %d", plant, c.n[l].s.raft.Term(), ps, want)
		}
	}
}

// A long entry holds up no other file's purge: with a sparse file's entry of 4 Mi chunks first in
// its slot, which takes a purger many minutes to punch, the entry after it in its slot and one in
// the next slot are removed within a few of its turns, while it stays, past its first record of
// progress (#213: xfstests' generic/308 deletes a 16 TiB sparse file, and generic/313's
// extensions, each waiting for its truncate's purge, stalled 23 minutes behind it).
func TestALongPurgeEntryHoldsUpNoOtherFilesPurge(t *testing.T) {
	c := newGroup(t, 3, false)
	c.renewLeases()
	l := c.elect()
	c.heartbeat()
	key := func(slot, ino uint64) []byte {
		return mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: slot << SeqBits, Tag: SlotPurge, ID: slot<<SeqBits | ino})
	}
	long, short, other := key(1, 3), key(1, 4), key(2, 3)
	c.txn(l, Txn{Ops: []Op{putRecord(1, 1), Put(long, AppendPurge(nil, Purge{Start: 0, End: 1 << 22})),
		Put(short, AppendPurge(nil, Purge{Start: 0, End: 1})), Put(other, AppendPurge(nil, Purge{Start: 0, End: 1}))}}, 1)
	c.settle()
	entry := func(k []byte) (Purge, bool) {
		var sc ScanResult
		if err := c.n[l].s.Scan(k, after(k), 1, &sc); err != nil || len(sc.KVs) == 0 {
			return Purge{}, false
		}
		e, err := DecodePurge(sc.KVs[0].Value)
		return e, err == nil
	}
	sv := NewServer()
	var ps []PurgePunch
	for range 64 {
		c.call(l, func(ctx *core.Context, out *Output) {
			for _, p := range ps {
				sv.Punched(p.Token, true)
			}
			ps = purgeHeld(ctx, sv, c.n[l].s, out)
		})
		c.settle()
		for _, pt := range slices.Clone(sv.pending) {
			if a, ok := c.n[l].answers[pt.token]; ok {
				sv.purgeAnswered(&a)
			}
		}
		_, s := entry(short)
		_, o := entry(other)
		if s || o {
			continue
		}
		if e, ok := entry(long); !ok || e.Start < PurgeProgress*core.ChunkSize {
			t.Fatalf("with the other entries removed, the long one is %+v, %v", e, ok)
		}
		return
	}
	e, _ := entry(long)
	t.Fatalf("after 64 purger rounds the long entry is %+v and the others are still pending", e)
}
