package fsclient

import (
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// unlockedFiles is n files session 9 has open and never locked, and what the mount lists for a successor.
func unlockedFiles(t *testing.T, n int) (h *mount, hs []Handle) {
	h = newMount(t, Config{})
	c := sessionNode(h, 9, chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 8, 9}})
	for i := range n {
		c.create(meta.RootInode, fmt.Sprintf("u%d", i))
	}
	return h, c.m.Handles(nil)
}

func (r *rolledBack) mkdir(name string) uint64 {
	return r.ask(fuseproto.Request{Opcode: fuseproto.OpMkdir, NodeID: meta.RootInode, Name: []byte(name), Mode: 0o755})
}

func (r *rolledBack) fence() {
	r.table = chunkstore.SessionTable{Version: 4, Acked: 4, Next: 11, Live: []uint64{8, 10}, Incs: []uint64{1, 1}}
	r.serves(10)
}

// The session ended while the node was down, longer than its 10 s lease, and nobody ever locked a file: the mount's changes go through.
func TestAnOlderStateOfAFencedSessionRefusesNothingWhereNobodyLocked(t *testing.T) {
	h, hs := unlockedFiles(t, 1)
	r := rollBack(t, h, plants{}, hs, nil)
	r.unique = 1 << 40
	r.fence()
	r.want("a mkdir on a mount where nobody ever locked a file ("+r.g.Refusing()+")", r.mkdir("d"), 0)
}

// A daemon that adopted an older state dies before its scans answer; its successor reads that daemon's last state, so without
// ResumeOlder, and nobody ever locked a file: the mount's changes go through.
func TestARestartInDoubtRefusesNothingWhereNobodyLocked(t *testing.T) {
	h, hs := unlockedFiles(t, 1)
	first := rollBack(t, h, plants{}, hs, nil)
	first.held = true
	first.serves(9)
	r := rollBack(t, h, plants{}, nil, nil)
	r.unique, r.g.older = 1<<40, false
	r.g.adoptedLocks = nil
	r.g.Resume(9, 3, fuseproto.Params{}, first.g.Handles(nil), first.g.Locks(nil), 0)
	r.table = chunkstore.SessionTable{Version: 4, Acked: 4, Next: 10, Live: []uint64{8, 9}, Incs: []uint64{1, 3}}
	r.unique = 1 << 40
	r.serves(9)
	r.want("a mkdir on a mount where nobody ever locked a file ("+r.g.Refusing()+")", r.mkdir("d"), 0)
}

// The metadata of one open file does not answer, as with its group without a leader: requests of other files are served.
func TestOneUnansweredScanHoldsNoOtherFile(t *testing.T) {
	h, hs := unlockedFiles(t, 2)
	r := rollBack(t, h, plants{}, hs, nil)
	r.held = true
	r.unique = 1 << 40
	r.serves(9)
	r.held = false
	t.Logf("%d scans sent", len(r.kept))
	for i := range r.kept[1:] {
		r.act(&r.kept[1+i])
	}
	r.answer()
	for range 100 {
		r.ctx.Now += core.Tick(1_000_000)
		r.g.SetSession(r.ctx, 9, meta.SessionLease, r.out)
		r.answer()
	}
	if len(r.g.waiting) != 0 {
		t.Fatal("requests held before any came")
	}
	w := r.write(hs[1].Ino, hs[1].Fh)
	r.want("100 s later, a write of the file whose scans answered", w, 0)
}

// The copy lists a file closed in the predecessor's last pass, on which another process holds a lock the copy lists: once that
// process closed it too, no process has the file open.
func TestAHandleClosedInTheLastPassRefusesNothingOnceTheLockIsGone(t *testing.T) {
	a := newMount(t, Config{})
	c := sessionNode(a, 9, chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 8, 9}})
	ino, fh := c.create(meta.RootInode, "f")
	c.open(ino)
	c.ok(c.send(lk(fuseproto.OpSetlk, ino, fh, 5, 0, wholeFile, fuseproto.LockWrite, false)))
	r := rollBack(t, a, plants{}, c.m.Handles(nil), c.m.Locks(nil))
	r.unique = 1 << 40
	r.serves(9)
	r.ask(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 5})
	r.ask(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})
	r.want("a mkdir with no file open ("+r.g.Refusing()+")", r.mkdir("d"), 0)
}

// How long the event loop is busy to adopt REVIEW_HANDLES open files, nobody locking, with the older state and planted as before the change.
func TestReviewTimeToAdoptManyOpenFiles(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("REVIEW_HANDLES"))
	if n == 0 {
		t.Skip("set REVIEW_HANDLES")
	}
	h, hs := unlockedFiles(t, n)
	for _, p := range []plants{{unlistedTrusted: true}, {}} {
		r := rollBack(t, h, p, hs, nil)
		r.unique, r.held = 1<<40, true
		start := time.Now()
		r.serves(9)
		t.Logf("before any scan answered: %v, %d scans, state of %d locks", time.Since(start), len(r.kept), len(r.g.Locks(nil)))
		r.held = false
		for i := range r.kept {
			r.act(&r.kept[i])
		}
		r.answer()
		t.Logf("%d open files, trusted %v: %v, refusing %q", n, p.unlistedTrusted, time.Since(start), r.g.Refusing())
		r.want("a mkdir", r.mkdir(fmt.Sprintf("d%v", p.unlistedTrusted)), 0)
	}
}

// Every way a process may change the file or its name after the adoption fails, as does a write under the lock taken again, through
// another open file, or beside a lock of the other kind.
func TestNoRequestChangesAFileUnderAnUnlistedLock(t *testing.T) {
	h, ino, fh, hs := lockedSinceTheCopy(t)
	r := rollBack(t, h, plants{}, hs, nil)
	r.unique = 1 << 40
	r.serves(9)
	u := r.ask(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino, Flags: 2})
	r.want("an open", u, 0)
	again := r.opened[u].Fh
	for _, owner := range []uint64{5, 6} {
		for _, flock := range []bool{false, true} {
			rq := lk(fuseproto.OpSetlk, ino, again, owner, 0, wholeFile, fuseproto.LockWrite, flock)
			u := r.ask(rq)
			t.Logf("lock owner %d flock %v: answered %v", owner, flock, r.replies[u])
			r.want("a write after it", r.write(ino, again), EIO)
			r.want("a write through the old file", r.write(ino, fh), EIO)
		}
	}
	u = r.ask(lk(fuseproto.OpSetlk, ino, fh, 5, 0, wholeFile, fuseproto.LockUnlock, false))
	r.want("the unlock", u, 0)
	r.want("a write after the unlock", r.write(ino, fh), EIO)
	for what, rq := range map[string]fuseproto.Request{
		"O_TRUNC":  {Opcode: fuseproto.OpOpen, NodeID: ino, Flags: 0o1002},
		"truncate": {Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}},
		"copy":     {Opcode: fuseproto.OpCopyFileRange, NodeID: ino, Fh: again},
		"unlink":   {Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")},
		"rename":   {Opcode: fuseproto.OpRename, NodeID: meta.RootInode, Name: []byte("x"), NewDir: meta.RootInode, NewName: []byte("f")},
		"create":   {Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Flags: 0o1002},
	} {
		r.want(what, r.ask(rq), EIO)
	}
	if len(r.updates) != 0 {
		t.Fatalf("the mount sent %d chunk writes", len(r.updates))
	}
}

// A write that comes while the scans are out waits for them, and is not refused where nobody locked.
func TestAWriteDuringTheScansWaits(t *testing.T) {
	h, hs := unlockedFiles(t, 1)
	r := rollBack(t, h, plants{}, hs, nil)
	r.unique, r.held = 1<<40, true
	r.serves(9)
	w := r.write(hs[0].Ino, hs[0].Fh)
	r.held = false
	for i := range r.kept {
		r.act(&r.kept[i])
	}
	r.answer()
	r.want("the write", w, 0)
}

// A flock the older copy lacks is refused as a POSIX lock is.
func TestAFlockTheOlderStateLacksIsRefused(t *testing.T) {
	h := newMount(t, Config{})
	c := sessionNode(h, 9, chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 8, 9}})
	ino, fh := c.create(meta.RootInode, "f")
	hs := c.m.Handles(nil)
	c.ok(c.send(lk(fuseproto.OpSetlk, ino, fh, 5, 0, wholeFile, fuseproto.LockWrite, true)))
	r := rollBack(t, h, plants{}, hs, nil)
	r.unique = 1 << 40
	r.serves(9)
	r.want("the write", r.write(ino, fh), EIO)
}

// The daemon that adopted the older state freed the lock's key and restarts: its successor finds no key, and refuses the write still.
func TestASuccessorOfTheAdoptingDaemonStillRefuses(t *testing.T) {
	h, ino, fh, hs := lockedSinceTheCopy(t)
	first := rollBack(t, h, plants{}, hs, nil)
	first.serves(9)
	r := rollBack(t, h, plants{}, nil, nil)
	r.g.adoptedLocks, r.g.older = nil, false
	r.g.Resume(9, 3, fuseproto.Params{}, first.g.Handles(nil), first.g.Locks(nil), 0)
	r.unique = 1 << 40
	r.table = chunkstore.SessionTable{Version: 4, Acked: 4, Next: 10, Live: []uint64{8, 9}, Incs: []uint64{1, 3}}
	r.serves(9)
	r.want("the write", r.write(ino, fh), EIO)
}
