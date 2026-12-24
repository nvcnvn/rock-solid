package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"

	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A member logged b at 3.1 and 3.2, and the record of 3.1 is lost at a restart in the same interval: peering reports b
// whole at no version, and the spec's restart drops 3.1 and 3.2 from dlog (gone(c, v) for v >= X.v). Store.Whole, which
// memberUpdate answers a resent copy OK by, must not still count either, or the primary takes an OK for a copy the
// member lost.
func TestStoreWholeCountsNoVersionPastALostRecord(t *testing.T) {
	h := newRecoveryHarness(t)
	b := chunkIn(pg0, 1, 2)
	h.sync(h.memberWrite(b, 0, 1, MakeVersion(3, 1), 2))
	x, ok := h.s.Index().Lookup(testPool, b, 0)
	if !ok || x.Header == 0 {
		t.Fatal("no mapping of b's block")
	}
	h.sync(h.memberWrite(b, 1, 1, MakeVersion(3, 2), 3))
	disklogtest.RotHeader(h.disk, x.Header, 60, 1)
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	restart(h)
	if h.s.Err() != nil || h.s.LostLSN() == 0 {
		t.Fatalf("the store opens with %v, lost LSN %d; want open past a lost record", h.s.Err(), h.s.LostLSN())
	}
	got, _ := h.peerState(0, 1)
	for _, p := range got {
		if p.Chunk == b && p.Whole != 0 {
			t.Fatalf("peering reports b %+v; want whole at no version", p)
		}
	}
	if w := h.s.Whole(testPool, b); w != 0 {
		t.Fatalf("Store.Whole(b) = %#x past the lost record of 3.1, which peering reports whole at no version: a resent 3.1 or 3.2 is answered OK", w)
	}
}

// The same through a replica: a member logs v1 (block 0) and v2 (block 1) of b, its record of v1 is lost at a restart
// before its interval ends, and v1 is sent to it again, as a primary resends a version whose OK it never heard. The
// member lacks v1's block, and the spec's member refuses or logs v1 again (v1 \notin dlog); it must not answer OK.
func TestAMemberPastALostRecordDoesNotAnswerALostVersionOK(t *testing.T) {
	t.Parallel()
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	r := seededSoleRunOn(t, 1, 2, 2, sim.DefaultSettings(), geo, nil)
	c := r.c
	b := chunkIn(pg0, 1, 1)
	ms := r.members()
	p, s := c.node(ms[0].Disk), c.node(ms[1].Disk)
	for i, fill := range []byte{0xaa, 0xbb} {
		if rp, ok := r.answered(c.write(pg0, b, uint32(i)*core.BlockSize, bytes.Repeat([]byte{fill}, core.BlockSize)), 10_000_000); !ok || rp.Status != StatusOK {
			t.Fatalf("write %x answered %+v %v", fill, rp, ok)
		}
	}
	c.settle()
	v1, v2 := c.newest(p, b)-1, c.newest(p, b)
	e, ok := c.reps[s].Store().Index().Lookup(testPool, b, 0)
	if !ok || e.Header == 0 {
		t.Fatal("the member maps no block 0 of b")
	}
	disklogtest.RotHeader(c.s.Node(uint32(s)).Disk(0), e.Header, 60, 1)
	c.s.Crash(uint32(s), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(s))
	c.runFor(2_000_000)
	st := c.reps[s].Store()
	if st == nil || st.Err() != nil || st.LostLSN() == 0 {
		t.Fatalf("the member's store after the restart: %v; want open past a lost record", st)
	}
	if _, e := c.table.entry(pg0); e.Interval != c.pgFields(pg0).Interval {
		t.Fatalf("interval moved")
	}
	for _, v := range []uint64{v1, v2} {
		w := c.replicaWrite(s, b, v)
		c.until(w)
		if rp := c.reply(w); rp.Status == StatusOK {
			t.Fatalf("version %#x, whose record the member lost, sent again in the same interval is answered %+v", v, rp)
		}
	}
}
