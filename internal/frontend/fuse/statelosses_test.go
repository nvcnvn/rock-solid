package fuse

import (
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

// ReadState reads the losses no FSYNC reported back, with and without a Sleep before them, however
// many, and one that follows a longer state in its slot reads none of that one's.
func TestReadStateKeepsTheLossesNoFsyncReported(t *testing.T) {
	many := make([]fsclient.Unreported, 3000)
	for i := range many {
		many[i] = fsclient.Unreported{Ino: uint64(i), Fh: uint64(i % 2)}
	}
	for name, st := range map[string]State{
		"alone":        {Unreported: many[:2]},
		"after sleep":  {Unreported: many[:2], Sleep: fsclient.Sleep{Slept: 9, Known: true}},
		"many":         {Unreported: many},
		"many, slept":  {Unreported: many, Sleep: fsclient.Sleep{Slept: 9, Known: true}},
		"with a floor": {Unreported: many[:1], Floor: 3, Handles: make([]fsclient.Handle, 5)},
		"none":         {Sleep: fsclient.Sleep{Slept: 9, Known: true}},
	} {
		for slot := range int64(2) {
			fd := tempState(t)
			longer := State{Seq: uint64(slot), Session: 7, Handles: make([]fsclient.Handle, 5), Unreported: many}
			if err := pwriteState(fd, AppendState(nil, &longer), slot*stateSlot, true); err != nil {
				t.Fatal(err)
			}
			st.Seq, st.Session = 4+uint64(slot), 7
			if err := pwriteState(fd, AppendState(nil, &st), slot*stateSlot, len(st.Unreported) > 0); err != nil {
				t.Fatal(err)
			}
			got, err := ReadState(fd)
			if err != nil || got.Seq != st.Seq || !slices.Equal(got.Unreported, st.Unreported) || got.Sleep != st.Sleep {
				t.Errorf("%s in slot %d: read back %d losses, sleep %+v, %v; want %d", name, slot, len(got.Unreported), got.Sleep, err, len(st.Unreported))
			}
		}
	}
}

// A state write a crash cuts anywhere leaves a state that names the loss: the older slot's, or the
// whole new one.
func TestACutStateWriteForgetsNoLoss(t *testing.T) {
	loss := []fsclient.Unreported{{Ino: 9}}
	older := State{Seq: 4, Session: 7, Unreported: loss, Sleep: fsclient.Sleep{Slept: 9, Known: true}}
	newer := State{Seq: 5, Session: 7, Unreported: loss, Handles: make([]fsclient.Handle, 2), Sleep: older.Sleep}
	b := AppendState(nil, &newer)
	state := int(stateEnd(b)) + 4
	for cut := range len(b) + 1 {
		fd := tempState(t)
		if err := pwriteState(fd, AppendState(nil, &older), 0, true); err != nil {
			t.Fatal(err)
		}
		tail := min(cut, len(b)-state)
		if _, err := unix.Pwrite(fd, b[state:state+tail], stateSlot+int64(state)); err != nil {
			t.Fatal(err)
		}
		if _, err := unix.Pwrite(fd, b[:cut-tail], stateSlot); err != nil {
			t.Fatal(err)
		}
		if got, err := ReadState(fd); err != nil || !slices.Equal(got.Unreported, loss) {
			t.Fatalf("a write cut after %d of %d bytes: state %d names losses %+v, %v", cut, len(b), got.Seq, got.Unreported, err)
		}
	}
}
