package chunkstore

import (
	"bytes"
	"cmp"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// dropRefusals drops every refusal the client would hear for request id.
func (c *rcluster) dropRefusals(id core.RequestID) {
	c.drop = func(_ int, a *core.Action) bool {
		var rp Response
		return a.Reply && DecodeResponse(a.Msg.Inline(), 0, &rp) == nil && rp.Kind == KindReply && rp.ID == id && rp.Status == StatusRefused
	}
}

// heldX checks that a client answered OK for X, written whole over the chunk's first 100 bytes, reads X back.
func (c *rcluster) heldX(id core.RequestID, ch core.ChunkID, xs []byte) error {
	if rp := c.reply(id); rp.Status != StatusOK {
		return fmt.Errorf("X answered %+v", rp)
	}
	if got := c.readNow(pg0, ch, 0, 100); !bytes.Equal(got, xs) {
		return fmt.Errorf("X acknowledged, read %q", got[:1])
	}
	return nil
}

// X is sent and at once sent again, and disk 3 refuses 1.1, which ends the interval: the resend,
// arriving while 1.1 is pending, waits for its outcome and is refused with it, the refusals lost.
// Interval 2's peering drops 1.1, and X sent once more is ordered afresh and read back. Answered
// OK with 1.1 at once (resendAtOnce, the epoch change model's ResendAtOnce), the client holds an
// acknowledgment of a version peering dropped.
func TestAResendWaitsForItsPendingVersion(t *testing.T) {
	t.Parallel()
	if err := resendWhilePending(t, false); err != nil {
		t.Fatal(err)
	}
	if err := resendWhilePending(t, true); err == nil {
		t.Fatal("answered at once, the resend passed")
	}
}

func resendWhilePending(t *testing.T, atOnce bool) error {
	c := newRCluster(t, rtable(4, 2))
	for _, r := range c.reps {
		r.plant.resendAtOnce = atOnce
	}
	ch := chunkIn(pg0, 4, 0)
	xs := bytes.Repeat([]byte{'x'}, 100)
	restore := c.refuse()
	id := c.write(pg0, ch, 0, xs)
	c.resend(id, pg0, ch, 0, xs)
	c.dropRefusals(id)
	c.settle()
	restore()
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, 2) }), true)
	c.settle()
	if _, ok := c.cl.replies[id]; !ok {
		c.resend(id, pg0, ch, 0, xs)
		c.settle()
	}
	return c.heldX(id, ch, xs)
}

// Disk 3 refuses X's 1.1, and interval 2's peering drops it. X sent again is ordered afresh as 2.1:
// the primary put no entry in its resend table for 1.1, which it never mapped. With the entry put
// once 1.1 is logged (writerAtLog, the epoch change model's KeepDroppedIds) the resend is answered
// OK with the dropped 1.1.
func TestAResendOfADroppedVersionIsOrderedAgain(t *testing.T) {
	t.Parallel()
	if err := resendDropped(t, false); err != nil {
		t.Fatal(err)
	}
	if err := resendDropped(t, true); err == nil {
		t.Fatal("with the dropped version's entry kept, the resend passed")
	}
}

func resendDropped(t *testing.T, atLog bool) error {
	c := newRCluster(t, rtable(4, 2))
	for _, r := range c.reps {
		r.st.plant.writerAtLog = atLog
	}
	ch := chunkIn(pg0, 4, 0)
	xs := bytes.Repeat([]byte{'x'}, 100)
	restore := c.refuse()
	id := c.write(pg0, ch, 0, xs)
	c.settle()
	if rp := c.reply(id); rp.Status != StatusRefused {
		return fmt.Errorf("1.1 answered %+v", rp)
	}
	restore()
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, 2) }), true)
	c.settle()
	c.resend(id, pg0, ch, 0, xs)
	c.settle()
	if rp := c.reply(id); rp.Version != MakeVersion(2, 1) {
		return fmt.Errorf("the resend answered %+v, want 2.1", rp)
	}
	return c.heldX(id, ch, xs)
}

// sendX sends write id, or a new one for 0, of data at the chunk's start, naming oldest as its
// session's oldest outstanding request ID, or the write's own for 0.
func (c *rcluster) sendX(id core.RequestID, ch core.ChunkID, data []byte, oldest core.RequestID) core.RequestID {
	delete(c.cl.replies, id)
	return c.update(c.pgFields(pg0), ch, 0, data, 0, func(u *Update) {
		if id != 0 {
			u.ID = id
		}
		u.Oldest = uint64(cmp.Or(oldest, u.ID))
	})
}

// X commits as 1.1 and its client hears it; W, naming W as its session's oldest outstanding
// request, commits as 1.2 and trims X. An attempt of X sent before its answer arrived then reaches
// the primary: it is at or below the session's watermark, so it is answered Stale and ordered
// nowhere, and a read sees W. With X's entry trimmed and no watermark (noWatermark, the epoch change
// model's NoWatermark) it is ordered again as 1.3: X, W, X.
func TestATrimmedWriteSentAgainIsStale(t *testing.T) {
	t.Parallel()
	if err := trimmedResend(t, false); err != nil {
		t.Fatal(err)
	}
	if err := trimmedResend(t, true); err == nil {
		t.Fatal("with no watermark, the late attempt passed")
	}
}

func trimmedResend(t *testing.T, noWatermark bool) error {
	c := newRCluster(t, rtable(4, 2))
	for _, r := range c.reps {
		r.st.plant.noWatermark = noWatermark
	}
	ch := chunkIn(pg0, 4, 0)
	xs, ws := bytes.Repeat([]byte{'x'}, 100), bytes.Repeat([]byte{'w'}, 100)
	x := c.sendX(0, ch, xs, 0)
	c.settle()
	w := c.sendX(0, ch, ws, 0)
	c.settle()
	if rx, rw := c.reply(x), c.reply(w); rx.Version != MakeVersion(1, 1) || rw.Version != MakeVersion(1, 2) {
		return fmt.Errorf("X answered %+v, W %+v", rx, rw)
	}
	c.sendX(x, ch, xs, x)
	c.settle()
	if rp := c.reply(x); rp.Status != StatusStale {
		return fmt.Errorf("the late attempt of X answered %+v, want stale", rp)
	}
	if got := c.readNow(pg0, ch, 0, 100); !bytes.Equal(got, ws) {
		return fmt.Errorf("read %q, want W", got[:1])
	}
	return nil
}

// X commits as 1.1 and its answer is lost; X sent again is answered 1.1 from the resend table. A
// disk that trims X once it maps 1.1 (trimOnAnswer, the epoch change model's TrimOnAnswer) answers
// the resend Stale, which leaves the client with no outcome for X.
func TestAWriteIsStaleOnlyOnceItsClientHeard(t *testing.T) {
	t.Parallel()
	if err := staleUnheard(t, false); err != nil {
		t.Fatal(err)
	}
	if err := staleUnheard(t, true); err == nil {
		t.Fatal("trimmed on its answer, the resend passed")
	}
}

func staleUnheard(t *testing.T, onAnswer bool) error {
	c := newRCluster(t, rtable(4, 2))
	for _, r := range c.reps {
		r.st.plant.trimOnAnswer = onAnswer
	}
	ch := chunkIn(pg0, 4, 0)
	xs := bytes.Repeat([]byte{'x'}, 100)
	lost := c.nextID + 1
	c.drop = func(_ int, a *core.Action) bool {
		var rp Response
		return a.Reply && DecodeResponse(a.Msg.Inline(), 0, &rp) == nil && rp.Kind == KindReply && rp.ID == lost && rp.Status == StatusOK
	}
	c.sendX(0, ch, xs, 0)
	c.settle()
	c.drop = nil
	c.sendX(lost, ch, xs, lost)
	c.settle()
	if rp := c.reply(lost); rp.Status != StatusOK || rp.Version != MakeVersion(1, 1) {
		return fmt.Errorf("X sent again answered %+v, never having heard 1.1", rp)
	}
	return nil
}

// X commits as 1.1 on every member and its answer is lost; interval 2 marks disk 1 down, so disk 2
// leads, and X sent to it is answered 1.1 from the entry disk 2 logged as a member.
func TestANewPrimaryAnswersAResendFromItsTable(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	xs := bytes.Repeat([]byte{'x'}, 100)
	x := c.sendX(0, ch, xs, 0)
	c.settle()
	c.publish(c.next(func(t *Table) { mark(t, pg0, 1, MarkDown) }), true)
	c.settle()
	c.sendX(x, ch, xs, x)
	c.settle()
	if rp := c.reply(x); rp.Status != StatusOK || rp.Version != MakeVersion(1, 1) {
		t.Fatalf("X sent to the new primary answered %+v, want 1.1", rp)
	}
}

// A session writes chunk B of the pool's one PG as requests 3 and 5, naming 4 as its oldest
// outstanding request with 5, so 3 is trimmed. The pool splits in two, B falling in half 1, and
// the session writes chunk A of half 0 naming 12 as its oldest. Its trim reaches the shared PG
// below and must leave a watermark there, so late attempts of 3 and 5 at half 1 are stale.
func TestASplitHalfsTrimKeepsItsSiblingsWritesStale(t *testing.T) {
	x := newIndex(t)
	a, b := chunkIn(core.PGID{Index: 0}, 2, 0), chunkIn(core.PGID{Index: 1}, 2, 0)
	whole := func(e disklog.Entry) disklog.Entry { e.Last = true; return e }
	apply(t, x, record(1, whole(disklog.WriterEntry(1, b, 1, 1, 7, 1, 3, 3))))
	apply(t, x, record(2, whole(disklog.WriterEntry(1, b, 2, 1, 7, 1, 5, 4))))
	apply(t, x, record(3, whole(disklog.WriterEntry(1, a, 1, 2, 7, 1, 12, 12))))
	for _, req := range []uint64{3, 5} {
		if v, stale := x.Resent(1, b, 2, 7, 1, req); !stale {
			t.Errorf("request %d at half 1: version %d, not stale", req, v)
		}
	}
}

// A client write of four records, its writer entry in the first, crashed at every disk action
// with no unflushed block landing, a seeded half of them, and all of them: after recovery, the
// resend table names its version only if the disk holds the version whole.
func TestAWriterEntryMapsOnlyWithItsWholeVersion(t *testing.T) {
	t.Parallel()
	ch := crashChunks[0]
	workload := func(h *harness) {
		h.writeReq(ch, 0, fill(core.ChunkSize-core.BlockSize, 1), Request{Pool: testPool, Request: 5, Oldest: 5, PGs: 1, Session: 7, Incarnation: 1})
		h.settle()
	}
	full := newHarness(t, crashConfig())
	workload(full)
	if v, _ := full.s.Index().Resent(testPool, ch, 1, 7, 1, 5); v == 0 {
		t.Fatal("the write left no entry")
	}
	torn := 0
	for k := 0; k <= full.executed; k++ {
		for landing := range 3 {
			h := newHarness(t, crashConfig())
			h.oracle = sim.NewOracle[writtenRecord](0, newStoreModel())
			h.crashAt = k
			func() {
				defer func() {
					if r := recover(); r != nil && r != errCrash {
						panic(r)
					}
				}()
				workload(h)
			}()
			switch landing {
			case 0:
				h.disk.Crash(func(int, core.LBA) bool { return false })
			case 1:
				h.disk.CrashRandom(core.NewRand(uint64(k)))
			default:
				h.disk.Crash(func(int, core.LBA) bool { return true })
			}
			h.crashAt = -1
			h.recoverStore(disklog.ModeOpen)
			c, _ := h.s.Index().Chunk(testPool, ch)
			if c.Version > c.Whole {
				torn++
			}
			if v, _ := h.s.Index().Resent(testPool, ch, 1, 7, 1, 5); v != 0 && c.Whole < v {
				t.Fatalf("crash at action %d, landing %d: the table names %#x, the disk holds %+v", k, landing, v, c)
			}
		}
	}
	if torn == 0 {
		t.Fatal("no crash tore the version")
	}
}

// A client write whose writer entry is durable and whose data item failed is answered with the
// failure and leaves no entry in the resend table.
func TestAFailedWriteLeavesNoResendEntry(t *testing.T) {
	t.Parallel()
	h := newHarness(t, testConfig())
	ci := h.s.chunkSlot(testPool, chunkC)
	oi := h.s.newOp(opWrite, Request{Pool: testPool, Chunk: chunkC, Request: 5, Oldest: 5, PGs: 1, Session: 7, Incarnation: 1})
	o := &h.s.ops[oi]
	v := MakeVersion(0, 1)
	o.chunk, o.version, o.left = ci, v, 1
	o.items = append(o.items, item{entry: disklog.WriterEntry(testPool, chunkC, v, 1, 7, 1, 5, 5), state: itemDurable},
		item{entry: disklog.WriteEntry(testPool, chunkC, v, 0, 1)})
	o.items[1].entry.Last = true
	h.s.chunks[ci].pending = append(h.s.chunks[ci].pending, oi)
	if h.s.itemFailed(&h.ctx, oi, 1, disklog.ErrNoSpace, &h.out) {
		h.s.mapResolved(&h.ctx, ci, &h.out)
	}
	h.take()
	if got, _ := h.s.Index().Resent(testPool, chunkC, 1, 7, 1, 5); got != 0 {
		t.Fatalf("the failed write's request names %#x", got)
	}
}

// A recovery write that fails after its resend entries are durable leaves none of them waiting.
func TestAFailedRecoveryWriteLeavesNoCopies(t *testing.T) {
	t.Parallel()
	h := newHarness(t, testConfig())
	ci := h.s.chunkSlot(testPool, chunkC)
	v := MakeVersion(1, 1)
	oi := h.s.newOp(opWrite, Request{Pool: testPool, Chunk: chunkC, Recover: true, PGs: 1})
	o := &h.s.ops[oi]
	o.chunk, o.version, o.left = ci, v, 1
	o.items = append(o.items, item{entry: disklog.ResendEntry(testPool, chunkC, v, 1, 7, 1, 5, v), state: itemDurable},
		item{entry: disklog.RecoveredEntry(testPool, chunkC, v, 1)})
	h.s.chunks[ci].pending = append(h.s.chunks[ci].pending, oi)
	if h.s.itemFailed(&h.ctx, oi, 1, disklog.ErrNoSpace, &h.out) {
		h.s.mapResolved(&h.ctx, ci, &h.out)
	}
	h.take()
	if n := len(h.s.ix.copies); n != 0 {
		t.Fatalf("the failed recovery write left %d copies", n)
	}
}

// A disk's resend table names a version only while the disk holds it: a client write's entry
// goes when a decision marker lists the chunk at a version below it, when the marker drops a
// recovery that brought the chunk, along with every version of an earlier interval, when a
// give-up drops the chunk, and when one reverts it, those above the version it keeps. A resend answered from the entry would acknowledge a version no disk
// may hold, so it must find none and be ordered again.
func TestAResendEntryGoesWithItsVersion(t *testing.T) {
	c := chunk(1)
	writer := func(v, req uint64) disklog.Entry {
		e := disklog.WriterEntry(1, c, v, 1, 7, 1, req, 1)
		e.Last = true
		return e
	}
	resent := func(x *Index, req uint64) uint64 {
		v, _ := x.Resent(1, c, 1, 7, 1, req)
		return v
	}
	t.Run("decision marker", func(t *testing.T) {
		x := newIndex(t)
		apply(t, x, record(1, disklog.PunchEntry(1, c, 1<<32|1, 0, 1), writer(1<<32|1, 3), disklog.PunchEntry(1, c, 1<<32|2, 0, 1), writer(1<<32|2, 4)))
		apply(t, x, record(2, disklog.MissingEntry(1, c, 1<<32|1, 2), disklog.DecisionEntry(1, 0, 1, 2)))
		if got := resent(x, 4); got != 0 {
			t.Fatalf("the dropped 1.2's request names %#x", got)
		}
		if got := resent(x, 3); got != 1<<32|1 {
			t.Fatalf("the kept 1.1's request names %#x", got)
		}
	})
	t.Run("dropped recovery", func(t *testing.T) {
		x := newIndex(t)
		apply(t, x, record(1, writer(1<<32|1, 3)))
		apply(t, x, record(2, disklog.MissingEntry(1, c, 1<<32|1, 2), disklog.DecisionEntry(1, 0, 1, 2)))
		apply(t, x, record(3, disklog.RecoveredEntry(1, c, 2<<32|1, 2)))
		apply(t, x, record(4, disklog.MissingEntry(1, c, 1<<32|1, 3), disklog.DecisionEntry(1, 0, 1, 3)))
		if got := resent(x, 3); got != 0 {
			t.Fatalf("1.1's request names %#x after its recovery was dropped", got)
		}
	})
	t.Run("give-up", func(t *testing.T) {
		x := newIndex(t)
		apply(t, x, record(1, writer(1<<32|1, 3)))
		apply(t, x, record(2, disklog.DroppedEntry(1, c, 0, 1)))
		if got := resent(x, 3); got != 0 {
			t.Fatalf("the dropped chunk's request names %#x", got)
		}
	})
	t.Run("give-up revert", func(t *testing.T) {
		x := newIndex(t)
		apply(t, x, record(1, writer(1<<32|1, 3), writer(1<<32|2, 4)))
		apply(t, x, record(2, disklog.MissingEntry(1, c, 1<<32|2, 1), disklog.DecisionEntry(1, 0, 1, 1)))
		apply(t, x, record(3, disklog.DroppedEntry(1, c, 1<<32|1, 1)))
		if got := resent(x, 4); got != 0 {
			t.Fatalf("the reverted-away 1.2's request names %#x", got)
		}
		if got := resent(x, 3); got != 1<<32|1 {
			t.Fatalf("the kept 1.1's request names %#x", got)
		}
	})
}

// A session the session table fences loses its entries and watermark, and a live one keeps its
// own, both on the live index and after a rebuild replays the writes: a fenced session's writes
// are refused before any lookup, so its table only takes room, and with no entry a retry would be
// ordered again.
func TestAFencedSessionLeavesTheResendTable(t *testing.T) {
	t.Parallel()
	h := newHarness(t, testConfig())
	h.s.SetSessions(SessionTable{Version: 1, Next: 10, Live: []uint64{7, 8}})
	for _, r := range []Request{{Request: 5, Oldest: 5}, {Request: 6, Oldest: 6}, {Session: 8, Request: 5, Oldest: 5}} {
		r.Session, r.Incarnation, r.PGs = cmp.Or(r.Session, 7), 1, 1
		h.sync(h.writeReq(chunkC, 0, []byte{byte(r.Session)}, r))
	}
	check := func(when string) {
		t.Helper()
		for _, req := range []uint64{5, 6} {
			if v, stale := h.s.Index().Resent(testPool, chunkC, 1, 7, 1, req); v != 0 || stale {
				t.Fatalf("%s: fenced session 7's request %d names %#x, stale %v", when, req, v, stale)
			}
		}
		if v, _ := h.s.Index().Resent(testPool, chunkC, 1, 8, 1, 5); v == 0 {
			t.Fatalf("%s: live session 8 lost its entry", when)
		}
	}
	if v, stale := h.s.Index().Resent(testPool, chunkC, 1, 7, 1, 5); v != 0 || !stale {
		t.Fatalf("session 7's trimmed request 5 names %#x, stale %v", v, stale)
	}
	h.s.SetSessions(SessionTable{Version: 2, Next: 10, Live: []uint64{8}})
	check("fenced")
	h.rebuild()
	check("rebuilt")
}

// Disk 2 is down while a session writes chunk A: X, whose answer it hears, Z, and then n more, each
// naming Z as the session's oldest outstanding request, which trims X. Disk 2 comes back and
// recovers A from disk 1, its write carrying the PG's watermarks and A's entries, the overwritten
// Z's included; then disk 1 goes down and disk 2 leads. X sent again to it is Stale and Z sent again
// is answered with its first version, with a few entries and with more than 16 blocks of recovery
// head hold. A recovery carrying no entry or watermark (recoveryForgetsIds, the epoch change model's
// RecoveryForgetsIds), or only the entries of the versions A's live map reads (recoveryLiveOnly,
// RecoveryLiveOnly), orders Z again.
func TestARecoveredMemberAnswersResendsFromItsCopy(t *testing.T) {
	t.Parallel()
	for _, n := range []int{3, 1500} {
		if err := recoveredResends(t, n, func(*plants) {}); err != nil {
			t.Fatalf("%d writes after Z: %v", n, err)
		}
	}
	for _, tc := range []struct {
		name  string
		plant func(*plants)
	}{
		{"no entries", func(p *plants) { p.recoveryForgetsIds = true }},
		{"the live map's own", func(p *plants) { p.recoveryLiveOnly = true }},
	} {
		if err := recoveredResends(t, 3, tc.plant); err == nil {
			t.Errorf("copying %s, the resends passed", tc.name)
		}
	}
}

func recoveredResends(t *testing.T, n int, plant func(*plants)) error {
	c := newRCluster(t, rtable(4, 2))
	for _, r := range c.reps {
		plant(&r.st.plant)
	}
	ch := chunkIn(pg0, 4, 0)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkDown) }), true)
	c.settle()
	x := c.sendX(0, ch, bytes.Repeat([]byte{'x'}, 100), 0)
	z := c.sendX(0, ch, bytes.Repeat([]byte{'z'}, 100), 0)
	c.settle()
	zv := c.reply(z).Version
	for i := range n {
		c.sendX(0, ch, bytes.Repeat([]byte{'a' + byte(i%20)}, 100), z)
		if i%50 == 49 {
			c.settle()
		}
	}
	c.settle()
	last := c.readNow(pg0, ch, 0, 100)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkUp) }), true)
	c.settle()
	if l := c.listed(1, ch); l.ListedIn != 0 {
		return fmt.Errorf("disk 2 still lists A: %+v", l)
	}
	c.publish(c.next(func(t *Table) { mark(t, pg0, 1, MarkDown) }), true)
	c.settle()
	c.sendX(x, ch, bytes.Repeat([]byte{'x'}, 100), x)
	c.sendX(z, ch, bytes.Repeat([]byte{'z'}, 100), z)
	c.settle()
	if rp := c.reply(x); rp.Status != StatusStale {
		return fmt.Errorf("X sent again answered %+v, want stale", rp)
	}
	if rp := c.reply(z); rp.Status != StatusOK || rp.Version != zv {
		return fmt.Errorf("Z sent again answered %+v, want %#x", rp, zv)
	}
	if got := c.readNow(pg0, ch, 0, 100); !bytes.Equal(got, last) {
		return fmt.Errorf("read %q, want %q", got[:1], last[:1])
	}
	return nil
}

// A recovery write in interval 2 copies session 7's watermark 4 and its entry for request 5 at
// 1.1. Once the recovered entry is applied the target answers request 5 with 1.1 and request 3 as
// stale, and it drops its own entry for request 9 at 1.3, an earlier interval's version the write
// does not leave on it, while keeping request 20's at 2.1, of the write's own interval. Copies whose
// recovered entry never came, as when the write tore, are dropped at the chunk's next recovery.
func TestARecoveryWriteReplacesTheTargetsEntriesForItsChunk(t *testing.T) {
	c := chunk(1)
	writer := func(v, req uint64) disklog.Entry {
		e := disklog.WriterEntry(1, c, v, 1, 7, 1, req, 1)
		e.Last = true
		return e
	}
	resent := func(x *Index, req uint64) (uint64, bool) { return x.Resent(1, c, 1, 7, 1, req) }
	copies := func(rv uint64) []disklog.Entry {
		return []disklog.Entry{disklog.ResendEntry(1, c, rv, 1, 7, 1, 0, 4), disklog.ResendEntry(1, c, rv, 1, 7, 1, 5, MakeVersion(1, 1))}
	}
	x := newIndex(t)
	apply(t, x, record(1, writer(MakeVersion(1, 3), 9), writer(MakeVersion(2, 1), 20)))
	apply(t, x, record(2, copies(MakeVersion(1, 2))...))
	apply(t, x, record(3, disklog.RecoveredEntry(1, c, MakeVersion(1, 2), 2)))
	for _, tc := range []struct {
		req     uint64
		version uint64
		stale   bool
	}{{5, MakeVersion(1, 1), false}, {3, 0, true}, {9, 0, false}, {20, MakeVersion(2, 1), false}} {
		if v, stale := resent(x, tc.req); v != tc.version || stale != tc.stale {
			t.Errorf("request %d names %#x, stale %v; want %#x, %v", tc.req, v, stale, tc.version, tc.stale)
		}
	}
	torn := newIndex(t)
	apply(t, torn, record(1, copies(MakeVersion(1, 2))...))
	apply(t, torn, record(2, disklog.RecoveredEntry(1, c, MakeVersion(1, 3), 2)))
	if v, stale := resent(torn, 5); v != 0 || stale {
		t.Errorf("a torn recovery's copy names %#x, stale %v", v, stale)
	}
}

// Chunk b's recovery at 1.2 tears after its resend entries; chunk a's recovery at the same
// version takes none of them, and b's drop, or the end of replay, forgets them.
func TestARecoveryTakesOnlyItsOwnChunksCopies(t *testing.T) {
	a, b := chunk(1), chunk(2)
	rv := MakeVersion(1, 2)
	torn := disklog.ResendEntry(1, b, rv, 1, 7, 1, 5, MakeVersion(1, 1))
	x := newIndex(t)
	apply(t, x, record(1, torn))
	apply(t, x, record(2, disklog.RecoveredEntry(1, a, rv, 2)))
	if v, stale := x.Resent(1, b, 1, 7, 1, 5); v != 0 || stale {
		t.Errorf("chunk b, never recovered, names %#x, stale %v", v, stale)
	}
	if len(x.copies) != 1 {
		t.Fatalf("chunk a's recovery left %d of b's copies, want 1", len(x.copies))
	}
	apply(t, x, record(3, disklog.DroppedEntry(1, b, 0, 2)))
	if len(x.copies) != 0 {
		t.Errorf("chunk b's drop left %d of its copies", len(x.copies))
	}
	apply(t, x, record(4, torn))
	x.EndReplay()
	if len(x.copies) != 0 {
		t.Errorf("the end of replay left %d torn copies", len(x.copies))
	}
}

// A member logs X as 2.1 and W as 2.2, W naming W as its session's oldest outstanding request, so X is trimmed;
// replay then holds both, interval 2 being its newest decision's, and decision 3 keeps 2.1 alone. A trim holds
// whatever happens to the version that carried it, so X stays stale throughout (seed 3 of TestConformResendSeeds).
func TestATrimHoldsWhenReplayHoldsOrDropsItsVersion(t *testing.T) {
	t.Parallel()
	h := newHarness(t, testConfig())
	c := chunk(2)
	h.sync(h.persist(0, 1, 2, nil))
	for i, req := range []uint64{5, 6} {
		buf, err := h.pool.Alloc(core.BlockSize)
		if err != nil {
			t.Fatal(err)
		}
		h.changed = true
		h.s.Write(&h.ctx, Request{Pool: testPool, ID: h.id(), Chunk: c, Len: core.BlockSize, Buf: buf, Version: MakeVersion(2, uint32(i+1)),
			Request: req, Oldest: req, PGs: 1, Session: 7, Incarnation: 1}, &h.out)
		h.take()
		h.settle()
	}
	stale := func(when string) {
		t.Helper()
		if v, ok := h.s.Index().Resent(testPool, c, 1, 7, 1, 5); !ok {
			t.Fatalf("%s: X names %#x, not stale", when, v)
		}
	}
	stale("logged")
	h.inv.Off(invReplay)
	restart(h)
	stale("replayed")
	h.sync(h.persist(0, 1, 3, nil))
	h.settleChunk(c, MakeVersion(2, 1))
	stale("2.2 dropped")
}

// A purger's entries and watermark in a PG are forgotten once a punch of a newer term of its
// shard is logged there in a later interval, on the live index and after a rebuild replays the punches: an older
// term's punches are fenced or never resent, so its records only take room, and a purger
// session is never fenced by the session table, which would forget them.
func TestANewerPurgerTermForgetsTheOlderTermsRecords(t *testing.T) {
	t.Parallel()
	h := newHarness(t, testConfig())
	h.s.SetSessions(SessionTable{Version: 1, Next: 10})
	h.sync(h.write(chunkC, 0, fill(3*core.BlockSize, 1), 0))
	purger := PurgerSession(7)
	punch := func(term uint64) {
		h.s.SeeIncarnation(purger, term)
		id := h.change(chunkC)
		h.send(id, change{c: chunkC, off: core.BlockSize, n: core.BlockSize})
		h.s.Punch(&h.ctx, Request{Pool: testPool, ID: id, Chunk: chunkC, Off: core.BlockSize, Len: core.BlockSize, Session: purger, Incarnation: term,
			Request: 5, Oldest: 5, PGs: 1, Interval: uint32(term)}, &h.out)
		h.take()
		h.sync(id)
	}
	punch(3)
	if v, _ := h.s.Index().Resent(testPool, chunkC, 1, purger, 3, 5); v == 0 {
		t.Fatal("term 3's punch left no entry")
	}
	punch(4)
	check := func(when string) {
		t.Helper()
		for _, req := range []uint64{4, 5} {
			if v, stale := h.s.Index().Resent(testPool, chunkC, 1, purger, 3, req); v != 0 || stale {
				t.Fatalf("%s: term 3's request %d names %#x, stale %v", when, req, v, stale)
			}
		}
		if v, _ := h.s.Index().Resent(testPool, chunkC, 1, purger, 4, 5); v == 0 {
			t.Fatalf("%s: term 4 lost its entry", when)
		}
	}
	check("live")
	h.rebuild()
	check("rebuilt")
}

// BenchmarkResendAfterWrites times a 4K client write's lookup in the resend table and the apply of
// its record, after the session wrote 1 GiB over and over in 128 KiB writes, its tree flushed every
// 64 MiB of them and merged as a disk's device loop merges it: the cost must not grow with the writes.
func BenchmarkResendAfterWrites(b *testing.B) {
	for _, before := range []int{0, 16_000, 96_000} {
		b.Run(fmt.Sprintf("writes=%d", before), func(b *testing.B) {
			x := NewIndex(slabTree(b, TreeConfig(lsm.Config{MaxPiece: 1 << 20})), 0, 0)
			s := &runStore{blobs: map[disklog.BlobRef][]byte{}, piece: 1 << 20}
			req := uint64(0)
			ev := record(0, disklog.Entry{}, disklog.Entry{})
			write := func(c core.ChunkID, first, count uint16) {
				req++
				if _, stale := x.Resent(1, c, 8, 7, 1, req); stale {
					b.Fatalf("request %d stale", req)
				}
				ev.LBA = core.LBA(64 * req)
				ev.Entries[0] = disklog.WriterEntry(1, c, req, 8, 7, 1, req, req)
				ev.Entries[1] = disklog.WriteEntry(1, c, req, first, count)
				ev.Entries[1].Last = true
				ev.Payloads[0], ev.Payloads[1] = disklog.PayloadOffset(ev.Entries, 0), disklog.PayloadOffset(ev.Entries, 1)
				x.must(x.Apply(ev))
			}
			const per = core.BlocksPerChunk / 32
			for i := range before {
				write(chunk(uint32(i/per%256)), uint16(i%per*32), 32)
				if req%512 == 0 {
					s.checkpoint(b, x.Tree())
					compactAll(b, x.Tree())
				}
			}
			b.Logf("%d runs", x.Tree().Runs())
			i := 0
			b.ReportAllocs()
			for b.Loop() {
				write(chunk(uint32(i%256)), uint16(i*7919%core.BlocksPerChunk), 1)
				i++
			}
		})
	}
}

// Disk 2 is down while session 1 writes chunk A: W, whose answer is lost, then Z, answered, both
// on disks 1 and 3. Disk 2 comes back (interval 3) and the client, already holding the table that
// then marks disk 1 down and makes disk 2 primary (interval 4), sends W again to disk 2, which
// parks it for that table. Session 1's lease ends and its fence reaches disk 1 alone, which drops
// the session's resend entries, before disk 1 copies A to disk 2. Disk 2 leads interval 4 with
// disk 3 and takes W: the copy named disk 1's session table, which disk 2 lacks, so it refuses W
// as fenced. Ordering it (fenceNotCarried, the epoch change model's FenceNotCarried), disk 2 finds
// no entry of W, and disk 3, unfenced too, accepts the new version: W, Z, W, losing the
// acknowledged Z.
func TestAResendParkedAcrossACopyFromAFencedSourceLandsOnce(t *testing.T) {
	t.Parallel()
	if err := parkedAcrossFence(t, false); err != nil {
		t.Fatal(err)
	}
	if err := parkedAcrossFence(t, true); err == nil {
		t.Fatal("with the source's fence not carried, W landed once")
	}
}

func parkedAcrossFence(t *testing.T, notCarried bool) error {
	c := newRCluster(t, rtable(4, 2))
	for _, r := range c.reps {
		r.st.plant.fenceNotCarried = notCarried
	}
	ch := chunkIn(pg0, 4, 0)
	ws, zs := bytes.Repeat([]byte{'w'}, 100), bytes.Repeat([]byte{'z'}, 100)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkDown) }), true)
	c.settle()
	w := c.sendX(0, ch, ws, 0)
	c.drop = func(_ int, a *core.Action) bool {
		var rp Response
		return a.Reply && DecodeResponse(a.Msg.Inline(), 0, &rp) == nil && rp.Kind == KindReply && rp.ID == w
	}
	c.settle()
	c.drop = nil
	z := c.sendX(0, ch, zs, w)
	c.settle()
	if rp := c.reply(z); rp.Status != StatusOK {
		return fmt.Errorf("Z answered %+v", rp)
	}
	c.hand(c.next(func(t *Table) { mark(t, pg0, 2, MarkUp) }), 0, 1, 2)
	c.setSessions(SessionTable{Version: 1, Next: 2}, 0)
	c.untilActive()
	c.hand(c.next(func(t *Table) { mark(t, pg0, 1, MarkDown) }))
	c.sendX(w, ch, ws, w)
	c.settle()
	if l := c.listed(1, ch); l.ListedIn != 0 {
		return fmt.Errorf("disk 2 still lists A: %+v", l)
	}
	c.publish(c.table, true)
	c.settle()
	if rp, ok := c.cl.replies[w]; ok && rp.Status == StatusOK && intervalOf(rp.Version) == 4 {
		return fmt.Errorf("W sent again was ordered again as %#x", rp.Version)
	}
	if got := c.readNow(pg0, ch, 0, 100); !bytes.Equal(got, zs) {
		return fmt.Errorf("read %q after the acknowledged Z", got[:1])
	}
	return nil
}

// Disk 2 is down while session 1's W, whose answer is lost, lands on disks 1 and 3. Disk 2 comes
// back (interval 3) listing chunk A, and Z, naming W as the session's oldest outstanding request,
// punches the whole chunk before the recovery copies it, landing on disk 2 under writeOnLister as the
// hold on its list stops it otherwise: the gated copy disk 1 sends disk 2 carries no block and no
// hole. Disk 1 is marked down (interval 4) and W sent again reaches disk 2, primary
// with disk 3: it must not be ordered again, losing the acknowledged Z.
func TestAResendAfterACopyItsIntervalCoveredLandsOnce(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	ws := bytes.Repeat([]byte{'w'}, 100)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkDown) }), true)
	c.settle()
	w := c.sendX(0, ch, ws, 0)
	c.drop = func(_ int, a *core.Action) bool {
		var rp Response
		return a.Reply && DecodeResponse(a.Msg.Inline(), 0, &rp) == nil && rp.Kind == KindReply && rp.ID == w
	}
	c.settle()
	c.drop = nil
	c.reps[0].plant.noRecovery = true
	plantAll(c, func(p *replicaPlants) { p.writeOnLister = true })
	c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkUp) }), true)
	z := c.update(c.pgFields(pg0), ch, 0, nil, core.ChunkSize, func(u *Update) { u.Oldest = uint64(w) })
	c.until(z)
	c.reps[0].plant.noRecovery = false
	c.runFor(RetryAfter / 2)
	c.settle()
	if rp := c.reply(z); rp.Status != StatusOK || intervalOf(rp.Version) != 3 {
		t.Fatalf("Z answered %+v", rp)
	}
	if l := c.listed(1, ch); l.ListedIn != 0 {
		t.Fatalf("disk 2 still lists A: %+v", l)
	}
	c.publish(c.next(func(t *Table) { mark(t, pg0, 1, MarkDown) }), true)
	c.sendX(w, ch, ws, w)
	c.settle()
	if rp, ok := c.cl.replies[w]; ok && rp.Status == StatusOK && intervalOf(rp.Version) == 4 {
		t.Fatalf("W sent again was ordered again as %#x", rp.Version)
	}
	if got := c.readNow(pg0, ch, 0, 100); !bytes.Equal(got, make([]byte, 100)) {
		t.Fatalf("read %q after the acknowledged Z", got[:1])
	}
}

// A primary whose session floor is above its table, as a corrupt copy's head leaves it, refuses a
// client write and asks for a session table. An answer to an ask from before the floor rose leaves
// the floor; the answer to the ask since, still older, shows no such table was committed, and the
// floor drops to it.
func TestASessionFloorAFetchAnswersBelowIsDropped(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.reps[0].st.sessionFloor = fenceFloor{version: 9}
	w := c.update(c.pgFields(pg0), ch, 0, []byte{1}, 0, nil)
	c.settle()
	if rp := c.reply(w); rp.Status == StatusOK || c.sessionAsks[0] == 0 {
		t.Fatalf("a write below the session floor answered %+v, asks %d", rp, c.sessionAsks[0])
	}
	t1 := SessionTable{Version: 1, Next: 2, Live: []uint64{1}}
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		r.SetSessions(ctx, t1, c.sessionAsks[0]-1, out)
	})
	w = c.update(c.pgFields(pg0), ch, 0, []byte{2}, 0, nil)
	c.settle()
	if rp := c.reply(w); rp.Status == StatusOK {
		t.Fatalf("after an answer to an ask from before the floor rose, a write answered %+v", rp)
	}
	c.setSessions(t1, 0)
	w = c.update(c.pgFields(pg0), ch, 0, []byte{3}, 0, nil)
	c.settle()
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("after the ask since the floor rose was answered, a write answered %+v", rp)
	}
}

// A disk reopened in a running node has lost the session floor it copied under, and the node's
// newest table may be older than it, so the node hands it none (node.Opened) and it asks for one
// as it opens: disk 2 copies A from disk 1, which holds the fence, then crashes and reopens while
// its node has not had the fence's table yet. A push of the table from before the fence, sent
// before it committed and delivered only now, is newer than its node's, so the node hands it on;
// the store takes only the answer to its ask. Its new holder serves the read once disk 3 grants it
// a lease.
func TestAReopenedStoreFetchesTheTableItCopiedUnder(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	ws, zs := bytes.Repeat([]byte{'w'}, 100), bytes.Repeat([]byte{'z'}, 100)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkDown) }), true)
	c.settle()
	w := c.sendX(0, ch, ws, 0)
	c.drop = func(_ int, a *core.Action) bool {
		var rp Response
		return a.Reply && DecodeResponse(a.Msg.Inline(), 0, &rp) == nil && rp.Kind == KindReply && rp.ID == w
	}
	c.settle()
	c.drop = nil
	z := c.sendX(0, ch, zs, w)
	c.settle()
	if rp := c.reply(z); rp.Status != StatusOK {
		t.Fatalf("Z answered %+v", rp)
	}
	fenced := SessionTable{Version: 1, Next: 2}
	c.setSessions(fenced, 0)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkUp) }), true)
	c.settle()
	if l := c.listed(1, ch); l.ListedIn != 0 {
		t.Fatalf("disk 2 still lists A: %+v", l)
	}
	c.sessions = SessionTable{}
	c.s.CrashRandom(1)
	c.s.Restart(1)
	for !c.s.Node(1).Up() && c.step() {
	}
	if c.sessionAsks[1] == 0 {
		t.Fatal("the reopened disk asked for no session table")
	}
	c.call(1, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		r.SetSessions(ctx, SessionTable{Next: 2, Live: []uint64{1}}, 0, out)
	})
	c.publish(c.next(func(t *Table) { mark(t, pg0, 1, MarkDown) }), true)
	c.sendX(w, ch, ws, w)
	c.settle()
	c.setSessions(fenced, 1)
	c.settle()
	if rp, ok := c.cl.replies[w]; ok && rp.Status == StatusOK && intervalOf(rp.Version) >= 4 {
		t.Fatalf("W sent again was ordered again as %#x", rp.Version)
	}
	c.runFor(lease.DefaultConfig.Lease + 500_000)
	if got := c.readNow(pg0, ch, 0, 100); !bytes.Equal(got, zs) {
		t.Fatalf("read %q after the acknowledged Z", got[:1])
	}
}

// A recovered entry clears a listing no later than its interval and keeps a later peering's: a restart's replay
// maps a primary's gated own copy after the PG left it (the epoch change model's RecoverReplay).
func TestARecoveredEntryKeepsALaterPeeringsListing(t *testing.T) {
	c := chunk(1)
	for _, planted := range []bool{false, true} {
		x := newIndex(t)
		if planted {
			x.plant = &plants{recoveredClearsLater: true}
		}
		apply(t, x, record(1, disklog.MissingEntry(1, c, MakeVersion(1, 1), 3), disklog.DecisionEntry(1, 0, 1, 3)))
		apply(t, x, record(2, disklog.RecoveredEntry(1, c, MakeVersion(1, 1), 2)))
		if ch, _ := x.Chunk(1, c); (ch.Listed == MakeVersion(1, 1)) == planted {
			t.Errorf("planted %v: listed %#x after a recovery of interval 2 under interval 3's listing", planted, ch.Listed)
		}
	}
}
