package chunkstore

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const (
	invLostTruly         = "a block a member lists as lost has no good copy on another member"
	invRotRepairedOrLost = "once the scrub has passed, no member maps a block on a bad block while another member holds it whole"
	invFailsByDesign     = "a store fails only where recovery must: a block outside any record, in a bad region"
	invLostListed        = "once the scrub has passed, each member lists lost a block every member maps on a bad block"
)

// rotScrubPeriod is the rot run's scrub_period, short enough that the scrub passes several times in a run.
const rotScrubPeriod = core.Tick(2_000_000)

// maxRotRegions bounds the sticky bad regions a rot run draws.
const maxRotRegions = 8

// rotRun adds to the primary-change run sticky bad regions, failing reads or damaging them, over
// live blocks of PG 0's chunks on random disks at random times, with the scrub on.
type rotRun struct {
	r       *primaryRun
	rng     *core.Rand
	regions []rotRegion
	// undesigned is the first store failure replaceFailed found that the design does not call for.
	undesigned error
	// unrepaired and unlisted are repairedOrLost's and lostListed's answers once the run has settled
	// and the scrub passed three times.
	unrepaired, unlisted error
	// slots runs on disks with chunk slots, the clients writing a whole chunk one write in 8.
	slots bool
	// listed is, for each block listed lost now, which nodes' good copies belie it.
	listed map[lostOn]func(o int) bool
	// peers is the peering each interval of PG 0 decided on, and ordered when a primary first ordered each version.
	peers   map[uint32]peerView
	ordered map[ChunkVersion]core.Tick
	// crashes is the nodes whose copies went bad that restart at crashAt: at once, or once later records may have
	// made theirs a lost record rather than one in doubt.
	crashes []int
	crashAt core.Tick
	// answers has the run restart members between their answer to a peering and its decision (restartAnswered), at most
	// maxAnswered times, answered counting them.
	answers  bool
	answered int
	// deaf is until when the run loses the replicas' asks on their way to the leader, so an interval outlives the restart.
	deaf core.Tick
	// quiet has the clients start no write but the allowed ones, granted as the member is back; strike is the disk restartAnswered restarts at
	// strikeAt, in interval struck, its replica then old.
	quiet    bool
	allowed  int
	granted  bool
	strike   uint32
	strikeAt core.Tick
	struck   uint32
	old      *Replica
	// calm is when the run may make the next region bad, so its regions spread over the clients' writes.
	calm core.Tick
}

// lostOn is a block node lists as lost.
type lostOn struct {
	node  int
	block UnrepairedBlock
}

// rotRegion is a sticky bad region the run made on node's disk over blocks of the record of version of chunk, which
// the node had written, or over that record's header: a write erases a region over the blocks it writes.
type rotRegion struct {
	node        int
	first, last core.LBA
	effect      sim.FaultEffect
	chunk       core.ChunkID
	version     uint64
	// with is the chunk versions the region's record held when it went bad (recordOf): a group commit logs several.
	with []ChunkVersion
	// disk is the node's disk ID then, which stays the region's after the disk is formatted again.
	disk uint32
}

// scrubPeriod is the scrub_period the run's stores take: none without rot.
func (rr *rotRun) scrubPeriod() core.Tick {
	if rr == nil {
		return 0
	}
	return rotScrubPeriod
}

// settings is the run's simulator settings: messages named by their chunkstore kind and, with
// slots, a pool for whole-chunk writes.
func (rr *rotRun) settings() sim.Settings {
	set := sim.DefaultSettings()
	set.MsgType = MsgType
	if rr != nil && rr.slots {
		set.PoolBytes = 128 << 20
	}
	return set
}

// geometry is how the run cuts its disks: with chunk slots, or as the default for diskBytes.
func (rr *rotRun) geometry(t *testing.T) disklog.Geometry {
	if rr != nil && rr.slots {
		return slotSeedGeometry
	}
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	return geo
}

// span is the bytes of each chunk the run checks: with slots, a whole chunk.
func (rr *rotRun) span() uint32 {
	if rr != nil && rr.slots {
		return core.ChunkSize
	}
	return 2 * faultSpan
}

// attach joins rr to the run r and registers its invariants.
func (rr *rotRun) attach(r *primaryRun) {
	if rr == nil {
		return
	}
	rr.r, r.rot = r, rr
	r.c.inv.Register(invLostTruly, rr.lostTruly)
	r.c.inv.Register(invFailsByDesign, func() error { return rr.undesigned })
	r.c.inv.Register(invLostListed, func() error { return rr.unlisted })
	r.c.inv.Register(invRotRepairedOrLost, func() error {
		if r.ended {
			return rr.repairedOrLost()
		}
		return rr.unrepaired
	})
}

// replaceFailed formats again, under a new log ID, the disk of each running node whose store
// failed by design, as the operator replaces a drive the detector marked down; any other store
// failure breaks invFailsByDesign.
func (rr *rotRun) replaceFailed() {
	if rr == nil {
		return
	}
	c := rr.r.c
	for n, rp := range c.reps {
		if rp == nil || c.reformat[n] || !c.s.Node(uint32(n)).Up() || rp.Store().Err() == nil {
			continue
		}
		if err := rp.Store().Err(); !rr.failsByDesign(n, err) {
			rr.undesigned = cmp.Or(rr.undesigned, fmt.Errorf("disk %d: %w", c.ids[n], err))
			continue
		}
		c.logs[n], c.reformat[n] = c.logs[n]+0x10000, true
		c.s.CrashRandom(uint32(n))
	}
}

// failsByDesign reports whether err is node n's recovery failing on a block within one of the
// run's bad regions: a superblock copy place (copyPlaceUnread), or one that may hide a record durable before the block
// went bad: one outside any record, or block 1 of a segment whose block 0 failed too and that nothing shows holds no record
// replay needs, such as a slot segment no slot of which the index maps. A block outside any
// record while a segment's blocks 0 and 1 are both still bad is not: recovery judges that segment
// by the head blocks' rule.
func (rr *rotRun) failsByDesign(n int, err error) bool {
	var u *disklog.UnreadError
	var derr core.DiskError
	disk := rr.r.c.s.Node(uint32(n)).Disk(0)
	if !errors.As(err, &u) {
		return errors.As(err, &derr) && copyPlaceUnread(disk.Read(0, 1), rr.geometry(rr.r.c.t).DiskBlocks(), func(lba core.LBA) bool {
			return rr.failsReads(n, lba)
		})
	}
	if !rr.inRegion(n, u.LBA) {
		return false
	}
	if u.Rule == disklog.RuleHeadBlocks {
		return true
	}
	if u.Rule != disklog.RuleOutsideRecord {
		return false
	}
	seg := core.LBA(rr.geometry(rr.r.c.t).SegmentBlocks)
	for _, g := range rr.regions {
		for lba := g.first; g.node == n && lba <= g.last; lba++ {
			if lba%seg == 0 && disk.StickyBadLeft(lba, lba+1) == 2 {
				return false
			}
		}
	}
	return true
}

// copyPlaceUnread reports whether recovery fails with a bare read error by design on a disk whose block 0, b0, holds
// no superblock: a place the superblock copy search reads, the last block of each power of two from MinSegmentBlocks
// blocks to MaxSegmentBytes within diskBlocks, is bad, so the disk can be neither repaired from a copy nor read as
// blank ("Superblock repair" in docs/design/log-cleaning.md), as after a format a crash cut short on a disk with a
// bad block in a later segment.
func copyPlaceUnread(b0 []byte, diskBlocks uint64, bad func(core.LBA) bool) bool {
	if _, err := disklog.DecodeSuperblock(b0); err == nil {
		return false
	}
	for b := uint64(disklog.MinSegmentBlocks); b <= disklog.MaxSegmentBytes/core.BlockSize && b <= diskBlocks; b *= 2 {
		if bad(core.LBA(b - 1)) {
			return true
		}
	}
	return false
}

// failsReads reports whether block lba of node n is still bad and fails reads: the last region over it, whose effect
// the disk keeps, is FailIO, not DamageRead, which reads the block with one byte changed.
func (rr *rotRun) failsReads(n int, lba core.LBA) bool {
	for _, g := range slices.Backward(rr.regions) {
		if g.node == n && g.first <= lba && lba <= g.last {
			return g.effect == sim.FailIO && rr.r.c.s.Node(uint32(n)).Disk(0).StickyBadLeft(lba, lba) > 0
		}
	}
	return false
}

// inRegion reports whether lba lies in one of node n's bad regions.
func (rr *rotRun) inRegion(n int, lba core.LBA) bool {
	return slices.ContainsFunc(rr.regions, func(g rotRegion) bool { return g.node == n && g.first <= lba && lba <= g.last })
}

// maxBadBlocks bounds a sticky bad region: a few bad sectors, not a whole chunk slot.
const maxBadBlocks = 16

// badRegion draws a region of up to maxBadBlocks blocks within extent e.
func badRegion(rng *core.Rand, e Extent) (first, last core.LBA) {
	first = e.LBA + core.LBA(rng.Below(uint64(e.Count)))
	return first, first + core.LBA(rng.Below(min(uint64(e.LBA)+uint64(e.Count)-uint64(first), maxBadBlocks)))
}

// serving is the nodes of PG 0's members up in the table whose stores serve.
func (rr *rotRun) serving() []int {
	var ns []int
	for _, m := range rr.r.members() {
		if n := rr.r.c.node(m.Disk); rr.r.running(m) && rr.r.c.reps[n].Store().Serving() {
			ns = append(ns, n)
		}
	}
	return ns
}

// good reports whether node n maps block b of ch on a readable block holding want.
func (rr *rotRun) good(n int, ch core.ChunkID, b uint16, want []byte) bool {
	c := rr.r.c
	e, ok := c.reps[n].Store().Index().Lookup(testPool, ch, b)
	at := e.BlockLBA(b)
	disk := c.s.Node(uint32(n)).Disk(0)
	return ok && at != 0 && disk.StickyBadLeft(at, at) == 0 && bytes.Equal(disk.Read(at, 1), want)
}

// bad reports whether node n maps block b of ch on a bad block, and which other member holds a
// good copy of it, -1 for none: the same bytes, which the bad copy still holds under a read's
// failure or damage, on a readable block. With counts, only a node it reports counts.
func (rr *rotRun) bad(n int, ch core.ChunkID, b uint16, counts func(o int) bool) (bool, int) {
	disk := rr.r.c.s.Node(uint32(n)).Disk(0)
	e, ok := rr.r.c.reps[n].Store().Index().Lookup(testPool, ch, b)
	at := e.BlockLBA(b)
	if !ok || at == 0 || disk.StickyBadLeft(at, at) == 0 {
		return false, -1
	}
	want := disk.Read(at, 1)
	for _, o := range rr.serving() {
		if o != n && (counts == nil || counts(o)) && rr.good(o, ch, b, want) {
			return true, o
		}
	}
	return true, -1
}

// belies is which nodes' good copies would show that node n, listing block b of ch lost now, was wrong to:
// the members its table names, but a copy one serving now maps only after a restart or elsewhere than now, as a
// repair writes from a read of a member that failed n's ask, or under a record header the run made bad, which the store
// checks a read against, so it answers such a read unfound but now and then (#322). No member could have given that
// copy, the older one under a version a decision dropped, nor one on a disk that joins the PG later; the next read or
// scrub finds either, as repairedOrLost checks at the run's end.
func (rr *rotRun) belies(n int, ch core.ChunkID, b uint16) func(o int) bool {
	c, ran, up := rr.r.c, slices.Clone(rr.r.c.reps), rr.serving()
	at := make([]core.LBA, len(ran))
	for o, rep := range ran {
		if ix := rep.Store().Index(); ix != nil {
			e, _ := ix.Lookup(testPool, ch, b)
			at[o] = e.BlockLBA(b)
		}
	}
	var asked []uint32
	if _, e := c.reps[n].table.entry(pg0); e != nil {
		asked = memberDisks(e.Members)
	}
	return func(o int) bool {
		e, _ := c.reps[o].Store().Index().Lookup(testPool, ch, b)
		return slices.Contains(asked, c.ids[o]) && !rr.headerRotted(o, ch, b) && (c.reps[o] == ran[o] && e.BlockLBA(b) == at[o] || !slices.Contains(up, o))
	}
}

// lostTruly checks that no member lists a block lost while another member holds a good copy of it
// that belies the listing, judged by the copies of when the listing was made: a disk marked down lists too.
func (rr *rotRun) lostTruly() error {
	c, was, up := rr.r.c, rr.listed, rr.serving()
	rr.listed = map[lostOn]func(int) bool{}
	for n, rep := range c.reps {
		if !c.s.Node(uint32(n)).Up() || !rep.Store().Serving() {
			continue
		}
		for _, u := range rep.Store().Unrepaired() {
			k := lostOn{n, u}
			if rr.listed[k] = was[k]; was[k] == nil {
				rr.listed[k] = rr.belies(n, u.Chunk, u.Block)
			}
			if !slices.Contains(up, n) {
				continue
			}
			if _, o := rr.bad(n, u.Chunk, u.Block, rr.listed[k]); o >= 0 {
				return factsf(c.facts(u.Chunk, []uint64{u.Version, 0}, append(memberDisks(rr.r.members()), c.ids[n])...), "disk %d lists block %d of %v at %#x lost, and disk %d holds it whole", c.ids[n], u.Block, u.Chunk, u.Version, c.ids[o])
			}
		}
	}
	return nil
}

// mappedBad is the blocks of ch in the run's span that node n's live map stores on a bad block:
// one index read per extent, where bad reads one per block.
func (rr *rotRun) mappedBad(n int, ch core.ChunkID) []uint16 {
	disk, blocks := rr.r.c.s.Node(uint32(n)).Disk(0), int(rr.r.span/core.BlockSize)
	var bs []uint16
	for _, e := range rr.r.c.reps[n].Store().ix.overlapping(nil, testPool, ch, 0, 0, blocks) {
		for b := e.First; e.LBA != 0 && int(b) < min(e.end(), blocks); b++ {
			if at := e.BlockLBA(b); disk.StickyBadLeft(at, at) > 0 {
				bs = append(bs, b)
			}
		}
	}
	return bs
}

// repairedOrLost checks that no member maps a block of its chunks on a bad block while another
// member holds a good copy of it: the scrub has read it and repaired it. A bad block no member
// holds a good copy of is lost, whether listed or not: a member answering at another version
// proves nothing, nor one holding its copy under a record header the run made bad (#322).
func (rr *rotRun) repairedOrLost() error {
	c := rr.r.c
	for _, n := range rr.serving() {
		for _, ch := range rr.r.chunks {
			for _, b := range rr.mappedBad(n, ch) {
				if _, o := rr.bad(n, ch, b, func(o int) bool { return !rr.headerRotted(o, ch, b) }); o >= 0 {
					return factsf(c.facts(ch, []uint64{0}, append(memberDisks(rr.r.members()), c.ids[n])...), "disk %d maps block %d of %v on a bad block, and disk %d holds it whole", c.ids[n], b, ch, c.ids[o])
				}
			}
		}
	}
	return nil
}

// gone reports whether a member maps a block of ch on a bad block and no other member holds a
// good copy of it: no read of ch answers, and recovery finds no source of it.
func (rr *rotRun) gone(ch core.ChunkID) bool {
	if rr == nil {
		return false
	}
	return slices.ContainsFunc(rr.serving(), func(n int) bool {
		for _, b := range rr.mappedBad(n, ch) {
			if bad, o := rr.bad(n, ch, b, nil); bad && o < 0 {
				return true
			}
		}
		return false
	})
}

// settle runs the settled cluster for three scrub periods, so every bad live block is read, then
// checks the run's end.
func (rr *rotRun) settle() {
	if rr == nil {
		return
	}
	c := rr.r.c
	end := c.s.Time() + 3*rotScrubPeriod
	for c.s.Time() < end {
		rr.r.tend()
		if next := c.s.Next(); next == 0 || next > end {
			c.s.Advance(end)
			break
		}
		c.step()
	}
	rr.r.settled()
	rr.unrepaired, rr.unlisted = rr.repairedOrLost(), rr.lostListed()
}

// lostListed checks, with every member serving, that each lists lost every block of its chunks
// that every member maps on a bad block: its scrub asked each other member and heard only bad copies.
func (rr *rotRun) lostListed() error {
	c, ns := rr.r.c, rr.serving()
	if len(ns) != len(rr.r.members()) {
		return nil
	}
	for _, ch := range rr.r.chunks {
		bad := make([][]uint16, len(ns))
		for i, n := range ns {
			bad[i] = rr.mappedBad(n, ch)
		}
		for i, n := range ns {
			for _, b := range bad[i] {
				everywhere := !slices.ContainsFunc(bad, func(bs []uint16) bool { return !slices.Contains(bs, b) })
				if everywhere && !slices.ContainsFunc(c.reps[n].Store().Unrepaired(), func(u UnrepairedBlock) bool { return u.Chunk == ch && u.Block == b && u.Map == 0 }) {
					return factsf(c.facts(ch, []uint64{0}, memberDisks(rr.r.members())...), "every member maps block %d of %v on a bad block, and disk %d does not list it lost", b, ch, c.ids[n])
				}
			}
		}
	}
	return nil
}

// runRot runs the primary-change run of seed with sticky bad regions, on disks with chunk slots if slots.
func runRot(t *testing.T, seed uint64, slots bool) error {
	_, err := runPrimaryRunOn(t, seed, nil, false, 2, false, false, true, &rotRun{rng: core.NewRand(seed ^ 0x707), slots: slots})
	return err
}

// TestACopyPlaceUnreadAfterACrashedFormatFailsByDesign: seed 216849400803 (#266) formats disk 3's node again, as disk
// 5, and a crash cuts the format short of its superblock; block 63 of segment 1, LBA 127, went bad under the old log,
// and the copy search reads it, so recovery fails with the bare read error; not with a superblock in block 0, nor with
// no copy place bad.
func TestACopyPlaceUnreadAfterACrashedFormatFailsByDesign(t *testing.T) {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	blank := make([]byte, core.BlockSize)
	at127 := func(lba core.LBA) bool { return lba == 127 }
	if !copyPlaceUnread(blank, geo.DiskBlocks(), at127) {
		t.Error("a blank block 0 and a bad copy place do not fail by design")
	}
	if copyPlaceUnread(blank, geo.DiskBlocks(), func(core.LBA) bool { return false }) {
		t.Error("failed by design with no copy place bad")
	}
	if copyPlaceUnread(blank, geo.DiskBlocks(), func(lba core.LBA) bool { return lba == 128 }) {
		t.Error("failed by design on a bad block the copy search does not read")
	}
	sb, err := disklog.AppendSuperblock(nil, disklog.Superblock{LogID: 5, Geometry: geo})
	if err != nil {
		t.Fatal(err)
	}
	if copyPlaceUnread(sb, geo.DiskBlocks(), at127) {
		t.Error("failed by design with a superblock in block 0")
	}
}

// TestADamagedCopyPlaceIsNotUnread: a copy place whose sticky region damages reads (DamageRead) reads with one byte
// changed and no error, so the copy search reads it and recovery cannot fail bare because of it; a bare read error on
// a blank disk whose only bad copy place is damaged is not by design. Nor when a later region over the same block
// damages it where an earlier one failed it, as the disk keeps the later effect; it is when the place fails reads.
func TestADamagedCopyPlaceIsNotUnread(t *testing.T) {
	s := sim.New(1, sim.DefaultSettings())
	geo := (*rotRun)(nil).geometry(t)
	s.AddNode(sim.DefaultClock, []sim.DiskSpec{{Blocks: geo.DiskBlocks(), Settings: sim.DefaultDiskSettings()}}, func(*sim.Node) {})
	rr := &rotRun{r: &primaryRun{c: &rcluster{t: t, s: s}}}
	bad := func(effect sim.FaultEffect) {
		s.Node(0).Disk(0).StickyBad(127, 127, effect)
		rr.regions = append(rr.regions, rotRegion{node: 0, first: 127, last: 127, effect: effect})
	}
	bad(sim.DamageRead)
	if rr.failsByDesign(0, core.DiskIO) {
		t.Error("excused a bare read error on a blank disk whose only bad copy place damages reads")
	}
	bad(sim.FailIO)
	if !rr.failsByDesign(0, core.DiskIO) {
		t.Error("a bare read error on a blank disk whose copy place fails reads is not excused")
	}
	bad(sim.DamageRead)
	if rr.failsByDesign(0, core.DiskIO) {
		t.Error("excused a bare read error on a copy place a later region damages instead of failing")
	}
}

// Sticky bad regions, failing reads or damaging them, land on live blocks of random disks, steered toward the newest
// records, every copy, and restarts (inject, tail), during the primary-change run, its primary moved, members marked
// down and up, restarted, formatted again and drained, with the scrub on every 2 s, a node crashed whether or
// not its disk has a bad block left. Besides the run's own checks (every acknowledged write kept and read back, but
// one its peering found in doubt on every copy and whole on none; no member holding other bytes under a version), no
// member lists a block lost while another member it asked holds it whole, and once the scrub has passed every bad
// block another member holds whole is repaired.
func TestRotAmongFaultsIsRepairedOrTrulyLost(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		if err := runRot(t, seed, false); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// The rot run on disks with chunk slots, its clients writing a whole chunk one write in 8, so the
// primary's and the members' copies of a chunk sit in slots under the small writes' log records,
// and bad regions land on both: read repair, the scrub and recovery move a slot's bad blocks out.
func TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 2, func(seed uint64) {
		if err := runRot(t, seed, true); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// Regression (seed 110 of the rot run): a member whose copy of a block went bad asks the others,
// which list the chunk, lacking a later version of another block, and so refuse the read with
// ErrMissing though they hold the block whole: the copy stays bad for good, and while its member
// is recovery's only source the chunk never recovers.
func TestABadBlockIsRepairedFromAMemberListingItsChunk(t *testing.T) {
	t.Parallel()
	if err := runRot(t, 110, false); err != nil {
		t.Fatal(err)
	}
}

// Regression (seed 1915 of the rot run): block 2 of acknowledged 3.5 rots on both members that
// held it, one of which replay then drops it from in doubt, and the third never held it: the
// primary calls the chunk unfound with every disk kept, a true loss the source check must excuse.
func TestAVersionRottedOnEveryCopyIsUnfound(t *testing.T) {
	t.Parallel()
	if err := runRot(t, 1915, false); err != nil {
		t.Fatal(err)
	}
}

// A primary answers a member's read for a block with StatusUnfound while its lead holds the
// chunk unfound, which the member takes as the primary's copy being bad too: with the third
// member's copy bad, the member lists the block lost though the primary holds it whole (seed 170
// of the rot run found it).
func TestAPrimaryWithAnUnfoundChunkIsNoProofABlockIsLost(t *testing.T) {
	t.Parallel()
	const period = core.Tick(10_000_000)
	c := newRClusterWith(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), scrubbing(period))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 2, 1, 0xaa)
	p := c.primary(pg0)
	x, _ := c.reps[p].Store().Index().Chunk(testPool, ch)
	l := &c.reps[p].leads[c.reps[p].lead(pg0)]
	l.kept = append(l.kept, keptChunk{chunk: ch, kept: x.Version, unfound: true})
	slices.SortFunc(l.kept, func(a, b keptChunk) int { return compareChunk(a.chunk, b.chunk) })
	for _, m := range []int{(p + 1) % 3, (p + 2) % 3} {
		c.rotAt(m, ch, 2, sim.DamageRead)
	}
	c.runFor(period + period/5)
	for _, m := range []int{(p + 1) % 3, (p + 2) % 3} {
		if lost := c.reps[m].Store().Unrepaired(); len(lost) > 0 {
			t.Fatalf("disk %d lists %+v lost, and the primary holds it whole", m+1, lost)
		}
	}
}

// Regression (seed 96 of the rot run): a block of a member recovery refilled fails its read, so
// its record header is unread and the member takes another's copy only under its own version, the
// chunk's, which the members that took the writes label with the write's: the copy stays bad, and
// recovery, whose only source the member is, never ends.
func TestAnUnreadableBlockOfARefilledMemberIsRepaired(t *testing.T) {
	t.Parallel()
	if err := runRot(t, 96, false); err != nil {
		t.Fatal(err)
	}
}

// Regression (seed 589 of the rot run): two members list a chunk left unfound, its recovery
// waiting, and one has a bad copy of a block of it the third holds whole; the scrub skipped
// listed chunks, so the copy stayed bad.
func TestTheScrubRepairsABadBlockOfAListedChunk(t *testing.T) {
	t.Parallel()
	if err := runRot(t, 589, false); err != nil {
		t.Fatal(err)
	}
}

// Regression (seed 414 of the rot run): a member's base fetch asks the third member, then the
// table moves to a new interval whose member order puts the one member holding the block whole
// first; the fetch's count of members tried skips it, and the member lists the block lost.
func TestABaseFetchAcrossATableChangeListsNothingItDidNotAsk(t *testing.T) {
	t.Parallel()
	if err := runRot(t, 414, false); err != nil {
		t.Fatal(err)
	}
}

// everyCopyRestart is a rep2 PG under the rot run's check of acknowledged writes: X then Y acknowledged on both members,
// the block of Y bad on the first copies of them, made so by the rot run if recorded and behind its back if not, and
// both members restarted. It returns the run and X's and Y's writes and versions.
func everyCopyRestart(t *testing.T, recorded bool, copies int) (s *soleRun, r *primaryRun, idX, idY core.RequestID, x, y uint64) {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	s = seededSoleRunOn(t, 1, 2, 3, sim.DefaultSettings(), geo, nil)
	c := s.c
	ch := chunkIn(pg0, 1, 0)
	r = &primaryRun{c: c, chunks: [2]core.ChunkID{ch, ch}, ops: map[core.RequestID]faultOp{}, version: map[core.RequestID][]uint64{},
		kept: map[uint32][]keptChunk{}, sent: map[[2]uint64]Update{}, acked: map[blockVersion][]byte{}, errs: map[string]error{}}
	r.rot = &rotRun{r: r}
	c.onPass = r.pass
	c.record()
	ms := s.members()
	p, q := c.node(ms[0].Disk), c.node(ms[1].Disk)
	write := func(fill byte) (core.RequestID, uint64) {
		data := bytes.Repeat([]byte{fill}, core.BlockSize)
		id := c.write(pg0, ch, 0, data)
		r.ops[id] = faultOp{c: ch, n: core.BlockSize, data: data}
		if rp, ok := s.answered(id, 10_000_000); !ok || rp.Status != StatusOK {
			t.Fatalf("write of %#x answered %+v %v", fill, rp, ok)
		}
		c.settle()
		return id, c.newest(p, ch)
	}
	idX, x = write(0xaa)
	idY, y = write(0xcc)
	for _, n := range []int{p, q}[:copies] {
		if recorded {
			r.rot.rotAt(n, ch, 0, sim.DamageRead)
		} else {
			c.rotAt(n, ch, 0, sim.DamageRead)
		}
	}
	for _, n := range []int{p, q} {
		c.s.Crash(uint32(n), func(int, int, core.LBA) bool { return false })
		c.s.Restart(uint32(n))
	}
	return s, r, idX, idY, x, y
}

// everyCopyRun is everyCopyRestart with the cluster run until the next decision.
func everyCopyRun(t *testing.T, recorded bool) (r *primaryRun, idX, idY core.RequestID, x, y uint64) {
	s, r, idX, idY, x, y := everyCopyRestart(t, recorded, 2)
	s.tick(30_000_000)
	if k, ok := r.decision(r.chunks[0], intervalOf(y)); !ok || k != x {
		t.Fatalf("the decision after Y (%#x) kept %#x (%v), want X (%#x): Y is in doubt on both members", y, k, ok, x)
	}
	return r, idX, idY, x, y
}

// Regression (#287, seed 429530782355 of the rot run): rep2. X, then Y, are acknowledged on both members; Y's block
// goes bad on both, and both restart, so each replay holds Y in doubt and neither holds it whole. The next peering
// drops Y and keeps X: the one loss of an acknowledged write the design accepts (LostOnEveryCopy in models/epoch).
// The rot run's check of acknowledged writes, which failed the seed, excuses Y and counts X among the kept writes, and
// the check of the chunk's history accepts a read of X after Y (#304, seed 429556053267).
func TestAnAcknowledgedVersionRottedOnEveryCopyIsLostOnEveryCopy(t *testing.T) {
	r, idX, idY, x, y := everyCopyRun(t, true)
	if !r.ackedKept(idX, x) {
		t.Errorf("the check leaves kept X (%#x) out of the kept writes", x)
	}
	if r.ackedKept(idY, y) {
		t.Errorf("the check counts dropped Y (%#x) among the kept writes", y)
	}
	if err := r.errs[invAckedKept]; err != nil {
		t.Errorf("Y (%#x) rotted on every copy, and the check fails: %v", y, err)
	}
	if got := r.c.readNow(pg0, r.chunks[0], 0, core.BlockSize); !bytes.Equal(got, r.ops[idX].data) {
		t.Fatalf("read %#x after Y was lost, want X's bytes", got[0])
	}
	if err := r.c.hist.check(); err != nil {
		t.Errorf("Y (%#x) lost on every copy, and the history check fails a read of X: %v", y, err)
	}
}

// As TestAnAcknowledgedVersionRottedOnEveryCopyIsLostOnEveryCopy, but Y's blocks go bad behind the rot run's back:
// each member's report, Y in doubt and not whole, is what a replay bug marking a clean acknowledged record torn on
// every member would send, a loss the design does not accept. The members' reports prove nothing alone, so the check
// fails on Y, in a rot run and outside one.
func TestADoubtOnEveryCopyTheRotRunDidNotCauseIsNotExcused(t *testing.T) {
	for _, inRot := range []bool{true, false} {
		r, _, idY, _, y := everyCopyRun(t, false)
		if !inRot {
			r.rot = nil
		}
		r.ackedKept(idY, y)
		if r.errs[invAckedKept] == nil {
			t.Errorf("rot run %v: acknowledged Y (%#x) was dropped with no bad block the run made, and the check excuses it", inRot, y)
		}
	}
}

// As TestADoubtOnEveryCopyTheRotRunDidNotCauseIsNotExcused, but the run also made a block bad on each member after Y
// was ordered: the last block of the disk, under no record, then X's block, a record replay kept whole. Neither is Y's
// record nor one replay dropped Y behind, so neither excuses Y (#297).
func TestRotOffTheLostRecordDoesNotExcuseIt(t *testing.T) {
	r, _, idY, _, y := everyCopyRun(t, false)
	c, ch := r.c, r.chunks[0]
	pv := r.rot.peers[r.decidedIn(intervalOf(y))]
	ms := membersIn(&pv.e, intervalOf(y))
	if len(ms) != 2 {
		t.Fatalf("Y's interval has members %v, want both of the rep2 PG", ms)
	}
	for _, m := range ms {
		n := c.node(m.Disk)
		lba := core.LBA(c.s.Node(uint32(n)).Disk(0).Blocks() - 1)
		c.s.Node(uint32(n)).Disk(0).StickyBad(lba, lba, sim.DamageRead)
		r.rot.regions = append(r.rot.regions, rotRegion{node: n, first: lba, last: lba, effect: sim.DamageRead})
	}
	for _, far := range []bool{true, false} {
		if !far {
			for _, m := range ms {
				r.rot.rotAt(c.node(m.Disk), ch, 0, sim.DamageRead)
			}
		}
		delete(r.errs, invAckedKept)
		r.ackedKept(idY, y)
		if r.errs[invAckedKept] == nil {
			t.Errorf("far %v: Y (%#x) dropped with no bad block the run made on its record, and the check excuses it", far, y)
		}
	}
}

// Versions count per chunk, so an earlier record of another chunk that replay drops, v behind it, can carry a larger
// version than v (#297 review). rep2 at commit_depth 2: X of ch, then three writes of other, then O of other (1.4) and
// Y of ch (1.2) in flight together, all acknowledged on both members. The run rots O's record on both, and both
// restart; replay drops O and Y behind it. Y is lost on every copy by the run's own rot, and is excused.
func TestRotOnAnotherChunksEarlierRecordExcusesTheVersionDroppedBehindIt(t *testing.T) {
	first, n := uint64(1), seeds.For(6, 16)
	for seed := first; !rotOnTheRecordBefore(t, seed); seed++ {
		if seed == first+uint64(n)-1 {
			t.Fatalf("none of %d seeds has O and Y in flight together on both members", n)
		}
	}
}

// rotOnTheRecordBefore is the run at seed, or false if O and Y were not in flight together on both members.
func rotOnTheRecordBefore(t *testing.T, seed uint64) bool {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	s := seededSoleRunOn(t, seed, 2, 3, sim.DefaultSettings(), geo, func(cfg *Config) { cfg.Log.MaxRecordBytes, cfg.Log.CommitDepth = 3*core.BlockSize, 2 })
	c := s.c
	ch, other := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
	r := &primaryRun{c: c, chunks: [2]core.ChunkID{ch, other}, ops: map[core.RequestID]faultOp{}, version: map[core.RequestID][]uint64{},
		kept: map[uint32][]keptChunk{}, sent: map[[2]uint64]Update{}, acked: map[blockVersion][]byte{}, errs: map[string]error{}}
	r.rot = &rotRun{r: r}
	c.onPass = r.pass
	c.record()
	ms := s.members()
	p, q := c.node(ms[0].Disk), c.node(ms[1].Disk)
	write := func(to core.ChunkID, fill byte) (core.RequestID, uint64) {
		data := bytes.Repeat([]byte{fill}, core.BlockSize)
		id := c.write(pg0, to, 0, data)
		r.ops[id] = faultOp{c: to, n: core.BlockSize, data: data}
		if rp, ok := s.answered(id, 10_000_000); !ok || rp.Status != StatusOK {
			t.Fatalf("write of %#x answered %+v %v", fill, rp, ok)
		}
		c.settle()
		return id, c.newest(p, to)
	}
	_, x := write(ch, 0xaa)
	for i := range 3 {
		write(other, byte(0x10+i))
	}
	submit := func(to core.ChunkID, fill byte) core.RequestID {
		data := bytes.Repeat([]byte{fill}, core.BlockSize)
		id := c.write(pg0, to, 0, data)
		r.ops[id] = faultOp{c: to, n: core.BlockSize, data: data}
		return id
	}
	idO, idY := submit(other, 0xbb), submit(ch, 0xcc)
	together := map[int]bool{}
	for _, id := range []core.RequestID{idO, idY} {
		for i := 0; i < 100_000 && c.cl.replies[id] == (Response{}); i++ {
			c.step()
			for _, n := range []int{p, q} {
				together[n] = together[n] || c.reps[n].Store().Log().InFlight() == 2
			}
		}
		if rp := c.reply(id); rp.Status != StatusOK {
			t.Fatalf("write %d answered %+v", id, rp)
		}
	}
	if !together[p] || !together[q] {
		return false
	}
	c.settle()
	o, y := c.newest(p, other), c.newest(p, ch)
	if o <= y {
		t.Fatalf("O %#x not above Y %#x", o, y)
	}
	for _, n := range []int{p, q} {
		r.rot.rotAt(n, other, 0, sim.DamageRead)
	}
	for _, n := range []int{p, q} {
		c.s.Crash(uint32(n), func(int, int, core.LBA) bool { return false })
		c.s.Restart(uint32(n))
	}
	s.tick(30_000_000)
	if k, ok := r.decision(ch, intervalOf(y)); !ok || k != x {
		t.Fatalf("the decision after Y (%#x) kept %#x (%v), want X (%#x): Y dropped behind O on both", y, k, ok, x)
	}
	r.ackedKept(idY, y)
	if err := r.errs[invAckedKept]; err != nil {
		t.Errorf("Y (%#x) dropped behind rotted O (%#x) on every copy, and the check fails: %v", y, o, err)
	}
	r.ackedKept(idO, o)
	c.readNow(pg0, ch, 0, core.BlockSize)
	c.readNow(pg0, other, 0, core.BlockSize)
	if err := c.hist.check(); err != nil {
		t.Errorf("Y and O lost on every copy, and the history check fails the reads back: %v", err)
	}
	return true
}

// peerView is what a lead's peering decided on: its PG's entry then and the replies it reached.
type peerView struct {
	id      core.RequestID
	e       PGEntry
	replies []peerReply
	// held is what each serving disk held whole of the PG's chunks as the peering decided, whatever its reply said.
	held map[uint32][]ChunkVersion
}

// notePass records, from a pass of rep, each version a primary ordered first and the peering its lead of PG 0 decided
// on and has yet to activate, as activation drops it.
func (rr *rotRun) notePass(rep *Replica) {
	if rr == nil {
		return
	}
	if rr.peers == nil {
		rr.peers, rr.ordered = map[uint32]peerView{}, map[ChunkVersion]core.Tick{}
	}
	for _, v := range rep.vers {
		if _, ok := rr.ordered[ChunkVersion{v.u.Chunk, v.u.Version}]; !ok && v.u.Version != 0 {
			rr.ordered[ChunkVersion{v.u.Chunk, v.u.Version}] = rr.r.c.s.Time()
		}
	}
	i := rep.lead(pg0)
	if i < 0 {
		return
	}
	l := &rep.leads[i]
	if l.active || l.peer == nil || !l.peer.decided || rr.peers[l.interval].id == l.peer.id && rr.peers[l.interval].replies != nil {
		return
	}
	v := peerView{id: l.peer.id, replies: slices.Clone(l.peer.replies), held: rr.wholeNow()}
	if _, at := rep.table.entry(l.pg); at != nil {
		v.e = *at
		v.e.Members, v.e.Past = slices.Clone(at.Members), slices.Clone(at.Past)
		for j := range v.e.Past {
			v.e.Past[j].Members = slices.Clone(v.e.Past[j].Members)
		}
	}
	rr.peers[l.interval] = v
}

// rotAt makes block b of ch on node n bad with effect, as inject does, and records the region.
func (rr *rotRun) rotAt(n int, ch core.ChunkID, b uint16, effect sim.FaultEffect) {
	e, _ := rr.r.c.reps[n].Store().Index().Lookup(testPool, ch, b)
	lba := rr.r.c.rotAt(n, ch, b, effect)
	rr.regions = append(rr.regions, rotRegion{n, lba, lba, effect, ch, e.Version, rr.recordOf(n, e.Header), rr.r.c.ids[n]})
}

// lostOnEveryCopy reports whether the peering reached every member up in version v's interval, each answering with v
// in doubt and not whole: the one loss of an acknowledged version the design accepts (LostOnEveryCopy in
// models/epoch, "No acknowledged write is lost" in docs/design/epochs.md).
func (p peerView) lostOnEveryCopy(ch core.ChunkID, v uint64) bool {
	up := 0
	for _, m := range membersIn(&p.e, intervalOf(v)) {
		if m.Mark != MarkUp {
			continue
		}
		up++
		j := slices.IndexFunc(p.replies, func(r peerReply) bool { return r.disk == m.Disk && !r.lost })
		if j < 0 {
			return false
		}
		k := slices.IndexFunc(p.replies[j].chunks, func(c ChunkPeer) bool { return c.Chunk == ch })
		if k < 0 || p.replies[j].chunks[k].Doubt < v || p.replies[j].chunks[k].Whole >= v {
			return false
		}
	}
	return up > 0
}

// rotted reports whether the peering of interval k found version v of ch lost on every copy and the run made a block
// bad on the disk of each member up in v's interval, on a record that member had written and its reply holds in doubt
// and not whole, of a version a primary ordered no later than v, or in v's record: v's record, which a group commit may
// share with later versions, or one before it that replay dropped, v behind it. Versions count per chunk, so records are ordered by when a primary ordered them. Members' reports alone
// prove nothing, as a replay bug reports the same, nor does rot elsewhere on their disks.
func (rr *rotRun) rotted(ch core.ChunkID, v uint64, k uint32) bool {
	if rr == nil {
		return false
	}
	p, ok := rr.peers[k]
	at, ordered := rr.ordered[ChunkVersion{ch, v}]
	if !ok || !ordered || !p.lostOnEveryCopy(ch, v) {
		return false
	}
	for _, m := range membersIn(&p.e, intervalOf(v)) {
		if m.Mark != MarkUp {
			continue
		}
		rp := p.replies[slices.IndexFunc(p.replies, func(r peerReply) bool { return r.disk == m.Disk && !r.lost })]
		if !slices.ContainsFunc(rr.regions, func(g rotRegion) bool {
			j := slices.IndexFunc(rp.chunks, func(c ChunkPeer) bool { return c.Chunk == g.chunk })
			u, known := rr.ordered[ChunkVersion{g.chunk, g.version}]
			return g.disk == m.Disk && known && (u <= at || slices.Contains(g.with, ChunkVersion{ch, v})) && j >= 0 && rp.chunks[j].Whole < g.version && g.version <= rp.chunks[j].Doubt
		}) {
			return false
		}
	}
	return true
}

// ackedKept checks that the first activated interval after acknowledged write id's version v kept it, unless the rot
// run lost v on every copy (rotted, lostBefore), which leaves the write out of the history's check, and reports whether v counts among the
// kept writes.
func (r *primaryRun) ackedKept(id core.RequestID, v uint64) bool {
	ch := r.ops[id].c
	k, decided := r.decision(ch, intervalOf(v))
	if !decided || v <= k {
		return true
	}
	if last := r.decidedIn(intervalOf(v)); !r.rot.rotted(ch, v, last) && !r.rot.lostBefore(ch, v, last) {
		r.fail(invAckedKept, factsf(r.c.facts(ch, []uint64{v, k}), "write %d acknowledged as %#x, interval %d kept %#x", id, v, intervalOf(v), k))
	} else if x := r.c.hist; x != nil {
		if i, ok := x.byID[id]; ok && x.ops[i].lostAt == 0 {
			x.ops[i].lostAt = r.c.s.Time()
		}
	}
	return false
}

// decidedIn is the first activated interval after interval i, 0 for none.
func (r *primaryRun) decidedIn(i uint32) uint32 {
	_, e := r.c.table.entry(pg0)
	for k := i + 1; k <= e.Interval; k++ {
		if _, ok := r.kept[k]; ok {
			return k
		}
	}
	return 0
}

// The excuse of a version lost on every copy holds only as the spec's DoubtedEverywhere does: every member up in the
// version's interval answered, unlost, holding it in doubt and not whole; a member down then has no say. Each case but
// the first breaks one condition and must not be excused.
func TestTheExcuseOfAVersionLostOnEveryCopyFollowsTheSpec(t *testing.T) {
	ch, v := chunkIn(pg0, 1, 0), uint64(2)<<32|1
	e := PGEntry{Interval: 3, Members: []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}},
		Past: []PastInterval{{Interval: 2, MinLive: 2, Members: []Member{{Disk: 1}, {Disk: 2}, {Disk: 3, Mark: MarkDown}}}}}
	reply := func(disk uint32, lost bool, whole, doubt uint64) peerReply {
		return peerReply{disk: disk, lost: lost, chunks: []ChunkPeer{{Chunk: ch, Whole: whole, Doubt: doubt}}}
	}
	below := uint64(1)<<32 | 1
	for _, tc := range []struct {
		name    string
		replies []peerReply
		excused bool
	}{
		{"in doubt on both up members, the down one unheard", []peerReply{reply(1, false, below, v), reply(2, false, below, v)}, true},
		{"an up member unreached", []peerReply{reply(1, false, below, v)}, false},
		{"an up member answering lost", []peerReply{reply(1, false, below, v), reply(2, true, 0, v)}, false},
		{"an up member lacking it, not in doubt", []peerReply{reply(1, false, below, v), reply(2, false, below, 0)}, false},
		{"an up member holding it whole", []peerReply{reply(1, false, below, v), reply(2, false, v, v)}, false},
		{"an up member not naming the chunk", []peerReply{reply(1, false, below, v), {disk: 2}}, false},
	} {
		if got := (peerView{e: e, replies: tc.replies}).lostOnEveryCopy(ch, v); got != tc.excused {
			t.Errorf("%s: excused %v, want %v", tc.name, got, tc.excused)
		}
	}
}

// The excuse needs, on each member up in v's interval, a region on the record of a version a primary ordered no later
// than v that the member's reply holds in doubt and not whole: v's own, or an earlier one replay dropped (another
// chunk's here, whose own counter may run past v's). Disk 1 always has one on v's record; each case gives disk 2 its
// regions and its reply's other chunk.
func TestTheExcuseOfAVersionLostOnEveryCopyNeedsRotOnADroppedRecord(t *testing.T) {
	ch, other := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
	below, v := uint64(2)<<32|1, uint64(2)<<32|3
	earlier, earlierAbove, later, unordered := uint64(2)<<32|2, uint64(2)<<32|7, uint64(2)<<32|8, uint64(2)<<32|9
	e := PGEntry{Interval: 3, Members: []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}},
		Past: []PastInterval{{Interval: 2, MinLive: 2, Members: []Member{{Disk: 1}, {Disk: 2}, {Disk: 3, Mark: MarkDown}}}}}
	ordered := map[ChunkVersion]core.Tick{{ch, v}: 100, {other, earlier}: 90, {other, earlierAbove}: 90, {other, later}: 110}
	on := func(node int, c core.ChunkID, ver uint64) rotRegion {
		return rotRegion{node: node, first: 9, last: 9, chunk: c, version: ver, disk: uint32(node + 1)}
	}
	for _, tc := range []struct {
		name         string
		whole, doubt uint64 // disk 2's reply for other
		region       rotRegion
		excused      bool
	}{
		{"on v's record", 0, 0, on(1, ch, v), true},
		{"on an earlier record dropped in doubt", below, earlier, on(1, other, earlier), true},
		{"on an earlier record dropped in doubt, its version above v", below, earlierAbove, on(1, other, earlierAbove), true},
		{"on a record ordered after v, in doubt", below, later, on(1, other, later), false},
		{"on a record no primary ordered, in doubt", below, unordered, on(1, other, unordered), false},
		{"under no record", 0, 0, on(1, core.ChunkID{}, 0), false},
		{"on an earlier record kept whole", earlier, earlier, on(1, other, earlier), false},
		{"on an earlier record neither whole nor in doubt", below, below, on(1, other, earlier), false},
		{"on a chunk the reply does not name", 0, 0, on(1, chunkIn(pg0, 1, 2), earlier), false},
		{"on the down member's disk", 0, 0, on(2, ch, v), false},
	} {
		reply := func(disk uint32, whole, doubt uint64) peerReply {
			return peerReply{disk: disk, chunks: []ChunkPeer{{Chunk: ch, Whole: below, Doubt: v}, {Chunk: other, Whole: whole, Doubt: doubt}}}
		}
		rr := &rotRun{r: &primaryRun{c: &rcluster{ids: []uint32{1, 2, 3}}},
			regions: []rotRegion{on(0, ch, v), tc.region},
			peers:   map[uint32]peerView{3: {e: e, replies: []peerReply{reply(1, 0, 0), reply(2, tc.whole, tc.doubt)}}},
			ordered: ordered}
		if got := rr.rotted(ch, v, 3); got != tc.excused {
			t.Errorf("%s: excused %v, want %v", tc.name, got, tc.excused)
		}
	}
}
