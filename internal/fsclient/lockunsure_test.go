package fsclient

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// A node whose change of its lock key landed, though the store's answer was an error, relies on the key no more: state in, one
// process holding a file's lock and another of its node waiting for it; events, the first lets go or downgrades, the store applies
// that and answers an error, and another node takes the lock; state out, no process of the node is given a lock that the other
// node's excludes, until that one is let go of.
func TestALockWhoseReleaseLandedUnansweredIsNotGivenOutAgain(t *testing.T) {
	for name, c := range map[string]struct {
		r     fuseproto.Request
		other uint32
	}{
		"close":     {fuseproto.Request{Opcode: fuseproto.OpFlush, LockOwner: 1}, fuseproto.LockWrite},
		"unlock":    {lk(fuseproto.OpSetlk, 0, 0, 1, 0, wholeFile, fuseproto.LockUnlock, false), fuseproto.LockWrite},
		"downgrade": {lk(fuseproto.OpSetlk, 0, 0, 1, 0, wholeFile, fuseproto.LockRead, false), fuseproto.LockRead},
	} {
		for _, err := range []error{meta.ErrHalted, meta.ErrMalformed} {
			t.Run(name+"/"+err.Error(), func(t *testing.T) {
				a := newMount(t, Config{})
				b := otherNode(a)
				ino, fh := a.create(meta.RootInode, "f")
				a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
				w := a.send(lk(fuseproto.OpSetlkw, ino, a.open(ino).Fh, 2, 0, wholeFile, fuseproto.LockWrite, false))
				a.held = true
				c.r.NodeID, c.r.Fh = ino, fh
				a.send(c.r)
				for len(a.sent) == 0 {
					rd := a.reads[0]
					a.reads = a.reads[1:]
					a.answerRead(rd)
					a.serve()
				}
				s := a.sent[0]
				a.sent = nil
				var res meta.Result
				if err := a.s.Apply(s.Txn, &res); err != nil || res.FailedCheck >= 0 {
					t.Fatal(err, res)
				}
				bh := b.open(ino).Fh
				b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 3, 0, wholeFile, c.other, false)))
				a.m.TxnDone(&a.ctx, s.Token, nil, err, &a.out)
				a.serve()
				a.settle()
				for range 20 {
					if !a.pollOnce() {
						break
					}
				}
				if answered(a, w) {
					t.Fatalf("a process is given the lock while another node holds it: keys %+v", lockKeys(a, ino))
				}
				if name != "close" {
					u := a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
					for !answered(a, u) {
						a.settle()
						a.pollOnce()
					}
					a.errno(u, EAGAIN)
					return
				}
				b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 3, 0, wholeFile, fuseproto.LockUnlock, false)))
				for !answered(a, w) && a.pollOnce() {
				}
				a.ok(w)
			})
		}
	}
}

// landedUnanswered has a's kernel send r, whose change of the key the store applies and answers with err once between ran.
func landedUnanswered(t *testing.T, a *mount, r fuseproto.Request, err error, between func()) uint64 {
	t.Helper()
	a.held = true
	u := a.send(r)
	for len(a.sent) == 0 {
		rd := a.reads[0]
		a.reads = a.reads[1:]
		a.answerRead(rd)
		a.serve()
	}
	s := a.sent[0]
	a.sent = nil
	var res meta.Result
	if err := a.s.Apply(s.Txn, &res); err != nil || res.FailedCheck >= 0 {
		t.Fatal(err, res)
	}
	between()
	a.m.TxnDone(&a.ctx, s.Token, nil, err, &a.out)
	a.serve()
	a.settle()
	a.held = false
	return u
}

// polled serves a's reads, polls too, until u is answered, and returns its errno.
func polled(a *mount, u uint64) int32 {
	for a.settle(); !answered(a, u) && a.pollOnce(); {
		a.settle()
	}
	errno, _ := a.reply(u)
	return errno
}

// sharedBesideExclusive has a process unlock its lock had, or ask for a shared one in its place, as the store applies that, gives
// another node the exclusive lock where it may and answers an error; restarts the daemon or not; and reports whether the process is then given a shared lock
// beside the other node's.
func sharedBesideExclusive(t *testing.T, p plants, had, to uint32, flock, restart bool, err error) bool {
	a := newMount(t, Config{})
	a.m.plant = p
	b := otherNode(a)
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, had, flock)))
	bh := b.open(ino).Fh
	u := landedUnanswered(t, a, lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, to, flock), err, func() {
		if to == fuseproto.LockUnlock {
			b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 3, 0, wholeFile, fuseproto.LockWrite, flock)))
		}
	})
	a.errno(u, EIO)
	if restart {
		hs, ls := a.m.Handles(nil), a.m.Locks(nil)
		a.successor(hs, ls)
		a.m.plant = p
		a.settle()
	}
	s := a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, flock))
	granted := polled(a, s) == 0
	if to != fuseproto.LockUnlock {
		if !granted {
			t.Errorf("a shared lock whose key the store holds is refused: keys %+v", lockKeys(a, ino))
		}
		granted = polled(b, b.send(lk(fuseproto.OpSetlk, ino, bh, 3, 0, wholeFile, fuseproto.LockWrite, flock))) == 0
	}
	return granted
}

// A process whose unlock or downgrade landed though it was told that it failed is given no shared lock beside another node's
// exclusive one, nor another node an exclusive one beside its shared one; nor once its daemon restarted, whose successor reads of its state only that the process holds the lock.
func TestNoSharedLockBesideAnothersExclusiveAfterAChangeThatLanded(t *testing.T) {
	for _, flock := range []bool{false, true} {
		for _, restart := range []bool{false, true} {
			for _, c := range [][2]uint32{{fuseproto.LockWrite, fuseproto.LockUnlock}, {fuseproto.LockRead, fuseproto.LockUnlock}, {fuseproto.LockWrite, fuseproto.LockRead}} {
				for _, err := range []error{meta.ErrHalted, meta.ErrMalformed} {
					if sharedBesideExclusive(t, plants{}, c[0], c[1], flock, restart, err) {
						t.Errorf("flock %v, restart %v, lock type %d to %d, %v: a shared and an exclusive lock on two nodes", flock, restart, c[0], c[1], err)
					}
				}
			}
		}
	}
}

// Planted, a downgrade under an unsure key is granted over another node's key, or any lock from memory.
func TestPlantedUnsureKeysGiveASharedLockBesideAnothersExclusive(t *testing.T) {
	if !sharedBesideExclusive(t, plants{unsureGranted: true}, fuseproto.LockWrite, fuseproto.LockUnlock, false, false, meta.ErrHalted) {
		t.Error("unsureGranted: the shared lock is refused")
	}
	if !sharedBesideExclusive(t, plants{unsureTrusted: true}, fuseproto.LockRead, fuseproto.LockUnlock, false, false, meta.ErrHalted) {
		t.Error("unsureTrusted: the shared lock is refused")
	}
}

// acquireLeft has a process that holds had, LockUnlock for nothing, ask for a lock of typ that lands and is answered with an error,
// while another process of its node reads under a shared lock when beside, and returns the session's keys once the mount is quiet.
func acquireLeft(t *testing.T, p plants, had, typ uint32, flock, beside bool, err error) []meta.Key {
	a := newMount(t, Config{})
	a.m.plant = p
	ino, fh := a.create(meta.RootInode, "f")
	fh2 := a.open(ino).Fh
	end := uint64(wholeFile)
	if beside {
		a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 9, 9, fuseproto.LockRead, false)))
		end = 8
	}
	if had != fuseproto.LockUnlock {
		a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, end, had, flock)))
	}
	a.errno(landedUnanswered(t, a, lk(fuseproto.OpSetlk, ino, fh, 1, 0, end, typ, flock), err, func() {}), EIO)
	for a.settle(); a.pollOnce(); a.settle() {
	}
	if n := a.m.Pending(); n != 0 {
		t.Fatalf("%d requests in hand", n)
	}
	return sessionKeys(a, ino)
}

// A lock request that landed though its process was told that it failed leaves the session the key its processes' locks
// need, none when they hold none: another node waits for nobody.
func TestALockThatLandedUnansweredLeavesNoKeyNobodyNeeds(t *testing.T) {
	for _, c := range []struct {
		name          string
		had, typ      uint32
		flock, beside bool
		want          byte
	}{
		{"shared", fuseproto.LockUnlock, fuseproto.LockRead, false, false, 0},
		{"exclusive", fuseproto.LockUnlock, fuseproto.LockWrite, false, false, 0},
		{"flock", fuseproto.LockUnlock, fuseproto.LockWrite, true, false, 0},
		{"upgrade", fuseproto.LockRead, fuseproto.LockWrite, false, false, meta.LockShared},
		{"flock upgrade", fuseproto.LockRead, fuseproto.LockWrite, true, false, 0},
		{"beside a reader", fuseproto.LockUnlock, fuseproto.LockWrite, false, true, meta.LockShared},
	} {
		for _, err := range []error{meta.ErrHalted, meta.ErrMalformed} {
			ks := acquireLeft(t, plants{}, c.had, c.typ, c.flock, c.beside, err)
			if c.want == 0 && len(ks) != 0 || c.want != 0 && (len(ks) != 1 || ks[0].Mode != c.want) {
				t.Errorf("%s, %v: the session keeps keys %+v, want mode %d", c.name, err, ks, c.want)
			}
		}
	}
	if ks := acquireLeft(t, plants{unsureLeft: true}, fuseproto.LockUnlock, fuseproto.LockWrite, false, false, meta.ErrHalted); len(ks) != 1 {
		t.Errorf("planted unsureLeft leaves keys %+v", ks)
	}
}

// failTxn answers one in three of n's changes of a lock key with an error, three in four of those once they landed, and reports
// whether it did. A settle gets only errors that clear: one refused for good leaves its key until the file's next lock, by design.
func (r *lockRun) failTxn(n *lockNode, s TxnSend) bool {
	if !slices.ContainsFunc(s.Txn.Ops, func(op meta.Op) bool {
		var k meta.Key
		return (op.Kind == meta.OpPut || op.Kind == meta.OpDelete) && meta.DecodeKey(op.Key, &k) == nil && k.Tag == meta.InodeLock
	}) || r.errs.IntN(3) != 0 {
		return false
	}
	h, w := n.h, n.h.m.waits[s.Token]
	if r.errs.IntN(4) != 0 {
		res := r.apply(n, s.Txn)
		r.floorKept(n, s.Txn, res)
		r.landed++
	} else {
		r.lost++
	}
	errs := []error{meta.ErrHalted, meta.ErrGroupGone, meta.ErrMalformed}
	if w.o.req.Unique == 0 {
		errs = errs[:2]
	}
	err := errs[r.errs.IntN(len(errs))]
	for _, o := range r.owners {
		o.failed = o.failed || r.nodes[o.node] == n && o.pending.Unique != 0 && o.pending.Unique == w.o.req.Unique
	}
	r.note(r.nodeOf(n), 0, "session %d: Txn %v answered with %v, keys now %+v", h.m.cfg.Session, s.Txn.Ops, err, lockKeys(h, r.ino))
	h.m.TxnDone(&h.ctx, s.Token, nil, err, &h.out)
	h.serve()
	return true
}

func newErrLockRun(t *testing.T, seed uint64, p plants) *lockRun {
	r := newLockRun(t, seed, p)
	r.takeFlocks(seed)
	if seed%2 == 1 {
		r.ranges = rand.New(rand.NewPCG(sim.Salted(seed), 0x5a9e))
	}
	r.errs = rand.New(rand.NewPCG(sim.Salted(seed), 0xe440))
	return r
}

// The lock run keeps its invariants with changes of a lock key answered with an error, most once they landed: unlocks, locks, upgrades,
// downgrades, closes and settles alike.
func TestTheLockRunWithFailedChangesKeepsItsInvariants(t *testing.T) {
	var grants, landed, lost, fences, restarts int
	seeds.Run(t, 1, 50, func(seed uint64) {
		r := newErrLockRun(t, seed, plants{})
		if err := r.runLocks(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		grants, landed, lost, fences, restarts = grants+r.grants, landed+r.landed, lost+r.lost, fences+r.fences, restarts+r.restarts
	})
	t.Logf("%d grants, %d changes answered with an error once they landed and %d that did not, %d fences, %d restarts", grants, landed, lost, fences, restarts)
	if seeds.Default() && (grants < 800 || landed < 100 || lost < 30 || fences < 50 || restarts < 50) {
		t.Fatal("the run's faults came too seldom")
	}
}

// Each rule of an unsure key taken out fails the run: a lock granted beside another node's, and a key left that no process needs.
func TestPlantedUnsureKeyBugsFailTheLockRun(t *testing.T) {
	for _, c := range []struct {
		name  string
		p     plants
		inv   []string
		seeds int
	}{
		{"unsureTrusted", plants{unsureTrusted: true}, []string{invLockHolder}, seeds.For(100, 3000)},
		{"unsureGranted", plants{unsureGranted: true}, []string{invLockHolder}, seeds.For(23, 3000)},
		{"unsureLeft", plants{unsureLeft: true}, []string{invKeyNeed, keyLeft}, seeds.For(120, 3000)},
	} {
		if !seeds.Catch(t, nil, 1, c.seeds, func(seed uint64) (bool, error) {
			err := newErrLockRun(t, seed, c.p).runLocks()
			return err != nil && slices.ContainsFunc(c.inv, func(inv string) bool { return strings.Contains(err.Error(), inv) }), nil
		}) {
			t.Errorf("%s: no seed broke %q", c.name, c.inv)
		}
	}
}

// A flock downgrade refused under an unsure key leaves its process no more than the shared lock it asked for, which its next upgrade
// drops: refused too, it holds nothing, so a later session of the mount refuses no write for it.
func TestARefusedDowngradeUnderAnUnsureKeyLeavesNoExclusiveLock(t *testing.T) {
	a := newMount(t, Config{})
	b := otherNode(a)
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	bh := b.open(ino).Fh
	a.errno(landedUnanswered(t, a, lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, true), meta.ErrHalted, func() {
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 3, 0, wholeFile, fuseproto.LockWrite, true)))
	}), EIO)
	for _, typ := range []uint32{fuseproto.LockRead, fuseproto.LockWrite} {
		if errno := polled(a, a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, typ, true))); errno != -int32(EAGAIN) && errno != int32(EAGAIN) {
			t.Fatalf("lock type %d answered %d", typ, errno)
		}
	}
	a.m.SetSession(9, &a.out)
	a.serve()
	if len(a.m.leftLocks) != 0 {
		t.Errorf("left locks %+v", a.m.leftLocks)
	}
}

// Processes 1 and 2 of a node hold a file's bytes 0 exclusive and 1 shared; 1 lets go, which lands unanswered, and another node locks
// the file shared. 2 asked again for its lock has it, in the same daemon or, once restarted, the next: its key is the session's, so no late
// unlock of the dead daemon frees it, and the other node gets the file exclusive only once 1 and 2 let go.
func TestAHeldSharedLockIsGrantedAgainBesideAnUnlockThatLandedUnanswered(t *testing.T) {
	for _, c := range []struct {
		name             string
		restart, settled bool
	}{{"same daemon", false, false}, {"next daemon", true, true}, {"next daemon, asked before its settle ends", true, false}} {
		t.Run(c.name, func(t *testing.T) {
			a := newMount(t, Config{})
			b := otherNode(a)
			ino, fh := a.create(meta.RootInode, "f")
			fh2, bh := a.open(ino).Fh, b.open(ino).Fh
			a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockWrite, false)))
			a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 1, 1, fuseproto.LockRead, false)))
			landedUnanswered(t, a, lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockUnlock, false), meta.ErrHalted, func() {
				b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 3, 5, 5, fuseproto.LockRead, false)))
			})
			var late meta.FS
			late.Volume = vol
			if err := late.Unlock(ino, meta.LockShared, a.m.cfg.Session, a.m.writer(), nil, 0); err != nil {
				t.Fatal(err)
			}
			if c.restart {
				a.held = !c.settled
				a.successor(a.m.Handles(nil), a.m.Locks(nil))
				a.held = false
			}
			if c.settled {
				a.settle()
			}
			if errno := polled(a, a.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 1, 1, fuseproto.LockRead, false))); errno != 0 {
				t.Fatalf("a process is refused the shared lock it holds: errno %d, keys %+v", errno, lockKeys(a, ino))
			}
			if c.restart {
				a.apply(&late.Txn)
			}
			take := lk(fuseproto.OpSetlk, ino, bh, 3, 0, wholeFile, fuseproto.LockWrite, false)
			if polled(b, b.send(take)) == 0 {
				t.Fatal("another node locks the file exclusive beside the shared lock")
			}
			a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockUnlock, false)))
			a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 1, 1, fuseproto.LockUnlock, false)))
			if errno := polled(b, b.send(take)); errno != 0 {
				t.Fatalf("every lock is let go of and another node is refused: errno %d, keys %+v", errno, lockKeys(a, ino))
			}
		})
	}
}

// A lock request refused by another node's key leaves no key of a dead daemon's that no process here needs, one that landed after its
// successor had read the keys: the other node then gets the file exclusive.
func TestARefusedLockLeavesNoKeyOfADeadDaemon(t *testing.T) {
	a := newMount(t, Config{})
	b := otherNode(a)
	ino, fh := a.create(meta.RootInode, "f")
	bh := b.open(ino).Fh
	var late meta.FS
	late.Volume = vol
	if err := late.Lock(ino, meta.LockShared, a.m.cfg.Session, nil, a.m.writer(), 0, 0); err != nil {
		t.Fatal(err)
	}
	a.successor(a.m.Handles(nil), []Lock{{Ino: ino}})
	a.settle()
	a.apply(&late.Txn)
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bh, 3, 0, wholeFile, fuseproto.LockRead, false)))
	if errno := polled(a, a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))); errno != int32(EAGAIN) {
		t.Fatalf("an exclusive lock beside another node's shared one answers %d", errno)
	}
	a.settle()
	if errno := polled(b, b.send(lk(fuseproto.OpSetlk, ino, bh, 3, 0, wholeFile, fuseproto.LockWrite, false))); errno != 0 {
		t.Fatalf("a node is refused a file no process of another holds: errno %d, keys %+v", errno, lockKeys(a, ino))
	}
}

// A lock that landed though its process was told it failed, and whose settle could not read the keys, is not forgotten: the next
// daemon frees its key.
func TestALeftKeyNeverReadIsFreedByTheNextDaemon(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.held = true
	u := a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
	a.settleToTxn()
	s := a.sent[0]
	a.sent = nil
	a.apply(s.Txn)
	a.m.TxnDone(&a.ctx, s.Token, nil, meta.ErrMalformed, &a.out)
	a.serve()
	a.errno(u, EIO)
	a.refuse(meta.ErrMalformed, true)
	a.serve()
	if n := a.m.Pending(); n != 0 || len(sessionKeys(a, ino)) != 1 {
		t.Fatalf("%d requests in hand, keys %+v", n, sessionKeys(a, ino))
	}
	if a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 5, 0, wholeFile, fuseproto.LockUnlock, false))); len(a.reads)+len(a.sent) != 0 {
		t.Error("an unlock by a process that holds nothing asks the store")
	}
	a.held = false
	a.successor(a.m.Handles(nil), a.m.Locks(nil))
	a.settle()
	if ks := sessionKeys(a, ino); len(ks) != 0 {
		t.Errorf("the next daemon leaves keys %+v", ks)
	}
}

// An unlock that landed unanswered, asked again, is answered once the keys read show it done, and the mount then remembers nothing of the file.
func TestAnUnlockThatLandedAskedAgainLeavesNothing(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	un := lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false)
	a.errno(landedUnanswered(t, a, un, meta.ErrMalformed, func() {}), EIO)
	a.ok(a.send(un))
	a.settle()
	if len(a.m.locks) != 0 {
		t.Errorf("the mount remembers %+v of a file nobody locks", *a.m.locks[0])
	}
}
