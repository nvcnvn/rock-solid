package ops

import (
	"slices"
	"strings"
	"testing"
)

// The original complaint: a disk 86% full read a green headline. With no PG concern on it, the
// disk is Degraded once the leader raises its pool's NearFull, Unavailable once Full, the
// cluster agrees, and before the leader raises anything the fill is named, not silent.
func TestANearFullDiskReadsAsItsPool(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fill      uint64
		set       func(c *cluster)
		disk, all State
	}{
		{"leader not yet", 860, func(c *cluster) {}, Healthy, Healthy},
		{"pool near full", 860, func(c *cluster) { c.node(10).Leader.Pools[0].NearFull = true }, Degraded, Degraded},
		{"pool full", 950, func(c *cluster) { c.node(10).Leader.Pools[0].Full = true }, Unavailable, Unavailable},
		{"near full in a full pool", 860, func(c *cluster) { c.node(10).Leader.Pools[0].Full = true }, Degraded, Unavailable},
		{"second pool near full", 860, func(c *cluster) {
			l := c.node(10).Leader
			l.Pools = append(l.Pools, PoolState{Pool: 2, Ready: true, NearFull: true, Disks: []PoolDisk{{Disk: 1}}})
		}, Degraded, Degraded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(1)
			d := &c.node(1).Disks[0]
			d.Blocks, d.Fill, d.LogFill.LimitBlocks = 1000, tc.fill, 950
			tc.set(c)
			st := c.status()
			i := slices.IndexFunc(st.Disks, func(d DiskStatus) bool { return d.Disk == 1 })
			k := st.Disks[i]
			if k.State != tc.disk || st.State != tc.all || !slices.ContainsFunc(k.Concerns, func(s string) bool { return strings.HasPrefix(s, "near full") || strings.HasPrefix(s, "full") }) {
				t.Errorf("disk 1 %s %q, status %s; want disk %s, status %s, its fill named", k.StateName, k.Concerns, st.Name, StateName(tc.disk), StateName(tc.all))
			}
		})
	}
}
