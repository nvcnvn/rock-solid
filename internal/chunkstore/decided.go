package chunkstore

import (
	"bytes"
	"encoding/binary"
	"math/bits"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// laterDecision is a decision the index applied whose marker, at LSN lsn, the replay point has not passed.
type laterDecision struct {
	key      []byte
	interval uint32
	lsn      uint64
}

// laterDecisions is the decisions the index applied whose markers the replay point has not passed, in log order, and the
// newest interval of each decision key among those it ever held: one that passed went into the tree, which keeps the
// newest, so the tree and newest together give a key's decision without a scan.
type laterDecisions struct {
	list   []laterDecision
	newest map[string]uint32
}

func (x *Index) decisionKey(pool core.PoolID, pg, pgs uint32) []byte {
	x.key = binary.BigEndian.AppendUint32(x.key[:0], uint32(DecisionPool))
	x.key = binary.BigEndian.AppendUint32(x.key, uint32(pool))
	x.key = append(x.key, byte(bits.TrailingZeros32(pgs)))
	x.key = binary.BigEndian.AppendUint32(x.key, pg)
	return x.key
}

// noteDecision records interval as PG pg's decision, decided by the marker at lsn. The tree takes it only once the replay
// point passes the marker (Pass): replay holds a write of an interval at or past the decision in force where the write
// lies in the log, and a checkpoint's tree holding a later decision would have replay map a write that decision's
// marker, replayed after it, drops.
func (x *Index) noteDecision(pool core.PoolID, pg, pgs, interval uint32, lsn uint64) {
	k := x.decisionKey(pool, pg, pgs)
	if x.decidedAt(k) >= interval {
		return
	}
	x.later.list = append(x.later.list, laterDecision{key: bytes.Clone(k), interval: interval, lsn: lsn})
	if x.later.newest == nil {
		x.later.newest = make(map[string]uint32)
	}
	x.later.newest[string(k)] = interval
}

// Pass puts into the tree each decision whose marker lies at or before lsn, the replay point of the checkpoint about
// to freeze the tree.
func (x *Index) Pass(lsn uint64) {
	x.later.list = slices.DeleteFunc(x.later.list, func(d laterDecision) bool {
		if d.lsn > lsn {
			return false
		}
		if v, ok := x.tree.Get(d.key); !ok || binary.LittleEndian.Uint32(v) < d.interval {
			x.val = binary.LittleEndian.AppendUint32(x.val[:0], d.interval)
			x.must(x.tree.Put(d.key, x.val))
		}
		return true
	})
}

// decidedAt is the newest interval decided under decision key k, in the tree or waiting for it.
func (x *Index) decidedAt(k []byte) uint32 {
	newest := x.later.newest[string(k)]
	if v, ok := x.tree.Get(k); ok {
		newest = max(newest, binary.LittleEndian.Uint32(v))
	}
	return newest
}

// Decided is the newest interval whose peering decision the disk persisted for PG pg of the pool's
// pgs PGs, or for the PG it split from, 0 for none.
func (x *Index) Decided(pool core.PoolID, pg, pgs uint32) uint32 {
	var newest uint32
	for {
		newest = max(newest, x.decidedAt(x.decisionKey(pool, pg, pgs)))
		if pgs <= 1 {
			return newest
		}
		pg, pgs = pg/2, pgs/2
	}
}

// decidedBeforeSplit reports whether the newest decision the disk persisted for PG pg of the pool's pgs PGs is one of a PG it split from.
func (x *Index) decidedBeforeSplit(pool core.PoolID, pg, pgs uint32) bool {
	return x.decidedAt(x.decisionKey(pool, pg, pgs)) < x.Decided(pool, pg, pgs)
}

// DecidedPGCount is the largest PG count of the pool's whose PGs the disk persisted a decision of, 0 for none.
func (x *Index) DecidedPGCount(pool core.PoolID) uint32 {
	x.lo = binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(x.lo[:0], uint32(DecisionPool)), uint32(pool))
	var n uint32
	x.tree.Iter(&x.it)
	for ok := x.it.SeekGE(x.lo); ok; ok = x.it.Next() {
		k := x.it.Key()
		if len(k) != decisionSize || !bytes.HasPrefix(k, x.lo) {
			break
		}
		n = max(n, 1<<k[8])
	}
	for _, d := range x.later.list {
		if bytes.HasPrefix(d.key, x.lo) {
			n = max(n, 1<<d.key[8])
		}
	}
	return n
}
