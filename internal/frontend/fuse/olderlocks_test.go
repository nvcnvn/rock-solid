package fuse

import (
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// lockStates is every state of a mount in one of the versions a release writes, beside each of a few
// sets of locks: none, one, the same under a raised floor, a second, and one a fence took.
func lockStates() []State {
	held := fsclient.Lock{Ino: 9, Owner: 5, Fh: 3, End: 9, PID: 77, Mode: meta.LockExclusive}
	second := fsclient.Lock{Ino: 10, Owner: 6, Fh: 4, End: 1<<64 - 1, PID: 78, Mode: meta.LockFlock | meta.LockShared}
	left := held
	left.Left = true
	var sts []State
	for _, locks := range []State{{}, {Locks: []fsclient.Lock{held}}, {Locks: []fsclient.Lock{held}, Floor: 2}, {Locks: []fsclient.Lock{held, second}}, {Locks: []fsclient.Lock{left}}} {
		for _, st := range []State{
			{Handles: []fsclient.Handle{{Fh: 3, Ino: 9}, {Fh: 4, Ino: 10}}},
			{Handles: []fsclient.Handle{{Fh: 3, Ino: 9, Direct: true}, {Fh: 4, Ino: 10}}},
			{Handles: []fsclient.Handle{{Fh: 3, Ino: 9}, {Fh: 4, Ino: 10}, {Fh: 5, Ino: 11, Unheld: true, Wrote: true}}},
			{FirstSent: []fsclient.FirstSent{{Session: 6, Last: 40}}},
			{Appends: []fsclient.Append{{Unique: 44, Offset: 4096}}},
		} {
			st.Session, st.Locks, st.Floor = 7, locks.Locks, locks.Floor
			sts = append(sts, st)
		}
	}
	return sts
}

// save has d write st as its mount's state.
func save(d *Daemon, st *State) {
	d.g.Resume(st.Session, 9, fuseproto.Params{}, st.Handles, st.Locks, st.Floor)
	d.g.ResumeFirstSent(st.FirstSent)
	d.g.ResumeAppends(st.Appends)
	d.writeState()
}

// olderCopy is the state that a release reading no version past v adopts from the memfd fd under
// -adopt-older-state, and the newest it cannot read; ok is false when it reads the newest or neither.
func olderCopy(t *testing.T, fd int, v uint32) (older, newest State, ok bool) {
	t.Helper()
	var sts [2]State
	var vs [2]uint32
	for slot := range sts {
		var head [4]byte
		if _, err := unix.Pread(fd, head[:], int64(slot)*stateSlot); err != nil {
			t.Fatal(err)
		}
		st, err := readSlot(fd, int64(slot)*stateSlot)
		if err != nil {
			t.Fatalf("slot %d: %v", slot, err)
		}
		sts[slot], vs[slot] = st, binary.LittleEndian.Uint32(head[:])
	}
	n := 0
	if sts[1].Seq > sts[0].Seq {
		n = 1
	}
	return sts[1-n], sts[n], vs[n] > v && vs[1-n] <= v
}

// olderCopiesMiss writes every sequence of three lockStates and returns the first in which an older release finds a copy
// that lists other locks, or another floor, than the newest: its process would write under a lock
// that release does not know.
func olderCopiesMiss(t *testing.T, plant bool) error {
	sts := lockStates()
	fd := tempState(t)
	kept := 0
	for i := range len(sts) * len(sts) * len(sts) {
		seq := []int{i % len(sts), i / len(sts) % len(sts), i / len(sts) / len(sts)}
		d := New(Config{Volume: 1, Pool: 1, Inc: 1})
		d.state, d.plant.lockInOneCopy = fd, plant
		save(d, &sts[seq[0]])
		save(d, &sts[seq[1]])
		save(d, &sts[seq[2]])
		if d.broken != nil {
			t.Fatal(d.broken)
		}
		for v := uint32(statePrev); v < stateVersion; v++ {
			older, newest, ok := olderCopy(t, fd, v)
			if !ok {
				continue
			}
			kept++
			if !slices.Equal(older.Locks, newest.Locks) || older.Floor != newest.Floor {
				return fmt.Errorf("states %v: a release of version %d adopts write %d with locks %+v and floor %d; write %d has %+v and %d", seq, v, older.Seq, older.Locks, older.Floor, newest.Seq, newest.Locks, newest.Floor)
			}
		}
	}
	if kept == 0 {
		t.Fatal("no sequence of states leaves an older release a copy to adopt")
	}
	return nil
}

// A daemon told to adopt an older copy of its predecessor's state (-adopt-older-state, #454) knows
// every lock a process was told it holds: where the last write changed one, there is no such copy.
func TestAnOlderReleaseAdoptsNoStateThatLacksALock(t *testing.T) {
	if err := olderCopiesMiss(t, false); err != nil {
		t.Fatal(err)
	}
}

func TestPlantedLockInOneCopyLeavesAnOlderReleaseACopyWithoutIt(t *testing.T) {
	if err := olderCopiesMiss(t, true); err == nil {
		t.Fatal("a lock written into one copy only is in every copy an older release adopts")
	}
}

// A daemon that adopted its predecessor's state knows which locks the copy it leaves lists.
func TestAnAdoptingDaemonLeavesNoCopyThatLacksALock(t *testing.T) {
	st := State{Seq: 5, Session: 7, Handles: []fsclient.Handle{{Fh: 3, Ino: 9}}}
	d := adopting(t, st)
	if _, err := unix.Pwrite(d.state, AppendState(nil, &d.st), stateSlot); err != nil {
		t.Fatal(err)
	}
	st.Locks, st.Floor = []fsclient.Lock{{Ino: 9, Owner: 5, Fh: 3, End: 9, Mode: meta.LockExclusive}}, 2
	save(d, &st)
	if older, newest, ok := olderCopy(t, d.state, stateDirect); ok || !slices.Equal(newest.Locks, st.Locks) {
		t.Fatalf("an older release adopts %+v, the newest is %+v", older, newest)
	}
}

// Only a write that raises the version and changes the locks goes into both slots: an append under a
// lock, whose state takes a later version while it is in hand, costs one write, and leaves the copy.
func TestAStateThatChangesNoLockIsWrittenOnce(t *testing.T) {
	lock := fsclient.Lock{Ino: 9, Owner: 5, Fh: 3, End: 9, Mode: meta.LockExclusive}
	hs := []fsclient.Handle{{Fh: 3, Ino: 9}}
	d := New(Config{Volume: 1, Pool: 1, Inc: 1})
	d.state = tempState(t)
	for _, w := range []struct {
		what   string
		st     State
		writes uint64
	}{
		{"an open", State{Handles: hs}, 1},
		{"a lock in the same version", State{Handles: hs, Locks: []fsclient.Lock{lock}}, 1},
		{"an append under it", State{Handles: hs, Locks: []fsclient.Lock{lock}, Appends: []fsclient.Append{{Unique: 4}}}, 1},
		{"the append's end", State{Handles: hs, Locks: []fsclient.Lock{lock}}, 1},
		{"an unlock beside an append", State{Handles: hs, Appends: []fsclient.Append{{Unique: 6}}}, 2},
	} {
		was := d.st.Seq
		if save(d, &w.st); d.broken != nil || d.st.Seq != was+w.writes {
			t.Fatalf("%s: %d writes, %v, want %d", w.what, d.st.Seq-was, d.broken, w.writes)
		}
	}
}
