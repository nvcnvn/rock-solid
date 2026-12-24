package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// giveUpOnLostRun is a PG on disks 1, 2 and 3 at min_live 2 whose chunks before, bad and after are acknowledged on all three,
// in that order, then a second block of bad. Disk 1 then misses interval 2, whose members 2 and 3 are lost for good, and restarts past the record of bad's first write. An
// operator gives interval 2 up, and disk 1 goes on with disk 4, which is new.
func giveUpOnLostRun(t *testing.T, rot bool, plant func(*replicaPlants)) (c *rcluster, before, bad, after core.ChunkID) {
	t.Helper()
	tbl := rtable(2, 2)
	tbl.Pools[0].PGs[1].Members = []Member{{Disk: 2}, {Disk: 3}, {Disk: 4}}
	c = newRCluster(t, tbl)
	if plant != nil {
		plantAll(c, plant)
	}
	before, bad, after = chunkIn(pg0, 2, 0), chunkIn(pg0, 2, 1), chunkIn(pg0, 2, 2)
	for i, ch := range []core.ChunkID{before, bad, after} {
		heldReplyWrite(c, ch, byte(7+i))
	}
	lostDroppedWrite(c, bad, 1, 18)
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 1, Mark: MarkDown}, {Disk: 2}, {Disk: 3}}
	}), true)
	c.runFor(3 * RetryAfter)
	if rot {
		e, ok := c.reps[0].Store().Index().Lookup(testPool, bad, 0)
		if !ok || e.Header == 0 {
			t.Fatal("disk 1 maps no record of the chunk")
		}
		disklogtest.RotHeader(c.s.Node(0).Disk(0), e.Header, 24, 0x10)
	}
	c.s.Crash(0, func(int, int, core.LBA) bool { return false })
	c.s.Restart(0)
	for _, gone := range []uint32{1, 2} {
		c.s.Partition(0, gone, false)
		c.s.Partition(3, gone, false)
	}
	members := []Member{{Disk: 1}, {Disk: 4}}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 3)
		_, e := t.entry(pg0)
		e.Members = members
	}), false)
	c.runFor(10 * RetryAfter)
	if c.active() {
		t.Fatal("interval 3 activated with every member of interval 2 gone")
	}
	_, e := c.table.entry(pg0)
	g, err := CheckGiveUp(pg0, e, func(d uint32) bool { return d == 2 || d == 3 }, nil)
	if err != nil {
		t.Fatalf("the leader refuses the give-up: %v", err)
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 4)
		_, e := t.entry(pg0)
		e.GiveUps = append(e.GiveUps, g.GiveUp)
	}), false)
	c.runFor(30 * RetryAfter)
	return c, before, bad, after
}

// What the disk left holds is read as it was acknowledged, also a chunk logged after the lost record whose versions run
// unbroken. One it cannot prove is unfound, never zeros, until a second give-up takes what the disk maps: the write the record
// held is gone from every disk, and its block reads as zeros (#399).
func TestAGiveUpKeepsWhatADiskPastALostRecordHolds(t *testing.T) {
	t.Parallel()
	for _, rot := range []bool{false, true} {
		c, before, bad, after := giveUpOnLostRun(t, rot, nil)
		want := func(ch core.ChunkID, st Status, fill byte) {
			t.Helper()
			got, b := readBlock(c, ch)
			if got != st || st == StatusOK && b[0] != fill {
				t.Errorf("rot %v: chunk %v reads as status %v, byte %v; want status %v, byte %d; disk 1 %+v", rot, ch, got, b[:min(1, len(b))], st, fill, c.listed(0, ch))
			}
		}
		want(before, StatusOK, 7)
		want(after, StatusOK, 9)
		if !rot {
			want(bad, StatusOK, 8)
			continue
		}
		want(bad, StatusUnfound, 0)
		_, e := c.table.entry(pg0)
		lead := &LeadState{PG: pg0, Interval: e.Interval, Active: true, Unfound: 1, Chunks: []core.ChunkID{bad}}
		g, err := CheckGiveUp(pg0, e, func(d uint32) bool { return d == 2 || d == 3 }, lead)
		if err != nil {
			t.Fatalf("the leader refuses the second give-up: %v", err)
		}
		c.publish(c.next(func(t *Table) {
			setInterval(t, pg0, 5)
			_, e := t.entry(pg0)
			e.GiveUps = append(e.GiveUps, g.GiveUp)
		}), true)
		want(before, StatusOK, 7)
		want(after, StatusOK, 9)
		want(bad, StatusOK, 0)
		if b := copyByte(c, 0, bad, 1); b != 18 {
			t.Errorf("the second block of the chunk given up holds %d; want 18", b)
		}
	}
}

// With giveUpKeepsActivated the interval given up fixes every chunk at version 0, which no disk left says otherwise; with
// lostCopyWiped a disk past a lost record offers nothing: the write reads as zeros with status OK.
func TestPlantedGiveUpsZeroWhatADiskStillHolds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		rot   bool
		plant func(*replicaPlants)
	}{
		{"giveUpKeepsActivated", false, func(p *replicaPlants) { p.giveUpKeepsActivated = true }},
		{"lostCopyWiped", true, func(p *replicaPlants) { p.lostCopyWiped = true }},
	} {
		c, before, _, _ := giveUpOnLostRun(t, tc.rot, tc.plant)
		if st, b := readBlock(c, before); st != StatusOK || b[0] != 0 {
			t.Errorf("%s: the chunk reads as status %v, byte %v; the bug reads zeros", tc.name, st, b[:min(1, len(b))])
		}
	}
}

// The keep rule after interval 43 of keepEntry was given up, 42 the last activated one: the table no longer lists 41, whose
// members are those that persisted its decision.
func TestTheKeepRuleAfterAGiveUp(t *testing.T) {
	ch := core.ChunkID{Volume: 1, Inode: 2}
	whole := func(v uint64) []ChunkPeer { return []ChunkPeer{{Chunk: ch, Whole: v, Logged: v}} }
	doubt := func(v uint64) []ChunkPeer { return []ChunkPeer{{Chunk: ch, Doubt: v}} }
	for _, tc := range []struct {
		name    string
		replies []peerReply
		kept    uint64
		unfound bool
	}{
		{"A holds 41.8, B is new", []peerReply{{disk: 1, decided: 41, chunks: whole(v41(8))}, {disk: 2}}, v41(8), false},
		{"A lost holds 41.8 from before its lost record", []peerReply{{disk: 1, decided: 41, lost: true, chunks: whole(v41(8))}, {disk: 2}}, v41(8), false},
		{"A lost maps 41.8", []peerReply{{disk: 1, decided: 41, lost: true, chunks: doubt(v41(8))}, {disk: 2}}, v41(8), true},
		{"A lost maps 41.8, B of 41 lacks it", []peerReply{{disk: 1, decided: 41, lost: true, chunks: doubt(v41(8))}, {disk: 2, decided: 41, chunks: whole(v41(7))}}, v41(7), false},
		{"A lost maps 41.8, B of 40 alone lacks it", []peerReply{{disk: 1, decided: 41, lost: true, chunks: doubt(v41(8))}, {disk: 2, decided: 40, chunks: whole(MakeVersion(40, 7))}}, v41(8), true},
		{"A holds 41.8, B persisted 42, which kept 41.7", []peerReply{{disk: 1, decided: 41, chunks: whole(v41(8))}, {disk: 2, decided: 42, chunks: whole(v41(7))}}, v41(7), false},
	} {
		e := &PGEntry{Interval: 44, Activated: 42, Members: []Member{{Disk: 1}, {Disk: 2}}, GiveUps: []GiveUp{{Interval: 43, All: true}}}
		if _, got := keep(e, tc.replies, nil, nil, replicaPlants{}); len(got) != 1 || got[0].kept != tc.kept || got[0].unfound != tc.unfound {
			t.Errorf("%s: decided %+v, want %#x unfound %v", tc.name, got, tc.kept, tc.unfound)
		}
	}
}
