package chunkstore

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// newestRecord is the newest record on disk, in segments of seg blocks, and where it is.
func newestRecord(disk *sim.Disk, seg uint64) (at core.LBA, newest disklog.RecordHeader) {
	eachRecord(disk, 0, core.LBA(disk.Blocks()), seg, func(lba core.LBA, h disklog.RecordHeader) {
		if !h.Doubt && h.Record.LSN > newest.Record.LSN {
			at, newest = lba, h
		}
	})
	return at, newest
}

// eachRecord calls f with each record whose header reads among n blocks from first on, in segments of seg blocks.
func eachRecord(disk *sim.Disk, first, n core.LBA, seg uint64, f func(at core.LBA, h disklog.RecordHeader)) {
	for lba := first; lba < first+n; lba++ {
		b := disk.Durable(lba)
		if b == nil || string(b[:4]) != "RSRC" && string(b[:4]) != "RSRD" {
			continue
		}
		place := disklog.Place{Offset: binary.LittleEndian.Uint32(b[12:]), LogID: binary.LittleEndian.Uint64(b[16:]), Seq: binary.LittleEndian.Uint64(b[24:])}
		left := seg - uint64(lba)%seg
		if h, err := disklog.DecodeHeader(disk.Read(lba, min(16, left)), place, uint32(left), nil); err == nil {
			f(lba, h)
		}
	}
}

// tear clears the first of sectors sectors of the header h at lba and the others from its end, where the parity is, as rot or a torn write
// leaves it.
func tear(disk *sim.Disk, at core.LBA, h disklog.RecordHeader, sectors int) {
	b := disk.Read(at, uint64(h.Layout.HeaderBlocks))
	clear(b[:sim.SectorSize])
	clear(b[len(b)-(sectors-1)*sim.SectorSize:])
	disk.Put(at, b)
}

// tearNewest tears the newest record on disk and returns what it held.
func tearNewest(t testing.TB, disk *sim.Disk, seg uint64, sectors int) []disklog.Entry {
	t.Helper()
	at, h := newestRecord(disk, seg)
	if at == 0 {
		t.Fatal("the disk holds no record")
	}
	tear(disk, at, h, sectors)
	return h.Entries
}

func (c unfoundRig) tearNewest(d uint32, sectors int, kind disklog.EntryKind) {
	c.t.Helper()
	es := tearNewest(c.t, c.s.Node(d-1).Disk(0), uint64(c.reps[d-1].Store().log.Superblock().SegmentBlocks), sectors)
	if !slices.ContainsFunc(es, func(e disklog.Entry) bool { return e.Kind == kind }) {
		c.t.Fatalf("disk %d's newest record holds %+v, want one of kind %d", d, es, kind)
	}
}

// decisionRig is three copies of a chunk of 7s, the disks' logs with plants p, and V, of 8s, on disks 1 and 3 of interval 2 alone.
func decisionRig(t *testing.T, p disklog.Plants) (c unfoundRig, v core.RequestID) {
	t.Helper()
	tbl := rtable(1, 2)
	tbl.Pools[0].Replicas = 2
	tbl.Pools[0].PGs[0].Members = []Member{upAs(1), upAs(2), upAs(3)}
	c = unfoundRig{rcluster: newRClusterWith(t, tbl, sim.New(1, sim.DefaultSettings()), func(cfg *Config) { cfg.Log.Plants = p }), ch: chunkIn(pg0, 1, 0)}
	c.acked(c.ch, 7)
	c.interval(2, 0, upAs(1), upAs(2), upAs(3))
	c.drop = func(n int, a *core.Action) bool {
		return n == 0 && a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindReplicaWrite && a.Peer.Node == 1
	}
	v = c.write(pg0, c.ch, 0, bytes.Repeat([]byte{8}, core.BlockSize))
	for i := 0; c.reps[0].Store().newestWhole(testPool, c.ch) != MakeVersion(2, 1) || c.reps[2].Store().newestWhole(testPool, c.ch) != MakeVersion(2, 1); i++ {
		if i > 1_000_000 || !c.step() {
			t.Fatal("disks 1 and 3 never logged V")
		}
	}
	c.s.Partition(0, 1, false)
	c.s.Partition(2, 1, false)
	return c, v
}

// V reaches disks 1 and 3 of three, not 2, which goes down, and interval 3, of disks 1 and 3, keeps V. One sector of the header of disk 1's
// record of that decision, its log's last, rots, and disk 1 restarts as disk 3 goes down and disk 2 comes back. With DecisionDropped disk 1 has then
// forgotten the decision without a word (#587). Until a table records interval 3 active its client hears nothing, and once one does, that table tells peering
// what disk 1 forgot, so V stays. With serveBeforeTable (epoch's neg-serve-before-table) V is answered OK before any table, and reads as zeros or the
// 7s before it, status OK.
func TestADecisionWhoseRecordRottedDropsNoAcknowledgedWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                      string
		forgets, recorded, before bool
	}{
		{name: "rebuilt", recorded: true},
		{name: "forgotten, recorded", forgets: true, recorded: true},
		{name: "forgotten, not recorded", forgets: true},
		{name: "forgotten, served before the table", forgets: true, before: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, v := decisionRig(t, disklog.Plants{DecisionDropped: tc.forgets})
			c.unrecorded = !tc.recorded
			c.plant(func(p *replicaPlants) { p.serveBeforeTable = tc.before })
			heldReplyTable(c.rcluster, 3, false, upAs(1), downAs(2), upAs(3))
			answered := tc.recorded || tc.before
			if answered {
				c.untilActive()
				c.until(v)
			} else {
				c.runFor(20 * RetryAfter)
			}
			if rp, ok := c.cl.replies[v]; ok != answered || ok && rp.Status != StatusOK {
				t.Fatalf("V is answered %v %+v, want an answer: %v", ok, rp, answered)
			}
			c.tearNewest(1, 1, disklog.EntryDecision)
			c.drop = nil
			c.restart(1)
			c.s.Partition(0, 2, false)
			c.s.Heal(0, 1)
			if !tc.recorded {
				c.activations = nil
			}
			c.unrecorded = false
			heldReplyTable(c.rcluster, 4, false, upAs(1), upAs(2), downAs(3))
			c.runFor(20 * RetryAfter)
			st, b := readBlock(c.rcluster, c.ch)
			if lost := st == StatusOK && b[0] != 8; lost != tc.before && answered {
				t.Fatalf("V, acknowledged as 8s, reads %v %d; want it lost: %v", st, b[:min(1, len(b))], tc.before)
			}
			if !tc.forgets && st != StatusOK {
				t.Fatalf("V reads %v with a copy on disk 1", st)
			}
			if !answered && st != StatusOK {
				t.Fatalf("the chunk reads %v: nobody waits for a version that no client was told of", st)
			}
			c.s.Heal(0, 2)
			heldReplyTable(c.rcluster, 5, true, upAs(1), upAs(2), upAs(3))
			c.runFor(20 * RetryAfter)
			if answered && !tc.before {
				c.reads("with disk 3 back", StatusOK, 8)
			}
		})
	}
}

// Power goes on every node as each disk logs interval 3's decision, and tears the first sector of each record: no disk told
// anyone of it. The PG starts again with what its clients heard, with nobody to ask for a lost or doubtful disk.
func TestAPowerCutThatTearsADecisionOnEveryDiskCostsNothing(t *testing.T) {
	t.Parallel()
	c := newUnfoundRig(t, upAs(1), upAs(2), upAs(3))
	c.drop = func(_ int, a *core.Action) bool {
		return a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindPersistAck
	}
	heldReplyTable(c.rcluster, 2, false, upAs(1), upAs(2), upAs(3))
	for i := 0; slices.ContainsFunc([]int{0, 1, 2}, func(n int) bool { return c.reps[n].Store().Decided(testPool, 0, 1) != 2 }); i++ {
		if i > 1_000_000 || !c.step() {
			t.Fatal("some disk never logged the decision")
		}
	}
	for d := uint32(1); d <= 3; d++ {
		c.tearNewest(d, 1, disklog.EntryDecision)
	}
	c.drop = nil
	c.restart(1, 2, 3)
	heldReplyTable(c.rcluster, 3, true, upAs(1), upAs(2), upAs(3))
	c.untilActive()
	c.runFor(2 * lease.DefaultConfig.Lease)
	c.reads("after the power cut", StatusOK, 7)
	c.acked(c.ch, 9)
}

func decisionStore(t *testing.T) (h *harness, b core.ChunkID, v uint64) {
	h = newRecoveryHarness(t)
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	h.oracle = nil
	b, v = core.ChunkID{Volume: 1, Inode: 7, Index: 2}, MakeVersion(3, 1)
	h.sync(h.persist(0, 1, 3, nil))
	h.sync(h.numbered(b, 0, 1, v, 1))
	return h, b, v
}

func (h *harness) tearNewest(kinds ...disklog.EntryKind) {
	h.t.Helper()
	es := tearNewest(h.t, h.disk, uint64(h.s.Log().Superblock().SegmentBlocks), 1)
	for _, k := range kinds {
		if !slices.ContainsFunc(es, func(e disklog.Entry) bool { return e.Kind == k }) {
			h.t.Fatalf("the newest record holds %+v, none of kind %d", es, k)
		}
	}
}

func (h *harness) wantDecided(when string, pg, pgs, k uint32, b core.ChunkID, listed uint64) {
	h.t.Helper()
	if err := h.s.Err(); err != nil {
		h.t.Fatalf("%s: the store opens with %v", when, err)
	}
	ch, _ := h.s.Index().Chunk(testPool, b)
	if got := h.s.Decided(testPool, pg, pgs); got != k || ch.Listed != listed {
		h.t.Fatalf("%s: PG %d of %d is decided in %d and lists the chunk for %#x; want %d and %#x", when, pg, pgs, got, ch.Listed, k, listed)
	}
}

// The disk says of a decision taken from a damaged record what it said before, whatever restarts come first, until the PG's next decision: that
// one stands though the mark of the damaged record is still on the disk, also where it is of a PG split from this one.
func TestADecisionTakenFromADamagedRecordLastsUntilTheNext(t *testing.T) {
	t.Parallel()
	h, b, v := decisionStore(t)
	kept := v + 1
	h.sync(h.persist(0, 1, 4, []ChunkVersion{{Chunk: b, Version: kept}}))
	h.tearNewest(disklog.EntryDecision)
	for _, when := range []string{"at the first start", "at the second", "at the third"} {
		restart(h)
		h.wantDecided(when, 0, 1, 4, b, kept)
	}
	half := core.PGIndexOf(b.Hash(), 2)
	h.sync(h.persist(half, 2, 5, []ChunkVersion{{Chunk: b, Version: v}}))
	for _, when := range []string{"after a later decision of its half", "again"} {
		h.wantDecided(when, half, 2, 5, b, v)
		h.wantDecided(when, 1-half, 2, 4, b, v)
		restart(h)
	}
	h.sync(h.persist(1-half, 2, 6, nil))
	restart(h)
	h.wantDecided("after one of the other half", 1-half, 2, 6, b, v)
}

// A decision keeps v of a chunk whose newest write, W, no other disk has, so the disk drops W. Its record is damaged and the disk takes the
// decision at a restart. The PG's next decisions, of which another record is damaged too or none, have nothing to say of the chunk, as every disk holds
// v alone by then. No later start brings W back: a peering would keep it again over what clients wrote and read since.
func TestAWriteDroppedByATakenDecisionStaysDropped(t *testing.T) {
	t.Parallel()
	for _, torn := range []bool{false, true} {
		h, b, v := decisionStore(t)
		h.sync(h.numbered(b, 0, 1, v+1, 2))
		id := h.id()
		h.s.Persist(&h.ctx, id, testPool, 0, 1, 4, nil, []ChunkVersion{{Chunk: b, Version: v}}, &h.out)
		h.take()
		h.sync(id)
		h.tearNewest(disklog.EntryDecision)
		for k := uint32(4); k < 7; k++ {
			for range 2 {
				restart(h)
				h.wantDecided("as the disk is back", 0, 1, k, b, 0)
				if w := h.s.newestWhole(testPool, b); w != v {
					t.Fatalf("next decisions torn %v: after decision %d the disk holds %#x of the chunk; interval 4 kept %#x", torn, k, w, v)
				}
			}
			h.sync(h.persist(0, 1, k+1, nil))
			if torn {
				h.tearNewest(disklog.EntryDecision)
			}
		}
	}
}

// A primary that restarts peers in the same interval again, and its second decision lists a chunk on the disk that its first did not. The record of the
// second, the disk's newest, is damaged: the disk lists the chunk after every restart.
func TestTheSecondDecisionOfAnIntervalIsTakenToo(t *testing.T) {
	t.Parallel()
	h, b, v := decisionStore(t)
	h.sync(h.persist(0, 1, 4, nil))
	h.sync(h.persist(0, 1, 4, []ChunkVersion{{Chunk: b, Version: v}}))
	h.tearNewest(disklog.EntryDecision)
	for range 2 {
		restart(h)
		h.wantDecided("as the disk is back", 0, 1, 4, b, v)
	}
}

// A decision that shares its record with a write of another PG is taken too where the write's data rotted, or the header.
func TestADecisionBesideADamagedWriteIsTaken(t *testing.T) {
	t.Parallel()
	for _, data := range []bool{false, true} {
		h, b, _ := decisionStore(t)
		half := core.PGIndexOf(b.Hash(), 2)
		other := b
		for core.PGIndexOf(other.Hash(), 2) == half {
			other.Index++
		}
		h.numbered(b, 1, 1, MakeVersion(3, 2), 2)
		w := h.numbered(other, 0, 1, MakeVersion(3, 1), 3)
		h.sync(h.persist(half, 2, 4, nil))
		h.sync(w)
		if data {
			x, _ := h.s.Index().Lookup(testPool, other, 0)
			disklogtest.RotHeader(h.disk, x.LBA, 60, 1)
			if es := h.records[len(h.records)-1].entries; !slices.ContainsFunc(es, func(e disklog.Entry) bool { return e.Kind == disklog.EntryDecision }) || len(es) < 2 {
				t.Fatalf("the decision's record holds %+v, no write beside it", es)
			}
		} else {
			h.tearNewest(disklog.EntryDecision, disklog.EntryWrite)
		}
		restart(h)
		h.wantDecided(fmt.Sprint("data rotted: ", data), half, 2, 4, b, 0)
		if !slices.ContainsFunc(h.s.doubt, func(it item) bool { return it.entry.Chunk == other }) {
			t.Errorf("data rotted %v: the write beside the decision is in no doubt: %+v", data, h.s.doubt)
		}
	}
}

// A decision logged after the lost record of a write ends no lostness, taken from a damaged record or not: its list may rest on that write.
func TestADecisionTakenBehindALostRecordEndsNoLostness(t *testing.T) {
	t.Parallel()
	h, b, _ := decisionStore(t)
	x, _ := h.s.Index().Lookup(testPool, b, 0)
	h.sync(h.persist(0, 1, 4, nil))
	disklogtest.RotHeader(h.disk, x.Header, 60, 1)
	h.tearNewest(disklog.EntryDecision)
	for _, when := range []string{"at the first start", "at the second"} {
		restart(h)
		h.wantDecided(when, 0, 1, 4, b, 0)
		if !h.s.LostPG(testPool, 0, 1) {
			t.Fatalf("%s: the disk no longer answers lost", when)
		}
	}
	h.sync(h.persist(0, 1, 5, nil))
	if h.s.LostPG(testPool, 0, 1) {
		t.Fatal("the next decision ended no lostness")
	}
}

// A decision whose list went out in records before its marker's, with two rounds in flight at once. Power goes at each step, and the two
// newest records land but for the first sector of each: the disk takes the decision with its whole list or not at all, and takes it if it was answered. With DecisionUnlisted (epoch's neg-decision-unlisted) it takes the marker alone, and says that it
// lacks nothing. A log that a build with that fault wrote (older) is read as safely: the disk takes no marker of it whose list may be missing, and names the decision before.
func TestADecisionIsNeverTakenWithoutItsList(t *testing.T) {
	t.Parallel()
	list := make([]ChunkVersion, 4)
	for i := range list {
		list[i] = ChunkVersion{Chunk: core.ChunkID{Volume: 1, Inode: 7, Index: uint32(i)}, Version: MakeVersion(3, 1)}
	}
	for _, x := range []struct{ plant, older bool }{{false, false}, {true, true}, {true, false}} {
		plant := x.plant && !x.older
		geo, err := disklog.GeometryFor(diskBytes)
		if err != nil {
			t.Fatal(err)
		}
		unlisted, answered := false, false
		for cut := 1; !answered; cut++ {
			if cut == 100 {
				t.Fatal("the decision is never answered")
			}
			cfg := testConfig()
			cfg.Log.CommitDepth, cfg.Log.Plants.DecisionUnlisted = 2, x.plant
			h := newHarnessOn(t, cfg, geo)
			h.s.SetSessions(SessionTable{Next: 1})
			h.inv.Off(invReplay)
			h.inv.Off(invReads)
			h.inv.Off(invAcked)
			h.oracle = sim.NewOracle[writtenRecord](0, newStoreModel())
			h.sync(h.persist(0, 1, 3, nil))
			id := h.persist(0, 1, 4, list)
			for i := 0; i < cut && !answered; i++ {
				h.step()
				_, answered = h.replies[id]
			}
			h.crashIf, h.oracle, h.queue = nil, nil, nil
			h.disk.Crash(func(int, core.LBA) bool { return true })
			for range 2 {
				tearNewest(t, h.disk, uint64(geo.SegmentBlocks), 1)
			}
			h.cfg.Log.Plants.DecisionUnlisted = plant
			h.recoverStore(disklog.ModeOpen)
			listed := 0
			for _, c := range list {
				if ch, _ := h.s.Index().Chunk(testPool, c.Chunk); ch.Listed != 0 {
					listed++
				}
			}
			k := h.s.Decided(testPool, 0, 1)
			unlisted = unlisted || k == 4 && listed < len(list)
			if !plant && (unlisted || answered && k != 4 && !x.older) {
				t.Fatalf("%+v, cut %d, answered %v: the disk says interval %d with %d of the %d listings of interval 4", x, cut, answered, k, listed, len(list))
			}
		}
		if plant != unlisted {
			t.Errorf("%+v: a decision was taken without its list: %v", x, unlisted)
		}
	}
}

// Y, acknowledged as 8s, is unfound: it rotted on disk 2, which lists it, and disk 1 lost a record. An operator gives the chunk up, disk 2 logs that its
// listing ends, and the header of that record, its newest, rots before the disk hears the next interval's decision. After its restart the listing is
// there again: the table still names the give-up, so the disk ends it once more before it answers, and the next give-up reads Y from disk 1, whose
// copy may miss what the lost record held.
func TestAGiveUpWhoseRecordRottedIsMadeAgain(t *testing.T) {
	t.Parallel()
	c := newUnfoundRig(t, upAs(1), upAs(2))
	c.acked(c.ch, 9)
	x := c.top(1, c.ch)
	c.acked(c.ch, 8)
	c.rotAt(1, c.ch, 0, sim.DamageRead)
	c.loseTop(1, x)
	c.restart(1, 2)
	c.interval(2, 0, upAs(1), upAs(2))
	listed := func() bool { return c.listed(1, c.ch).ListedIn != 0 }
	if !listed() {
		t.Fatal("disk 2 does not list Y")
	}
	c.s.Partition(0, 1, false)
	c.publish(c.next(func(t *Table) {
		_, e := t.entry(pg0)
		e.GiveUps = []GiveUp{{Interval: 2, Drop: true, Chunks: []core.ChunkID{c.ch}}}
		setInterval(t, pg0, 3)
	}), false)
	c.runFor(3 * RetryAfter)
	c.tearNewest(2, 1, disklog.EntryDropped)
	c.restart(2)
	c.runFor(3 * RetryAfter)
	if listed() {
		t.Error("disk 2 lists Y again")
	}
	c.s.Heal(0, 1)
	c.untilActive()
	c.runFor(100 * RetryAfter)
	c.reads("after the give-up", StatusUnfound, 0)
	c.giveUp(4)
	c.runFor(100 * RetryAfter)
	c.reads("after the second give-up", StatusOK, 8)
}
