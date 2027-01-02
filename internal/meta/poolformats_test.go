package meta

import (
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// drives is node's report of drives of its own, the first ready of them opened and the others under format.
func drives(node uint32, ready, of int) *NodeReport {
	nr := &NodeReport{Node: node, Formatting: uint32(of - ready)}
	for d := range uint64(ready) {
		nr.Opened = append(nr.Opened, OpenedDisk{Device: d + 1, Log: uint64(node)<<8 | d, Blocks: 1 << 20})
	}
	return nr
}

// asked sends the host an operator's command and returns the refusal it was answered with, "" once it took effect.
func (r *hostRun) asked(request uint64, a Admin) string {
	r.t.Helper()
	r.answers()
	r.admin(request, a)
	for range 10 {
		if got := r.answers()[request]; len(got) == 1 {
			return got[0].Refused
		}
		r.run(StepInterval)
	}
	r.t.Fatalf("%+v was never answered", a)
	return ""
}

func (r *hostRun) pgCount(pool core.PoolID) uint32 {
	for _, p := range r.h.Control().Pools() {
		if p.ID == pool {
			return p.Pool.PGCount
		}
	}
	return 0
}

// Three nodes of 4 new drives have one ready each as the operator makes the pool. With no pg_count the command is refused,
// naming each node, its drives under format and both ways on, and once they are ready the pool gets the PGs that 12
// disks call for, not 3's.
func TestAPoolIsNotSizedWhileDrivesStillFormat(t *testing.T) {
	r := newHostRun(t)
	r.settled()
	for n := uint32(2); n <= 4; n++ {
		r.report(drives(n, 1, 4))
	}
	r.run(StepInterval)
	no := r.asked(1, Admin{Op: AdminPool, Pool: 1})
	for _, want := range []string{ErrDrivesPending.Error(), "3 drives of node 2 under format, 3 drives of node 3 under format, 3 drives of node 4 under format", "again", "-pg-count"} {
		if !strings.Contains(no, want) {
			t.Errorf("answered %q, which lacks %q", no, want)
		}
	}
	r.report(drives(2, 4, 4))
	r.report(drives(3, 4, 4))
	r.report(drives(4, 3, 4))
	if no := r.asked(2, Admin{Op: AdminPool, Pool: 1}); !strings.Contains(no, ": 1 drive of node 4 under format;") {
		t.Errorf("with one drive left to format: answered %q", no)
	}
	r.report(drives(4, 4, 4))
	if no := r.asked(3, Admin{Op: AdminPool, Pool: 1}); no != "" {
		t.Fatalf("with every drive ready: refused: %s", no)
	}
	if got, want := r.pgCount(1), chunkstore.PGCountFor(12, 3); got != want {
		t.Errorf("the pool has %d PGs, want %d for 12 disks", got, want)
	}
}

// What a drive under format does not hold back: a pool given its pg_count, a change of a pool that exists or the same
// command again, and any pool once its node fell silent. A setting no pool takes is refused for itself.
func TestADriveUnderFormatHoldsBackOnlyAPoolSizedByIt(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	hear := func(last uint32) {
		for n := uint32(2); n <= last; n++ {
			r.report(drives(n, 1, 1))
		}
	}
	hear(4)
	r.report(drives(5, 0, 2))
	r.run(StepInterval)
	if no := r.asked(1, Admin{Op: AdminPool, Pool: 1, Spec: chunkstore.PoolSpec{Replicas: new(9)}}); no == "" || strings.Contains(no, ErrDrivesPending.Error()) {
		t.Errorf("9 replicas: answered %q", no)
	}
	for i, spec := range []chunkstore.PoolSpec{{PGCount: new(uint32(64))}, {}, {WriteLimit: new(uint8(50))}} {
		if no := r.asked(uint64(i)+2, Admin{Op: AdminPool, Pool: 1, Spec: spec}); no != "" || r.pgCount(1) != 64 {
			t.Errorf("command %d on pool 1: refused %q, %d PGs", i, no, r.pgCount(1))
		}
	}
	if no := r.asked(5, Admin{Op: AdminPool, Pool: 2}); !strings.Contains(no, "2 drives of node 5") {
		t.Errorf("a second pool with no pg_count: answered %q", no)
	}
	for range chunkstore.NodeDownAfter/StepInterval + 2 {
		hear(4)
		r.run(StepInterval)
	}
	if no := r.asked(6, Admin{Op: AdminPool, Pool: 2}); no != "" {
		t.Errorf("with the node of the drives under format silent for node_down_after: refused: %s", no)
	}
}

// A voter that takes the lead knows the drives under format from the reports it heard as a follower, before any node reports
// to it again.
func TestANewLeaderKnowsTheDrivesThatStillFormat(t *testing.T) {
	r, l := failedOver(t, func(n uint32) *NodeReport { return drives(n, 1, 4) }, true)
	if an, ok := r.command(l, 1, Admin{Op: AdminPool, Pool: 1}); !ok || !strings.Contains(an.Refused, "3 drives of node 2 under format, 3 drives of node 3 under format, 3 drives of node 4 under format") {
		t.Errorf("the new leader answered %v, %q", ok, an.Refused)
	}
}

// An operator's command on a node whose drives all still format says so, rather than only that the node has no disk.
func TestANodeActionSaysThatTheNodesDrivesStillFormat(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	r.report(drives(2, 0, 4))
	r.run(StepInterval)
	for i, a := range []Admin{{Op: AdminMaintenance, Node: 2, For: AgeStep}, {Op: AdminHold, Node: 2, For: AgeStep}, {Op: AdminRefill, Node: 2}} {
		for _, a.DryRun = range []bool{true, false} {
			if no := r.asked(uint64(2*i+map[bool]int{true: 1, false: 2}[a.DryRun]), a); !strings.Contains(no, "node 2: "+ErrUnknownNode.Error()) || !strings.Contains(no, "yet: it has 4 drives under format") {
				t.Errorf("%+v answered %q", a, no)
			}
		}
	}
	if no := r.asked(9, Admin{Op: AdminHold, Node: 3, For: AgeStep}); !strings.HasSuffix(no, ErrUnknownNode.Error()) {
		t.Errorf("a node never heard from: answered %q", no)
	}
}

// yetToOpen is node's report of drives of its own, the first ready of them opened and the others not yet read, held as held says.
func yetToOpen(node uint32, ready int, held ...string) *NodeReport {
	nr := drives(node, ready, ready)
	for i, h := range held {
		nr.Pending = append(nr.Pending, PendingDrive{Device: uint64(ready + i + 1), Held: h})
	}
	return nr
}

// Nodes that restart while their drives format report none under format until each was read again: a pool with no pg_count
// still waits for them, and gets the PGs that all 12 disks call for.
func TestAPoolWaitsForTheDrivesANodeHasYetToRead(t *testing.T) {
	r := newHostRun(t)
	r.settled()
	for n := uint32(2); n <= 4; n++ {
		r.report(drives(n, 1, 4))
	}
	r.run(StepInterval)
	for n := uint32(2); n <= 4; n++ {
		r.report(yetToOpen(n, 1, "", "", ""))
	}
	if no := r.asked(1, Admin{Op: AdminPool, Pool: 1}); !strings.Contains(no, ErrDrivesPending.Error()+": 3 drives of node 2 still being read, 3 drives of node 3 still being read, 3 drives of node 4 still being read; run") {
		t.Errorf("answered %q", no)
	}
	for n := uint32(2); n <= 4; n++ {
		r.report(drives(n, 4, 4))
	}
	if no := r.asked(2, Admin{Op: AdminPool, Pool: 1}); no != "" {
		t.Fatalf("with every drive ready: refused: %s", no)
	}
	if got, want := r.pgCount(1), chunkstore.PGCountFor(12, 3); got != want {
		t.Errorf("the pool has %d PGs, want %d for 12 disks", got, want)
	}
}

// A held drive holds a pool sized by the disks back, and the refusal names it, its node, what holds it and both ways on: the
// pool is made once its node no longer waits for it, or with a pg_count. Past 8 such drives it counts the others.
func TestARefusedPoolNamesTheDriveThatIsHeld(t *testing.T) {
	r := newHostRun(t)
	r.settled()
	const held = "/dev/sdb, which is mounted at /mnt/old"
	r.report(drives(2, 1, 1))
	r.report(drives(3, 1, 1))
	r.report(yetToOpen(4, 1, held))
	r.run(StepInterval)
	no := r.asked(1, Admin{Op: AdminPool, Pool: 1})
	for _, want := range []string{ErrDrivesPending.Error(), "node 4 waits for " + held, "off the node's devices", "run the command again", "-pg-count"} {
		if !strings.Contains(no, want) {
			t.Errorf("answered %q, which lacks %q", no, want)
		}
	}
	if no := r.asked(2, Admin{Op: AdminPool, Pool: 1, Spec: chunkstore.PoolSpec{PGCount: new(uint32(256))}}); no != "" || r.pgCount(1) != 256 {
		t.Errorf("with a pg_count: refused %q, %d PGs", no, r.pgCount(1))
	}
	r.report(yetToOpen(4, 1, slices.Repeat([]string{held}, 11)...))
	if no := r.asked(3, Admin{Op: AdminPool, Pool: 2}); strings.Count(no, held) != 8 || !strings.Contains(no, "3 drives more held by something else") {
		t.Errorf("with 11 drives held: answered %q", no)
	}
	r.report(drives(4, 1, 1))
	if no := r.asked(4, Admin{Op: AdminPool, Pool: 2}); no != "" || r.pgCount(2) != chunkstore.PGCountFor(3, 3) {
		t.Errorf("with the drive off its node: refused %q, %d PGs", no, r.pgCount(2))
	}
}

// A disk of the cluster counts toward a pool's size also while its node, started again, has yet to open its drive or finds it held,
// so it holds no pool back; a new drive beside it does.
func TestADiskOfTheClusterThatItsNodeHasYetToOpenHoldsNoPoolBack(t *testing.T) {
	r := newHostRun(t)
	r.settled()
	for n := uint32(2); n <= 4; n++ {
		r.report(drives(n, 2, 2))
	}
	r.run(StepInterval)
	for n := uint32(2); n <= 4; n++ {
		r.report(yetToOpen(n, 0, "", "/dev/sdb, which something else holds"))
	}
	if no := r.asked(1, Admin{Op: AdminPool, Pool: 1}); no != "" || r.pgCount(1) != chunkstore.PGCountFor(6, 3) {
		t.Fatalf("refused %q, %d PGs, want %d for the 6 disks", no, r.pgCount(1), chunkstore.PGCountFor(6, 3))
	}
	nr := yetToOpen(4, 0, "", "")
	nr.Pending[1].Device = 9
	r.report(nr)
	if no := r.asked(2, Admin{Op: AdminPool, Pool: 2}); !strings.Contains(no, ": 1 drive of node 4 still being read;") {
		t.Errorf("with a new drive beside the disks: answered %q", no)
	}
}

// A report of a build from before the count of drives under format, or from before the drives yet to open, ends without them,
// and says none.
func TestAReportOfAnEarlierBuildSaysNoDriveHasYetToJoin(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	full := appendNodeReport(nil, drives(2, 1, 4))
	full = full[:len(full)-1] // without the address, which came after the drives yet to open
	held := yetToOpen(2, 1, "", "/dev/b, which something else holds")
	held.Formatting = 3
	for _, c := range []struct {
		body    []byte
		want    uint32
		pending int
		bad     bool
	}{{full[:len(full)-2], 0, 0, false}, {full[:len(full)-1], 3, 0, false}, {full, 3, 0, false}, {appendNodeReport(nil, held), 3, 2, false},
		{append(slices.Clone(full[:len(full)-2]), 0xff, 0xff, 0xff, 0xff, 0x1f), 0, 0, true}, {append(slices.Clone(full[:len(full)-1]), 2, 7, 0), 0, 0, true}} {
		var m core.Msg
		if err := encodeBody(pool, 1, KindNodeReport, 0, c.body, &m); err != nil {
			t.Fatal(err)
		}
		nr := NodeReport{Formatting: 7, Pending: []PendingDrive{{Device: 1}}}
		err := DecodeNodeReport(pool, &m, &nr)
		if c.bad != (err != nil) || !c.bad && (nr.Formatting != c.want || len(nr.Pending) != c.pending || len(nr.Opened) != 1) {
			t.Errorf("%x decodes to %+v, %v, want %d drives under format and %d to open", c.body, nr, err, c.want, c.pending)
		}
	}
}

// A cluster of 98 nodes that starts is told of in one readable line: of each thing waited for the refusal names 8 nodes and counts the rest.
func TestTheRefusalOfAPoolNamesFewNodes(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	hear := func(says func(n uint32) *NodeReport) {
		for n := uint32(2); n <= 99; n++ {
			r.report(says(n))
		}
	}
	hear(func(n uint32) *NodeReport {
		nr := yetToOpen(n, 1, "", "")
		nr.Formatting = 3
		return nr
	})
	r.run(3 * StepInterval)
	no := r.asked(1, Admin{Op: AdminPool, Pool: 1})
	for _, want := range []string{"3 drives of node 9 under format", "2 drives of node 9 still being read", "270 drives of 90 more nodes under format", "180 drives of 90 more nodes still being read"} {
		if !strings.Contains(no, want) {
			t.Errorf("answered %q, which lacks %q", no, want)
		}
	}
	if strings.Contains(no, "node 10 ") {
		t.Errorf("answered %q, which names a ninth node", no)
	}
	r.restart(0)
	r.lead()
	if no := r.asked(2, Admin{Op: AdminPool, Pool: 1}); !strings.Contains(no, "hear from node 2, node 3, node 4, node 5, node 6, node 7, node 8, node 9 and 90 more nodes, which may") {
		t.Errorf("a leader that heard none answered %q", no)
	}
}

// A pool that no wait can make valid is refused for itself, not told to wait: its ID is reserved, or its copies need more nodes or disks
// than there are, also with the drives yet to join, however many a node tells of. One that these make valid waits.
func TestAPoolNoWaitCanMakeIsRefusedForItself(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	r.report(yetToOpen(2, 1, "", "/dev/sdb, which something else holds"))
	r.report(&NodeReport{Node: 3, Formatting: math.MaxUint32})
	r.run(StepInterval)
	disk := chunkstore.PoolSpec{FailureDomain: chunkstore.DomainDisk}
	ssd := chunkstore.PoolSpec{Replicas: new(2), DiskClass: "ssd"}
	for i, c := range []struct {
		pool core.PoolID
		spec chunkstore.PoolSpec
		want string
	}{
		{0, chunkstore.PoolSpec{}, ErrReservedPool.Error()},
		{chunkstore.RecordPool, chunkstore.PoolSpec{}, ErrReservedPool.Error()},
		{1, chunkstore.PoolSpec{}, "needs 3 nodes with disks, and 2 have them, counting the drives yet to join; start the missing nodes, then run the command again"},
		{1, chunkstore.PoolSpec{Replicas: new(2)}, ErrDrivesPending.Error()},
		{1, disk, ErrDrivesPending.Error()},
		{1, ssd, ErrDrivesPending.Error()},
	} {
		if no := r.asked(uint64(i)+1, Admin{Op: AdminPool, Pool: c.pool, Spec: c.spec}); !strings.Contains(no, c.want) {
			t.Errorf("pool %d, %+v: answered %q, which lacks %q", c.pool, c.spec, no, c.want)
		}
	}
	none := newHostRun(t)
	none.lead()
	if no := none.asked(1, Admin{Op: AdminPool, Pool: 1}); !strings.HasSuffix(no, "no disk has joined yet") {
		t.Errorf("with no node yet: answered %q, where the command line says itself what to do", no)
	}
	r.report(drives(2, 1, 1))
	r.report(drives(3, 1, 1))
	if no := r.asked(8, Admin{Op: AdminPool, Pool: 1}); !strings.HasSuffix(no, "needs 3 nodes with disks, and 2 have them; start the missing nodes, then run the command again") {
		t.Errorf("3 copies on two nodes with no drive yet to join: answered %q", no)
	}
	r.restart(0)
	r.lead()
	if no := r.asked(9, Admin{Op: AdminPool, Pool: 1, Spec: disk}); !strings.Contains(no, ErrNodesUnheard.Error()) {
		t.Errorf("3 copies on the disks of a node not heard from: answered %q", no)
	}
}
