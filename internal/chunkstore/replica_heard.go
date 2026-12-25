package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// peeringID names one peering of a primary, whose asks and missing lists carry its request ID.
type peeringID struct {
	peer core.NodeID
	id   core.RequestID
}

// heardPeerings is the peerings of a PG's interval this disk heard an ask of, in the order it first heard them, and the newest table epoch one named. A missing list may wait
// for its table while the PG's writes go on, and the replay of one logged behind them drops them. So the disk takes a list only of the last
// peering here, and the last list it logged not again. IDs of two runs of a primary have no order of their own; its messages arrive in the order it sent them.
type heardPeerings struct {
	pgInterval
	epoch uint64
	ids   []peeringID
}

// listPlants remove the rules on which missing lists a member logs (the peerpages model's negative configurations): listTwice logs a copy of the last list again, olderList takes the list of a peering older than the newest heard, and listTakenBack one made from an answer of which the member dropped something since.
type listPlants struct{ listTwice, olderList, listTakenBack bool }

// hears notes the peering an ask is of, and reports whether it is the newest one heard of its PG's interval.
func (r *Replica) hears(peer core.NodeID, p *Peering) bool {
	q := peeringID{peer, p.ID}
	i := r.heardOf(p.PG.PG, p.PG.Interval)
	if i < 0 {
		r.heard = append(r.heard, heardPeerings{pgInterval: pgInterval{p.PG.PG, p.PG.Interval}})
		i = len(r.heard) - 1
	}
	h := &r.heard[i]
	switch j := slices.Index(h.ids, q); {
	case j < 0:
		h.ids = append(h.ids, q)
	case j < len(h.ids)-1 && !r.plant.olderList:
		return false
	}
	h.epoch = max(h.epoch, p.PG.Epoch)
	return true
}

func (r *Replica) heardOf(pg core.PGID, interval uint32) int {
	return slices.IndexFunc(r.heard, func(h heardPeerings) bool { return h.pg == pg && h.interval == interval })
}

// newestHeard reports whether this disk heard no peering of the PG's interval after q. A list made from an answer of this run has its peering heard; one it heard none for is of an earlier run, which persistAsked refuses.
func (r *Replica) newestHeard(pg core.PGID, interval uint32, q peeringID) bool {
	i := r.heardOf(pg, interval)
	return r.plant.olderList || i < 0 || r.heard[i].ids[len(r.heard[i].ids)-1] == q
}

// persistedBefore reports whether q made the last list this run of the store persisted for the PG's interval: a primary sends a list again whose
// acknowledgment was late or lost.
func (r *Replica) persistedBefore(pg core.PGID, interval uint32, q peeringID) bool {
	i, ok := slices.BinarySearchFunc(r.joined, pg, joinedPG)
	return ok && r.joined[i].interval == interval && r.joined[i].last == q && !r.plant.listTwice
}

// endHeard forgets the peerings of the intervals the table has ended, and keeps those of a newer table.
func (r *Replica) endHeard() {
	r.heard = slices.DeleteFunc(r.heard, func(h heardPeerings) bool {
		_, e := r.table.named(PGFields{Epoch: h.epoch, PG: h.pg})
		return h.epoch <= r.table.Epoch && (e == nil || e.Interval != h.interval)
	})
}
