package meta

import (
	"bytes"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// floors is an owner whose server answers in got, by token, with nothing settled until settle.
type floors struct {
	*owner
	got  map[uint64]error
	kvs  map[uint64][]byte
	from uint64
}

func newFloors(t *testing.T, p floorPlants) *floors {
	f := &floors{owner: newOwner(t, regPlants{}), got: map[uint64]error{}, kvs: map[uint64][]byte{}}
	f.sv.fplant = p
	f.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 4, Live: []uint64{1, 2, 3}, Incs: []uint64{1, 1, 1}})
	f.from = f.sv.next
	return f
}

func (f *floors) take(acts []core.Action) {
	pool := f.c.n[f.l].pool
	for i := range acts {
		var a Answer
		var ra ReadAnswer
		if DecodeAnswer(pool, &acts[i].Msg, &a) == nil {
			f.got[a.Token] = a.Err
		} else if DecodeReadAnswer(pool, &acts[i].Msg, &ra) == nil {
			f.got[ra.Token] = ra.Err
			if len(ra.KVs) > 0 {
				f.kvs[ra.Token] = bytes.Clone(ra.KVs[0].Value)
			}
		}
	}
}

// on runs g and the server's Free on the leader.
func (f *floors) on(g func(ctx *core.Context, out *Output) []core.Action) {
	f.c.call(f.l, func(ctx *core.Context, out *Output) {
		acts := g(ctx, out)
		f.take(f.sv.Free(ctx, f.c.n[f.l].s, out, acts))
	})
}

// settle commits what the leader proposed and replies the answers, until nothing is left.
func (f *floors) settle() {
	for {
		f.c.settle()
		to := f.sv.next
		f.on(func(ctx *core.Context, _ *Output) (acts []core.Action) {
			for ; f.from < to; f.from++ {
				if a, ok := f.c.n[f.l].answers[ServerToken|(f.from+1)]; ok {
					acts = f.sv.Reply(ctx, []Answer{a}, acts)
				}
			}
			return acts
		})
		if f.sv.next == to {
			return
		}
	}
}

func (f *floors) hand(t chunkstore.SessionTable) {
	f.on(func(*core.Context, *Output) []core.Action {
		f.sv.SetSessions(&t, f.sv.FetchSessions())
		return nil
	})
}

var floorCell = mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: regFile, Tag: InodeXattr, Name: []byte("cell")})

// put sends, under token, from's write of value to the one cell the test's sessions share.
func (f *floors) put(token uint64, from Sender, value string) {
	ev := f.msg(func(pool core.BufPool, m *core.Msg) error {
		return EncodeTxn(pool, f.c.n[f.l].s.group, token, &Txn{Ops: []Op{Put(floorCell, []byte(value))}, From: from}, m)
	})
	f.on(func(ctx *core.Context, out *Output) []core.Action {
		return f.sv.Serve(ctx, &ev, f.c.n[f.l].s, out, nil)
	})
}

func (f *floors) read(token, floor uint64) {
	ev := f.msg(func(pool core.BufPool, m *core.Msg) error {
		return EncodeRead(pool, f.c.n[f.l].s.group, token, &Read{Start: floorCell, End: append(bytes.Clone(floorCell), 0), Limit: 1, Floor: floor}, m)
	})
	f.on(func(ctx *core.Context, _ *Output) []core.Action {
		return f.sv.ServeRead(ctx, &ev, f.c.n[f.l].s, nil)
	})
}

func (f *floors) cell() string {
	var r ScanResult
	if err := f.c.n[f.l].s.Scan(floorCell, append(bytes.Clone(floorCell), 0), 1, &r); err != nil {
		f.t.Fatal(err)
	}
	if len(r.KVs) == 0 {
		return ""
	}
	return string(r.KVs[0].Value)
}

func (f *floors) elect(p floorPlants) {
	f.failover(regPlants{})
	f.sv.fplant, f.from = p, 0
	f.on(func(*core.Context, *Output) []core.Action { return nil })
}

func from(session, inc, floor uint64) Sender {
	return Sender{Mount: true, Session: session, Inc: inc, Floor: floor}
}

// fenced is the table once session 1 is fenced, and restarted once its daemon's second start is listed.
var (
	fenced    = chunkstore.SessionTable{Version: 2, Acked: 2, Next: 4, Live: []uint64{2, 3}, Incs: []uint64{1, 1}}
	restarted = chunkstore.SessionTable{Version: 2, Acked: 2, Next: 4, Live: []uint64{1, 2, 3}, Incs: []uint64{2, 1, 1}}
)

// lateTxn has session 2 write under a floor past session 1's end, and session 1's write arrive
// after: it reports the cell and what session 1 was answered.
func lateTxn(t *testing.T, p floorPlants, end chunkstore.SessionTable) (string, error) {
	f := newFloors(t, p)
	f.hand(end)
	f.put(20, from(2, 1, 2), "next")
	f.put(10, from(1, 1, 1), "late")
	f.settle()
	if err := f.got[20]; err != nil {
		t.Fatalf("session 2's write was answered %v", err)
	}
	return f.cell(), f.got[10]
}

// A write a session sent before its fence, or a daemon before its next start, changes nothing once
// the next session wrote, and is refused as fenced.
func TestAFencedSessionsTxnIsRefusedAtTheLeader(t *testing.T) {
	for _, end := range []chunkstore.SessionTable{fenced, restarted} {
		if v, err := lateTxn(t, floorPlants{}, end); v != "next" || err != ErrFenced {
			t.Errorf("the cell holds %q, and the late write was answered %v", v, err)
		}
		if v, _ := lateTxn(t, floorPlants{notRefused: true}, end); v == "next" {
			t.Error("a leader that refuses nobody kept the next session's write")
		}
	}
}

// behindTable has a leader that has not heard of session 1's fence serve session 2's write, whose
// floor names it, then session 1's, and hear of the fence after.
func behindTable(t *testing.T, p floorPlants) string {
	f := newFloors(t, p)
	f.put(20, from(2, 1, 2), "next")
	f.settle()
	f.put(10, from(1, 1, 1), "late")
	f.settle()
	f.hand(fenced)
	f.settle()
	if err, ok := f.got[20]; !ok || err != nil {
		t.Fatalf("session 2's write was answered %v, %v", err, ok)
	}
	return f.cell()
}

// A leader whose session table is older than a write's floor holds the write until a newer table
// comes, so none of the sessions that table shows fenced writes after it.
func TestALeaderBehindATxnsFloorHoldsIt(t *testing.T) {
	if v := behindTable(t, floorPlants{}); v != "next" {
		t.Errorf("the cell holds %q", v)
	}
	if v := behindTable(t, floorPlants{skipped: true}); v == "next" {
		t.Error("a leader that skips the floor kept the next session's write")
	}
}

// laterLeader has session 2 write at a leader that knows of session 1's fence, and session 1's write
// reach the next leader, which has not heard of it.
func laterLeader(t *testing.T, p floorPlants) string {
	f := newFloors(t, p)
	f.hand(fenced)
	f.put(20, from(2, 1, 2), "next")
	f.settle()
	f.elect(p)
	f.settle()
	f.hand(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 4, Live: []uint64{1, 2, 3}, Incs: []uint64{1, 1, 1}})
	f.put(10, from(1, 1, 1), "late")
	f.settle()
	f.hand(fenced)
	f.settle()
	return f.cell()
}

// A leader elected after a write that named a fence takes no write of the fenced session, though
// its own session table does not show the fence yet: the group's log does.
func TestTheNextLeaderKnowsTheFloorOfTheLast(t *testing.T) {
	if v := laterLeader(t, floorPlants{}); v != "next" {
		t.Errorf("the cell holds %q", v)
	}
	if v := laterLeader(t, floorPlants{notLogged: true}); v == "next" {
		t.Error("a group that logs no floor kept the next session's write")
	}
}

// slowEntry has session 1's write proposed and not yet committed as the leader hears of its fence,
// and session 2 read: it reports whether what session 2 was told is what the cell holds.
func slowEntry(t *testing.T, p floorPlants) bool {
	f := newFloors(t, p)
	f.put(10, from(1, 1, 1), "late")
	f.hand(fenced)
	f.read(20, 2)
	f.settle()
	if err, ok := f.got[20]; !ok || err != nil {
		t.Fatalf("session 2's read was answered %v, %v", err, ok)
	}
	return string(f.kvs[20]) == f.cell()
}

// What a leader proposed for a session before it heard of the fence applies before the leader
// answers the first read that names the fence, so nothing changes under the reader after.
func TestAReadPastAFenceSeesWhatTheLeaderTookBefore(t *testing.T) {
	if !slowEntry(t, floorPlants{}) {
		t.Error("the fenced session's write applied after a read past its fence was answered")
	}
	if slowEntry(t, floorPlants{readUnsettled: true}) {
		t.Error("a leader that answers before the floor applied told the reader what the cell holds")
	}
}

// One entry of the log raises the floor for every message that asked while the last was on its way,
// and none is written while the floor stands.
func TestRaisesOfTheFloorThatComeTogetherMakeOneEntry(t *testing.T) {
	f := newFloors(t, floorPlants{})
	f.hand(chunkstore.SessionTable{Version: 9, Acked: 9, Next: 4, Live: []uint64{2, 3}, Incs: []uint64{1, 1}})
	from2 := f.sv.next
	for i := range uint64(8) {
		f.read(20+i, 2+i)
	}
	f.settle()
	if n := f.sv.next - from2; n != 1 {
		t.Errorf("8 reads with floors 2 to 9 made %d entries, want 1", n)
	}
	for i := range uint64(8) {
		f.read(40+i, 2+i)
		if err, ok := f.got[40+i]; !ok || err != nil {
			t.Fatalf("a read at the group's floor was answered %v, %v", err, ok)
		}
	}
	if n := f.sv.next - from2; n != 1 {
		t.Errorf("reads at the group's floor made %d entries more", n-1)
	}
}

// A leader that waits for a session table newer than the control plane's own says so, with the
// version it wants and since when, and asks again meanwhile.
func TestALeaderThatWaitsForASessionTableShowsIt(t *testing.T) {
	f := newFloors(t, floorPlants{})
	f.read(20, 7)
	at := f.c.now
	asks := map[uint64]bool{}
	for range 5 {
		asks[f.sv.FetchSessions()] = true
		f.hand(fenced)
		f.later(ReclaimGap)
	}
	if b := f.sv.Behind(nil); len(b) != 1 || b[0] != (Behind{Group: f.c.n[f.l].s.group, Want: 7, Since: at}) {
		t.Errorf("the leader shows %+v, want version 7 since %d", b, at)
	}
	if len(asks) < 3 {
		t.Errorf("the leader asked for a table %d times", len(asks))
	}
	f.hand(chunkstore.SessionTable{Version: 7, Acked: 7, Next: 4, Live: []uint64{2, 3}, Incs: []uint64{1, 1}})
	f.settle()
	if err, ok := f.got[20]; !ok || err != nil || len(f.sv.Behind(nil)) != 0 {
		t.Errorf("once the table came the read was answered %v, %v, and the leader shows %+v", err, ok, f.sv.Behind(nil))
	}
}

// A leader with no room to hold more messages has the sender try again, and one that no longer
// leads sends those it held to the next.
func TestMessagesALeaderHoldsAreAnsweredInTheEnd(t *testing.T) {
	f := newFloors(t, floorPlants{})
	f.sv.Held = 2
	for i := range uint64(3) {
		f.read(20+i, 7)
	}
	if err := f.got[22]; err != ErrBehind {
		t.Errorf("a read past the room to hold was answered %v", err)
	}
	old := f.l
	f.c.cut[old] = true
	f.c.elect()
	f.c.cut[old] = false
	f.c.heartbeat()
	f.on(func(*core.Context, *Output) []core.Action { return nil })
	for _, token := range []uint64{20, 21} {
		if _, ok := f.got[token].(NotLeader); !ok {
			t.Errorf("a read held by a leader that lost its term was answered %v", f.got[token])
		}
	}
}

// A group loaded from an export of one whose floor is above every session table there is serves its
// clients: the load leaves the floor out. Loaded with it, the group would hold them for good.
func TestAGroupLoadedFromAnExportServesUnderAnOlderTable(t *testing.T) {
	f := newFloors(t, floorPlants{})
	f.hand(chunkstore.SessionTable{Version: 9, Acked: 9, Next: 4, Live: []uint64{2, 3}, Incs: []uint64{1, 1}})
	f.put(20, from(2, 1, 9), "kept")
	f.settle()
	var export ScanResult
	if err := f.c.n[f.l].s.Scan([]byte{SpaceVolume}, nil, 256, &export); err != nil {
		t.Fatal(err)
	}
	for _, all := range []bool{false, true} {
		g := newFloors(t, floorPlants{})
		for i, kv := range export.KVs {
			if all || !IsGroupKey(kv.Key) {
				g.c.loadStep(g.l, Txn{Ops: []Op{Put(bytes.Clone(kv.Key), bytes.Clone(kv.Value))}}, uint64(100+i))
			}
		}
		g.elect(floorPlants{})
		g.settle()
		g.hand(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 4, Live: []uint64{1, 2, 3}, Incs: []uint64{1, 1, 1}})
		if g.cell() != "kept" {
			t.Fatalf("the loaded group's cell holds %q", g.cell())
		}
		g.put(30, from(1, 1, 1), "new")
		g.settle()
		if served := g.cell() == "new"; served == all {
			t.Errorf("with the export's floor loaded %v, the group served its client: %v", all, served)
		}
	}
}

// Routers send a new leader what they held through its election, before its first entry commits. No
// table is behind, so it takes 1,024 of them: one refused waits a second in its router.
func TestANewLeaderHoldsABurstUntilItsFirstEntryCommits(t *testing.T) {
	f := newFloors(t, floorPlants{})
	f.c.cut[f.l] = true
	f.c.renewLeases()
	f.c.drop = func(envelope) bool { return f.c.leader() >= 0 }
	f.l, f.sv = f.c.elect(), NewServer()
	f.hand(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 4, Live: []uint64{1, 2, 3}, Incs: []uint64{1, 1, 1}})
	if f.c.n[f.l].s.raft.TermCommitted() {
		t.Fatal("the new leader's entry committed")
	}
	from1 := f.sv.next
	const sent = ServerHeld + 1
	for i := range uint64(sent) {
		f.put(100+i, from(2, 1, 1), string(bytes.Repeat([]byte("v"), 300)))
	}
	for i := range uint64(sent) {
		if err, answered := f.got[100+i], i == ServerHeld; (err == ErrBehind) != answered {
			t.Fatalf("Txn %d of %d was answered %v", i+1, sent, err)
		}
	}
	f.c.drop, f.from = nil, from1
	f.c.heartbeat()
	f.settle()
	for i := range uint64(ServerHeld) {
		if err, ok := f.got[100+i]; !ok || err != nil {
			t.Fatalf("Txn %d was answered %v, %v once the leader's entry committed", i+1, err, ok)
		}
	}
	if f.sv.heldBytes != 0 {
		t.Errorf("the leader holds %d bytes with nothing held", f.sv.heldBytes)
	}
}

// Large Txns fill the room for held messages by their bytes, long before there are 1,024 of them.
func TestAFewLargeTxnsFillTheRoomForHeldMessages(t *testing.T) {
	f := newFloors(t, floorPlants{})
	f.hand(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 4, Live: []uint64{1, 2, 3}, Incs: []uint64{1, 1, 1}})
	const size, sent = 32 * 1000, 200
	txn := Txn{From: from(2, 1, 9)}
	for i := range uint64(size / 1000) {
		txn.Ops = append(txn.Ops, Put(attr(1, 2, i+1), []byte(strings.Repeat("v", 1000))))
	}
	for i := range uint64(sent) {
		ev := f.msg(func(pool core.BufPool, m *core.Msg) error { return EncodeTxn(pool, f.c.n[f.l].s.group, 100+i, &txn, m) })
		f.on(func(ctx *core.Context, out *Output) []core.Action {
			return f.sv.Serve(ctx, &ev, f.c.n[f.l].s, out, nil)
		})
	}
	held, refused := len(f.sv.behind), 0
	for i := range uint64(sent) {
		if f.got[100+i] == ErrBehind {
			refused++
		}
	}
	if held == 0 || held+refused != sent || held*size > 4<<20 {
		t.Errorf("of %d Txns of %d bytes the leader holds %d and refused %d", sent, size, held, refused)
	}
}
