package node

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The heartbeat carries the metadata replicas each device last reported, and a delete from the
// voter the node talks to reaches the loop only for a replica that report showed had learned its
// removal or held no configuration, as one no leader reached, or of a group the newest shard map
// the node took no longer holds.
func TestADeleteReachesOnlyAReplicaThatLearnedItsRemovalOrHeldNoConfiguration(t *testing.T) {
	r := newRun(t, 1)
	reps := []meta.ReplicaReport{{Group: 5, ID: 3, ConfIndex: 4, Joint: true, Removed: true, Voters: []uint64{1, 2, 4}}, {Group: 5, ID: 7, ConfIndex: 4, Voters: []uint64{7}}, {Group: 6, ID: 3}, {Group: 8, ID: 2, ConfIndex: 1, Voters: []uint64{2}}}
	r.n.Replicas(1, reps[2:])
	r.n.Replicas(2, reps[:1])
	r.n.Replicas(1, reps[1:])
	reps[0].Voters[0] = 9
	if nr := r.report(); len(nr.Replicas) != 4 || nr.Replicas[0].Voters[0] != 1 || !nr.Replicas[0].Removed || nr.Replicas[1].ConfIndex != 4 {
		t.Fatalf("the heartbeat reports %+v", nr.Replicas)
	}
	del := func(pool core.BufPool, m *core.Msg) error {
		return meta.EncodeDelete(pool, group, []meta.ReplicaRef{{Group: 5, ID: 3}, {Group: 5, ID: 7}, {Group: 6, ID: 3}, {Group: 5, ID: 9}, {Group: 8, ID: 2}}, m)
	}
	r.from(core.NodeID{Node: 5}, del)
	if len(r.out.Deletes) != 0 {
		t.Fatalf("took a delete from a node that is no voter: %v", r.out.Deletes)
	}
	r.from(ctl, del)
	if !slices.Equal(r.out.Deletes, []meta.ReplicaRef{{Group: 5, ID: 3}, {Group: 6, ID: 3}}) {
		t.Fatalf("handed the loop deletes %v, want replica 3 of groups 5 and 6", r.out.Deletes)
	}
	r.from(ctl, func(pool core.BufPool, m *core.Msg) error {
		return meta.EncodeDisks(pool, group, &meta.Membership{MapV: 1, Plans: []meta.Group{{ID: 5}}}, m)
	})
	r.from(ctl, del)
	if !slices.Equal(r.out.Deletes, []meta.ReplicaRef{{Group: 5, ID: 3}, {Group: 6, ID: 3}, {Group: 8, ID: 2}}) {
		t.Fatalf("once the map drops group 8 handed the loop deletes %v, want its replica too", r.out.Deletes)
	}
	if r.ctx.Pool.(*sim.Pool).Live() != 0 {
		t.Fatal("a buffer left")
	}
}
