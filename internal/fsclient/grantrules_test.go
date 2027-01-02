package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Whatever call of another process a grant meets, a WRITE and a READ of the file, whose pages its drop waits for, are answered. Those calls
// whose answer could cut the page of the lock's holder wait for the grant, and a resize does not: the kernel would hold the inode meanwhile.
func TestNoCallBesideAGrantHoldsUpAWriteOrARead(t *testing.T) {
	db := []byte("db")
	set := func(s fuseproto.Setattr) fuseproto.Request {
		return fuseproto.Request{Opcode: fuseproto.OpSetattr, Setattr: s}
	}
	for _, c := range []struct {
		name  string
		waits bool
		r     fuseproto.Request
	}{
		{"getattr", true, fuseproto.Request{Opcode: fuseproto.OpGetattr}},
		{"lookup", true, fuseproto.Request{Opcode: fuseproto.OpLookup, NodeID: meta.RootInode, Name: db}},
		{"chmod", true, set(fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600})},
		{"utimes", true, set(fuseproto.Setattr{Valid: fuseproto.AttrMtime, Mtime: 3})},
		{"cut", false, set(fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 64})},
		{"grow", false, set(fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 8192})},
		{"link", true, fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, Name: []byte("l")}},
		{"open", false, fuseproto.Request{Opcode: fuseproto.OpOpen, Flags: 2}},
		{"open trunc", false, fuseproto.Request{Opcode: fuseproto.OpOpen, Flags: 2 | oTrunc}},
		{"create", false, fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: db, Flags: 2, Mode: 0o100644}},
		{"create trunc", false, fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: db, Flags: 2 | oTrunc, Mode: 0o100644}},
		{"unlink", false, fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: db}},
		{"fsync", false, fuseproto.Request{Opcode: fuseproto.OpFsync}},
	} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "db")
		h.write(ino, fh, 0, make([]byte, 4096))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
		h.keepDrops = true
		h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, 0, fuseproto.LockWrite, false))
		h.settle()
		if c.r.NodeID == 0 {
			c.r.NodeID = ino
		}
		c.r.OldNodeID, c.r.PID = ino, 9
		u := h.send(c.r)
		h.purgeEnds(ino)
		h.settle()
		w := h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 4, Data: []byte("abcd"), PID: 8})
		h.settle()
		r := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 4096, PID: 8})
		h.settle()
		if !answered(h, w) || !answered(h, r) {
			t.Errorf("%s: the WRITE is answered %v, the READ %v", c.name, answered(h, w), answered(h, r))
		}
		if answered(h, u) == c.waits {
			t.Errorf("%s: answered %v during the grant", c.name, !c.waits)
		}
		h.m.DropDone(&h.ctx, h.drops[0].Token, DropSized, &h.out)
		h.serve()
		h.settle()
		if !answered(h, u) {
			t.Errorf("%s: not answered after the grant", c.name)
		}
	}
}

// Answers wait for as long as a grant's thread may ask, however long the drop before took, and while the size is raised.
func TestAnswersWaitWhileTheSizeIsAskedOrRaisedAfterASlowDrop(t *testing.T) {
	for _, raise := range []bool{false, true} {
		h, ino, lock, stat := held(t)
		h.ctx.Now += grantHold
		h.m.SyncUnsynced(&h.ctx, &h.out)
		h.serve()
		h.settle()
		if !answered(h, stat) {
			t.Fatal("a stat waits longer than grantHold")
		}
		drop := h.drops[0].Token
		var grants []Read
		if raise {
			h.held = true
			h.m.DropDone(&h.ctx, drop, DropUnsized, &h.out)
			h.serve()
			grants, h.reads, h.held = h.reads, nil, false
		} else {
			u := h.send(fuseproto.Request{Opcode: fuseproto.OpGetxattr, NodeID: meta.RootInode, PID: 50, Name: []byte(fuseproto.GrantXattr(ino, drop))})
			h.settle()
			h.errno(u, ENODATA)
		}
		o := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, PID: 7})
		if h.settle(); answered(h, o) || answered(h, lock) {
			t.Errorf("raised %v: another process's stat is answered %v before the lock, the lock %v", raise, answered(h, o), answered(h, lock))
		}
		if h.reads = grants; !raise {
			h.m.DropDone(&h.ctx, drop, DropSized, &h.out)
			h.serve()
		}
		if h.settle(); !answered(h, o) || !answered(h, lock) {
			t.Errorf("raised %v: the stat is answered %v, the lock %v", raise, answered(h, o), answered(h, lock))
		}
	}
}

// startOf is a mount served by start inc of its daemon.
func startOf(t *testing.T, inc uint64) *mount {
	h := newMount(t, Config{})
	g := NewMount(h.m.cfg, inc)
	g.SetSession(&core.Context{Now: 1, Pool: h.ctx.Pool}, 7, meta.SessionLease, &MountOutput{})
	h.m = g.m
	h.m.left = meta.SessionLease
	h.m.node(meta.RootInode).attr = rootAttr
	return h
}

// The thread of a grant left from before the daemon's restart is refused by the next daemon, whose grants are for the same file and as many
// calls from its start: taken for the new grant's, its answer could be cut in after that grant.
func TestAThreadOfAPredecessorsGrantIsRefused(t *testing.T) {
	old, ino, _, _ := heldOf(t, startOf(t, 1))
	h, _, _, _ := heldOf(t, startOf(t, 2))
	for _, c := range []struct {
		of   *mount
		want fuseproto.Errno
	}{{old, EOPNOTSUPP}, {h, ENODATA}} {
		u := h.send(fuseproto.Request{Opcode: fuseproto.OpGetxattr, NodeID: meta.RootInode, PID: 50, Name: []byte(fuseproto.GrantXattr(ino, c.of.drops[0].Token))})
		h.settle()
		h.errno(u, c.want)
	}
}

// Where a grant leaves the kernel its size, as another node cut the file, its last byte can't be read or the holder is an older one, the
// kernel drops its attributes once more as the lock is granted: it takes no answer to a request from before.
func TestAGrantThatBringsNoSizeDropsTheAttributesAgain(t *testing.T) {
	for name, c := range map[string]struct {
		end   DropEnd
		grown bool
	}{"cut": {DropUnsized, false}, "its last byte unread": {DropUnsized, true}, "an older holder": {DropOld, true}} {
		h, ino, lock, _ := held(t)
		if c.grown {
			a := h.attr(ino)
			a.Size, a.Mtime = 64, a.Mtime+1
			h.setAttr(ino, a)
			h.data[ino] = make([]byte, 64)
		}
		h.noRoom, h.replies = func(c ChunkCall) bool { return c.Read }, nil
		h.m.DropDone(&h.ctx, h.drops[0].Token, c.end, &h.out)
		h.serve()
		h.settle()
		h.ok(lock)
		drop := fuseproto.AppendInvalInode(nil, ino, -1, 0)
		if !bytes.Equal(h.replies[0], drop) {
			t.Errorf("%s: the lock is granted with no drop of the attributes before it", name)
		}
	}
}

// A chmod read the attributes again before another node appended, and is answered them after this node has the lock: the first append under
// the lock reads the stored size all the same.
func TestAnOlderAnswerLeavesTheFirstAppendToFetch(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}})
	h.settleToTxn()
	h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	s := h.sent[0]
	h.sent = nil
	h.answerTxn(s)
	h.serve()
	rds, kvs := h.reads, make([][]meta.KV, len(h.reads))
	for i, rd := range rds {
		kvs[i] = h.scanNow(rd)
	}
	h.reads, h.held = nil, false
	b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: bfh, Size: 4, Data: []byte("bbbb"), Flags: openAppend}))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockUnlock, false)))
	b.settle()
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.held = true
	for i, rd := range rds {
		h.m.ReadDone(&h.ctx, rd.Token, kvs[i], &h.out)
	}
	h.serve()
	h.held = false
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 4, Data: []byte("aaaa"), Flags: openAppend}))
	h.settle()
	if got := string(h.data[ino]); got != "bbbbaaaa" {
		t.Errorf("the log is %q", got)
	}
}

// A lock asked behind a grant whose session ended has a grant of its own, for which another thread asks.
func TestAGrantAfterAnEndedOneHasItsOwnThread(t *testing.T) {
	h, ino, first, _ := held(t)
	ask := func(pid uint32) uint64 {
		u := h.send(fuseproto.Request{Opcode: fuseproto.OpGetxattr, NodeID: meta.RootInode, PID: pid, Name: []byte(fuseproto.GrantXattr(ino, h.drops[len(h.drops)-1].Token))})
		h.settle()
		return u
	}
	h.errno(ask(50), ENODATA)
	for _, k := range lockKeys(h, ino) { // The fence frees them.
		key, err := meta.AppendKey(nil, &k)
		if err != nil {
			t.Fatal(err)
		}
		h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
	}
	h.m.SetSession(9, &h.out)
	h.serve()
	h.send(lk(fuseproto.OpSetlkw, ino, h.open(ino).Fh, 2, 8, 8, fuseproto.LockWrite, false))
	h.settle()
	h.m.DropDone(&h.ctx, h.drops[0].Token, DropSized, &h.out)
	h.serve()
	h.settle()
	h.errno(first, EIO)
	if len(h.drops) != 2 {
		t.Fatalf("%d grants waited for a drop", len(h.drops))
	}
	h.errno(ask(51), ENODATA)
}

// A process without the lock asks for the attributes after the grant's drop and is answered once the lock is granted, and its thread cuts the
// pages late, with the lock holder's append in them. A grant that brought the size leaves it nothing to cut; one that kept the old size has the
// record stored as zeros, with no mapped write in play.
func TestAnAnswerAfterAGrantCutsNoAppend(t *testing.T) {
	for _, p := range []plants{{}, {lockKeepsKernelSize: true}} {
		lost := 0
		for seed := range uint64(16) {
			r := newRig(t, p, sim.Linux6_12a)
			r.stored(1)
			a, b, c := r.k.Process(1), r.k.Process(2), r.k.Process(3)
			for _, q := range []*sim.Process{a, b, c} {
				q.Open("f", 0o2002)
				r.settle()
			}
			a.Read(0, rec)
			r.settle()
			r.stored(2)
			r.now += 2_000_000
			a.Lock(true)
			r.settle()
			r.k.Lag(core.NewRand(seed))
			b.Read(0, rec)
			r.h.kernel(r.k, -1)
			c.Read(0, rec)
			r.settle()
			a.Append(words(9, 2*rec, rec))
			r.now += 20_000
			r.settle()
			if a.Busy() || a.Errno != 0 {
				t.Fatalf("seed %d: the append is busy %v, errno %d", seed, a.Busy(), a.Errno)
			}
			if got := r.h.data[r.ino]; len(got) != 3*rec || !bytes.Equal(got[2*rec:], words(9, 2*rec, rec)) {
				lost++
			}
		}
		if lost > 0 != p.lockKeepsKernelSize {
			t.Errorf("lockKeepsKernelSize %v: %d of 16 appends were not stored as written", p.lockKeepsKernelSize, lost)
		}
	}
}
