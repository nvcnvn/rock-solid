package fsclient

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// rolledBack is the mount of session 9 whose daemon started on an older copy of its predecessor's
// state (-adopt-older-state), over the metadata of h; updates are the chunk writes it sent.
type rolledBack struct {
	t       *testing.T
	h       *mount
	g       *Mount
	ctx     *core.Context
	out     *MountOutput
	unique  uint64
	replies map[uint64]fuseproto.Errno
	opened  map[uint64]fuseproto.Open
	updates []chunkstore.Update
	table   chunkstore.SessionTable
	// held keeps the metadata Reads the mount sends in kept, unanswered.
	held bool
	kept []core.Action
	// asksAt is when the mount next asks a metadata voter again, 0 for never.
	asksAt core.Tick
}

// rollBack starts it with the copy's handles hs and locks ls, its node's table not yet
// acknowledging the version that freed the file's lock.
func rollBack(t *testing.T, h *mount, p plants, hs []Handle, ls []Lock) *rolledBack {
	r := &rolledBack{t: t, h: h, ctx: &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}, out: &MountOutput{},
		replies: map[uint64]fuseproto.Errno{}, opened: map[uint64]fuseproto.Open{}}
	r.g = NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	r.g.plant = p
	r.g.Resume(9, 2, fuseproto.Params{}, hs, ls, 0)
	r.g.ResumeOlder()
	r.table = chunkstore.SessionTable{Version: 3, Acked: 1, Next: 10, Live: []uint64{8, 9}, Incs: []uint64{1, 2}}
	return r
}

// serves gives the mount its session, tables and lease, and answers what it asks.
func (r *rolledBack) serves(session uint64) {
	r.g.Settled()
	tbl := runTable()
	for range 2 {
		r.g.SetSessions(&r.table)
		r.g.SetSession(r.ctx, session, meta.SessionLease, r.out)
		mapMount(r.ctx, r.g, r.out)
		r.g.SetTable(r.ctx, &tbl, nil, r.out)
	}
	r.answer()
}

func (r *rolledBack) answer() {
	r.t.Helper()
	for {
		acts, replies := r.out.Actions, r.out.Replies
		r.out.Actions, r.out.Replies = nil, nil
		if len(acts) == 0 && len(replies) == 0 {
			if r.asksAt == 0 {
				return
			}
			r.ctx.Now, r.asksAt = max(r.ctx.Now, r.asksAt), 0
			r.g.OnEvent(r.ctx, &core.Event{Kind: core.EvTimer, Timer: MountTimer}, r.out)
			continue
		}
		for ; len(replies) > 0; replies = replies[binary.LittleEndian.Uint32(replies):] {
			u := binary.LittleEndian.Uint64(replies[8:])
			r.replies[u] = fuseproto.Errno(-int32(binary.LittleEndian.Uint32(replies[4:])))
			if o, err := fuseproto.DecodeOpen(replies[fuseproto.OutHeaderSize:binary.LittleEndian.Uint32(replies)]); err == nil {
				r.opened[u] = o
			}
		}
		for i := range acts {
			r.act(&acts[i])
		}
	}
}

func (r *rolledBack) act(a *core.Action) {
	r.t.Helper()
	if a.Kind == core.ActSetTimer && a.Timer == MountTimer {
		r.asksAt = a.At
	}
	if a.Kind != core.ActNetSend {
		return
	}
	if !a.Msg.Group() {
		var u chunkstore.Update
		var rd chunkstore.Read
		var rp chunkstore.Response
		if frame, data := chunkstore.Frame(r.ctx.Pool, &a.Msg); chunkstore.DecodeUpdate(frame, data, &u) == nil {
			r.updates = append(r.updates, u)
			rp = chunkstore.Response{Kind: chunkstore.KindReply, ID: u.ID, Version: chunkstore.MakeVersion(1, uint32(len(r.updates)))}
		} else if chunkstore.DecodeRead(frame, data, &rd) == nil {
			rp = chunkstore.Response{Kind: chunkstore.KindReadReply, ID: rd.ID, Version: chunkstore.MakeVersion(1, 1)}
		} else {
			return
		}
		ev := core.Event{Kind: core.EvNetRecv, Peer: a.Peer}
		if rp.Kind == chunkstore.KindReadReply {
			b, err := r.ctx.Pool.AllocZeroed(int((rd.Off%core.BlockSize + rd.Len + core.BlockSize - 1) / core.BlockSize * core.BlockSize))
			if err != nil {
				r.t.Fatal(err)
			}
			ev.Msg.Buf = b
		}
		ev.Msg.Len = uint16(len(chunkstore.AppendResponse(ev.Msg.Body[:0], &rp)))
		r.g.OnEvent(r.ctx, &ev, r.out)
		return
	}
	group, kind, token, _ := meta.Peek(&a.Msg)
	var m core.Msg
	var err error
	switch kind {
	case meta.KindRead:
		if r.held && token != 0 {
			r.kept = append(r.kept, *a)
			return
		}
		var rd meta.Read
		var res meta.ScanResult
		if err = meta.DecodeRead(r.ctx.Pool, &a.Msg, &rd); err == nil {
			err = r.h.s.Scan(rd.Start, rd.End, rd.Limit, &res)
		}
		if err == nil {
			err = meta.EncodeReadAnswer(r.ctx.Pool, group, &meta.ReadAnswer{Token: token, KVs: res.KVs}, &m)
		}
	case meta.KindTxn:
		var txn meta.Txn
		ans := meta.Answer{Token: token}
		if err = meta.DecodeTxn(r.ctx.Pool, &a.Msg, &txn); err == nil {
			err = r.h.s.Apply(&txn, &ans.Result)
		}
		if err == nil {
			err = meta.EncodeAnswer(r.ctx.Pool, group, &ans, &m)
		}
	default:
		return
	}
	if err != nil {
		r.t.Fatal(err)
	}
	r.g.OnEvent(r.ctx, &core.Event{Kind: core.EvNetRecv, Peer: a.Peer, Msg: m}, r.out)
}

// ask hands the mount rq of the kernel's, and answers what it asks.
func (r *rolledBack) ask(rq fuseproto.Request) uint64 {
	r.t.Helper()
	r.unique += 2
	rq.Unique = r.unique
	if err := r.g.Request(r.ctx, int64(r.unique), fuseproto.AppendRequest(nil, &rq), r.out); err != nil {
		r.t.Fatal(err)
	}
	r.answer()
	return rq.Unique
}

func (r *rolledBack) write(ino, fh uint64) uint64 {
	return r.ask(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 64, Data: words(5, 0, 64)})
}

func (r *rolledBack) want(what string, unique uint64, errno fuseproto.Errno) {
	r.t.Helper()
	if e, ok := r.replies[unique]; !ok || e != errno {
		r.t.Fatalf("%s: answered %v with errno %d, want %d", what, ok, e, errno)
	}
}

// lockedSinceTheCopy is a file a process of session 9 locked after the copy of the state, hs, was
// written, the file open: session 7 held the lock and was fenced at version 2, session 8 freed its
// key and unlocked, so the lock's floor is 2.
func lockedSinceTheCopy(t *testing.T) (h *mount, ino, fh uint64, hs []Handle) {
	a := newMount(t, Config{})
	ino, afh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, afh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	b := sessionNode(a, 8, chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{8, 9}})
	bfh := b.open(ino).Fh
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 3, 0, wholeFile, fuseproto.LockUnlock, false)))
	c := sessionNode(a, 9, chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 8, 9}})
	fh = c.open(ino).Fh
	hs = c.m.Handles(nil)
	c.ok(c.send(lk(fuseproto.OpSetlk, ino, fh, 5, 0, wholeFile, fuseproto.LockWrite, false)))
	if f := heldFloor(c); f != 2 {
		t.Fatalf("the lock's holder names floor %d, want 2", f)
	}
	return a, ino, fh, hs
}

// A process took a lock after the copy of the state its restarted daemon adopts (#454). It relies on
// a lock the daemon does not know, so its write fails: sent, it would name floor 1, and a store that
// lacks the fence of session 7 would order 7's late write after it (chunkstore's
// TestAWriteBelowItsLocksFloorIsOverwrittenByTheFencedHolders).
func TestAProcessWhoseLockTheOlderStateLacksWritesNothing(t *testing.T) {
	h, ino, fh, hs := lockedSinceTheCopy(t)
	r := rollBack(t, h, plants{}, hs, nil)
	w := r.write(ino, fh)
	r.serves(9)
	r.want("the process's write", w, EIO)
	if len(r.updates) != 0 {
		t.Fatalf("the mount sent %d chunk writes, the first with floor %d", len(r.updates), r.updates[0].Floor)
	}
}

// The daemon frees the key of the lock its state lacks, so another node takes the lock and writes;
// the process that still relies on it changes nothing after.
func TestTheHolderAfterALockTheOlderStateLacksIsNotOverwritten(t *testing.T) {
	h, ino, fh, hs := lockedSinceTheCopy(t)
	r := rollBack(t, h, plants{}, hs, nil)
	r.serves(9)
	b := sessionNode(h, 8, chunkstore.SessionTable{Version: 3, Acked: 3, Next: 10, Live: []uint64{8, 9}, Incs: []uint64{1, 2}})
	bfh := b.open(ino).Fh
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 6, 0, wholeFile, fuseproto.LockWrite, false)))
	if f := heldFloor(b); f < 3 {
		t.Fatalf("the next holder names floor %d, below version 3 that lists the successor", f)
	}
	b.ok(b.write(ino, bfh, 0, words(6, 0, 64)))
	r.want("the old process's write", r.write(ino, fh), EIO)
	if len(r.updates) != 0 {
		t.Fatalf("the mount sent %d chunk writes under a lock session 8 holds", len(r.updates))
	}
}

// The sessions model's neg-unlisted-lock-write: a daemon that takes the older copy for its
// predecessor's last state sends the process's write, naming a floor below its lock's.
func TestPlantedUnlistedTrustedWritesBelowTheLocksFloor(t *testing.T) {
	h, ino, fh, hs := lockedSinceTheCopy(t)
	r := rollBack(t, h, plants{unlistedTrusted: true}, hs, nil)
	r.write(ino, fh)
	r.serves(9)
	if len(r.updates) != 1 || r.updates[0].Floor != 1 {
		t.Fatalf("planted, the mount sent %+v, want one write with floor 1", r.updates)
	}
}

// A process that locks nothing loses nothing to the adoption: its write, resent while the daemon
// still looks for the session's keys, waits for them and goes through.
func TestAnOlderStateRefusesNoWriteWhereTheSessionHoldsNoLock(t *testing.T) {
	a := newMount(t, Config{})
	c := sessionNode(a, 9, chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 8, 9}})
	ino, fh := c.create(meta.RootInode, "g")
	r := rollBack(t, a, plants{}, c.m.Handles(nil), nil)
	w := r.write(ino, fh)
	r.serves(9)
	if len(r.updates) != 1 {
		t.Fatalf("the mount sent %d chunk writes, want 1; refusing: %q", len(r.updates), r.g.Refusing())
	}
	r.want("the write", w, 0)
	if ls := r.g.Locks(nil); len(ls) != 0 {
		t.Fatalf("the mount's state lists locks %+v", ls)
	}
}

// The mount's lease ends while its scan of the lock keys is on its way, session 8 takes the lock once
// session 9's fence is acknowledged, and the scan's answer finds no key of session 9: that says
// nothing of the process's lock, and its write under the mount's next session fails.
func TestAScanAnsweredPastTheLeaseClearsNoUnlistedLock(t *testing.T) {
	h, ino, _, hs := lockedSinceTheCopy(t)
	r := rollBack(t, h, plants{}, hs, nil)
	r.held = true
	r.serves(9)
	if len(r.kept) == 0 {
		t.Fatal("the mount sent no scan of the lock keys")
	}
	b := sessionNode(h, 8, chunkstore.SessionTable{Version: 4, Acked: 4, Next: 11, Live: []uint64{8, 10}, Incs: []uint64{1, 1}})
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 6, 0, wholeFile, fuseproto.LockWrite, false)))
	r.ctx.Now += 2 * meta.SessionLease
	r.held = false
	for i := range r.kept {
		r.act(&r.kept[i])
	}
	r.table = chunkstore.SessionTable{Version: 4, Acked: 4, Next: 11, Live: []uint64{8, 10}, Incs: []uint64{1, 1}}
	r.serves(10)
	u := r.ask(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino, Flags: 2})
	r.want("an open", u, 0)
	r.want("a write under the lock session 8 holds", r.write(ino, r.opened[u].Fh), EIO)
}

// The refusal lasts until the process closes its file, across a fence of the session and another
// restart, whose state lists it; then the mount's changes go through again.
func TestAnUnlistedLockIsRefusedUntilItsFileCloses(t *testing.T) {
	for _, fenced := range []bool{false, true} {
		h, ino, fh, hs := lockedSinceTheCopy(t)
		r := rollBack(t, h, plants{}, hs, nil)
		if !fenced {
			r.serves(9)
		} else {
			// The resumed session was fenced before the mount served: its key may be gone, and
			// tells nothing.
			r.table = chunkstore.SessionTable{Version: 4, Acked: 4, Next: 11, Live: []uint64{8, 10}, Incs: []uint64{1, 1}}
			r.serves(10)
		}
		u := r.ask(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino, Flags: 2})
		r.want("an open", u, 0)
		again := r.opened[u].Fh
		r.want("a write through a later open", r.write(ino, again), EIO)
		left := slices.DeleteFunc(r.g.Locks(nil), func(l Lock) bool { return !l.Left })
		if len(left) == 0 || r.g.Refusing() == "" {
			t.Fatalf("fenced %v: the state lists left locks %+v, refusing %q", fenced, left, r.g.Refusing())
		}
		r.ask(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 5})
		r.ask(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})
		if why := r.g.Refusing(); why != "" {
			t.Fatalf("fenced %v: with the file closed the mount still refuses: %s", fenced, why)
		}
		r.want("a write once the process closed the file", r.write(ino, again), 0)
	}
}
