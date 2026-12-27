package node

import (
	"errors"
	"math"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"

	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
)

// cutFromVoters cuts storage node id from every voter, never from the other storage nodes.
func (r *nodesRun) cutFromVoters(id uint32) {
	for v := range r.vs {
		r.s.Partition(uint32(v)+firstVoter, id, false)
	}
}

// twoLeaders is AtMostOneLeader's scripted run: the leader stands still and the other two voters, cut from each
// other, ask it for its vote until it resumes with both asks waiting, so both campaign in one term; voteEveryone has
// it grant both.
func twoLeaders(r *nodesRun) error {
	if err := r.setup(); err != nil {
		return err
	}
	if err := r.settle(); err != nil {
		return err
	}
	id := func(i int) uint32 { return uint32(i%3) + firstVoter }
	l := r.leader()
	r.s.Partition(id(l+1), id(l+2), false)
	r.s.Pause(id(l), clock.PauseCounted, 3*chunkstore.NodeDownAfter, false)
	r.until(3*chunkstore.NodeDownAfter+6*Interval, r.stopped)
	return nil
}

// staleReader is OneReader's scripted run: on a pool of three copies, node 4, whose one disk leads
// some PGs at seed 1, is cut from every voter but none of its PGs' members. The leader marks its
// disk down and moves those PGs to another primary, a table node 4 never gets; its members refuse its renewals
// for its older table, and once its lease lapses it asks for one afresh, which freshGrantNoCheck
// grants while the new primary holds its own.
func staleReader(r *nodesRun) error {
	if err := r.setup(); err != nil {
		return err
	}
	r.rep3()
	if err := r.settle(); err != nil {
		return err
	}
	r.cutFromVoters(r.ns[0].id)
	r.until(30*Interval, r.stopped)
	return nil
}

// earlyAck is NoFencedWriteApplied's scripted run: the leader fences node 4's session, a version
// every node takes, then evicts its next one. Within a heartbeat of that fence, node 6 is cut from
// every voter; the leader commits the fence but, still counting node 6 among the nodes it heard,
// acknowledges nothing, and its node crashes. ackReachableOnly has the new leader acknowledge the
// fence before node 6, whose disk is still up in the record and which holds the version before,
// ever reported to it.
func earlyAck(r *nodesRun) error {
	if err := r.setup(); err != nil {
		return err
	}
	if err := r.settle(); err != nil {
		return err
	}
	ctl := func() *meta.Control {
		if l := r.leader(); l >= 0 {
			return r.vs[l].h.Control()
		}
		return nil
	}
	// evict is the time left before the eviction of node 4's session, which it asks for while none is under way: a new leader knows of none
	// until the owner that waits asks again.
	asked := core.Tick(0)
	evict := func() core.Tick {
		left, c := core.Tick(math.MaxInt64), ctl()
		if c == nil {
			return left
		}
		ctx := r.s.Node(uint32(r.leader()) + firstVoter).Context()
		c.Evicting(lease.Now(&ctx), func(_ uint64, _ uint32, _, l core.Tick) { left = l })
		if left == math.MaxInt64 && r.s.Time() >= asked {
			asked = r.s.Time() + Interval
			r.evict()
		}
		return left
	}
	n4 := r.ns[0].nl.N
	first := n4.sess.Session()
	if !r.until(60*Interval, func() bool {
		if n4.sess.Session() == first {
			evict()
			return false
		}
		return n4.sess.Session() != 0 && slices.IndexFunc(r.ns, func(sr *storeRep) bool { return sr.nl.N.table.Version == 0 }) < 0
	}) {
		return errors.New("no node took the first fence")
	}
	v := ctl().SessionTable().Version
	if !r.until(60*Interval, func() bool { return evict() < Interval }) {
		return errors.New("the second eviction never came due")
	}
	old := r.leader()
	r.cutFromVoters(r.ns[2].id)
	if !r.until(5*Interval, func() bool { c := ctl(); return c != nil && c.SessionTable().Version > v }) {
		return errors.New("the second fence never committed")
	}
	r.crash(uint32(old)+firstVoter, 3600*Interval, r.s.Time()+3600*Interval)
	r.until(30*Interval, r.stopped)
	return nil
}

// plantFreshGrant has freshGrantNoCheck set in every running replica, every step.
func plantFreshGrant(r *nodesRun) {
	r.planted = func() {
		for _, sr := range r.ns {
			for _, dm := range sr.dms {
				if d := dm.dl.D; d != nil && d.Replica() != nil {
					d.Replica().PlantFreshGrantNoCheck()
				}
			}
		}
	}
}

func plantAckReachableOnly(r *nodesRun) {
	plantEvery(r, func(h *meta.CtlHost) {
		if c := h.Control(); c != nil {
			c.PlantAckReachableOnly()
		}
	})
}

// evict has the leader evict node 4's session, as a lock's owner asks of a holder that stopped
// answering it, and asks again as the owner does while the leader refuses.
func (r *nodesRun) evict() {
	l, n := r.leader(), r.ns[0].nl.N
	if l < 0 || n == nil || n.sess == nil || n.sess.Session() == 0 {
		return
	}
	id, at := n.sess.Session(), core.NodeID{Node: uint32(l) + firstVoter}
	r.s.Node(at.Node).Call(at, func(ctx *core.Context, acts []core.Action) []core.Action {
		if h := r.vs[l].h; h != nil && h.Control() != nil {
			if err := h.Control().Evict(id, 0, ctx.Now); errors.Is(err, meta.ErrBarred) {
				r.evictAt = r.s.Time() + Interval
			}
		}
		return acts
	})
}
