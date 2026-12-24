package chunkstore

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const relogLossBlocks = 200

// loggedAgainLoss plays random undecided writes of one chunk, most over several records, whose entries the store logs again up to a
// random one, with a checkpoint that passes the first records or stalls, a decision that keeps the writes or none, records of the
// chunk or of another that rot, and one to three restarts. It returns whether the disk then reported the chunk whole past a lost
// record, whether it doubted it though the copy was whole, and, for a version reported whole that is not, what differs. With refilled
// the disk lacks the chunk and a refill comes before the writes, some of these are punches, and some are committed, so that a
// checkpoint holds them mapped.
func loggedAgainLoss(t *testing.T, seed uint64, refilled bool) (proven, needless bool, bad string) {
	r := rand.New(rand.NewPCG(sim.Salted(seed), 551))
	var missing []ChunkVersion
	if refilled {
		missing = []ChunkVersion{{Chunk: chunk(3), Version: MakeVersion(1, 9)}}
	}
	x := newRelogRun(t, missing...)
	for _, i := range []string{invAcked, invVersions, invUsage, invPools, invRebuild} {
		x.inv.Off(i)
	}
	type image [relogLossBlocks]byte
	content, log := map[uint64]image{}, ""
	var top uint64
	pending := func() []item {
		ci, ok := x.s.chunkOf[PoolChunk{testPool, x.z}]
		if !ok {
			return nil
		}
		var its []item
		for _, oi := range x.s.chunks[ci].pending {
			for _, it := range x.s.ops[oi].items {
				if it.state == itemDurable {
					its = append(its, it)
				}
			}
		}
		return its
	}
	var logged []item
	decided := uint32(2)
	decide := func() {
		decided++
		x.settle()
		x.sync(x.persist(0, 1, decided, nil))
		for _, c := range []core.ChunkID{x.z, x.hold} {
			if _, ok := x.s.chunkOf[PoolChunk{testPool, c}]; ok {
				x.settleChunk(c, x.s.Settled(testPool, c))
			}
		}
		x.settle()
	}
	if r.IntN(4) > 0 {
		x.replayFrom()
	}
	if refilled {
		x.s.Cover(testPool, x.z, 2)
		held := map[uint16]byte{0: 99, 1: 99, uint16(x.s.maxWrite) + 1: 98, 150: 97}
		x.refill(held)
		top = MakeVersion(1, 9)
		var im image
		for b, v := range held {
			im[b] = v
		}
		content[top] = im
		x.commitAll()
		log += " refill"
	}
	for k := range 1 + r.IntN(3) {
		first, n := r.IntN(relogLossBlocks-8), 1+r.IntN(8)
		if r.IntN(3) > 0 {
			first, n = 0, int(x.s.maxWrite)+r.IntN(relogLossBlocks-int(x.s.maxWrite))
		}
		for range r.IntN(3) {
			x.other() // shares its round
		}
		im, v := content[top], byte(k+1)
		if refilled && r.IntN(4) == 0 {
			v = 0
			x.punch(uint16(first), uint16(n), uint64(k+1))
		} else {
			x.put(uint16(first), uint16(n), v)
		}
		for b := first; b < first+n; b++ {
			im[b] = v
		}
		top = x.s.Newest(testPool, x.z)
		content[top] = im
		log += fmt.Sprintf(" write %d as %x [%d,%d)", v, top, first, first+n)
		logged = append(logged, pending()...)
		if refilled && r.IntN(3) > 0 {
			x.commitAll()
			log += " commit"
		}
	}
	for range 1 + r.IntN(2) {
		its, stuck := pending(), false
		if len(its) > 0 && r.IntN(4) > 0 {
			if r.IntN(4) == 0 {
				x.s.checkpointing = true
				log += " no checkpoint"
			}
			k := r.IntN(len(its))
			// With no checkpoint the log takes no more writes once a window is full.
			for i := 0; i < 600 && !stuck && pending()[k].lsn == its[k].lsn; i++ {
				id := x.write(chunk(1), uint32(i%16)*4*core.BlockSize, fill(4*core.BlockSize, byte(i)), 0)
				x.settle()
				_, answered := x.replies[id]
				stuck = !answered
			}
			log += fmt.Sprintf(" again up to entry %d of %d", k, len(its))
			if !x.s.checkpointing && r.IntN(4) > 0 {
				x.checkpoint()
				log += " checkpoint"
			}
			its = pending()
		} else if refilled && r.IntN(4) > 0 {
			x.checkpoint()
			log += " checkpoint"
		}
		// Peering lists a chunk in doubt, so only a decision on a report without one leaves the list empty.
		if decided == 2 && !x.s.checkpointing && r.IntN(3) == 0 {
			if got, _ := x.peerState(0, 1); !slices.ContainsFunc(got, func(p ChunkPeer) bool { return p.Doubt != 0 }) {
				decide()
				log += " decide"
			}
		}
		if refilled && r.IntN(2) == 0 {
			its = logged // mapped ones too
		}
		if len(its) > 0 && r.IntN(4) > 0 {
			it := its[r.IntN(len(its))]
			if r.IntN(2) == 0 {
				it = slices.MaxFunc(its, func(a, b item) int { return cmp.Compare(a.lsn, b.lsn) })
			}
			disklogtest.RotHeader(x.disk, it.lba, 60, 1)
			log += fmt.Sprintf(" LOSE lsn %d (%v first %d of %x)", it.lsn, it.entry.Kind, it.entry.First, it.entry.Version)
		}
		if e, ok := x.s.Index().Lookup(testPool, chunk(1), uint16(r.IntN(64))); ok && e.Header != 0 && r.IntN(3) == 0 {
			disklogtest.RotHeader(x.disk, e.Header, 60, 1)
			log += " LOSE another chunk's"
		}
		restart(x.harness)
		log += " restart"
		if x.s.Err() != nil {
			return false, false, ""
		}
	}
	whole, doubt := uint64(0), uint64(0)
	got, _ := x.peerState(0, 1)
	for _, p := range got {
		if p.Chunk == x.z {
			whole, doubt = p.Whole, p.Doubt
		}
	}
	lost := x.s.LostLSN() != 0
	if whole == 0 && (doubt == 0 || !lost) {
		return false, false, ""
	}
	decide()
	want := content[max(whole, doubt)]
	for b := range want {
		var has byte
		if e, ok := x.s.Index().Lookup(testPool, x.z, uint16(b)); ok && e.LBA != 0 {
			has = x.disk.Read(e.LBA+core.LBA(uint16(b)-e.First), 1)[0]
		}
		if has != want[b] {
			if whole != 0 {
				bad = fmt.Sprintf("seed %d: reported whole at %x, block %d holds %d, want %d:%s", seed, whole, b, has, want[b], log)
			}
			return whole != 0 && lost, false, bad
		}
	}
	return whole != 0 && lost, whole == 0, ""
}

// Random histories of undecided writes logged again in part, with records lost: what the disk reports whole is whole.
func TestAWriteLoggedAgainAndLostInPartIsNotWhole(t *testing.T) {
	t.Parallel()
	loggedAgainHistories(t, false)
}

// The same with a refill before the writes, and some of them mapped before their records are lost: a replay then takes the
// chunk back to a version below the one the checkpoint maps, and the map must hold what that version held.
func TestARefillPastALostRecordHoldsWhatItReports(t *testing.T) {
	t.Parallel()
	loggedAgainHistories(t, true)
}

func loggedAgainHistories(t *testing.T, refilled bool) {
	proven, needless := 0, 0
	seeds.Run(t, 0, 100, func(seed uint64) {
		t.Run("", func(t *testing.T) {
			p, n, bad := loggedAgainLoss(t, seed, refilled)
			if p {
				proven++
			}
			if n {
				needless++
			}
			if bad != "" {
				t.Error(bad)
			}
		})
	})
	t.Logf("%d reported whole past a lost record, %d whole and doubted", proven, needless)
	if seeds.Default() && proven == 0 {
		t.Error("the chunk was never reported whole past a lost record, so nothing was checked")
	}
}
