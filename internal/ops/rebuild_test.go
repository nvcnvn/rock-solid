package ops

import (
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
)

func (st *Status) coming(rule string) int {
	return slices.IndexFunc(st.Coming, func(it Item) bool { return it.Rule == rule })
}

// A rebuild past its time names why it has not started: three copies, each on its own node, with
// one of three nodes down leave no node to refill on, and the leader names the first PG stuck; with
// none named, the leader's next pass places them.
func TestStatusRebuildWithNowhereToGo(t *testing.T) {
	c := newCluster(1)
	c.down(3, 2*3600_000_000)
	l := c.node(10).Leader
	l.Disks[2].Nowhere = &PGName{Pool: 1, PG: 0}
	st := c.status()
	i := st.coming("rebuild_pending")
	if i < 0 || !strings.Contains(st.Coming[i].Text, "rebuild of 6 PGs on disk 3 (node-3) has nowhere to go for PG 1.0: pool 1 puts each of its 3 copies on its own node, and only 2 nodes have an up disk to take one") {
		t.Fatalf("a due rebuild with no node to go to:\n%s", st.Text())
	}
	k := c.node(10).Ctl
	l.Disks[2].Nowhere = nil
	st = c.status()
	if i := st.coming("rebuild_pending"); i < 0 || !strings.Contains(st.Coming[i].Text, "is due and has not started: each of its PGs has a disk to refill on") {
		t.Fatalf("a due rebuild with a disk to go to:\n%s", st.Text())
	}
	k.Disks[2].Hold, k.Disks[2].HoldLeftUs = true, 600_000_000
	if st = c.status(); !strings.Contains(st.Text(), "rebuild of 6 PGs on disk 3 (node-3) is held until 2026") {
		t.Fatalf("a held rebuild:\n%s", st.Text())
	}
}

// The leader's placement, not a copy of it, says a rebuild has nowhere to go: the PG its facts
// name, with the pool's rule: an erasure-coded pool of 6 members at most 1 to a disk, which the 3
// up disks, a spare among them, cannot hold.
func TestStatusRebuildNowhereFromTheLeader(t *testing.T) {
	c := newCluster(1)
	k := c.node(10).Ctl
	k.Pools[0].Replicas, k.Pools[0].Data, k.Pools[0].Parity, k.Pools[0].MaxPerDomain, k.Pools[0].FailureDomain = 0, 4, 2, 1, "disk"
	k.Disks = append(k.Disks, RecordedDisk{Disk: 4, Log: 104, Node: 1, Device: 4, Up: true, Class: "ssd"})
	c.down(3, 2*3600_000_000)
	c.node(10).Leader.Disks[2].Nowhere = &PGName{Pool: 1, PG: 2}
	st := c.status()
	if i := st.coming("rebuild_pending"); i < 0 || !strings.Contains(st.Coming[i].Text, "has nowhere to go for PG 1.2: pool 1 puts its 6 members at most 1 to a disk, and only 3 disks have an up disk to take one") {
		t.Fatalf("a due rebuild placement finds nowhere for:\n%s", st.Text())
	}
}

// explain disk of a disk the record holds gone says it is retired and names the disk its drive
// reports as since it was formatted again.
func TestExplainRetiredDisk(t *testing.T) {
	c := newCluster(1)
	k := c.node(10).Ctl
	k.Disks[2].Up, k.Disks[2].Gone = false, true
	k.Disks = append(k.Disks, RecordedDisk{Disk: 4, Log: 204, Node: 3, Device: 3, Up: true, Class: "ssd"})
	out, err := c.status().Explain("disk", "3")
	if err != nil || !strings.Contains(out, "disk 3  retired, was on node-3") || !strings.Contains(out, "reports as disk 4") {
		t.Fatalf("explain disk 3 (%v):\n%s", err, out)
	}
	k.Disks = k.Disks[:3]
	if out, err = c.status().Explain("disk", "3"); err != nil || !strings.Contains(out, "no disk reports from its drive") {
		t.Fatalf("explain disk 3 with no successor (%v):\n%s", err, out)
	}
}

// Status raises disk_rebuilding in each phase of an index rebuild, and in no other store phase.
func TestDiskRebuildingFiresInEachRebuildPhaseOnly(t *testing.T) {
	for _, phase := range []string{"draining", "recovering", "replaying", "serving", "failed", ""} {
		c, want := newCluster(1), phase == "draining" || phase == "recovering" || phase == "replaying"
		c.node(1).Disks[0].Store = phase
		if st := c.status(); st.Fires("disk_rebuilding") != want {
			t.Errorf("store phase %q: disk_rebuilding fires %v, want %v", phase, !want, want)
		}
	}
}

// A disk rebuilding its index serves nothing, so none of its PGs counts its copy clean: each runs a
// copy short, explain pg says so on its member's line, and with two copies the data is at risk.
func TestARebuildingDiskIsNoCleanCopy(t *testing.T) {
	c := newCluster(1)
	c.node(1).Disks[0].Store = "replaying"
	st := c.status()
	for _, p := range st.PGs {
		if p.Clean != 2 || p.Health != Degraded {
			t.Fatalf("PG %d.%d with disk 1 rebuilding: %d clean, %s", p.Pool, p.PG, p.Clean, StateName(p.Health))
		}
	}
	if out, err := st.Explain("pg", "1.1"); err != nil || !strings.Contains(out, "up, copy     rebuilding    no: its disk rebuilds its index") {
		t.Fatalf("explain pg 1.1 (%v):\n%s", err, out)
	}
	c.node(10).Ctl.Pools[0].Replicas = 2
	for i := range c.node(10).Ctl.Table.Pools[0].PGs {
		pg := &c.node(10).Ctl.Table.Pools[0].PGs[i]
		pg.Members = pg.Members[:2]
	}
	c.node(10).Ctl.Table.Pools[0].Replicas = 2
	if st = c.status(); st.State != AtRisk || !st.Fires("one_clean_copy") {
		t.Fatalf("two copies, one on a rebuilding disk:\n%s", st.Text())
	}
}

// A copy on a rebuilding disk is no clean copy to stop beside, no recovery source, and not one a
// lost disk takes away: safe-to-stop says no for the other copy's node, the rebuild reads the
// serving member, and losing the rebuilding disk leaves its PGs' clean count as it was.
func TestARebuildingDiskIsNoSourceNorCopyToStopBeside(t *testing.T) {
	c := newCluster(1)
	want := c.status().ifLost(1)
	c.node(1).Disks[0].Store = "replaying"
	if got := c.status().ifLost(1); got != want {
		t.Fatalf("if disk 1 is lost while it rebuilds: %q, want %q as when it serves", got, want)
	}
	c.node(1).Members[0].Short = 1 << 1
	st := c.status()
	safe(t, st, 3, false, "PG 1.0: node-3 holds its last clean copy")
	i := slices.IndexFunc(st.Rebuilds, func(r Rebuild) bool { return r.PG == 0 })
	if i < 0 || st.Rebuilds[i].Source != 3 || !slices.Equal(st.Rebuilds[i].Destination, []uint32{2}) {
		t.Fatalf("rebuilds %+v, want PG 1.0 read from disk 3 into disk 2", st.Rebuilds)
	}
}

// stuckLine is status's stuck item of pool 1, "" for none.
func stuckLine(st *Status) string {
	if i := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "stuck" }); i >= 0 {
		return st.Now[i].Text + " · " + st.Now[i].Action
	}
	return ""
}

// A pool's Stuck condition names PGs that copied nothing for stuck_after, which a PG whose member's
// disk is down does until its rebuild starts: status says the pool is stuck only when a PG copies
// nothing it could, says a rebuild with nowhere to go and what to add, and explain pool says which.
// In k8swalk "pool 1 is stuck" showed while a down disk waited refill_after, and with three nodes
// under rep3, with no reason or action.
func TestStuckOnlyWhenItIs(t *testing.T) {
	waiting := func() *cluster {
		c := newCluster(1)
		c.down(3, 120_000_000)
		c.node(10).Leader.Pools[0].Stuck = []uint32{0, 1, 2, 3, 4, 5}
		return c
	}
	c := waiting()
	st := c.status()
	if line := stuckLine(st); line != "" {
		t.Fatalf("status says a pool whose PGs wait for their down disk's rebuild is stuck: %s", line)
	}
	if ex, err := st.Explain("pool", "1"); err != nil || !strings.HasPrefix(ex, "pool 1  no condition\n") || !strings.Contains(ex, "\nwaiting  PGs [0 1 2 3 4 5] copy nothing until the rebuild of disk 3 (node-3), which starts 20") {
		t.Fatalf("explain pool of PGs waiting for a rebuild: %v\n%s", err, ex)
	}

	c = waiting()
	c.down(3, 2*3600_000_000)
	c.node(10).Leader.Disks[2].Nowhere = &PGName{Pool: 1, PG: 0}
	st = c.status()
	want := "pool 1 cannot rebuild PGs [0 1 2 3 4 5]: disk 3 (node-3) has nowhere to go for PG 1.0: pool 1 puts each of its 3 copies on its own node, and only 2 nodes have an up disk to take one · bring node-3 back, or add a node with a disk in the pool for placement to rebuild on"
	if line := stuckLine(st); line != want {
		t.Fatalf("status of a rebuild with nowhere to go says\n%s\nwant\n%s", line, want)
	}
	if ex, err := st.Explain("pool", "1"); err != nil || !strings.HasPrefix(ex, "pool 1  stuck\n") || !strings.Contains(ex, "\nnowhere  PGs [0 1 2 3 4 5]: disk 3 (node-3) has nowhere to go for PG 1.0") {
		t.Fatalf("explain pool of PGs with nowhere to rebuild: %v\n%s", err, ex)
	}

	c = newCluster(1)
	c.node(10).Leader.Pools[0].Stuck = []uint32{0, 1, 2, 3, 4, 5}
	st = c.status()
	if line := stuckLine(st); !strings.HasPrefix(line, "pool 1 is stuck: PGs [0 1 2 3 4 5] copied nothing for 1m0s · ") {
		t.Fatalf("status of PGs that copy nothing with every member up says %q", line)
	}
	if ex, err := st.Explain("pool", "1"); err != nil || !strings.Contains(ex, "\nstuck    PGs [0 1 2 3 4 5] copied nothing for 1m0s with nothing to wait for") {
		t.Fatalf("explain pool of stuck PGs: %v\n%s", err, ex)
	}
}

// A down disk past refill_after whose rebuild has somewhere to go but never starts leaves its PGs
// stuck, and status says so.
func TestDueRebuildThatNeverStartsIsStuck(t *testing.T) {
	c := newCluster(1)
	c.down(3, 2*3600_000_000)
	c.node(10).Leader.Pools[0].Stuck = []uint32{0, 1, 2, 3, 4, 5}
	if line := stuckLine(c.status()); line == "" {
		t.Fatal("a due rebuild that never starts raises no stuck item")
	}
}

// An operator's `node refill` makes a down disk's rebuild due at once: the record commits its age
// as at least refill_after, while the leader's detector still reports the minutes since it went
// down. A PG that then copies nothing is stuck, not waiting for a rebuild that started.
func TestRefillAskedRebuildThatCopiesNothingIsStuck(t *testing.T) {
	c := newCluster(1)
	c.down(3, 120_000_000)
	c.node(10).Ctl.Disks[2].DownAgeUs = chunkstore.RefillAfter
	c.node(10).Leader.Pools[0].Stuck = []uint32{0, 1, 2, 3, 4, 5}
	st := c.status()
	if line := stuckLine(st); line == "" {
		ex, _ := st.Explain("pool", "1")
		t.Fatalf("a refill asked by the operator that copies nothing raises no stuck item; explain pool says\n%s", ex)
	}
}

// A PG whose up member lacks copies its up primary holds, and copies nothing, is stuck whatever its
// down member waits for; a hold on the down node must not hide it for the hold's length.
func TestUpMemberLackingCopiesIsStuckBesideAHeldDownMember(t *testing.T) {
	c := newCluster(1)
	c.down(3, 1200_000_000)
	k := c.node(10).Ctl
	k.Disks[2].Hold, k.Disks[2].HoldLeftUs = true, 4*3600_000_000
	c.short(0, 1)
	c.node(10).Leader.Pools[0].Stuck = []uint32{0}
	st := c.status()
	if line := stuckLine(st); line == "" {
		ex, _ := st.Explain("pool", "1")
		t.Fatalf("PG 1.0's up member lacks copies and nothing copies for 4 h of hold, and status raises no stuck item; explain pool says\n%s", ex)
	}
}

// A PG with two down members, one whose rebuild is not due and one whose rebuild is due with
// somewhere to go, is stuck: the second rebuild should be copying.
func TestOneDueRebuildMakesAPGStuck(t *testing.T) {
	c := newCluster(1)
	c.down(3, 30_000_000)
	c.down(2, 2*3600_000_000)
	c.node(10).Leader.Pools[0].Stuck = []uint32{0}
	if line := stuckLine(c.status()); line == "" {
		t.Fatal("a PG with a due rebuild that copies nothing raises no stuck item, as its other down member waits")
	}
}

// A volume on a pool whose PGs only wait for a down disk's rebuild carries no stuck concern.
func TestVolumeVerdictIgnoresWaitingPGs(t *testing.T) {
	c := newCluster(1)
	c.down(3, 120_000_000)
	c.node(10).Leader.Pools[0].Stuck = []uint32{0, 1, 2, 3, 4, 5}
	st := c.status()
	i := slices.IndexFunc(st.Volumes, func(v VolumeStatus) bool { return v.Volume == 3 })
	if i < 0 {
		t.Fatalf("no volume 3: %+v", st.Volumes)
	}
	if slices.ContainsFunc(st.Volumes[i].Concerns, func(s string) bool { return strings.Contains(s, "copy nothing") || strings.Contains(s, "stuck") }) {
		t.Fatalf("volume 3's concerns name waiting PGs as stuck: %v", st.Volumes[i].Concerns)
	}
}
