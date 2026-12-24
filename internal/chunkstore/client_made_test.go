package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// besideStuck has a write to stopped's PG 0 wait, sends more writes than a window to PG 1, each answered, and returns how
// many of them completed. The PGs are those of a pool of 2; in a pool that split, their first halves.
func besideStuck(h *tclient) (done, sent int) {
	h.write(1, offIn(0), []byte("stuck"))
	done, sent = len(h.done), RequestWindow+100
	for i := range sent {
		h.write(uint64(i+2), offIn(1), []byte("x"))
		h.ok()
	}
	return len(h.done) - done, sent
}

// With ID 1 waiting, a write of its PG takes ID RequestWindow+1, the last a primary takes with oldest 1, and the next
// one waits. All land once the PG serves.
func TestAWriteTakesTheLastIDOfItsWindow(t *testing.T) {
	h := newTClient(t, stopped())
	h.ids = newIDRules(h.ctx.Pool, 2)
	h.write(1, offIn(0), []byte("stuck"))
	for i := range RequestWindow - 1 {
		h.write(uint64(i+2), offIn(1), []byte("x"))
		h.ok()
	}
	h.write(RequestWindow+1, offIn(0), []byte("last in"))
	h.write(RequestWindow+2, offIn(0), []byte("first out"))
	if len(h.c.writes) != 2 || h.c.waiting != 1 {
		t.Fatalf("%d writes with an ID and %d without, want 2 and 1", len(h.c.writes), h.c.waiting)
	}
	tbl := rtable(2, 2)
	tbl.Epoch++
	h.c.SetTable(&h.ctx, tbl, &h.out)
	h.take()
	for h.c.Pending() > 0 && h.ids.err == nil && h.ok() > 0 {
	}
	if h.ids.err != nil || h.c.Pending() > 0 {
		t.Fatalf("%v, %d pending", h.ids.err, h.c.Pending())
	}
}

// Two pools split before the client's first table, so each counts as one PG: a write that waits in one holds up none of the other.
func TestAWriteThatWaitsHoldsUpNoOtherPool(t *testing.T) {
	tbl := stopped()
	other := cloneTable(rtable(2, 2)).Pools[0]
	other.ID = testPool + 1
	tbl.Pools = append(tbl.Pools, other)
	tbl.Pools[0].Split, tbl.Pools[1].Split = tbl.Epoch, tbl.Epoch
	h := newTClient(t, tbl)
	h.write(1, offIn(0), []byte("stuck"))
	f := testFile
	f.Pool = other.ID
	for i := range RequestWindow + 100 {
		if err := h.c.Write(&h.ctx, uint64(i+2), f, 0, []byte("x"), false, &h.out); err != nil {
			t.Fatal(err)
		}
		h.take()
		h.ok()
	}
	if n := len(h.done); n != RequestWindow+100 {
		t.Fatalf("%d of %d writes to another pool completed", n, RequestWindow+100)
	}
}

// Writes made before the client has a table are counted over their whole pool, so none is past the window of the PG the
// table then puts it in. That table divides those with no ID over its PGs, each in the order asked for.
func TestWritesBeforeTheFirstTableKeepTheWindowAndTheirOrder(t *testing.T) {
	for _, pgs := range []uint32{1, 4} {
		h := newTClient(t, Table{})
		h.ids = newIDRules(h.ctx.Pool, pgs)
		if err := h.c.Punch(&h.ctx, 1, testFile, 0, (RequestWindow+500)*core.ChunkSize, &h.out); err != nil {
			t.Fatal(err)
		}
		h.take()
		if len(h.c.writes) != RequestWindow+1 {
			t.Fatalf("%d IDs taken before a table, want %d", len(h.c.writes), RequestWindow+1)
		}
		h.c.SetTable(&h.ctx, rtable(pgs, 2), &h.out)
		h.take()
		last := make([]Update, pgs)
		for h.c.Pending() > 0 && h.ids.err == nil {
			us, as := h.updates()
			if len(as) == 0 {
				break
			}
			for i, u := range us {
				if l := &last[u.PG.PG.Index]; u.ID < l.ID || u.Chunk.Index < l.Chunk.Index {
					t.Fatalf("with %d PGs, the punch of chunk %d has ID %d, after that of chunk %d with %d", pgs, u.Chunk.Index, u.ID, l.Chunk.Index, l.ID)
				}
				last[u.PG.PG.Index] = u
				h.answer(as[i], Response{Kind: KindReply, Version: MakeVersion(1, 1)})
			}
		}
		if h.ids.err != nil || h.c.Pending() > 0 {
			t.Fatalf("with %d PGs: %v, %d pending", pgs, h.ids.err, h.c.Pending())
		}
	}
}

// A window of writes made before the client has a table leaves one to another PG with no ID. The table shows that no write of
// its PG is ahead of it, so it goes with that table, though no answer comes to any other.
func TestTheFirstTableSendsAWriteThatOnlyWaitedForOtherPGs(t *testing.T) {
	h := newTClient(t, Table{})
	for i := range RequestWindow + 1 {
		h.write(uint64(i), offIn(0), []byte("x"))
	}
	h.write(RequestWindow+1, offIn(1), []byte("other"))
	if h.c.waiting != 1 {
		t.Fatalf("%d writes wait for an ID before a table, want 1", h.c.waiting)
	}
	h.c.SetTable(&h.ctx, stopped(), &h.out)
	h.take()
	if us, _ := h.updates(); len(us) != 1 || us[0].PG.PG.Index != 1 || h.c.waiting != 0 {
		t.Fatalf("the table sent %d writes and left %d with no ID, want the one to the healthy PG and none", len(us), h.c.waiting)
	}
}

// A mount that knew a pool before it split takes a new session, whose client gets a table that no longer tells the count.
// It counts over the PGs the old client knew; a client that replaces none counts over the whole pool, and stalls.
func TestAClientKeepsWhatTheOneItReplacesKnewOfTheMadePGs(t *testing.T) {
	for _, inherit := range []bool{true, false} {
		tbl := stopped()
		h := newTClient(t, tbl)
		next := cloneTable(split(tbl))
		h.c.SetTable(&h.ctx, next, &h.out)
		old := h.c
		h.c = NewClient(ClientConfig{Session: 4, Incarnation: 1, IDBase: old.LastID()})
		if inherit {
			h.c.InheritMade(old)
		}
		for d := uint32(1); d <= 3; d++ {
			h.c.SetAddr(d, core.NodeID{Node: d - 1})
		}
		h.c.SetTable(&h.ctx, next, &h.out)
		h.take()
		if done, sent := besideStuck(h); (done == sent) != inherit {
			t.Errorf("inheriting %v, %d of %d writes to a healthy PG completed beside one that waits", inherit, done, sent)
		}
	}
}

// Dropped, a punch that waits holds its PG's window up no more: a write behind it takes an ID, and one of the token's own
// other chunks does not.
func TestADroppedPunchLetsTheWritesBehindItGo(t *testing.T) {
	h := newTClient(t, stopped())
	if err := h.c.Punch(&h.ctx, 1, testFile, offIn(0), core.BlockSize, &h.out); err != nil {
		t.Fatal(err)
	}
	h.take()
	for i := range RequestWindow {
		h.write(uint64(i+2), offIn(1), []byte("x"))
		h.ok()
	}
	if err := h.c.Punch(&h.ctx, 1, testFile, offIn(0), core.BlockSize, &h.out); err != nil {
		t.Fatal(err)
	}
	h.write(RequestWindow+2, offIn(0), []byte("behind"))
	next := h.c.next
	if h.c.waiting != 2 {
		t.Fatalf("%d writes wait for an ID, want the second punch and the write", h.c.waiting)
	}
	h.c.DropPunch(1)
	if h.c.waiting != 0 || len(h.c.writes) != 1 || h.c.next != next+1 {
		t.Fatalf("%d writes wait, %d have an ID, %d IDs taken, want 0, 1 and 1", h.c.waiting, len(h.c.writes), h.c.next-next)
	}
}

// What an event costs beside writes of other PGs: a punch of 100 GiB, and a write beside 2,000 stopped PGs, each with one
// write unsent and one behind it past the window, reach through the PGs' lists a few writes for each of their own.
func TestAnAnswerLooksOnlyAtItsOwnMadePG(t *testing.T) {
	const most = 8
	h := newTClient(t, rtable(1024, 2))
	const chunks = 25_600
	if err := h.c.Punch(&h.ctx, 1, testFile, 0, chunks*core.ChunkSize, &h.out); err != nil {
		t.Fatal(err)
	}
	h.take()
	for h.ok() > 0 {
	}
	if len(h.done) != chunks || h.c.looks > most*chunks {
		t.Errorf("%d of %d chunks punched, %d looks at writes, want at most %d a chunk", len(h.done), chunks, h.c.looks, most)
	}

	const stoppedPGs = 2000
	tbl := rtable(4096, 2)
	var stuck []uint64
	seen := map[uint32]bool{}
	for i := uint64(1); len(stuck) < stoppedPGs; i++ {
		pg := core.PGIndexOf(core.ChunkID{Volume: testFile.Volume, Inode: testFile.Inode, Index: uint32(i)}.Hash(), 4096)
		if !seen[pg] && pg != core.PGIndexOf(core.ChunkID{Volume: testFile.Volume, Inode: testFile.Inode}.Hash(), 4096) {
			seen[pg] = true
			stuck = append(stuck, i*core.ChunkSize)
			for j := range tbl.Pools[0].PGs[pg].Members {
				tbl.Pools[0].PGs[pg].Members[j].Mark = MarkDown
			}
		}
	}
	h = newTClient(t, tbl)
	data := make([]byte, 100)
	var ev core.Event
	each := func() {
		for i, off := range stuck {
			if err := h.c.Write(&h.ctx, uint64(i), testFile, off, data, false, &h.out); err != nil {
				t.Fatal(err)
			}
		}
		h.out.Reset()
	}
	each()
	op := func() { oneClientOp(h, false, data, &ev) }
	for range RequestWindow {
		op()
	}
	each()
	if h.c.waiting != stoppedPGs {
		t.Fatalf("%d writes wait for an ID, want %d", h.c.waiting, stoppedPGs)
	}
	before := h.c.looks
	if n := testing.AllocsPerRun(100, op); n != 0 {
		t.Errorf("%v allocations a write beside the stopped PGs", n)
	}
	if n := h.c.looks - before; n > 101*most {
		t.Errorf("101 writes beside the stopped PGs looked at %d writes, want at most %d each", n, most)
	}
}
