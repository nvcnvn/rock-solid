package ops

import "testing"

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
