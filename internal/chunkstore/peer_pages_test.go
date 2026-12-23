package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const invWholePages = "a member's answer put together from its pages is what its store says at once"

// pagedAnswer names a member's answer to one peering of a primary's run.
type pagedAnswer struct {
	primary  int
	run      uint64
	id       core.RequestID
	disk     uint32
	interval uint32
}

// wholePages checks each answer a primary has put together, once, against its member's store as it is then, unless the member
// has gone on to another run or interval since.
func (c *rcluster) wholePages() error {
	for n, r := range c.reps {
		if r == nil || !c.s.Node(uint32(n)).Up() {
			continue
		}
		for i := range r.leads {
			l := &r.leads[i]
			if l.peer == nil {
				continue
			}
			for _, rp := range l.peer.replies {
				k := pagedAnswer{primary: n, run: r.run, id: l.peer.id, disk: rp.disk, interval: l.interval}
				d := slices.Index(c.ids, rp.disk)
				if c.paged[k] || d < 0 {
					continue
				}
				c.paged[k] = true
				m := c.reps[d]
				if m == nil || !c.s.Node(uint32(d)).Up() || m.run != rp.run {
					continue
				}
				p, e := m.table.entry(l.pg)
				if e == nil || e.Interval != l.interval {
					continue
				}
				now, decided, err := m.st.PeerState(l.pg.Pool, l.pg.Index, uint32(len(p.PGs)), nil)
				if err != nil {
					continue
				}
				got := slices.Clone(rp.chunks)
				for j := range got {
					got[j].Full = false
				}
				if !slices.Equal(got, now) || decided != rp.decided {
					return factsf(sim.Facts{Nodes: []int{n, d}}, "disk %d peers PG %v in interval %d and has disk %d's answer as %+v decided %d, which its store now gives as %+v decided %d", n, l.pg, l.interval, rp.disk, got, rp.decided, now, decided)
				}
			}
		}
	}
	return nil
}
