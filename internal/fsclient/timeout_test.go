package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// No entry or attribute timeout a reply gives reaches past the session lease once the kernel has
// rounded it up to a jiffy and trusted it through that jiffy, two ticks at HZ=100, counting on a
// CLOCK_BOOTTIME slewed 22.6% slow while the lease ends on the raw clock, and one is given while
// the lease has a cache time left.
func TestNoTimeoutReachesPastTheSessionLease(t *testing.T) {
	const twoTicks core.Tick = 20_000
	slowest := func(boot core.Tick) core.Tick { return boot * 1000 / 774 }
	h := newMount(t, Config{})
	h.create(meta.RootInode, "f")
	h.mkdir(meta.RootInode, "d")
	for _, left := range []core.Tick{2 * cacheTime, cacheTime, 300_000, 30_000, leaseSlack, twoTicks, 1} {
		h.m.left = left
		for _, name := range []string{"f", "d"} {
			e := h.entry(h.lookup(meta.RootInode, name))
			for _, d := range [][2]uint64{{e.EntryValid, uint64(e.EntryValidNsec)}, {e.AttrValid, uint64(e.AttrValidNsec)}} {
				if to := core.Tick(d[0]*1e6 + d[1]/1e3); to != 0 && slowest(to+twoTicks) > left {
					t.Fatalf("%q's entry with %d µs of lease left: %+v", name, left, e)
				}
			}
			if left > cacheTime && e.AttrValid == 0 && e.AttrValidNsec == 0 {
				t.Fatalf("%q's entry with %d µs of lease left gives no attributes: %+v", name, left, e)
			}
		}
	}
}
