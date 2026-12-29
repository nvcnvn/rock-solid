package fuse

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

// A mount's state named losses, and the next one in its slot, of as many handles, names none: an FSYNC reported them. A
// successor reads that state alone. The losses left behind it would have the file's reads fail for a loss already told, or, as
// one told while a handle was yet to hear of it, take a new loss for that one, which a later open is then never told of.
func TestAStateThatNamesNoLossReadsNoneOfTheOneBefore(t *testing.T) {
	slept := fsclient.Sleep{Slept: 9, Known: true}
	before := []fsclient.Handle{{Fh: 2, Ino: 3, Lost: true}}
	for name, now := range map[string]State{
		"told since":            {Handles: []fsclient.Handle{{Fh: 2, Ino: 3, Failed: 290}}, Sleep: slept},
		"told, and written on":  {Handles: []fsclient.Handle{{Fh: 2, Ino: 3, Lost: true}}, Sleep: slept},
		"no clock of its sleep": {Handles: []fsclient.Handle{{Fh: 2, Ino: 3}}},
	} {
		for _, left := range [][]fsclient.Unreported{{{Ino: 3}}, {{Ino: 3, Fh: fsclient.Told}}, {{Ino: 3}, {Ino: 3, Fh: 2}}} {
			fd := tempState(t)
			for _, st := range []*State{{Seq: 4, Session: 7, Handles: before, Unreported: left, Sleep: now.Sleep}, &now} {
				if st == &now {
					st.Seq, st.Session = 6, 7
				}
				if err := pwriteState(fd, AppendState(nil, st), 0); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := ReadState(fd); err != nil || got.Seq != 6 || !slices.Equal(got.Handles, now.Handles) || got.Sleep != now.Sleep || len(got.Unreported) != 0 {
				t.Errorf("%s, behind it %+v: state %d reads losses %+v, %v", name, left, got.Seq, got.Unreported, err)
			}
		}
	}
}

// So does one a crash cuts at any byte: what a successor reads is the state before in the other slot, or the new one whole.
func TestACutStateThatNamesNoLossReadsNoneOfTheOneBefore(t *testing.T) {
	st := func(seq uint64, ls ...fsclient.Unreported) []byte {
		return AppendState(nil, &State{Seq: seq, Session: 7, Handles: make([]fsclient.Handle, 2), Unreported: ls, Sleep: fsclient.Sleep{Slept: 9, Known: true}})
	}
	b := inSlot(st(6))
	for cut := range len(b) + 1 {
		fd, left := tempState(t), cut
		if err := errors.Join(pwriteState(fd, st(4, fsclient.Unreported{Ino: 3}), 0), pwriteState(fd, st(5), stateSlot)); err != nil {
			t.Fatal(err)
		}
		for _, w := range stateWrites(b) {
			n := min(left, w.to-w.from)
			if _, err := unix.Pwrite(fd, b[w.from:w.from+n], int64(w.from)); err != nil {
				t.Fatal(err)
			}
			left -= n
		}
		if got, err := ReadState(fd); err != nil || got.Seq < 5 || len(got.Unreported) != 0 {
			t.Fatalf("a write cut after %d of %d bytes: state %d names losses %+v, %v", cut, len(b), got.Seq, got.Unreported, err)
		}
	}
}

// An older release reads a slot this one wrote as it reads its own: by a count of losses, behind the state and its Sleep, and
// for the last one the generation's lead. What ends the slot is no count to it.
func TestTheReleaseBeforeReadsWhatEndsASlotAsNothing(t *testing.T) {
	for _, sleep := range []fsclient.Sleep{{}, {Slept: 9, Known: true}} {
		for _, ls := range [][]fsclient.Unreported{nil, {{Ino: 3}, {Ino: 3, Fh: fsclient.Told}}} {
			st := State{Seq: 6, Session: 7, Handles: make([]fsclient.Handle, 2), Unreported: ls, Sleep: sleep}
			plain := AppendState(nil, &st)
			at := stateEnd(plain) + 4
			if sleep.Known {
				at += stateSleep
			}
			b := inSlot(slices.Clone(plain))
			if end := lossesEnd(b, at); end != uint64(len(plain)) || !slices.Equal(decodeLosses(b, at), ls) || !bytes.Equal(b[:len(plain)], plain) {
				t.Errorf("%+v: the release before reads losses %+v, up to byte %d of %d", st, decodeLosses(b, at), end, len(plain))
			}
			if n := binary.LittleEndian.Uint32(b[len(plain):]); n <= maxStateLosses || n == keptLead {
				t.Errorf("the slot's end is led by %#x, which the release before knows", n)
			}
		}
	}
}

// The release before writes its state and no more, so one with no losses may have those of a longer one behind it, and
// nothing tells that from a state of its own losses. Its successor takes them for losses to tell, which are told twice at the
// worst, and takes none for told already, which would hide a loss since.
func TestAnOlderReleasesLossesAreToldAndNeverTakenAsTold(t *testing.T) {
	losses := []fsclient.Unreported{{Ino: 3}, {Ino: 4, Fh: 2}, {Ino: 5, Fh: fsclient.Told}, {Ino: 6, Fh: fsclient.Heard}}
	now := State{Seq: 6, Session: 7, Handles: []fsclient.Handle{{Fh: 2, Ino: 5, Lost: true}}, Sleep: fsclient.Sleep{Slept: 9, Known: true}}
	own, before := now, now
	own.Unreported, before.Unreported, before.Seq = losses, losses, 4
	for name, writes := range map[string][]*State{"its own": {&own}, "left behind it": {&before, &now}} {
		fd := tempState(t)
		for _, st := range writes {
			if _, err := unix.Pwrite(fd, AppendState(nil, st), 0); err != nil {
				t.Fatal(err)
			}
		}
		got, err := ReadState(fd)
		if err != nil || got.Seq != 6 || !slices.Equal(got.Handles, now.Handles) || got.Sleep != now.Sleep || !slices.Equal(got.Unreported, losses[:2]) {
			t.Errorf("losses %s: read back %+v, %v; want losses %+v", name, got, err, losses[:2])
		}
	}
}
