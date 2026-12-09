package ops

import (
	"slices"
	"strings"
	"testing"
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

// The leader's placement, not a copy of it, says a rebuild has nowhere to go: on an erasure-coded
// pool with no max_per_domain, which placement reads as no member to any domain, a spare disk of
// the failure domain does not take the down disk's members.
func TestStatusRebuildNowhereFromTheLeader(t *testing.T) {
	c := newCluster(1)
	k := c.node(10).Ctl
	k.Pools[0].Replicas, k.Pools[0].Data, k.Pools[0].Parity, k.Pools[0].MaxPerDomain, k.Pools[0].FailureDomain = 0, 4, 2, 0, "disk"
	k.Disks = append(k.Disks, RecordedDisk{Disk: 4, Log: 104, Node: 1, Device: 4, Up: true, Class: "ssd"})
	c.down(3, 2*3600_000_000)
	c.node(10).Leader.Disks[2].Nowhere = &PGName{Pool: 1, PG: 2}
	st := c.status()
	if i := st.coming("rebuild_pending"); i < 0 || !strings.Contains(st.Coming[i].Text, "has nowhere to go for PG 1.2: pool 1 puts its 6 members at most 0 to a disk, and only 3 disks have an up disk to take one") {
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
