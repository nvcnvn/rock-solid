package meta

import (
	"cmp"
	"fmt"
	"math"
	"runtime"
	"runtime/debug"
	"slices"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/testenv"
)

// owner is a three-replica group's leader serving the open registry, as a host drives its Server.
type owner struct {
	t    *testing.T
	c    *group
	l    int
	sv   *Server
	fs   FS
	sent []core.Action
	// mark is what its mounts answer a drain with, and drain the drain they name, the last if 0.
	mark, drain uint64
	// term is the term the end of a re-registration names, the leader's if 0.
	term uint64
	// file is what the file has, and conform keeps the steps scripts/conform.sh checks, nil for none.
	file    Attr
	conform *purgeTrace
	// inc is the start its mounts name.
	inc uint64
}

const regFile = 5

var regAttr = Attr{Mode: ModeFile | 0o644, Nlink: 1, Size: 10, AllocEnd: 1}

func newOwner(t *testing.T, p regPlants) *owner { return newOwnerOf(t, p, regAttr, nil) }

// newOwnerOf is newOwner whose file is created as file, its steps kept in f.
func newOwnerOf(t *testing.T, p regPlants, file Attr, f *purgeTrace) *owner {
	o := &owner{t: t, c: newGroup(t, 3, false), fs: FS{Volume: 1}, file: file, conform: f}
	if f != nil {
		f.now = func() core.Tick { return o.c.now }
	}
	for i, n := range o.c.n {
		n.s.SetTrace(f.on(uint32(i)))
	}
	o.c.renewLeases()
	o.l = o.c.elect()
	o.serveNew(p)
	o.c.heartbeat()
	if err := o.fs.Root(&Attr{Mode: ModeDir | 0o755, Nlink: 2}); err != nil {
		t.Fatal(err)
	}
	o.c.txn(o.l, Txn{Ops: append(o.fs.Txn.Ops, putRecord(1, 1))}, 1)
	a := o.file
	if err := o.fs.Create(RootInode, RootInode, []byte("f"), regFile, &a, nil, 1); err != nil {
		t.Fatal(err)
	}
	o.c.txn(o.l, o.fs.Txn, 2)
	o.c.settle()
	if ans := o.c.answer(o.l, 2); ans.Err != nil || ans.Result.FailedCheck >= 0 || !o.has(&Key{Space: SpaceFS, Volume: 1, Inode: regFile, Tag: InodeAttr}) {
		t.Fatalf("the create was answered %+v", ans)
	}
	o.table(chunkstore.SessionTable{Next: 1})
	return o
}

// failover cuts the leader off and elects another, whose server starts empty.
func (o *owner) failover(p regPlants) {
	o.c.cut[o.l] = true
	o.c.renewLeases()
	o.l = o.c.elect()
	o.serveNew(p)
	o.c.heartbeat()
}

// serveNew starts the leader's server.
func (o *owner) serveNew(p regPlants) {
	o.sv = NewServer()
	o.sv.reg.plant = p
	o.sv.SetTrace(o.conform.on(uint32(o.l)))
}

func (o *owner) attrKey(inode uint64) []byte {
	return mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: inode, Tag: InodeAttr})
}

func (o *owner) has(k *Key) bool {
	var r ScanResult
	key := mustKey(k)
	if err := o.c.n[o.l].s.Scan(key, append(key, 0), 1, &r); err != nil {
		o.t.Fatal(err)
	}
	return len(r.KVs) == 1
}

// freed reports whether the file is off the orphan list with its keys gone and its purge entry made.
func (o *owner) freed() bool {
	gone := !o.has(&Key{Space: SpaceFS, Volume: 1, Inode: regFile, Tag: InodeAttr}) &&
		!o.has(&Key{Space: SpaceFS, Volume: 1, Inode: regFile >> SeqBits << SeqBits, Tag: SlotOrphan, ID: regFile})
	if gone != o.has(&Key{Space: SpaceFS, Volume: 1, Inode: regFile >> SeqBits << SeqBits, Tag: SlotPurge, ID: regFile}) {
		o.t.Fatal("the file's keys and its purge entry disagree")
	}
	return gone
}

// step runs f on the leader, then the host's Free, settling the group and replying every answer
// to the server until nothing more is proposed.
func (o *owner) step(f func(ctx *core.Context, out *Output)) {
	from := o.sv.next
	o.c.call(o.l, f)
	for {
		o.c.call(o.l, func(ctx *core.Context, out *Output) { o.sent = o.sv.Free(ctx, o.c.n[o.l].s, out, o.sent[:0]) })
		o.c.settle()
		to := o.sv.next
		if from == to {
			return
		}
		for tok := from + 1; tok <= to; tok++ {
			if a, ok := o.c.n[o.l].answers[ServerToken|tok]; ok {
				ctx := o.c.ctx(o.l)
				o.sv.Reply(&ctx, []Answer{a}, nil)
			}
		}
		from = to
	}
}

func (o *owner) msg(encode func(pool core.BufPool, m *core.Msg) error) core.Event {
	ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 3}}
	if err := encode(o.c.n[o.l].pool, &ev.Msg); err != nil {
		o.t.Fatal(err)
	}
	return ev
}

// ask sends session's open, release or re-registration of the file from mount 1, or the end of its
// re-registration with the leader's term, and returns its answer.
func (o *owner) ask(reg byte, session uint64) ReadAnswer {
	rd := Read{Start: o.attrKey(regFile), End: append(o.attrKey(regFile), 0), Limit: 1, Reg: reg, Session: session, Mount: 1, Inc: o.inc, Term: cmp.Or(o.term, o.c.n[o.l].s.raft.Term())}
	if reg == RegDrained || reg == RegDraining {
		rd.Drain, rd.Mark = cmp.Or(o.drain, o.sv.reg.lastDrain), o.mark
	}
	ev := o.msg(func(pool core.BufPool, m *core.Msg) error { return EncodeRead(pool, o.c.n[o.l].s.group, 7, &rd, m) })
	var acts []core.Action
	o.step(func(ctx *core.Context, out *Output) { acts = o.sv.ServeRead(ctx, &ev, o.c.n[o.l].s, nil) })
	var ra ReadAnswer
	if len(acts) != 1 || DecodeReadAnswer(o.c.n[o.l].pool, &acts[0].Msg, &ra) != nil {
		o.t.Fatal("the open or release was not answered")
	}
	return ra
}

// serve serves session's open or release of the file from mount 1 with no free after it.
func (o *owner) serve(reg byte, session uint64) {
	rd := Read{Start: o.attrKey(regFile), End: append(o.attrKey(regFile), 0), Limit: 1, Reg: reg, Session: session, Mount: 1}
	ev := o.msg(func(pool core.BufPool, m *core.Msg) error { return EncodeRead(pool, o.c.n[o.l].s.group, 7, &rd, m) })
	o.c.call(o.l, func(ctx *core.Context, out *Output) { o.sv.ServeRead(ctx, &ev, o.c.n[o.l].s, nil) })
}

// reg is ask, failing on an error, and returns the links it was answered.
func (o *owner) reg(reg byte, session uint64) uint64 {
	ra := o.ask(reg, session)
	if ra.Err != nil {
		o.t.Fatalf("the open or release was answered %+v", ra)
	}
	var a Attr
	if len(ra.KVs) == 0 || DecodeAttr(ra.KVs[0].Value, &a) != nil {
		return 0
	}
	return a.Nlink
}

// unlink sends a client's unlink of the file's one link, which makes it an orphan.
func (o *owner) unlink() {
	a := o.file
	if err := o.fs.Unlink(RootInode, []byte("f"), regFile, &a, 5); err != nil {
		o.t.Fatal(err)
	}
	token := ServerToken | (o.sv.next + 1)
	ev := o.msg(func(pool core.BufPool, m *core.Msg) error {
		return EncodeTxn(pool, o.c.n[o.l].s.group, 8, &o.fs.Txn, m)
	})
	o.step(func(ctx *core.Context, out *Output) { o.sv.Serve(ctx, &ev, o.c.n[o.l].s, out, nil) })
	if ans := o.c.answer(o.l, token); ans.Err != nil || ans.Result.FailedCheck >= 0 {
		o.t.Fatalf("the unlink was answered %+v", ans)
	}
	ctx := o.c.ctx(o.l)
	o.sv.Reply(&ctx, []Answer{o.c.answer(o.l, token)}, nil)
	o.step(func(*core.Context, *Output) {})
}

// propose sends the server the FS's Txn, as a client's.
func (o *owner) propose() {
	ev := o.msg(func(pool core.BufPool, m *core.Msg) error {
		return EncodeTxn(pool, o.c.n[o.l].s.group, 8, &o.fs.Txn, m)
	})
	o.step(func(ctx *core.Context, out *Output) { o.sv.Serve(ctx, &ev, o.c.n[o.l].s, out, nil) })
}

// table hands the server t, as read after every ask it made.
func (o *owner) table(t chunkstore.SessionTable) {
	o.step(func(*core.Context, *Output) {})
	o.step(func(*core.Context, *Output) { o.sv.SetSessions(&t, o.sv.FetchSessions()) })
}

// asked reports the sessions the last Free asked to re-register.
func (o *owner) asked() []uint64 {
	var ids []uint64
	for i := range o.sent {
		if _, session, term, err := DecodeReclaim(o.c.n[o.l].pool, &o.sent[i].Msg); err == nil && term == o.c.n[o.l].s.raft.Term() {
			ids = append(ids, session)
		}
	}
	return ids
}

// later moves the clock on by d, renewing the leader's lease.
func (o *owner) later(d core.Tick) {
	o.c.now += d
	o.c.renewLeases()
	o.c.heartbeat()
	o.step(func(*core.Context, *Output) {})
}

// An unlinked file no mount has open is freed once its unlink is answered: the owner's scan of the
// orphans ended before, and no release will come.
func TestAnUnlinkOfAFileNobodyHasOpenFreesIt(t *testing.T) {
	o := newOwner(t, regPlants{})
	if o.unlink(); !o.freed() {
		t.Fatal("the file is still an orphan after its unlink's answer")
	}
}

// An unlinked file stays an orphan while any mount has it open, and its owner frees it at its last
// release; an orphan takes no new open.
func TestAnOrphanIsFreedAtItsLastRelease(t *testing.T) {
	o := newOwner(t, regPlants{})
	if o.reg(RegOpen, 1) != 1 || o.reg(RegOpen, 2) != 1 {
		t.Fatal("an open was not answered the file's attributes")
	}
	o.unlink()
	if o.freed() {
		t.Fatal("an open file was freed at its unlink")
	}
	o.reg(RegOpen, 3)
	o.reg(RegRelease, 1)
	if o.freed() {
		t.Fatal("the orphan was freed while a mount has it open")
	}
	o.reg(RegRelease, 2)
	if !o.freed() {
		t.Fatal("the orphan was not freed at its last release, though the open after its unlink did not register")
	}
}

// A fenced session's opens count until a table acknowledges a version at or above the first that
// showed it fenced; the planted bug closes them when its fence commits.
func TestAFencedSessionsOpensCloseOnlyOnceItsFenceIsAcknowledged(t *testing.T) {
	for _, p := range []regPlants{{}, {releaseOnCommit: true}} {
		o := newOwner(t, p)
		o.table(chunkstore.SessionTable{Version: 1, Next: 4, Live: []uint64{1, 2, 3}})
		o.reg(RegOpen, 2)
		o.reg(RegOpen, 3)
		o.unlink()
		o.table(chunkstore.SessionTable{Version: 3, Acked: 1, Next: 4, Live: []uint64{1, 3}})
		o.table(chunkstore.SessionTable{Version: 4, Acked: 2, Next: 4, Live: []uint64{1}})
		o.reg(RegRelease, 3)
		if o.freed() != p.releaseOnCommit {
			t.Fatalf("with %+v, freed before session 2's fence was acknowledged: %v", p, o.freed())
		}
		o.table(chunkstore.SessionTable{Version: 4, Acked: 3, Next: 4, Live: []uint64{1}})
		if !o.freed() {
			t.Fatal("the orphan was not freed once its holder's fence was acknowledged")
		}
	}
}

// An open from a session the table shows fenced is refused with no attributes, and registers
// nothing, so the orphan is freed at once.
func TestAnOpenFromAFencedSessionIsRefused(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.table(chunkstore.SessionTable{Version: 2, Acked: 1, Next: 4, Live: []uint64{1, 3}})
	if ra := o.ask(RegOpen, 2); ra.Err != ErrFenced || len(ra.KVs) != 0 {
		t.Fatalf("an open from a fenced session was answered %+v", ra)
	}
	o.unlink()
	if !o.freed() {
		t.Fatal("the refused open was registered")
	}
}

// An unlink of a file no mount has open frees it in a Txn of the owner's; the planted bug frees an
// open one too.
func TestAnUnlinkFreesAFileOnlyOnceNoMountHasItOpen(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.unlink()
	if !o.freed() {
		t.Fatal("an unlinked file no mount had open was not freed")
	}
	o = newOwner(t, regPlants{unlinkOpen: true})
	o.reg(RegOpen, 1)
	o.unlink()
	if !o.freed() {
		t.Fatal("the planted bug did not free an open file")
	}
}

// A new owner frees no orphan in its grace period, which ends only once every live session has
// re-registered, an empty re-registration counting, never by time alone; then it scans the orphan
// list, and frees an orphan at its last release. The planted bugs free the orphan a live session
// has open but has not yet re-registered: one at the grace period's start, and one at its end by
// time.
func TestAGracePeriodEndsOnlyOnceEveryLiveSessionReregistered(t *testing.T) {
	for _, p := range []regPlants{{}, {orphanInGrace: true}, {graceByTime: true}} {
		o := newOwner(t, p)
		o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
		o.reg(RegOpen, 1)
		o.unlink()
		o.failover(p)
		o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
		if got := o.asked(); len(got) != 2 {
			t.Fatalf("with %+v, the new owner asked sessions %v to re-register, want 1 and 2", p, got)
		}
		o.reg(RegReclaimed, 2)
		o.later(SessionLease / 2)
		if o.freed() != (p != regPlants{}) {
			t.Fatalf("with %+v, the orphan session 1 has open was freed before it re-registered: %v", p, o.freed())
		}
		if p != (regPlants{}) {
			continue
		}
		if got := o.asked(); len(got) != 1 || got[0] != 1 {
			t.Fatalf("the new owner asked sessions %v to re-register, want 1", got)
		}
		o.reg(RegReopen, 1)
		o.reg(RegReclaimed, 1)
		if o.freed() || !o.sv.reg.open(inodeAt{o.c.n[o.l].s.group, 1, regFile}) {
			t.Fatal("the orphan was freed, or its re-registered open not counted, at the grace period's end")
		}
		o.reg(RegRelease, 1)
		if !o.freed() {
			t.Fatal("the orphan was not freed at its last release after the grace period")
		}
	}
}

// A session that does not re-register within a lease is evicted, asked again each lease since an
// ask may reach a voter that does not lead, and the grace period ends once its fence is
// acknowledged, not at its commit.
func TestAnUnregisteredSessionIsEvictedAndTheGraceEndsAtItsFence(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.reg(RegOpen, 2)
	o.unlink()
	o.failover(regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
	o.reg(RegReclaimed, 1)
	o.later(SessionLease / 2)
	if got := o.sv.Evictions(nil); len(got) != 0 {
		t.Fatalf("sessions %v evicted within a lease", got)
	}
	o.later(SessionLease / 2)
	if got := o.sv.Evictions(nil); len(got) != 1 || got[0] != 2 {
		t.Fatalf("sessions %v evicted, want 2", got)
	}
	group := o.c.n[o.l].s.group
	first := o.sv.EvictAsks()
	if len(first) != 1 || first[0].Session != 2 || first[0].Group != group || first[0].Inode != 0 {
		t.Fatalf("the facts' evictions asked %+v, want session 2 of group %d for its re-registration", first, group)
	}
	at := first[0].At
	o.later(SessionLease / 2)
	if got := o.sv.Evictions(nil); len(got) != 0 {
		t.Fatalf("sessions %v evicted again within a lease", got)
	}
	o.later(SessionLease / 2)
	if got := o.sv.Evictions(nil); len(got) != 1 || got[0] != 2 {
		t.Fatalf("a lease after the ask, sessions %v evicted, want 2", got)
	}
	if got := o.sv.EvictAsks(); len(got) != 1 || got[0].At <= at {
		t.Fatalf("the facts' evictions asked %+v after asking again, want one, newer than %d", got, at)
	}
	o.table(chunkstore.SessionTable{Version: 2, Acked: 1, Next: 3, Live: []uint64{1}, Nodes: []uint32{3}})
	if o.freed() {
		t.Fatal("the grace period ended at the fence's commit")
	}
	o.table(chunkstore.SessionTable{Version: 2, Acked: 2, Next: 3, Live: []uint64{1}, Nodes: []uint32{3}})
	if !o.freed() {
		t.Fatal("the grace period did not end once the evicted session's fence was acknowledged")
	}
}

// A new owner scans a large group's orphan list a step per loop pass, however many events the
// pass delivers, each step no more than a Scan's MaxScanBytes, and frees every orphan by the
// scan's end: here 16 orphans, one per slot, each followed by about 200 KB of keys, so a step
// reaches at most 2 of them. Frees proposed per pass stand for keys read; a whole-group scan in one
// pass reads all 3 MiB, which on a shard of millions of keys holds the loop past its leases.
func TestAGroupsOrphansAreScannedAStepPerPass(t *testing.T) {
	o := newOwner(t, regPlants{})
	const files, fill = 16, 200
	inodes := make([]uint64, files)
	token := uint64(10)
	propose := func(tx Txn) {
		token++
		o.c.txn(o.l, tx, token)
		o.c.settle()
		if ans := o.c.answer(o.l, token); ans.Err != nil || ans.Result.FailedCheck >= 0 {
			t.Fatalf("a setup Txn was answered %+v", ans)
		}
	}
	value := make([]byte, MaxValue)
	for i := range inodes {
		inodes[i] = uint64(i+1)<<SeqBits | 1
		name := fmt.Appendf(nil, "f%d", i)
		a := regAttr
		if err := o.fs.Create(RootInode, RootInode, name, inodes[i], &a, nil, 1); err != nil {
			t.Fatal(err)
		}
		propose(o.fs.Txn)
		var tx Txn
		for j := range fill {
			tx.Ops = append(tx.Ops, Put(mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: inodes[i], Tag: InodeXattr, Name: fmt.Appendf(nil, "x%03d", j)}), value))
		}
		propose(tx)
		a = regAttr
		if err := o.fs.Unlink(RootInode, name, inodes[i], &a, 5); err != nil {
			t.Fatal(err)
		}
		propose(o.fs.Txn)
	}
	o.failover(regPlants{})
	o.step(func(*core.Context, *Output) {})
	tbl := chunkstore.SessionTable{Next: 1}
	o.c.call(o.l, func(*core.Context, *Output) { o.sv.SetSessions(&tbl, o.sv.FetchSessions()) })
	freed := func() (n int) {
		for _, in := range inodes {
			if !o.has(&Key{Space: SpaceFS, Volume: 1, Inode: in, Tag: InodeAttr}) {
				n++
			}
		}
		return n
	}
	passes := 0
	for ; freed() < files && passes < 100; passes++ {
		from := o.sv.next
		for range 4 {
			o.c.call(o.l, func(ctx *core.Context, out *Output) { o.sent = o.sv.Free(ctx, o.c.n[o.l].s, out, o.sent[:0]) })
		}
		if n := o.sv.next - from; n > 2 {
			t.Fatalf("one pass of 4 events proposed the frees of %d orphans, want at most the 2 a step reaches", n)
		}
		o.c.settle()
		for tok := from + 1; tok <= o.sv.next; tok++ {
			ctx := o.c.ctx(o.l)
			o.sv.Reply(&ctx, []Answer{o.c.answer(o.l, ServerToken|tok)}, nil)
		}
		o.c.tick()
	}
	if freed() != files || passes < files/2 {
		t.Fatalf("%d of %d orphans freed over %d passes", freed(), files, passes)
	}
}

// An orphan whose free is in flight is not proposed again when the scan or a release reaches it
// before the free applies: the second free would only fail its check.
func TestAnOrphanWhoseFreeIsInFlightIsNotProposedAgain(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.reg(RegOpen, 1)
	o.unlink()
	o.serve(RegRelease, 1)
	from := o.sv.next
	free := func() {
		o.c.call(o.l, func(ctx *core.Context, out *Output) { o.sent = o.sv.Free(ctx, o.c.n[o.l].s, out, o.sent[:0]) })
	}
	free()
	o.sv.reg.look(inodeAt{o.c.n[o.l].s.group, 1, regFile})
	free()
	if n := o.sv.next - from; n != 1 {
		t.Fatalf("%d frees proposed of one orphan, want 1", n)
	}
	o.c.settle()
	ctx := o.c.ctx(o.l)
	o.sv.Reply(&ctx, []Answer{o.c.answer(o.l, ServerToken|o.sv.next)}, nil)
	o.step(func(*core.Context, *Output) {})
	if !o.freed() || len(o.sv.reg.listed) != 0 || len(o.sv.reg.freeing) != 0 {
		t.Fatalf("the orphan freed: %v, %d orphans listed and %d frees in flight", o.freed(), len(o.sv.reg.listed), len(o.sv.reg.freeing))
	}
}

// A new owner holds new opens in its grace period, refusing them ErrGrace for the router to send
// again, while it takes re-registrations; the planted bug registers a new open in it.
func TestANewOpenWaitsOutTheGracePeriod(t *testing.T) {
	for _, p := range []regPlants{{}, {openInGrace: true}} {
		o := newOwner(t, p)
		o.failover(p)
		o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
		if ra := o.ask(RegOpen, 1); (ra.Err == ErrGrace) == p.openInGrace {
			t.Fatalf("with %+v, an open in the grace period was answered %+v", p, ra)
		}
		o.reg(RegReclaimed, 1)
		o.reg(RegReclaimed, 2)
		if ra := o.ask(RegOpen, 2); ra.Err != nil || !o.sv.reg.open(inodeAt{o.c.n[o.l].s.group, 1, regFile}) {
			t.Fatalf("an open after the grace period was answered %+v", ra)
		}
	}
}

// A re-registration that ends at an older owner counts for none after it.
func TestAReregistrationForAnOlderOwnerDoesNotCount(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.failover(regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 2, Live: []uint64{1}, Nodes: []uint32{3}})
	rd := Read{Start: o.attrKey(regFile), End: append(o.attrKey(regFile), 0), Limit: 1, Reg: RegReclaimed, Session: 1, Mount: 1, Term: o.c.n[o.l].s.raft.Term() - 1}
	ev := o.msg(func(pool core.BufPool, m *core.Msg) error { return EncodeRead(pool, o.c.n[o.l].s.group, 7, &rd, m) })
	o.step(func(ctx *core.Context, out *Output) { o.sv.ServeRead(ctx, &ev, o.c.n[o.l].s, nil) })
	if !o.sv.reg.owners[0].grace {
		t.Fatal("a re-registration with an older owner ended the grace period")
	}
}

// A free proposed by a leader cut off before it commits is answered dropped once the replica
// applies the next leader's entries, so no token waits forever and the orphan is looked at again.
func TestAFreeDroppedAtALeaderChangeIsAnswered(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.reg(RegOpen, 1)
	o.unlink()
	old := o.l
	o.c.cut[old] = true
	o.reg(RegRelease, 1)
	if len(o.sv.reg.freeing) != 1 {
		t.Fatalf("%d frees in flight, want 1", len(o.sv.reg.freeing))
	}
	o.c.renewLeases()
	o.l = o.c.elect()
	o.c.heartbeat()
	o.c.cut[old] = false
	o.c.heartbeat()
	o.c.settle()
	ctx := o.c.ctx(old)
	o.sv.Reply(&ctx, []Answer{o.c.answer(old, ServerToken|o.sv.next)}, nil)
	if len(o.sv.reg.freeing) != 0 || len(o.sv.reg.frees) != 1 {
		t.Fatalf("%d frees in flight and %d orphans to look at after the drop", len(o.sv.reg.freeing), len(o.sv.reg.frees))
	}
}

// An orphan whose free the replica refuses, as when its round holds all it may, is looked at again.
func TestAFreeRefusedIsTriedAgain(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.reg(RegOpen, 1)
	o.unlink()
	o.serve(RegRelease, 1)
	ctx := o.c.ctx(o.l)
	o.sv.free(&ctx, o.c.n[o.l].s, nil, func(*Txn, uint64) error { return ErrOverloaded })
	if len(o.sv.reg.frees) != 1 || len(o.sv.reg.freeing) != 0 {
		t.Fatalf("after a refused free, %d orphans to look at and %d frees in flight", len(o.sv.reg.frees), len(o.sv.reg.freeing))
	}
	o.step(func(*core.Context, *Output) {})
	if !o.freed() {
		t.Fatal("the orphan was not freed once the replica took its free")
	}
}

// An orphan whose free the replica refuses for good, as a halted replica does, is not looked at
// again.
func TestAFreeRefusedForGoodIsDropped(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.reg(RegOpen, 1)
	o.unlink()
	o.serve(RegRelease, 1)
	ctx := o.c.ctx(o.l)
	o.sv.free(&ctx, o.c.n[o.l].s, nil, func(*Txn, uint64) error { return ErrHalted })
	if len(o.sv.reg.frees) != 0 || len(o.sv.reg.listed) != 0 {
		t.Fatalf("after a lasting refusal, %d orphans to look at", len(o.sv.reg.frees))
	}
}

// A leader that loses its group drops the opens it registered, which a later leader serves, at
// its next free.
func TestAnExLeaderDropsItsOpens(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.reg(RegOpen, 1)
	old := o.l
	o.c.cut[old] = true
	o.c.renewLeases()
	o.l = o.c.elect()
	o.c.heartbeat()
	o.c.cut[old] = false
	o.c.heartbeat()
	o.c.settle()
	if len(o.sv.reg.rows) != 1 {
		t.Fatalf("%d opens before the ex-leader frees, want 1", len(o.sv.reg.rows))
	}
	o.c.call(old, func(ctx *core.Context, out *Output) { o.sv.Free(ctx, o.c.n[old].s, out, nil) })
	if len(o.sv.reg.rows) != 0 || len(o.sv.reg.index) != 0 || len(o.sv.reg.opens) != 0 || len(o.sv.reg.groups) != 0 || len(o.sv.reg.owners) != 0 {
		t.Fatalf("the ex-leader kept %d opens", len(o.sv.reg.rows))
	}
}

// Closing a fenced session's opens takes time linear in them: closing 50,000 costs about what
// registering them did, where a scan per close costs fifty times that. Each close is measured
// right after its registrations, at the same size, in the process's CPU time with the collector
// off, so a busy runner that deschedules the test, or a collection landing in one phase, moves
// neither; a count of steps would not see a scan inside a library call such as slices.Contains.
func TestClosingAFencedSessionsOpensIsLinear(t *testing.T) {
	const n = 50_000
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	ratio := math.Inf(1)
	for range 5 {
		sv := NewServer()
		sv.SetSessions(&chunkstore.SessionTable{Version: 1, Acked: 1, Next: 2, Live: []uint64{1}}, 0)
		runtime.GC()
		start := testenv.CPUTime(t)
		for i := range n {
			sv.reg.insert(openRow{openKey: openKey{inodeAt{1, 1, uint64(i)}, opener{1, 1}}})
		}
		insert := testenv.CPUTime(t) - start
		start = testenv.CPUTime(t)
		sv.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 2}, 0)
		ratio = min(ratio, float64(testenv.CPUTime(t)-start)/float64(max(insert, time.Microsecond)))
		if len(sv.reg.rows) != 0 || len(sv.reg.frees) != n {
			t.Fatalf("%d opens left and %d orphans to look at, want 0 and %d", len(sv.reg.rows), len(sv.reg.frees), n)
		}
	}
	if ratio > 8 {
		t.Fatalf("closing %d opens took %.1f times the CPU registering them did", n, ratio)
	}
}

// A replica on the round driver that has not started its shard frees nothing and keeps the
// orphans and opens it holds for once it does.
func TestARoundReplicaNotStartedFreesNothing(t *testing.T) {
	sv := NewServer()
	sv.reg.insert(openRow{openKey: openKey{inodeAt{1, 1, 6}, opener{1, 1}}})
	sv.reg.look(inodeAt{1, 1, regFile})
	var ctx core.Context
	sv.FreeRound(&ctx, &RoundShard{}, nil)
	if len(sv.reg.frees) != 1 || len(sv.reg.rows) != 1 {
		t.Fatalf("%d orphans to look at and %d opens after a free on a replica not started", len(sv.reg.frees), len(sv.reg.rows))
	}
}

// purge runs the leader's purger and returns the punches it sends.
func (o *owner) purge() []PurgePunch {
	var ps []PurgePunch
	o.c.call(o.l, func(ctx *core.Context, out *Output) { o.sent, ps = o.sv.Purge(ctx, o.c.n[o.l].s, out, o.sent[:0], nil) })
	return ps
}

// drains reports the sessions the last Free or Purge asked to drain the file, at the leader's term.
func (o *owner) drains() []uint64 {
	var ids []uint64
	for i := range o.sent {
		if _, session, a, err := DecodeDrain(o.c.n[o.l].pool, &o.sent[i].Msg); err == nil && a.Term == o.c.n[o.l].s.raft.Term() && a.Inode == regFile {
			ids = append(ids, session)
		}
	}
	return ids
}

// The purger runs a truncate's entry only once every mount that had the file open answered its
// owner's drain, or left as its session's fence was acknowledged; the purger's pass that starts the
// drain asks each mount at once, not a Free later, as an extension waits on it; the owner asks
// each again and evicts one silent for recall_timeout. The planted bug runs it at once (the purge model's neg-no-drain).
func TestAPurgeOfAnOpenFileWaitsForItsDrain(t *testing.T) {
	for _, p := range []purgePlants{{}, {noDrain: true}} {
		o := newOwner(t, regPlants{})
		o.sv.pplant = p
		o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 4, Live: []uint64{1, 2, 3}, Nodes: []uint32{3, 4, 5}})
		o.reg(RegOpen, 1)
		o.reg(RegOpen, 2)
		o.reg(RegOpen, 3)
		a, b := regAttr, regAttr
		b.Size, b.AllocEnd = 3, 0
		if err := o.fs.SetAttr(regFile, &a, &b, nil); err != nil {
			t.Fatal(err)
		}
		o.c.txn(o.l, o.fs.Txn, 3)
		o.c.settle()
		if ps := o.purge(); len(ps) != 0 != p.noDrain {
			t.Fatalf("with %+v, the purger sent %v before any drain answered", p, ps)
		}
		if p.noDrain {
			continue
		}
		if got := o.drains(); len(got) != 3 {
			t.Fatalf("the purger's pass that started the drain asked sessions %v, want 1, 2 and 3", got)
		}
		o.later(ReclaimGap)
		if got := o.drains(); len(got) != 3 {
			t.Fatalf("the owner asked sessions %v to drain the file, want 1, 2 and 3", got)
		}
		o.reg(RegDrained, 1)
		o.table(chunkstore.SessionTable{Version: 2, Acked: 2, Next: 4, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
		if ps := o.purge(); len(ps) != 0 {
			t.Fatalf("the purger sent %v before session 2 answered", ps)
		}
		o.later(ReclaimGap)
		if got := o.drains(); len(got) != 1 || got[0] != 2 {
			t.Fatalf("the owner asked sessions %v to drain the file again, want 2", got)
		}
		o.later(SessionLease)
		if got := o.sv.Evictions(nil); len(got) != 0 {
			t.Fatalf("sessions %v evicted after a lease, want none before recall_timeout", got)
		}
		o.later(RecallTimeout - SessionLease)
		if got := o.sv.Evictions(nil); len(got) != 1 || got[0] != 2 {
			t.Fatalf("sessions %v evicted, want 2, silent for recall_timeout", got)
		}
		if got := o.sv.EvictAsks(); len(got) != 1 || got[0].Session != 2 || got[0].Inode != regFile {
			t.Fatalf("the facts' evictions asked %+v, want session 2 for its drain of inode %#x", got, regFile)
		}
		o.reg(RegDrained, 2)
		if ps := o.purge(); len(ps) != 1 || ps[0].Inode != regFile || ps[0].Off != 3 {
			t.Fatalf("once drained, the purger sent %+v, want the first chunk's punch from byte 3", ps)
		}
	}
}

// A drain answer carries the file's purge entry while one is pending, and none otherwise: a mount
// cuts its writes past the size only while a truncate's purge is to come.
func TestADrainAnswerCarriesThePendingPurgeEntry(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 2, Live: []uint64{1}, Nodes: []uint32{3}})
	o.reg(RegOpen, 1)
	purges := func() int {
		ra := o.ask(RegDrained, 1)
		return len(slices.DeleteFunc(ra.KVs, func(kv KV) bool {
			var k Key
			return DecodeKey(kv.Key, &k) != nil || k.Tag != SlotPurge || k.ID != regFile
		}))
	}
	if n := purges(); n != 0 {
		t.Fatalf("with no truncate, the drain answer carries %d purge entries", n)
	}
	a, b := regAttr, regAttr
	b.Size, b.AllocEnd = 3, 0
	if err := o.fs.SetAttr(regFile, &a, &b, nil); err != nil {
		t.Fatal(err)
	}
	o.propose()
	if n := purges(); n != 1 {
		t.Fatalf("with the truncate's purge pending, the drain answer carries %d purge entries, want 1", n)
	}
}

// The purger reads its lists again at once, rather than PurgeIdle later, when a Txn adds a purge
// entry and when a mount answers a drain, so an extension waiting for the purge waits round trips.
func TestThePurgerWakesForANewEntryAndADrainAnswer(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 2, Live: []uint64{1}, Nodes: []uint32{3}})
	o.reg(RegOpen, 1)
	if ps := o.purge(); len(ps) != 0 {
		t.Fatalf("the purger sent %v with no entry", ps)
	}
	a, b := regAttr, regAttr
	b.Size, b.AllocEnd = 3, 0
	if err := o.fs.SetAttr(regFile, &a, &b, nil); err != nil {
		t.Fatal(err)
	}
	o.propose()
	if ps := o.purge(); len(ps) != 0 {
		t.Fatalf("the purger sent %v before the drain", ps)
	}
	if got := o.drains(); len(got) != 1 {
		t.Fatalf("the owner asked sessions %v to drain the file, want 1, once the purger read the new entry", got)
	}
	o.reg(RegDrained, 1)
	if ps := o.purge(); len(ps) != 1 || ps[0].Off != 3 {
		t.Fatalf("once drained, the purger sent %+v, want the punch from byte 3", ps)
	}
}

// A run whose removal fails its check, as a truncate moved its entry's start while it ran, is read
// again at once from the lists' start, since the truncate woke the purger, rather than PurgeIdle
// later.
func TestARunATruncateChangedIsReadAgainAtOnce(t *testing.T) {
	o := newOwner(t, regPlants{})
	a, b := regAttr, regAttr
	b.Size, b.AllocEnd = 3, 0
	if err := o.fs.SetAttr(regFile, &a, &b, nil); err != nil {
		t.Fatal(err)
	}
	o.propose()
	ps := o.purge()
	if len(ps) != 1 || ps[0].Off != 3 {
		t.Fatalf("the purger sent %+v, want the punch from byte 3", ps)
	}
	o.sv.Punched(ps[0].Token, true)
	a, b.Size = b, 1
	if err := o.fs.SetAttr(regFile, &a, &b, &Purge{Start: 3, End: 1}); err != nil {
		t.Fatal(err)
	}
	o.propose()
	o.step(func(ctx *core.Context, out *Output) { _, ps = o.sv.Purge(ctx, o.c.n[o.l].s, out, nil, nil) })
	if len(ps) != 0 || len(o.sv.pending) != 0 {
		t.Fatalf("the purger sent %+v and waits on %d Txns, want only its removal, answered", ps, len(o.sv.pending))
	}
	o.purge()
	if ps := o.purge(); len(ps) != 1 || ps[0].Off != 1 {
		t.Fatalf("after its removal failed, the purger sent %+v, want the punch from byte 1", ps)
	}
}

// A run whose punch failed waits PurgeIdle before the purger reads the lists again, though a
// truncate wakes it meanwhile, so a punch its PG keeps refusing is not sent at round-trip rate.
func TestARefusedPunchWaitsPurgeIdleThoughWoken(t *testing.T) {
	o := newOwner(t, regPlants{})
	a, b := regAttr, regAttr
	b.Size, b.AllocEnd = 3, 0
	if err := o.fs.SetAttr(regFile, &a, &b, nil); err != nil {
		t.Fatal(err)
	}
	o.propose()
	ps := o.purge()
	if len(ps) != 1 || ps[0].Off != 3 {
		t.Fatalf("the purger sent %+v, want the punch from byte 3", ps)
	}
	o.sv.Punched(ps[0].Token, false)
	o.purge()
	a, b.Size = b, 1
	if err := o.fs.SetAttr(regFile, &a, &b, &Purge{Start: 3, End: 1}); err != nil {
		t.Fatal(err)
	}
	o.propose()
	if ps := o.purge(); len(ps) != 0 {
		t.Fatalf("woken after a refused punch, the purger sent %+v at once", ps)
	}
	o.later(PurgeIdle)
	if ps := o.purge(); len(ps) != 1 || ps[0].Off != 1 {
		t.Fatalf("PurgeIdle after a refused punch, the purger sent %+v, want the punch from byte 1", ps)
	}
}

// A drain of a file freed before every mount answered ends once the purger reads its entry: the
// owner asks none to drain it again and evicts none.
func TestADrainOfAFreedFileEnds(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 2, Live: []uint64{1}, Nodes: []uint32{3}})
	o.reg(RegOpen, 1)
	a, b := regAttr, regAttr
	b.Size, b.AllocEnd = 3, 0
	if err := o.fs.SetAttr(regFile, &a, &b, nil); err != nil {
		t.Fatal(err)
	}
	o.propose()
	o.purge()
	if got := o.drains(); len(got) != 1 {
		t.Fatalf("the owner asked sessions %v to drain the file, want 1", got)
	}
	if err := o.fs.Unlink(RootInode, []byte("f"), regFile, &b, 5); err != nil {
		t.Fatal(err)
	}
	o.propose()
	o.reg(RegRelease, 1)
	if !o.freed() {
		t.Fatal("the file was not freed at its last release")
	}
	o.later(PurgeIdle)
	o.purge()
	o.later(ReclaimGap)
	if got := o.drains(); len(got) != 0 {
		t.Fatalf("the owner asked sessions %v to drain a freed file", got)
	}
	o.later(SessionLease)
	if got := o.sv.Evictions(nil); len(got) != 0 {
		t.Fatalf("sessions %v evicted over a freed file's drain", got)
	}
}

// A drain waiting on a session newer than the owner's session table asks for a newer table, as a
// grace period does, and reaches the mount through it rather than evicting it; a session that
// table shows fenced is asked for no table again and evicted after recall_timeout.
func TestADrainOfASessionNewerThanTheOwnersTableReachesItsMount(t *testing.T) {
	for _, fenced := range []bool{false, true} {
		o := newOwner(t, regPlants{})
		o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 2, Live: []uint64{1}, Nodes: []uint32{3}})
		o.reg(RegOpen, 2)
		a, b := regAttr, regAttr
		b.Size, b.AllocEnd = 3, 0
		if err := o.fs.SetAttr(regFile, &a, &b, nil); err != nil {
			t.Fatal(err)
		}
		o.propose()
		o.purge()
		o.step(func(*core.Context, *Output) {})
		if o.sv.FetchSessions() == 0 {
			t.Fatal("a drain waiting on a session its table does not list asked for no newer table")
		}
		if fenced {
			o.table(chunkstore.SessionTable{Version: 2, Acked: 1, Next: 3, Live: []uint64{1}, Nodes: []uint32{3}})
		} else {
			o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
		}
		o.later(ReclaimGap)
		if got := o.drains(); len(got) != 0 == fenced {
			t.Fatalf("with session 2 fenced %v, the owner asked sessions %v to drain the file", fenced, got)
		}
		if k := o.sv.FetchSessions(); k != 0 {
			t.Fatalf("with session 2 fenced %v, the owner asks for a table again (%d)", fenced, k)
		}
		if !fenced {
			o.reg(RegDrained, 2)
			if ps := o.purge(); len(ps) != 1 || ps[0].Off != 3 {
				t.Fatalf("once drained, the purger sent %+v, want the punch from byte 3", ps)
			}
		}
		o.later(RecallTimeout)
		if got := o.sv.Evictions(nil); len(got) != 0 == !fenced {
			t.Fatalf("with session 2 fenced %v, sessions %v evicted after recall_timeout", fenced, got)
		}
	}
}

// An owner asking again to evict a session it already asked to keeps that ask's place among those
// kept, so the node's facts do not reorder each lease while sessions wait.
func TestAnEvictionAskedAgainKeepsItsPlace(t *testing.T) {
	var g registry
	g.evict(EvictAsk{Session: 1, Group: 4, At: 1})
	g.evict(EvictAsk{Session: 2, Group: 4, At: 2})
	g.evict(EvictAsk{Session: 1, Group: 4, At: 3})
	if want := []EvictAsk{{Session: 1, Group: 4, At: 3}, {Session: 2, Group: 4, At: 2}}; !slices.Equal(g.asked, want) {
		t.Fatalf("asks kept %+v, want %+v", g.asked, want)
	}
}

// The orphan scan frees files whose keys include a tag or lock mode this build never writes.
func TestTheOrphanScanSkipsLaterBuildsKeys(t *testing.T) {
	o := newOwner(t, regPlants{})
	const files = 4
	inodes := make([]uint64, files)
	token := uint64(10)
	propose := func(tx Txn) {
		token++
		o.c.txn(o.l, tx, token)
		o.c.settle()
		if ans := o.c.answer(o.l, token); ans.Err != nil || ans.Result.FailedCheck >= 0 {
			t.Fatalf("a setup Txn was answered %+v", ans)
		}
	}
	for i := range inodes {
		inodes[i] = uint64(i+1)<<SeqBits | 1
		name := fmt.Appendf(nil, "f%d", i)
		a := regAttr
		if err := o.fs.Create(RootInode, RootInode, name, inodes[i], &a, nil, 1); err != nil {
			t.Fatal(err)
		}
		propose(o.fs.Txn)
		var tx Txn
		later := mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: inodes[i], Tag: InodeLock, Mode: LockExclusive, Session: 7})
		later[len(later)-9] = LockFloorMode + 1
		tag := mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: inodes[i], Tag: InodeAttr})
		tag[len(tag)-1] = InodeBirth + 1
		slot := mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: inodes[i] &^ seqMask, Tag: SlotOrphan, ID: 1})
		slot[13] = SlotSum + 1
		tx.Ops = append(tx.Ops, Put(later, nil), Put(tag, nil), Put(slot, nil))
		propose(tx)
		a = regAttr
		if err := o.fs.Unlink(RootInode, name, inodes[i], &a, 5); err != nil {
			t.Fatal(err)
		}
		propose(o.fs.Txn)
	}
	o.failover(regPlants{})
	o.step(func(*core.Context, *Output) {})
	tbl := chunkstore.SessionTable{Next: 1}
	o.c.call(o.l, func(*core.Context, *Output) { o.sv.SetSessions(&tbl, o.sv.FetchSessions()) })
	freed := func() (n int) {
		for _, in := range inodes {
			if !o.has(&Key{Space: SpaceFS, Volume: 1, Inode: in, Tag: InodeAttr}) {
				n++
			}
		}
		return n
	}
	passes := 0
	for ; freed() < files && passes < 100; passes++ {
		from := o.sv.next
		for range 4 {
			o.c.call(o.l, func(ctx *core.Context, out *Output) { o.sent = o.sv.Free(ctx, o.c.n[o.l].s, out, o.sent[:0]) })
		}
		o.c.settle()
		for tok := from + 1; tok <= o.sv.next; tok++ {
			ctx := o.c.ctx(o.l)
			o.sv.Reply(&ctx, []Answer{o.c.answer(o.l, ServerToken|tok)}, nil)
		}
		o.c.tick()
	}
	if freed() != files || passes < 1 {
		t.Fatalf("%d of %d orphans freed over %d passes", freed(), files, passes)
	}
}
