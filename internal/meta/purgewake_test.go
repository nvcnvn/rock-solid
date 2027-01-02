package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// A file no mount has open is unlinked and its owner's Free Txn moves it to the purge list while
// the slot's purger sits idle between passes. The Txn added an entry, so the purger must read the
// list at once rather than wait out PurgeIdle, and send the file's punch without the clock moving.
func TestAPurgeEntryFromAnOrphanFreeIsReadAtOnce(t *testing.T) {
	c := newGroup(t, 3, false)
	c.renewLeases()
	l := c.elect()
	c.heartbeat()
	f := FS{Volume: 1}
	if err := f.Root(&rootDir); err != nil {
		t.Fatal(err)
	}
	c.txn(l, Txn{Ops: append(f.Txn.Ops, putRecord(1, 1))}, 1)
	a := Attr{Mode: ModeFile | 0o644, Nlink: 1, Size: 10, AllocEnd: 1, Mtime: 10 * second, Ctime: 10 * second}
	if err := f.Create(RootInode, RootInode, []byte("f"), 5, &a, nil, 20*second); err != nil {
		t.Fatal(err)
	}
	c.txn(l, f.Txn, 2)
	c.settle()
	sv := NewServer()
	free := func() {
		c.call(l, func(ctx *core.Context, out *Output) { sv.Free(ctx, c.n[l].s, out, nil) })
	}
	free()
	ask := sv.FetchSessions()
	c.call(l, func(ctx *core.Context, out *Output) {
		sv.SetSessions(&chunkstore.SessionTable{Version: 1, Acked: 1, Next: 1}, ask)
	})
	free()
	c.call(l, func(ctx *core.Context, out *Output) {
		if _, ps := sv.Purge(ctx, c.n[l].s, out, nil, nil); len(ps) != 0 {
			t.Fatalf("the purger sent %+v with no purge entry", ps)
		}
	})
	if err := f.Unlink(RootInode, []byte("f"), 5, &a, 30*second); err != nil {
		t.Fatal(err)
	}
	token := ServerToken | (sv.next + 1)
	ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 3}}
	if err := EncodeTxn(c.n[l].pool, c.n[l].s.group, 8, &f.Txn, &ev.Msg); err != nil {
		t.Fatal(err)
	}
	c.call(l, func(ctx *core.Context, out *Output) { sv.Serve(ctx, &ev, c.n[l].s, out, nil) })
	c.settle()
	ua := c.answer(l, token)
	if ua.Err != nil || ua.Result.FailedCheck >= 0 {
		t.Fatalf("the unlink was answered %+v", ua)
	}
	ctx := c.ctx(l)
	sv.Reply(&ctx, []Answer{ua}, nil)
	from := sv.next
	free()
	c.settle()
	if sv.next <= from {
		t.Fatal("the owner proposed no Free Txn for the orphan")
	}
	for tok := from + 1; tok <= sv.next; tok++ {
		if an, ok := c.n[l].answers[ServerToken|tok]; ok {
			ctx := c.ctx(l)
			sv.Reply(&ctx, []Answer{an}, nil)
		}
	}
	c.call(l, func(ctx *core.Context, out *Output) {
		_, ps := sv.Purge(ctx, c.n[l].s, out, nil, nil)
		if len(ps) == 0 || ps[0].Inode != 5 {
			t.Fatalf("after the orphan's Free Txn added its purge entry, the purger sent %+v at the same instant, want its punch at once", ps)
		}
	})
}

// A leader owns the group, has fetched its session table and ended its grace period, and session 1
// has the file open when a truncate puts its purge entry. The purger's pass starts the file's drain
// and then waits PurgeIdle. The session is then fenced and its fence acknowledged, which closes its
// open and ends the drain; the purge must run at once, without the idle wait, so an extension
// waiting on it is not held past the page's 100 ms bound.
func TestAPurgeRunsAtOnceWhenAFencedSessionsFenceIsAcknowledged(t *testing.T) {
	for _, fenced := range []bool{false, true} {
		o := &owner{t: t, c: newGroup(t, 3, false), fs: FS{Volume: 1}}
		o.c.renewLeases()
		o.l = o.c.elect()
		o.sv = NewServer()
		o.c.heartbeat()
		if err := o.fs.Root(&Attr{Mode: ModeDir | 0o755, Nlink: 2}); err != nil {
			t.Fatal(err)
		}
		o.c.txn(o.l, Txn{Ops: append(o.fs.Txn.Ops, putRecord(1, 1))}, 1)
		a := regAttr
		if err := o.fs.Create(RootInode, RootInode, []byte("f"), regFile, &a, nil, 1); err != nil {
			t.Fatal(err)
		}
		o.c.txn(o.l, o.fs.Txn, 2)
		o.c.settle()
		o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 2, Live: []uint64{1}, Nodes: []uint32{3}})
		o.reg(RegReclaimed, 1)
		o.reg(RegOpen, 1)
		o.cut(3, 3)
		if ps := o.purge(); len(ps) != 0 {
			t.Fatalf("fenced %v: the purger sent %+v before the drain ended", fenced, ps)
		}
		if fenced {
			o.table(chunkstore.SessionTable{Version: 2, Acked: 2, Next: 2})
		}
		if ps := o.purge(); (len(ps) == 0) == fenced {
			t.Fatalf("fenced %v: the purger sent %+v, want punches: %v", fenced, ps, fenced)
		}
	}
}
