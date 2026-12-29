package chunkstore

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

type doubtCase struct {
	first      bool // the rotted write is the chunk's first: no earlier version on the member
	header     bool // rot the record's header block instead of its chunk block
	crashTwice bool // crash the member again once its store serves, before the decision
}

// doubtRun is lastRecordGoesBad with variants. Returns an error if the acknowledged v is rolled back.
func doubtRun(t *testing.T, dc doubtCase) error {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	r := seededSoleRunOn(t, 1, 2, 3, sim.DefaultSettings(), geo, nil)
	c := r.c
	a := chunkIn(pg0, 1, 0)
	if !dc.first {
		c.until(c.write(pg0, a, 0, bytes.Repeat([]byte{0xaa}, core.BlockSize)))
		c.settle()
	}
	ms := r.members()
	p, s := ms[0].Disk, ms[1].Disk
	ns := c.node(s)
	id := c.write(pg0, a, 0, bytes.Repeat([]byte{0xcc}, core.BlockSize))
	if rp, ok := r.answered(id, 10_000_000); !ok || rp.Status != StatusOK {
		t.Fatalf("v answered %+v %v", rp, ok)
	}
	v := c.newest(c.node(p), a)
	if dc.header {
		e, _ := c.reps[ns].Store().Index().Lookup(testPool, a, 0)
		disklogtest.SpoilParity(c.s.Node(uint32(ns)).Disk(0), e.Header)
		c.s.Node(uint32(ns)).Disk(0).StickyBad(e.Header, e.Header, sim.DamageRead)
	} else {
		c.rotAt(ns, a, 0, sim.DamageRead)
	}
	c.s.Crash(uint32(ns), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(ns))
	if dc.crashTwice {
		for i := 0; c.reps[ns].Store().phase != serving; i++ {
			if i > 1_000_000 {
				t.Fatal("the store never served")
			}
			c.step()
		}
		if len(c.reps[ns].Store().doubt) == 0 {
			t.Fatal("no doubt left to forget at the second crash")
		}
		c.s.Crash(uint32(ns), func(int, int, core.LBA) bool { return false })
		c.s.Restart(uint32(ns))
	}
	r.tick(30_000_000)
	if got := c.newest(c.node(p), a); got < v {
		return fmt.Errorf("the primary rolled acknowledged v (%d) back to %d", v, got)
	}
	if rp, data := r.read(a); rp.Status == StatusOK && data[0] != 0xcc {
		return fmt.Errorf("acknowledged v reads as % x... (status %d)", data[:4], rp.Status)
	}
	return nil
}

// A rotted first write of a chunk: the member's index names no chunk, so its report must add one.
func TestAVersionInDoubtOnAChunksFirstWriteIsKept(t *testing.T) {
	if err := doubtRun(t, doubtCase{first: true}); err != nil {
		t.Fatal(err)
	}
}

// A second crash before the PG's decision must not forget the doubt (unticked item).
func TestAVersionInDoubtSurvivesASecondCrash(t *testing.T) {
	if err := doubtRun(t, doubtCase{crashTwice: true}); err != nil {
		t.Fatal(err)
	}
}

// Regression (seed 1375 of the rot run): a restart puts an acknowledged write in doubt and erases its
// record's header; a second restart before the PG decides sees a blank there and drops the record's
// unreadable block behind it, forgetting the version.
func TestAVersionInDoubtSurvivesASecondRestartAmongFaults(t *testing.T) {
	t.Parallel()
	if err := runRot(t, 1375, false); err != nil {
		t.Fatal(err)
	}
}

// a version in doubt outlives the mark recovery left on disk: once
// checkpoints since the restart pass the marked record and the cleaner may take its segment, a
// second restart before PG 0 decides reads the doubt from the index alone.
func TestAVersionInDoubtSurvivesACheckpointPastItsMark(t *testing.T) {
	h := newRecoveryHarness(t)
	a, b := core.ChunkID{Volume: 1, Inode: 7, Index: 1}, core.ChunkID{Volume: 1, Inode: 7, Index: 2}
	h.sync(h.memberWrite(a, 0, 1, MakeVersion(3, 1), 1))
	h.sync(h.memberWrite(b, 0, 1, MakeVersion(3, 2), 2))
	x, ok := h.s.Index().Lookup(testPool, b, 0)
	if !ok || x.LBA == 0 {
		t.Fatal("no mapping of b's block")
	}
	h.disk.StickyBad(x.LBA, x.LBA, sim.FailIO)
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	h.oracle = nil
	restart(h)
	doubt := func(when string) {
		t.Helper()
		got, _ := h.peerState(0, 1)
		if !slices.ContainsFunc(got, func(p ChunkPeer) bool { return p.Chunk == b && p.Doubt == MakeVersion(3, 2) }) {
			t.Fatalf("%s: b not in doubt at 3.2: %+v", when, got)
		}
	}
	doubt("first restart")
	floor := h.s.Log().ReplayFloor()
	for i := uint32(1); h.s.Log().ReplayFloor() <= floor+200; i++ {
		if i == 2000 {
			t.Fatalf("replay floor %d after %d writes", h.s.Log().ReplayFloor(), i)
		}
		h.sync(h.memberWrite(a, uint16(i%8), 1, MakeVersion(4, i), byte(i)))
	}
	restart(h)
	if h.s.Err() != nil {
		t.Fatal(h.s.Err())
	}
	doubt("second restart past checkpoints")
}

// Regression (#147, seed 10795 of TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup): rep3, min_live 2.
// X is acknowledged on every member. Y, three records long, reaches every member, but no member's acknowledgement reaches
// the primary, so its client hears nothing. The third member crashes with only Y's first record durable, its block rotted:
// its replay holds Y in doubt over X. The primary's own last record of Y rots, and Z reaches the second member alone, as
// the primary's own write of it fails; the primary crashes, its replay holding Y in doubt over X and leaving Y's first records
// unmapped. No member holds Y whole but under Z, so the next peering keeps Z, which rests on Y, rather than Y with every
// member listed (#216): the chunk is found, the second member its source, and property 19 holds throughout.
func TestAPrimaryHoldingItsOwnVersionInPartIsTheAcknowledgedWritesSource(t *testing.T) {
	t.Parallel()
	r := seededSoleRun(t, 1, 3, 3)
	c := r.c
	watchEpochs(c, &r.a.rec)
	ch := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, 128*core.BlockSize)))
	c.settle()
	r.recovery(false)
	ms := r.members()
	pn, bn, dn := c.node(ms[0].Disk), c.node(ms[1].Disk), c.node(ms[2].Disk)
	x := c.newest(pn, ch)
	y := x + 1
	c.drop = func(n int, a *core.Action) bool {
		return n != pn && a.Kind == core.ActNetSend && a.Peer.Node == uint32(pn) && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindAck
	}
	c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, 128*core.BlockSize))
	for d, last := durableWrites(c.reps[dn].Store(), ch, y); len(d) == 0 || last; d, last = durableWrites(c.reps[dn].Store(), ch, y) {
		if !c.step() {
			t.Fatal("the third member never held Y in part")
		}
	}
	d, _ := durableWrites(c.reps[dn].Store(), ch, y)
	c.rotRecord(dn, d[0])
	c.s.Crash(uint32(dn), func(int, int, core.LBA) bool { return false })
	for d, last := durableWrites(c.reps[pn].Store(), ch, y); !last || c.listed(bn, ch).Whole != y; d, last = durableWrites(c.reps[pn].Store(), ch, y) {
		if !c.step() {
			t.Fatalf("the primary never logged Y (%d records) or the second member never held it", len(d))
		}
	}
	p, _ := durableWrites(c.reps[pn].Store(), ch, y)
	c.rotRecord(pn, p[len(p)-1])
	c.s.Node(uint32(pn)).Disk(0).Inject(sim.Fault{Effect: sim.FailIO, When: sim.Once(sim.OnKind(core.ActDiskWrite))})
	c.write(pg0, ch, 0, bytes.Repeat([]byte{0x33}, core.BlockSize))
	for c.listed(bn, ch).Whole == y {
		if !c.step() {
			t.Fatal("the second member never held Z")
		}
	}
	c.s.Crash(uint32(pn), func(int, int, core.LBA) bool { return false })
	c.drop = nil
	c.s.Restart(uint32(pn))
	if !c.s.Node(uint32(dn)).Up() {
		c.s.Restart(uint32(dn))
	}
	r.tick(10_000_000)
	z := c.listed(bn, ch).Whole
	if z <= y || c.listed(bn, ch).Listed != 0 {
		t.Fatalf("second member %+v: the shape needs it holding Z whole, listing nothing", c.listed(bn, ch))
	}
	if n, _ := c.reps[pn].Unfound(pg0); n != 0 {
		t.Fatalf("the primary counts %d chunks unfound, with Z, which rests on Y, held whole", n)
	}
}

// durableWrites are the durable data records of version v of ch that s has not mapped yet, and whether its last is among them.
func durableWrites(s *Store, ch core.ChunkID, v uint64) (its []item, last bool) {
	ci, ok := s.chunkOf[PoolChunk{testPool, ch}]
	if !ok {
		return nil, false
	}
	for _, oi := range s.chunks[ci].pending {
		if o := &s.ops[oi]; o.version == v {
			for _, it := range o.items {
				if it.state == itemDurable && it.entry.Kind == disklog.EntryWrite {
					its = append(its, it)
					last = last || it.entry.Last
				}
			}
		}
	}
	return its, last
}

// rotRecord makes the first data block of record it on node d's disk unreadable.
func (c *rcluster) rotRecord(d int, it item) {
	lba := it.lba + core.LBA(it.headerBlocks)
	c.s.Node(uint32(d)).Disk(0).StickyBad(lba, lba, sim.DamageRead)
}

// A primary that lists the chunk and logs a version whole is no source of the acknowledged writes (15a1e63d4, the epoch
// model's neg-lister-orders): rep3, min_live 1, the listerOrders plant. A is acknowledged on the second and third members
// while the primary is down; it comes back listing the chunk. With the two clean members down, the primary orders Y alone
// and logs it whole; the next decision keeps Y and calls the chunk unfound. The second member comes back listing Y, holding
// A whole though it was not Y's primary. Property 19 breaks: no member is a source of A.
func TestAPrimaryLoggingItsListedVersionWholeIsNoSource(t *testing.T) {
	t.Parallel()
	r := newSoleRun(t, 3, 1, 3)
	c := r.c
	plantAll(c, func(p *replicaPlants) { p.listerOrders, p.keptInDoubtForGood = true, true })
	watchEpochs(c, &r.a.rec)
	c.planted = true
	c.inv.Only(invHasSource)
	ch := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize)))
	c.settle()
	ms := r.members()
	r.lose(ms[0].Disk)
	r.publish()
	c.untilActive()
	c.settle()
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x33}, core.BlockSize)))
	c.settle()
	a := c.newest(c.node(ms[1].Disk), ch)
	for n := range c.reps {
		c.reps[n].plant.noRecovery = true
	}
	r.back(ms[0].Disk)
	r.publish()
	c.untilActive()
	c.settle()
	r.lose(ms[1].Disk)
	r.lose(ms[2].Disk)
	c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, core.BlockSize))
	c.runFor(5_000)
	r.publish()
	r.tick(10_000_000)
	pn := c.node(ms[0].Disk)
	if l := c.listed(pn, ch); l.Whole != l.Listed || l.Listed <= a {
		t.Fatalf("primary %+v: the shape needs it listing Y and holding it whole", l)
	}
	if n, _ := c.reps[pn].Unfound(pg0); n != 1 || c.found != nil {
		t.Fatalf("%d chunks unfound, %v: the shape needs Y unfound while the clean members, down, are its sources", n, c.found)
	}
	r.back(ms[1].Disk)
	r.back(ms[2].Disk)
	r.tick(10_000_000)
	if l := c.listed(c.node(ms[1].Disk), ch); l.Whole != a || l.Listed <= a {
		t.Fatalf("second member %+v: the shape needs it listing Y, holding A whole", l)
	}
	if c.found == nil || !strings.Contains(c.found.Error(), invHasSource) {
		t.Fatalf("property 19 holds: %v", c.found)
	}
}

// b's record opens a segment and a restart marks it in doubt at block 1; before any checkpoint holds the
// doubt in the index, the segment's header is lost. The next restart reads that segment in full and must
// still find the mark: the index alone no longer knows b is in doubt, so peering would take b's version
// as never logged and roll the acknowledged write back.
func TestAVersionInDoubtSurvivesItsSegmentHeaderLostBeforeACheckpoint(t *testing.T) {
	h := newRecoveryHarness(t)
	// The start is an older release's: a record behind the mark, as this one's own, has the disk refused once the header is gone.
	h.cfg.Log.Plants.LSNsGivenAgain = true
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	a, b := core.ChunkID{Volume: 1, Inode: 7, Index: 1}, core.ChunkID{Volume: 1, Inode: 7, Index: 2}
	var x Extent
	v := MakeVersion(3, 0)
	for i := uint32(1); uint32(x.Header)%geo.SegmentBlocks != 1; i++ {
		if i == 200 {
			t.Fatalf("b's record never opened a segment: %+v", x)
		}
		h.sync(h.memberWrite(a, 0, 1, MakeVersion(2, i), 1))
		v = MakeVersion(3, i)
		h.sync(h.memberWrite(b, 0, 1, v, 2))
		x, _ = h.s.Index().Lookup(testPool, b, 0)
	}
	h.disk.StickyBad(x.LBA, x.LBA, sim.DamageRead)
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	h.oracle = nil
	restart(h)
	doubt := func(when string) {
		t.Helper()
		got, _ := h.peerState(0, 1)
		if !slices.ContainsFunc(got, func(p ChunkPeer) bool { return p.Chunk == b && p.Doubt == v }) {
			t.Fatalf("%s: b not in doubt at %d: %+v", when, v, got)
		}
	}
	doubt("first restart")
	seg := uint32(x.Header) / geo.SegmentBlocks
	h.disk.Put(geo.LBA(seg, 0), make([]byte, core.BlockSize))
	restart(h)
	if h.s.Err() != nil {
		t.Fatal(h.s.Err())
	}
	doubt("restart with the mark's segment header lost")
	if u, _ := h.s.Log().Usage(seg); u.State == disklog.SegmentFree {
		t.Fatalf("segment %d, holding the mark, is free for a lane to write over before a checkpoint", seg)
	}
}

// The last acknowledged record's header block rots instead of its chunk block, while the node is down:
// recovery reads its first sector changed, so the record is lost, not a torn round, and peering
// refills the write rather than roll the PG back.
func TestABadHeaderOfAnAcknowledgedLastRecordLosesNoWrite(t *testing.T) {
	if err := doubtRun(t, doubtCase{header: true}); err != nil {
		t.Fatal(err)
	}
}
