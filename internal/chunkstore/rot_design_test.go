package chunkstore

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// failsByDesign reports whether err is node n's recovery failing on a block within one of the
// run's bad regions: one of the start of a disk with no superblock (startUnread, startDamaged), or one that may hide a record durable before the block
// went bad: one outside any record, or block 1 of a segment whose block 0 failed too and that nothing shows holds no record
// replay needs, such as a slot segment no slot of which the index maps. A block outside any
// record while a segment's blocks 0 and 1 are both still bad is not: recovery judges that segment
// by the head blocks' rule.
func (rr *rotRun) failsByDesign(n int, err error) bool {
	var u *disklog.UnreadError
	var nb *disklog.NotBlankError
	var derr core.DiskError
	disk := rr.r.c.s.Node(uint32(n)).Disk(0)
	switch b0 := disk.Read(0, 1); {
	case errors.As(err, &nb):
		return startDamaged(b0, nb, func(lba core.LBA) bool { return rr.reads(n, lba, sim.DamageRead) })
	case !errors.As(err, &u):
		return errors.As(err, &derr) && startUnread(b0, rr.geometry(rr.r.c.t).DiskBlocks(), func(lba core.LBA) bool { return rr.reads(n, lba, sim.FailIO) })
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
			if lba%seg == 0 && lba/seg != u.LBA/seg && disk.StickyBadLeft(lba, lba+1) == 2 {
				return false
			}
		}
	}
	return true
}

// startUnread reports whether recovery fails with a bare read error by design on a disk whose block 0, b0, holds
// no superblock: a block of its first StartBytes is bad, so the disk can't be read as blank ("Superblock repair" in
// docs/design/log-cleaning.md), as after a format a crash cut short on a disk with a bad block there.
func startUnread(b0 []byte, diskBlocks uint64, bad func(core.LBA) bool) bool {
	if _, err := disklog.DecodeSuperblock(b0); err == nil {
		return false
	}
	for lba := range core.LBA(min(disklog.StartBytes/core.BlockSize, diskBlocks)) {
		if bad(lba) {
			return true
		}
	}
	return false
}

// startDamaged reports whether recovery takes a disk whose block 0, b0, holds no superblock for one that holds
// something, by design: the byte it names lies in a block whose reads the run damages.
func startDamaged(b0 []byte, err *disklog.NotBlankError, damaged func(core.LBA) bool) bool {
	_, derr := disklog.DecodeSuperblock(b0)
	return derr != nil && !err.Array && err.At < disklog.StartBytes && damaged(core.LBA(err.At/core.BlockSize))
}

// reads reports whether block lba of node n is still bad with that effect on reads, the one of the last region over it,
// which the disk keeps: FailIO fails them, DamageRead changes one byte.
func (rr *rotRun) reads(n int, lba core.LBA, effect sim.FaultEffect) bool {
	for _, g := range slices.Backward(rr.regions) {
		if g.node == n && g.first <= lba && lba <= g.last {
			return g.effect == effect && rr.r.c.s.Node(uint32(n)).Disk(0).StickyBadLeft(lba, lba) > 0
		}
	}
	return false
}

// TestABadBlockOfABlankStartFailsByDesign: a crash cuts a format short of its superblock, on a disk where a block went bad
// under the log before. Recovery reads the disk's first StartBytes, so it fails with the bare read error (seed 216849400803,
// #266, with LBA 127) or, where the block reads with a byte changed, takes the disk for one that holds something. Neither is by
// design with a superblock in block 0, with no bad block there, or where the byte named lies elsewhere.
func TestABadBlockOfABlankStartFailsByDesign(t *testing.T) {
	const start = disklog.StartBytes / core.BlockSize
	blank := make([]byte, core.BlockSize)
	sb, err := disklog.AppendSuperblock(nil, disklog.Superblock{LogID: 5, Geometry: (*rotRun)(nil).geometry(t)})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		b0     []byte
		blocks uint64
		bad    core.LBA
		want   bool
	}{
		{"a copy's place", blank, 2 * start, 127, true},
		{"another block", blank, 2 * start, 128, true},
		{"the start's last block", blank, 2 * start, start - 1, true},
		{"past the start", blank, 2 * start, start, false},
		{"past the disk's end", blank, 100, 100, false},
		{"a superblock in block 0", sb, 2 * start, 127, false},
	} {
		if got := startUnread(c.b0, c.blocks, func(lba core.LBA) bool { return lba == c.bad }); got != c.want {
			t.Errorf("%s fails reads: by design %v, want %v", c.name, got, c.want)
		}
	}
	at := func(b0 []byte, e disklog.NotBlankError) bool {
		return startDamaged(b0, &e, func(lba core.LBA) bool { return lba == 73 })
	}
	const in73 = 73*core.BlockSize + 2270
	for _, c := range []struct {
		name string
		b0   []byte
		err  disklog.NotBlankError
		want bool
	}{
		{"a byte in the damaged block", blank, disklog.NotBlankError{At: in73}, true},
		{"a byte in a sound block", blank, disklog.NotBlankError{At: in73 + core.BlockSize}, false},
		{"an array's superblock", blank, disklog.NotBlankError{At: in73, Array: true}, false},
		{"a superblock in block 0", sb, disklog.NotBlankError{At: in73}, false},
	} {
		if got := at(c.b0, c.err); got != c.want {
			t.Errorf("%s: by design %v, want %v", c.name, got, c.want)
		}
	}
}

// TestADamagedCopyPlaceIsNotUnread: a copy place whose sticky region damages reads (DamageRead) reads with one byte
// changed and no error, so recovery reads it and cannot fail bare because of it; a bare read error on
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
