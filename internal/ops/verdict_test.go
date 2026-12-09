package ops

import (
	"slices"
	"strings"
	"testing"
)

// emptyDisk adds disk 4 on node 1, up, holding no PG member.
func emptyDisk(c *cluster) {
	k, l := c.node(10).Ctl, c.node(10).Leader
	k.Disks = append(k.Disks, RecordedDisk{Disk: 4, Log: 104, Node: 1, Device: 4, Up: true, Class: "ssd"})
	l.Disks = append(l.Disks, LeaderDisk{Disk: 4, Mark: "up", HeardAgeUs: 400_000})
	c.node(1).Disks = append(c.node(1).Disks, Disk{Disk: 4, State: "open", Path: "/dev/disk/by-id/nvme-4"})
}

// One fact, one severity: the cluster is never better than its worst disk, on cases the rule
// scenarios do not reach.
func TestNoDiskDownOrInMaintenanceIsWorseThanItsCluster(t *testing.T) {
	for name, set := range map[string]func(c *cluster){
		"an empty disk down beside an up one on its node": func(c *cluster) {
			emptyDisk(c)
			k, l := c.node(10).Ctl, c.node(10).Leader
			k.Disks[3].Up, k.Disks[3].DownAgeUs = false, 1
			l.Disks[3].Mark, l.Disks[3].DownAgeUs = "down", 1
		},
		"an empty disk of a node in maintenance": func(c *cluster) {
			emptyDisk(c)
			c.node(10).Ctl.Disks[3].Maintenance, c.node(10).Ctl.Disks[3].MaintenanceLeftUs = true, 600_000_000
		},
		"a disk whose maintenance mark the table does not carry yet": func(c *cluster) {
			c.node(10).Ctl.Disks[0].Maintenance, c.node(10).Ctl.Disks[0].MaintenanceLeftUs = true, 600_000_000
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(1)
			set(c)
			st := c.status()
			for _, d := range st.Disks {
				if d.State > st.State {
					t.Errorf("disk %d is %s (%q) while status is %s: %+v", d.Disk, d.StateName, d.Concerns, st.Name, st.Now)
				}
			}
		})
	}
}

// The disk a near-full concern names reads no worse than the cluster while the leader's figures,
// read apart from the node's, have not raised NearFull yet.
func TestNearFullDiskWaitsForThePool(t *testing.T) {
	c := newCluster(1)
	d := &c.node(1).Disks[0]
	d.Blocks, d.Fill, d.LogFill.LimitBlocks = 1000, 860, 950
	st := c.status()
	for _, d := range st.Disks {
		if d.State > st.State {
			t.Errorf("disk %d is %s (%q) while status is %s", d.Disk, d.StateName, d.Concerns, st.Name)
		}
	}
}

// The other side of one severity per fact: a disk an item names is at least that item's state.
func TestNoDiskIsBetterThanItsItem(t *testing.T) {
	for id, set := range scenarios {
		c := newCluster(1)
		set(c)
		st := c.status()
		for _, it := range append(st.Now, st.Coming...) {
			n, ok := strings.CutPrefix(it.Explain, "rock-solid explain disk ")
			if !ok {
				continue
			}
			for _, d := range st.Disks {
				if n == strconvU(d.Disk) && d.State < it.State {
					t.Errorf("rule %s: disk %d is %s (%q) while its item %s is %s", id, d.Disk, d.StateName, d.Concerns, it.Rule, it.Name)
				}
			}
		}
	}
}

func strconvU(d uint32) string { return strings.TrimPrefix(explainDisk(d), "rock-solid explain disk ") }

// A disk whose PG no report gives is rated as pg_unknown rates that PG.
func TestDiskOfAnUnknownPGIsDegraded(t *testing.T) {
	c := newCluster(1)
	scenarios["pg_unknown"](c)
	for _, d := range c.status().Disks {
		if d.Disk == 2 && (d.State != Degraded || !slices.ContainsFunc(d.Concerns, func(s string) bool { return strings.HasPrefix(s, "no report gives the copies") })) {
			t.Errorf("disk 2 beside unknown PGs: %s %q", d.StateName, d.Concerns)
		}
	}
}

// A disk's document lists the items behind its concerns: those naming its PGs, its pools and its
// node, besides those naming it.
func TestDiskDocumentListsTheItemsBehindItsConcerns(t *testing.T) {
	c := newCluster(1)
	c.short(0, 1)
	c.node(10).Leader.Pools[0].NearFull = true
	d, _ := c.status().ExplainDoc("disk", "1")
	var rules []string
	for _, it := range d.Now {
		rules = append(rules, it.Rule)
	}
	if !slices.Contains(rules, "pg_short") || !slices.Contains(rules, "near_full") {
		t.Errorf("explain disk 1 beside a short PG 1.0 and a near-full pool lists %q", rules)
	}
}
