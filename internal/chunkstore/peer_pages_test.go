package chunkstore

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const invWholePages = "a member's answer put together from its pages is what its store says at once"

// drawPeerSizes cuts a run's peering messages by its seed: at one chunk a page and part an answer of two chunks takes several; at two most
// go whole in one, as those of a PG below the default sizes do. Its source is its own, so the run draws nothing else otherwise.
func drawPeerSizes(seed uint64) peerSizes {
	n := 1 + int(core.NewRand(seed^0x7061676573).Below(2))
	return peerSizes{page: n, part: n, window: 3, pgs: 1}
}

// cut has every replica, one that restarts later too, cut its peering messages by sizes in place of the seed's draw.
func (c *rcluster) cut(sizes peerSizes) {
	c.sizes = sizes
	for _, r := range c.reps {
		r.pager.peerSizes = sizes
	}
}

// twoAPage has most answers go whole in one page.
var twoAPage = peerSizes{page: 2, part: 2, window: 3, pgs: 1}

// pagedAnswer names a member's answer to one peering of a primary's run.
type pagedAnswer struct {
	primary  int
	run      uint64
	id       core.RequestID
	disk     uint32
	interval uint32
}

// holdsNothing reports whether a member names a chunk it has nothing of, as while its own recovery copy of version 0 waits: it
// names it no longer once the copy ends, and peering decides the same either way
// (TestAChunkAMemberHasNothingOfDecidesAsOneItDoesNotName).
func holdsNothing(c ChunkPeer) bool {
	return c.Whole == 0 && c.Logged == 0 && !c.Listed && c.Doubt == 0
}

// wholePages checks each answer a primary has put together, once, against its member's store as it is then, unless the member
// has gone on to another run, interval or answer since.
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
				if e == nil || e.Interval != l.interval || m.answerOf(l.pg) != rp.answer {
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
				got, now = slices.DeleteFunc(got, holdsNothing), slices.DeleteFunc(now, holdsNothing)
				for j := range min(len(got), len(now)) {
					// Punched, and mapped since its page: TestAPunchAcknowledgedBehindItsPageCostsNoWrite.
					now[j].Empty = now[j].Empty && got[j].Empty
				}
				if !slices.Equal(got, now) || decided != rp.decided {
					return factsf(sim.Facts{Nodes: []int{n, d}}, "disk %d peers PG %v in interval %d and has disk %d's answer as %+v decided %d, which its store now gives as %+v decided %d", n, l.pg, l.interval, rp.disk, got, rp.decided, now, decided)
				}
			}
		}
	}
	return nil
}

// Members of three intervals answer with random versions, lists, doubts and lost records, and name some chunks they have nothing of.
func TestAChunkAMemberHasNothingOfDecidesAsOneItDoesNotName(t *testing.T) {
	named, listed := 0, 0
	for seed := range uint64(20_000) {
		rng := core.NewRand(seed + 1)
		version := func() uint64 {
			return []uint64{0, MakeVersion(1, 1), MakeVersion(1, 2), MakeVersion(2, 3), MakeVersion(2, 4)}[rng.Below(5)]
		}
		e := &PGEntry{Interval: 3, Activated: uint32(rng.Below(3)), Members: []Member{{Disk: 1}, {Disk: 2}, {Disk: 3, Mark: Mark(rng.Below(2))}},
			Past: []PastInterval{{Interval: 2, MinLive: 1, Members: []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}}}}
		var with, without []peerReply
		for d := range uint32(3) {
			rp := peerReply{disk: d + 1, decided: uint32(rng.Below(3)), lost: rng.Below(8) == 0}
			var some []ChunkPeer
			var images []ChunkVersion
			for i := range core.InodeID(4) {
				c := ChunkPeer{Chunk: core.ChunkID{Volume: 1, Inode: i + 1}}
				if rng.Below(3) != 0 {
					c.Whole = version()
					c.Logged = max(c.Whole, version())
					if rng.Below(4) == 0 {
						c.Listed, c.Kept = true, version()
					}
					if rng.Below(6) == 0 {
						c.Doubt = version()
					}
				} else if rng.Below(2) == 0 {
					continue
				}
				rp.chunks = append(rp.chunks, c)
				// An image is of a version the member holds whole (Store.Images).
				image := ChunkVersion{Chunk: c.Chunk, Version: min(version(), c.Whole)}
				if !c.Listed {
					rp.images = append(rp.images, image)
				}
				if holdsNothing(c) {
					named++
					continue
				}
				some = append(some, c)
				if !c.Listed {
					images = append(images, image)
				}
			}
			with = append(with, rp)
			rp.chunks, rp.images = some, images
			without = append(without, rp)
		}
		say := func(replies []peerReply) string {
			_, kept := keep(e, replies, nil, nil, replicaPlants{})
			s := fmt.Sprint(slices.DeleteFunc(kept, func(k keptChunk) bool { return k.kept == 0 }))
			for _, rp := range replies {
				s += fmt.Sprint(" disk ", rp.disk, " listed ", rp.list, " imaged ", rp.imaged)
				listed += len(rp.list)
			}
			return s
		}
		if a, b := say(with), say(without); a != b {
			t.Fatalf("seed %d, answers %+v:\n%s\nwithout the chunks a member has nothing of\n%s", seed, with, a, b)
		}
	}
	if named == 0 || listed == 0 {
		t.Fatalf("%d chunks named for nothing, %d listed: the runs prove nothing", named, listed)
	}
}
