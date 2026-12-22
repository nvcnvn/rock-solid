package meta

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// leaderGrace is how long a new leader waits for nodes that still talk to the one before, and a restore
// with it.
const leaderGrace = MoveAfter + chunkstore.RetryAfter + chunkstore.NodeDownAfter + StepInterval

// A restore is refused while a node reports, since the replicas of the groups it drops would run
// on; once the node is silent past node_down_after it is answered when the map has committed, each
// data group replaced by an empty one over the same range under a new ID, which placement boots
// on the node's disk when it reports again.
func TestARestoreReplacesEveryDataGroupOnceNoNodeReports(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	node := NodeReport{Node: 2, Meta: true, Opened: []OpenedDisk{{Device: 1, Log: 0x77, Blocks: 1 << 20, Loop: 1}}}
	r.report(&node)
	r.run(StepInterval * 5)
	r.answers()
	old := r.h.Control().ShardMap().Groups[1]
	if len(old.Voters) != 1 {
		t.Fatalf("the first data group is %+v", old)
	}
	r.admin(1, Admin{Op: AdminRestore})
	if got := r.answers(); len(got[1]) != 1 || !strings.Contains(got[1][0].Refused, "nodes still report") {
		t.Fatalf("a restore while node 2 reports answered %+v", got)
	}
	r.run(leaderGrace)
	r.answers()
	r.admin(2, Admin{Op: AdminRestore})
	r.run(StepInterval * 5)
	if got := r.answers(); len(got[2]) != 1 || got[2][0].Refused != "" {
		t.Fatalf("a restore with no node reporting answered %+v", got)
	}
	gs := r.h.Control().ShardMap().Groups
	if len(gs) != 2 || gs[0].ID != hostGroup || gs[1].ID != old.ID+1 || string(gs[1].Start) != string(old.Start) || len(gs[1].Voters) != 0 {
		t.Fatalf("the map after the restore is %+v", gs)
	}
	for range 10 {
		r.report(&node)
		var m core.Msg
		if err := chunkstore.Attach(r.pool, &m, chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1, Disks: []chunkstore.DiskState{{Log: 0x77}}}), core.NoBuf); err != nil {
			t.Fatal(err)
		}
		r.recv(core.NodeID{Node: 2, Loop: 1}, m)
		r.run(StepInterval)
	}
	if g := r.h.Control().ShardMap().Groups[1]; len(g.Voters) != 1 || g.Voters[0].Node != 2 || g.Boot != 1 {
		t.Fatalf("once node 2 reports again the new group is %+v", g)
	}
}

// A map that drops the highest group keeps its ID as held, so a restore, by the leader that
// dropped it or the next, numbers its new groups past it, and no later map names it again: a node
// may still hold a replica of the dropped group.
func TestARestoreAfterTheHighestGroupWasDroppedHandsOutAnIDAboveIt(t *testing.T) {
	r := newCtlRun(t)
	three := twoGroups()
	three.Groups = append(three.Groups, Group{ID: 3, Start: []byte{SpaceFS}})
	if err := r.ctl.SetShardMap(three); err != nil {
		t.Fatal(err)
	}
	r.step(&ControlInputs{Now: r.now})
	two := &ShardMap{Groups: slices.Clone(r.ctl.ShardMap().Groups[:2])}
	if err := r.ctl.SetShardMap(two); err != nil {
		t.Fatal(err)
	}
	r.step(&ControlInputs{Now: r.now})
	two.Groups = append(slices.Clone(r.ctl.ShardMap().Groups), Group{ID: 3, Start: []byte{SpaceFS}})
	if err := r.ctl.SetShardMap(two); !errors.Is(err, ErrGroupID) {
		t.Fatalf("a map naming the dropped group 3 again was answered %v", err)
	}
	r.ctl = r.load(r.l)
	top, err := r.ctl.RestoreGroups(0)
	if err != nil || top != 3 {
		t.Fatalf("the restore answered %d, %v; want the dropped group's 3", top, err)
	}
	r.step(&ControlInputs{Now: r.now})
	if gs := r.ctl.ShardMap().Groups; len(gs) != 2 || gs[1].ID != 4 {
		t.Fatalf("the map after the restore is %+v, want group 2 replaced by group 4", gs)
	}
}

// A restore told to number its groups above an ID does, and the next numbers past those.
func TestARestoreNumbersItsGroupsAboveTheIDItIsGiven(t *testing.T) {
	r := newCtlRun(t)
	if err := r.ctl.SetShardMap(twoGroups()); err != nil {
		t.Fatal(err)
	}
	r.step(&ControlInputs{Now: r.now})
	for _, c := range [][2]uint64{{7, 8}, {3, 9}, {0, 10}} {
		r.ctl = r.load(r.l)
		if _, err := r.ctl.RestoreGroups(c[0]); err != nil {
			t.Fatal(err)
		}
		r.step(&ControlInputs{Now: r.now})
		if got := r.ctl.ShardMap().Groups[1].ID; got != c[1] {
			t.Fatalf("a restore above %d made group %d, want %d", c[0], got, c[1])
		}
	}
}

// A leader knows the running nodes from their reports alone, and a node that talks to the leader
// before it moves only MoveAfter later: a new leader refuses a restore until every node that runs
// has had the time to report, then for as long as one does.
func TestARestoreAskedOfANewLeaderIsRefusedWhileANodeRuns(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	r.restart(0)
	r.h = r.hs[0]
	r.lead()
	refused := func(request uint64) string {
		t.Helper()
		r.answers()
		r.admin(request, Admin{Op: AdminRestore})
		r.run(StepInterval * 5)
		got := r.answers()[request]
		if len(got) != 1 {
			t.Fatalf("the restore got answers %+v", got)
		}
		return got[0].Refused
	}
	if got := refused(1); !strings.Contains(got, ErrNewLeader.Error()) {
		t.Fatalf("a new leader that has heard no node answered a restore %q", got)
	}
	r.run(MoveAfter)
	node := NodeReport{Node: 2, Meta: true, Opened: []OpenedDisk{{Device: 1, Log: 0x77, Blocks: 1 << 20, Loop: 1}}}
	r.report(&node)
	r.run(chunkstore.NodeDownAfter - 6*StepInterval)
	if got := refused(2); !strings.Contains(got, ErrNodesReport.Error()) {
		t.Fatalf("a leader that heard a node within node_down_after answered a restore %q", got)
	}
	r.run(leaderGrace)
	if got := refused(3); got != "" {
		t.Fatalf("a restore with no node running is refused: %s", got)
	}
}

// A new leader's wait before a restore is counted on both of its clocks, as a time daemon can slew
// CLOCK_BOOTTIME by up to 22.6%: it goes on until the slower one has passed it, and says how long.
func TestANewLeaderTakesARestoreOnceBothItsClocksPassedItsGrace(t *testing.T) {
	const grace = MoveAfter + chunkstore.RetryAfter + chunkstore.NodeDownAfter
	for _, c := range []struct {
		rate float64
		left int
	}{{0.8, 3}, {1.2, 2}} {
		rate := c.rate
		r := newHostRun(t)
		r.lead()
		from, n := r.now, uint64(0)
		r.bootOf = func(int) core.Tick { return from + core.Tick(float64(r.now-from)*rate) }
		refusedAt := func(at core.Tick) string {
			r.run(from + at - r.now)
			r.answers()
			n++
			r.admin(n, Admin{Op: AdminRestore})
			r.run(StepInterval * 2)
			got := r.answers()[n]
			if len(got) != 1 {
				t.Fatalf("boot clock at rate %v: the restore got answers %+v", rate, got)
			}
			return got[0].Refused
		}
		boot := core.Tick(float64(grace) / rate)
		fast, slow := min(boot, grace), max(boot, grace)
		if got, want := refusedAt(fast+sec/2), fmt.Sprintf("%v: ask again in %d s", ErrNewLeader, c.left); got != want {
			t.Errorf("boot clock at rate %v: once the faster clock passed the grace a restore was answered %q, want %q", rate, got, want)
		}
		if got := refusedAt(slow + sec/2); got != "" {
			t.Errorf("boot clock at rate %v: once both clocks passed the grace a restore was refused: %s", rate, got)
		}
	}
}
