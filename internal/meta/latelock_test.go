package meta

import (
	"fmt"
	"testing"
)

// lateLock has session 9 build a lock Txn of mode while nobody holds f's lock and its floor key holds kept (0: none).
// Before it lands, session 7 takes the lock and is fenced, and session 8 frees 7's key, which raises the floor by 1,
// and unlocks. It returns whether 9's Txn was granted then, failing if it was refused for good or changed anything.
func lateLock(t *testing.T, mode byte, kept uint64, planted bool) bool {
	h := newFS(t)
	f, kind := ino(0, 2), mode&LockFlock
	h.create(RootInode, "f", f, plain)
	free := func(held []Holder, floor uint64) {
		h.ok(h.f.Lock(f, kind|LockExclusive, 7, held, b("seven"), 0, 0))
		held = append([]Holder{{kind | LockExclusive, 7, false, b("seven")}}, held...)
		h.ok(h.f.Lock(f, kind|LockExclusive, 8, held, b("eight"), floor, 0))
		h.ok(h.f.Unlock(f, kind|LockExclusive, 8, b("eight"), nil, 0))
	}
	floorIs := func(v uint64) []Holder {
		if v == 0 {
			return nil
		}
		return []Holder{{kind | LockFloorMode, 0, true, []byte{0, 0, 0, 0, 0, 0, 0, byte(v)}}}
	}
	if kept != 0 {
		free(nil, kept)
	}
	h.f.floorUnchecked = planted
	if err := h.f.Lock(f, mode, 9, floorIs(kept), b("nine"), 1, 0); err != nil {
		t.Fatal(err)
	}
	late := h.built()
	h.f.floorUnchecked = false
	free(floorIs(kept), kept+1)

	before := h.keysOf(f)
	r := run(t, h.s, late)
	if r.FailedCheck == -1 {
		return true
	}
	if late.Ops[r.FailedCheck].Final || fmt.Sprint(before) != fmt.Sprint(h.keysOf(f)) {
		t.Fatalf("mode %#x, floor %d: the late Txn failed for good, or changed the keys from %q to %q", mode, kept, before, h.keysOf(f))
	}
	h.ok(h.f.Lock(f, mode, 9, floorIs(kept+1), b("nine"), 1, 0))
	return false
}

// A lock's Txn that lands after the lock was taken, fenced, freed and unlocked grants nothing: its holder would
// name the floor it scanned, older than the fence. One built from a new scan does.
func TestALockTxnThatLandsAfterItsFloorWasRaisedGrantsNothing(t *testing.T) {
	for _, mode := range []byte{LockShared, LockExclusive, LockFlock | LockShared, LockFlock | LockExclusive} {
		for _, kept := range []uint64{0, 2} {
			if lateLock(t, mode, kept, false) {
				t.Errorf("mode %#x: a lock scanned at floor %d is granted once the floor is %d", mode, kept, kept+1)
			}
			if !lateLock(t, mode, kept, true) {
				t.Errorf("mode %#x, floor %d: the late lock is refused with the floor key unchecked too", mode, kept)
			}
		}
	}
}
