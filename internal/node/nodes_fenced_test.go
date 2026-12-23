package node

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// A follower's disk is wiped and its peers fence it, as #240's runs did; a storage node then
// restarts with that voter first in its list. The fenced voter stays up to serve its facts, so the
// node's sends reach it and no connection drops: the node must still reach the leader before
// node_down_after, so no disk of a live node goes down for the fence.
func TestNodesRunAFencedVoterFirstInANodesListMarksNoLiveDiskDown(t *testing.T) {
	seeds.Run(t, 0, 4, func(seed uint64) {
		r := newNodesRun(t, seed, loopPlants{})
		if err := r.setup(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		l := r.leader()
		f := (l + 1) % len(r.vs)
		fenced := core.NodeID{Node: uint32(f) + firstVoter}
		r.s.Node(fenced.Node).Disk(0).Wipe()
		r.vs[f].wiped = true
		r.s.CrashFor(fenced.Node, 300_000)
		if !r.until(settleWithin, func() bool {
			if a := r.vs[f].ask; a != nil {
				_, err := a.Done()
				return errors.Is(err, meta.ErrVoterFenced)
			}
			return false
		}) {
			t.Fatalf("seed %d: voter %d on its wiped disk was never fenced", seed, fenced.Node)
		}
		if !r.until(settleWithin, r.settled) {
			t.Fatalf("seed %d: never settled: %s", seed, r.unsettled())
		}
		sr := r.ns[0]
		i := slices.Index(sr.ctls, fenced)
		sr.ctls = append(slices.Clone(sr.ctls[i:]), sr.ctls[:i]...)
		var logs []uint64
		for _, dm := range sr.dms {
			logs = append(logs, dm.dl.D.log)
		}
		r.s.CrashFor(sr.id, 300_000)
		for end := r.s.Time() + 3*meta.MoveAfter; r.s.Time() < end; {
			r.step()
			l := r.leader()
			if l < 0 {
				continue
			}
			for _, d := range r.vs[l].h.Control().Disks() {
				if !d.Up && slices.Contains(logs, d.Log) {
					t.Fatalf("seed %d: at %d leader %d marks disk %d of node %d, which restarted with fenced voter %d first, down", seed, r.s.Time(), l+firstVoter, d.ID, sr.id, fenced.Node)
				}
			}
		}
		if !r.until(settleWithin, r.settled) {
			t.Fatalf("seed %d: never settled after the restart: %s", seed, r.unsettled())
		}
		if err := r.inv.Check(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}
