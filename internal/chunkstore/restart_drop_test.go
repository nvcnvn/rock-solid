package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A block another member repaired is on the disk whole, so a restart of the disk's node leaves it whole, once its PG
// settled the interval that wrote it. One replay still holds back for the next decision goes bad again (#436).
func TestARepairedBlockIsStillGoodAfterARestart(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 2, 1, 0xaa)
	c.nextInterval()
	p := c.primary(pg0)
	bad := c.rotAt(p, ch, 2, 0)
	c.readNow(pg0, ch, 2*core.BlockSize, core.BlockSize)
	c.settle()
	if at := c.storedAt(p, ch, 2); at == bad {
		t.Fatal("the block was not repaired")
	}
	c.s.Crash(uint32(p), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(p))
	c.settle()
	c.nextInterval()
	if at := c.storedAt(p, ch, 2); at == bad {
		t.Fatalf("after the restart the block is back at its bad copy, %d", at)
	}
	c.blockIs(p, ch, 2, 0xaa)
}

// A block no member holds whole is listed lost in memory only, and an overwrite ends the listing: a restart after the
// overwrite, whose version replay holds back, lists nothing and reads the new bytes. A restart before it forgets the
// loss, which the next read finds again.
func TestALostBlocksListingAfterARestart(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 2, 1, 0xaa)
	c.writeWhole(pg0, chunkIn(pg0, 4, 1), 0, 1, 1) // Else replay drops ch's bad record as the log's torn end.
	for d := range 3 {
		c.rotAt(d, ch, 2, 0)
	}
	p := c.primary(pg0)
	lost := func(want int, when string) {
		t.Helper()
		if got := c.reps[p].Store().Unrepaired(); len(got) != want {
			t.Fatalf("%s: listed lost %+v, want %d", when, got, want)
		}
	}
	readFails := func(when string) {
		t.Helper()
		id := c.read(pg0, ch, 2*core.BlockSize, core.BlockSize, p)
		c.until(id)
		if rp := c.reply(id); rp.Status == StatusOK {
			t.Fatalf("%s: a block no member holds whole answered %+v", when, rp)
		}
		c.settle()
		lost(1, when)
	}
	restart := func() {
		c.s.Crash(uint32(p), func(int, int, core.LBA) bool { return false })
		c.s.Restart(uint32(p))
		c.settle()
		c.nextInterval()
		c.runFor(2 * RetryAfter)
	}
	readFails("written")
	restart()
	lost(0, "restarted")
	readFails("read again")
	c.writeWhole(pg0, ch, 2, 1, 0xbb)
	lost(0, "overwritten")
	restart()
	if got := c.readNow(pg0, ch, 2*core.BlockSize, core.BlockSize); !bytes.Equal(got, bytes.Repeat([]byte{0xbb}, core.BlockSize)) {
		t.Fatalf("the overwrite reads % x... after a restart", got[:4])
	}
	c.settle()
	lost(0, "overwritten and restarted")
}

// A decision that drops a version drops the version's resend entry with it, in memory only: a restart before the next
// checkpoint, after it, or while another PG's undecided write holds the replay point below the decision, names the
// dropped version to no resend, and still names the kept one.
func TestADroppedVersionsResendEntryStaysDroppedAfterARestart(t *testing.T) {
	t.Parallel()
	const pgs = 2
	inPG := func(pg uint32) core.ChunkID {
		for i := uint32(1); ; i++ {
			if c := chunk(i); core.PGIndexOf(c.Hash(), pgs) == pg {
				return c
			}
		}
	}
	for _, tc := range []struct {
		name                                string
		lowPoint, before, after, settleOnly bool
	}{
		{name: "no checkpoint"},
		{name: "checkpoint before the decision", before: true},
		{name: "checkpoint after the decision", after: true},
		{name: "replay point held low", lowPoint: true, after: true},
		{name: "settled, its marker not durable", settleOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, testConfig())
			c, other := inPG(0), inPG(1)
			h.sync(h.persist(0, pgs, 2, nil))
			h.sync(h.persist(1, pgs, 2, nil))
			if tc.lowPoint {
				h.gated(other, 0, fill(core.BlockSize, 9), 2)
				h.settle()
			}
			for i, req := range []uint64{5, 6} {
				buf, err := h.pool.AllocZeroed(core.BlockSize)
				if err != nil {
					t.Fatal(err)
				}
				h.changed = true
				h.s.Write(&h.ctx, Request{Pool: testPool, ID: h.id(), Chunk: c, Len: core.BlockSize, Buf: buf, Version: MakeVersion(2, uint32(i+1)),
					Request: req, Oldest: 5, PGs: pgs, Session: 7, Incarnation: 1}, &h.out)
				h.take()
				h.settle()
			}
			v1 := MakeVersion(2, 1)
			checkpoint := func() {
				h.s.beginCheckpoint(&h.ctx, true, &h.out)
				h.take()
				h.settle()
			}
			check := func(when string) {
				t.Helper()
				for req, want := range map[uint64]uint64{5: v1, 6: 0} {
					if v, stale := h.s.Index().Resent(testPool, c, pgs, 7, 1, req); v != want || stale {
						t.Errorf("%s: request %d names %#x, stale %v, want %#x", when, req, v, stale, want)
					}
				}
			}
			if tc.before {
				checkpoint()
			}
			h.inv.Off(invReplay)
			if !tc.settleOnly {
				h.sync(h.persist(0, pgs, 3, []ChunkVersion{{Chunk: c, Version: v1}}))
				check("decided")
			}
			if tc.after {
				checkpoint()
			}
			restart(h)
			if tc.settleOnly {
				h.settleChunk(c, v1)
				id := h.id()
				h.s.Persist(&h.ctx, id, testPool, 0, pgs, 3, nil, []ChunkVersion{{Chunk: c, Version: v1}}, &h.out)
				h.take()
				h.sync(id)
			}
			check("restarted")
			restart(h)
			check("restarted twice")
		})
	}
}
