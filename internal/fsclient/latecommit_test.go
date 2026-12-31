package fsclient

import (
	"errors"
	"fmt"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// lateTo delivers txn, which session sent from its start inc before it ended, to the leader of the
// shard, which holds table t; direct applies it as a leader that asks nothing of a Txn's sender would.
func (h *mount) lateTo(txn *meta.Txn, session, inc uint64, t chunkstore.SessionTable, direct bool) error {
	h.t.Helper()
	if direct {
		h.apply(txn)
		return nil
	}
	st := raftshard.NewStorage()
	if err := st.ApplySnapshot(raftpb.Snapshot{Metadata: raftpb.SnapshotMetadata{Index: 1, Term: 1, ConfState: raftpb.ConfState{Voters: []uint64{1}}}}); err != nil {
		h.t.Fatal(err)
	}
	pool, start := h.ctx.Pool, h.ctx.Now
	s, err := meta.NewShard(meta.Config{State: h.s, Raft: raftshard.Config{Group: runGroup, ID: 1, Storage: st, Timer: 1,
		Holder: lease.NewHolder(lease.DefaultConfig), Grantor: lease.NewGrantor(lease.DefaultConfig, 1, lease.Time{}), Peers: []raftshard.Peer{{ID: 1}}}})
	if err != nil {
		h.t.Fatal(err)
	}
	sv := meta.NewServer()
	answer := meta.Answer{Err: errors.New("no answer")}
	call := func(f func(ctx *core.Context, out *meta.Output)) {
		ctx := core.Context{Now: start, Raw: start, Pool: pool}
		var out meta.Output
		for f(&ctx, &out); out.Raft.Flush != 0; {
			round := out.Raft.Flush
			out.Raft.Reset()
			s.Durable(&ctx, round, &out)
		}
		for _, a := range sv.Free(&ctx, s, &out, sv.Reply(&ctx, out.Answers, nil)) {
			_ = meta.DecodeAnswer(pool, &a.Msg, &answer)
		}
	}
	call(func(ctx *core.Context, out *meta.Output) { s.Start(ctx, out) })
	for i := 0; s.Raft().Leader() != 1; i++ {
		if i == 1000 {
			h.t.Fatal("the shard's one replica does not lead")
		}
		start += raftshard.TickInterval
		call(func(ctx *core.Context, out *meta.Output) {
			s.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: 1}, out)
		})
	}
	call(func(*core.Context, *meta.Output) { sv.SetSessions(&t, sv.FetchSessions()) })
	late := *txn
	late.From = meta.Sender{Mount: true, Session: session, Inc: inc}
	ev := core.Event{Kind: core.EvNetRecv}
	if err := meta.EncodeTxn(pool, runGroup, 9, &late, &ev.Msg); err != nil {
		h.t.Fatal(err)
	}
	call(func(ctx *core.Context, out *meta.Output) {
		for _, a := range sv.Serve(ctx, &ev, s, out, nil) {
			_ = meta.DecodeAnswer(pool, &a.Msg, &answer)
		}
	})
	return answer.Err
}

// appendTo appends rec to ino through fh, whose kernel holds size.
func (h *mount) appendTo(ino, fh, size uint64, rec string) {
	h.t.Helper()
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: size, Size: uint32(len(rec)), Data: []byte(rec), Flags: openAppend}))
}

// gone is the session table once session 7 is fenced, and restarted once its daemon's second start
// is listed.
var (
	gone      = chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{8, 9}, Incs: []uint64{1, 1}}
	restarted = chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{7, 8, 9}, Incs: []uint64{2, 1, 1}}
)

// lateCommit has session 7 append "lost" to a log of "base", under the whole file's lock if locks,
// and send the commit of its size, which stays on its way.
func lateCommit(t *testing.T, flock, locks bool) (h *mount, ino, fh uint64, commit *meta.Txn) {
	h = newMount(t, Config{})
	h.m.plant.ownUnchecked = true // the commit's check of the mtime refuses it too
	ino, fh = h.create(meta.RootInode, "log")
	h.appendTo(ino, fh, 0, "base")
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	if locks {
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, flock)))
	}
	h.appendTo(ino, fh, 4, "lost")
	h.held = true
	h.sync(fuseproto.OpFsync, ino, fh)
	h.held = false
	if len(h.sent) != 1 {
		t.Fatalf("the fsync sent %d Txns, not its commit alone", len(h.sent))
	}
	return h, ino, fh, h.takeSent()[0].Txn
}

// nextHolderAppends has b, whose session took the lock, see the log, and the late commit then
// arrive before b appends "nx" and lets go: it returns the log.
func nextHolderAppends(t *testing.T, b *mount, ino uint64, flock bool, deliver func()) string {
	t.Helper()
	bfh := b.open(ino).Fh
	b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 3, 0, wholeFile, fuseproto.LockWrite, flock)))
	if got := b.getattrSize(ino); got != 4 {
		t.Fatalf("the lock's next holder sees %d bytes, want the committed 4", got)
	}
	deliver()
	b.appendTo(ino, bfh, 4, "nx")
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 3, 0, wholeFile, fuseproto.LockUnlock, flock)))
	b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 3, 0, wholeFile, fuseproto.LockRead, flock)))
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
	return string(b.read(ino, bfh, 0, 64))
}

// lands runs a scenario with its late Txn delivered to a leader, which must leave want, and applied
// by one that asks nothing of its sender, which must not, or the scenario shows no harm.
func lands(t *testing.T, want string, run func(late func(h *mount, txn *meta.Txn, end chunkstore.SessionTable)) string) {
	t.Helper()
	for _, direct := range []bool{false, true} {
		got := run(func(h *mount, txn *meta.Txn, end chunkstore.SessionTable) {
			if err := h.lateTo(txn, 7, 1, end, direct); !direct && !errors.Is(err, meta.ErrFenced) {
				t.Errorf("the late Txn was answered %v", err)
			}
		})
		if (got == want) == direct {
			t.Errorf("the file reads %q with a leader that asks nothing of the sender: %v; want %q only without", got, direct, want)
		}
	}
}

// A fenced holder's commit that was on its way changes nothing under the next holder's lock: the
// log grows only by what the lock's holder appends.
func TestAFencedHoldersLateCommitLeavesTheNextHoldersFile(t *testing.T) {
	for _, flock := range []bool{false, true} {
		lands(t, "basenx", func(late func(*mount, *meta.Txn, chunkstore.SessionTable)) string {
			h, ino, _, commit := lateCommit(t, flock, true)
			return nextHolderAppends(t, sessionNode(h, 8, gone), ino, flock, func() { late(h, commit, gone) })
		})
	}
}

// A dead daemon's commit that was on its way changes nothing once its successor, which told the
// file's handles of the loss, let go of the lock and another node took it.
func TestADeadDaemonsLateCommitLeavesTheNextHoldersFile(t *testing.T) {
	for _, flock := range []bool{false, true} {
		lands(t, "basenx", func(late func(*mount, *meta.Txn, chunkstore.SessionTable)) string {
			h, ino, fh, commit := lateCommit(t, flock, true)
			h.s.PlantNoMark() // the mark refuses the commit too
			h.successor(h.m.Handles(nil), h.m.Locks(nil))
			h.errno(h.sync(fuseproto.OpFsync, ino, fh), EIO)
			h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, flock)))
			return nextHolderAppends(t, otherNode(h), ino, flock, func() { late(h, commit, restarted) })
		})
	}
}

// A fenced session's commit that was on its way changes nothing for a node that opened the file
// after the fence and buffers its append under no lock.
func TestAFencedWritersLateCommitLeavesTheNextOpenersFile(t *testing.T) {
	lands(t, "basenx", func(late func(*mount, *meta.Txn, chunkstore.SessionTable)) string {
		h, ino, _, commit := lateCommit(t, false, false)
		b := sessionNode(h, 8, gone)
		b.m.cfg.Grants, b.m.cfg.WriteBack = granted(0, 16), 1<<20
		bfh := b.open(ino).Fh
		b.appendTo(ino, bfh, b.getattrSize(ino), "nx")
		late(h, commit, gone)
		b.ok(b.sync(fuseproto.OpFsync, ino, bfh))
		b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
		return string(b.read(ino, bfh, 0, 64))
	})
}

// What a fenced holder of a lock asked for and never heard of, a truncate, a rename over the file
// or its removal, does not take the next holder's write from it: the write returned under the
// lock, and its fsync returned 0.
func TestAFencedHoldersLateRequestKeepsTheNextHoldersWrite(t *testing.T) {
	for _, c := range []struct {
		name string
		req  func(ino uint64) fuseproto.Request
	}{
		{"truncate", func(ino uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}}
		}},
		{"rename", func(uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpRename, NodeID: meta.RootInode, NewDir: meta.RootInode, Name: []byte("new"), NewName: []byte("db")}
		}},
		{"unlink", func(uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("db")}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			lands(t, "next", func(late func(*mount, *meta.Txn, chunkstore.SessionTable)) string {
				h := newMount(t, Config{})
				h.create(meta.RootInode, "new")
				ino, fh := h.create(meta.RootInode, "db")
				h.ok(h.write(ino, fh, 0, []byte("base")))
				h.ok(h.sync(fuseproto.OpFsync, ino, fh))
				h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
				h.held = true
				h.send(c.req(ino))
				for len(h.sent) == 0 && h.step() {
				}
				h.held = false
				if len(h.sent) != 1 {
					t.Fatalf("the request sent %d Txns", len(h.sent))
				}
				txn := h.takeSent()[0].Txn

				b := sessionNode(h, 8, gone)
				bfh := b.open(ino).Fh
				b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
				b.ok(b.write(ino, bfh, 0, []byte("next")))
				late(h, txn, gone)
				if _, pending := b.purgeOf(ino); pending {
					b.regs = nil
					b.m.Drain(&b.ctx, &meta.DrainAsk{Term: 1, ID: 1, Volume: vol, Inode: ino}, &b.out)
					b.serve()
					b.purgeNow(ino)
				}
				b.ok(b.sync(fuseproto.OpFsync, ino, bfh))

				d := sessionNode(h, 9, gone)
				if errno, _ := d.reply(d.lookup(meta.RootInode, "db")); errno != 0 {
					return "no db"
				}
				at := d.entry(d.lookup(meta.RootInode, "db")).NodeID
				return string(d.read(at, d.open(at).Fh, 0, 64))
			})
		})
	}
}

// A fenced session's mkdir that was on its way does not make the directory a second time, once its
// daemon's successor sent it again and was answered, the record went with a later call's Txn, and
// the process removed the directory; the shard keeps no mark here, which would refuse it too.
func TestAFencedSessionsLateFirstSendIsNotDoneAgain(t *testing.T) {
	lands(t, "removed", func(late func(*mount, *meta.Txn, chunkstore.SessionTable)) string {
		h := newMount(t, Config{})
		h.s.PlantNoMark()
		mkdir := func(name string) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpMkdir, NodeID: meta.RootInode, Name: []byte(name), Mode: 0o755}
		}
		d, e := mkdir("d"), mkdir("e")
		h.held = true
		d.Unique, e.Unique = h.send(d), h.send(e)
		for len(h.sent) < 2 && h.step() {
		}
		h.held = false
		if len(h.sent) != 2 {
			t.Fatalf("two mkdirs sent %d Txns", len(h.sent))
		}
		first := cloneTxn(h.sent[0].Txn)
		h.reads, h.sent = nil, nil
		h.restartLost(d.Unique, e.Unique)
		h.ok(h.resend(d))
		h.held = true
		h.resend(e)
		rmdir := h.send(fuseproto.Request{Opcode: fuseproto.OpRmdir, NodeID: meta.RootInode, Name: []byte("d")})
		for h.step() {
		}
		h.held = false
		h.ok(e.Unique | fuseproto.UniqueResend)
		h.ok(rmdir)
		late(h, &first, gone)
		o := sessionNode(h, 9, gone)
		if errno, _ := o.reply(o.lookup(meta.RootInode, "d")); errno != 0 {
			return "removed"
		}
		return "there"
	})
}

// What a restarted mount puts on the wire: each Txn names its session, its own start and the table
// that lists it, each Read that table. A leader can refuse the start before only by these.
func TestAMountsMessagesNameItsStartAndItsTable(t *testing.T) {
	ctx, g, out, _ := unlistedMount(t, plants{})
	g.Settled()
	listed := restarted
	listed.Version, listed.Acked, listed.Incs = 5, 5, []uint64{g.resumedInc, 1, 1}
	g.SetSessions(&listed)
	g.SetSession(ctx, 7, meta.SessionLease, out)
	out.Reset()
	g.out = out
	key, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: 6, Tag: meta.InodeAttr})
	if err != nil {
		t.Fatal(err)
	}
	g.txn(ctx, TxnSend{Token: 1, Txn: &meta.Txn{Ops: []meta.Op{meta.Put(key, []byte("v"))}}})
	g.read(ctx, Read{Token: 2, Start: key, End: append(append([]byte(nil), key...), 0), Limit: 1})
	txns, reads := 0, 0
	for _, a := range out.Actions {
		if a.Kind != core.ActNetSend {
			continue
		}
		var txn meta.Txn
		var rd meta.Read
		switch a.Msg.Inline()[9] {
		case meta.KindTxn:
			if err := meta.DecodeTxn(ctx.Pool, &a.Msg, &txn); err != nil {
				t.Fatal(err)
			}
			txns++
			if want := (meta.Sender{Mount: true, Session: 7, Inc: g.resumedInc, Floor: 5}); txn.From != want {
				t.Errorf("the Txn names %+v, want %+v", txn.From, want)
			}
		case meta.KindRead:
			if err := meta.DecodeRead(ctx.Pool, &a.Msg, &rd); err != nil {
				t.Fatal(err)
			}
			reads++
			if rd.Floor != 5 {
				t.Errorf("the Read names table %d, want 5", rd.Floor)
			}
		}
	}
	if txns != 1 || reads != 1 {
		t.Fatalf("the mount sent %d Txns and %d Reads", txns, reads)
	}
}

// A mount that follows another, its own session after a fence or its daemon's next start, sends
// nothing until its node's session table shows that one gone, and names the table that does.
func TestAMountServesOnceItsPredecessorIsSeenGone(t *testing.T) {
	for _, p := range []plants{{}, {succeedsUnseen: true}} {
		ctx, g, out, _ := unlistedMount(t, p)
		g.Settled()
		unlisted := restarted
		unlisted.Version, unlisted.Acked, unlisted.Incs = 1, 1, []uint64{g.resumedInc - 1, 1, 1}
		listed := restarted
		listed.Incs = []uint64{g.resumedInc, 1, 1}
		g.SetSessions(&unlisted)
		g.SetSession(ctx, 7, meta.SessionLease, out)
		early := g.until > ctx.Now
		g.SetSessions(&listed)
		g.SetSession(ctx, 7, meta.SessionLease, out)
		if g.until <= ctx.Now {
			t.Fatal("the mount serves nothing though its start is listed")
		}
		if late := early || g.txnFloor() < listed.Version; late != p.succeedsUnseen {
			t.Errorf("with %+v the mount served before its start was listed: %v, and names version %d", p, early, g.txnFloor())
		}

		g.lose(ctx.Now)
		live := listed
		live.Next, live.Live, live.Incs = 11, []uint64{7, 8, 9, 10}, []uint64{g.resumedInc, 1, 1, 1}
		after := live
		after.Version, after.Acked, after.Live, after.Incs = 3, 2, []uint64{8, 9, 10}, []uint64{1, 1, 1}
		g.SetSessions(&live)
		g.SetSession(ctx, 10, meta.SessionLease, out)
		early = g.until > ctx.Now
		g.SetSessions(&after)
		g.SetSession(ctx, 10, meta.SessionLease, out)
		if g.until <= ctx.Now {
			t.Fatal("the mount serves nothing though its last session is gone")
		}
		if late := early || g.txnFloor() < after.Version; late != p.succeedsUnseen {
			t.Errorf("with %+v the mount's next session served before the last was gone: %v, and names version %d", p, early, g.txnFloor())
		}
	}
}

// A new mount, as of a pod moved off a node that died, names the newest table its node holds, a fence
// not yet acknowledged included: a leader behind it takes nothing more of that session's once the
// mount opened a file. A node with no table knows no fence to name.
func TestANewMountNamesTheNewestTableItsNodeHolds(t *testing.T) {
	for _, tab := range []*chunkstore.SessionTable{
		nil,
		{Version: 5, Acked: 4, Next: 10, Live: []uint64{9}, Incs: []uint64{1}},
		{Version: 5, Acked: 5, Next: 10, Live: []uint64{9}, Incs: []uint64{1}},
	} {
		ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
		g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
		want := uint64(0)
		if tab != nil {
			want = tab.Version
			g.SetSessions(tab)
		}
		g.SetSession(ctx, 9, meta.SessionLease, &MountOutput{})
		if g.until <= ctx.Now || g.txnFloor() != want {
			t.Errorf("under table %+v the mount serves: %v, and names version %d, want %d", tab, g.until > ctx.Now, g.txnFloor(), want)
		}
	}
}

// models/recall/recall.tla has a fenced node's commit end at the lock's next grant, though it may land until the
// new holder's first look at the file. Before that look the holder shows nothing: a read, and a write past the
// size it holds, ask the metadata first. A write inside that size does not, and the commit, which brings no
// bytes, leaves the file as it would have before the grant.
func TestTheNextHolderLooksBeforeItShowsOrExtends(t *testing.T) {
	for _, c := range []struct {
		name  string
		looks bool
		call  fuseproto.Request
	}{
		{"a read", true, fuseproto.Request{Opcode: fuseproto.OpRead, Size: 64}},
		{"a write past the size", true, fuseproto.Request{Opcode: fuseproto.OpWrite, Offset: 4, Size: 2, Data: []byte("nx")}},
		{"a write inside the size", false, fuseproto.Request{Opcode: fuseproto.OpWrite, Size: 2, Data: []byte("nx")}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, ino, _, commit := lateCommit(t, false, true)
			b := sessionNode(h, 8, gone)
			b.entry(b.lookup(meta.RootInode, "log"))
			fh := b.open(ino).Fh
			b.ok(b.write(ino, fh, 0, []byte("b"))) // It learns that no purge is pending.
			b.ok(b.send(lk(fuseproto.OpSetlkw, ino, fh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
			b.held = true
			c.call.NodeID, c.call.Fh = ino, fh
			u := b.send(c.call)
			if looks := len(b.reads) > 0; looks != c.looks {
				t.Fatalf("it asks the metadata: %t, want %t", looks, c.looks)
			}
			if c.looks {
				return
			}
			for b.step() {
			}
			b.held = false
			b.ok(u)
			h.apply(commit)
			b.ok(b.sync(fuseproto.OpFsync, ino, fh))
			d := sessionNode(h, 9, gone)
			d.entry(d.lookup(meta.RootInode, "log"))
			if got := string(d.read(ino, d.open(ino).Fh, 0, 64)); got != "nxselost" {
				t.Errorf("the file reads %q, want %q", got, "nxselost")
			}
		})
	}
}

// What recall.tla's CutSince, PurgedSince and PurgeFirst ask of the metadata: the commit of a fenced node, on its
// way since before a truncate to the size it compares, or a settle, is refused while the purge is pending and
// once it ended. The size alone would let it land.
func TestALateCommitIsRefusedOverACutAndASettle(t *testing.T) {
	for i := range 4 {
		settles, purged := i&1 != 0, i&2 != 0
		t.Run(fmt.Sprintf("a settle %t, its purge ended %t", settles, purged), func(t *testing.T) {
			h, ino, _, commit := lateCommit(t, false, false)
			if settles {
				a, f := h.attr(ino), meta.FS{Volume: vol}
				if err := f.Settle(ino, &a, 0); err != nil {
					t.Fatal(err)
				}
				if r := h.apply(&f.Txn); r.FailedCheck != -1 {
					t.Fatal(r)
				}
			} else {
				b := sessionNode(h, 8, gone)
				b.entry(b.lookup(meta.RootInode, "log"))
				b.resize(ino, 2)
				b.purgeNow(ino)
				b.resize(ino, 4)
			}
			if _, pending := h.purgeOf(ino); purged {
				h.purgeNow(ino)
			} else if !pending && settles {
				t.Fatal("no purge is pending")
			}
			if got := h.attr(ino).Size; got != 4 {
				t.Fatalf("the file holds %d bytes, want the 4 the commit compares", got)
			}
			if r := h.apply(commit); r.FailedCheck == -1 {
				t.Errorf("the late commit lands, and the file holds %d bytes", h.attr(ino).Size)
			}
		})
	}
}

// A fenced node held no lock, and its commit is on its way. Another node takes the file's lock, looks at the
// file, and only then does the commit reach the leader. It lands if the leader has not heard of the fence: the key names
// no fenced holder, so the lock's holder brings the leader no newer table. A lock promises nothing against a writer outside it.
func TestAFencedWritersLateCommitUnderAnotherNodesLock(t *testing.T) {
	still := gone
	still.Version, still.Acked, still.Live, still.Incs = 1, 1, []uint64{7, 8, 9}, []uint64{1, 1, 1}
	for _, c := range []struct {
		name  string
		table chunkstore.SessionTable
		lands bool
	}{{"the leader has not heard of the fence", still, true}, {"it has", gone, false}} {
		t.Run(c.name, func(t *testing.T) {
			h, ino, _, commit := lateCommit(t, false, false)
			b := sessionNode(h, 8, c.table)
			fh := b.open(ino).Fh
			b.ok(b.send(lk(fuseproto.OpSetlkw, ino, fh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
			if got := b.getattrSize(ino); got != 4 {
				t.Fatalf("the holder sees %d bytes, want 4", got)
			}
			if err := h.lateTo(commit, 7, 1, c.table, false); (err == nil) != c.lands {
				t.Errorf("the leader answers %v", err)
			}
			if got := h.attr(ino).Size; (got == 8) != c.lands {
				t.Errorf("under the other node's lock the file holds %d bytes", got)
			}
			if b.m.floor > c.table.Acked {
				t.Errorf("the lock names table %d, newer than the leader's", b.m.floor)
			}
		})
	}
}
