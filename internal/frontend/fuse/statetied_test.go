package fuse

import (
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

// A state's own word that a loss was told reads back: dropped, a file whose loss an FSYNC reported fails its reads again after a crash.
func TestAStateKeepsItsOwnWordThatALossWasTold(t *testing.T) {
	st := State{Seq: 6, Session: 7, Handles: []fsclient.Handle{{Fh: 2, Ino: 3, Lost: true}}, Sleep: fsclient.Sleep{Slept: 9, Known: true}, Unreported: []fsclient.Unreported{{Ino: 3, Fh: fsclient.Told}, {Ino: 4, Fh: fsclient.Heard}}}
	fd := tempState(t)
	if err := pwriteState(fd, AppendState(nil, &st), 0); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadState(fd); err != nil || !slices.Equal(got.Unreported, st.Unreported) {
		t.Errorf("read back losses %+v, %v; want %+v", got.Unreported, err, st.Unreported)
	}
}

// An older release that took the mount over leaves this one's losses and its mark behind a state of its own as long, and the
// mark ties them to no state but the one they were written with.
func TestAMarkLeftBehindAnOlderReleasesStateTiesNothingToIt(t *testing.T) {
	st := State{Seq: 4, Session: 7, Handles: []fsclient.Handle{{Fh: 2, Ino: 3, Lost: true}}, Unreported: []fsclient.Unreported{{Ino: 3, Fh: fsclient.Told}}}
	fd := tempState(t)
	if err := pwriteState(fd, AppendState(nil, &st), 0); err != nil {
		t.Fatal(err)
	}
	st.Seq, st.Unreported = 6, nil
	if _, err := unix.Pwrite(fd, AppendState(nil, &st), 0); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadState(fd); err != nil || got.Seq != 6 || len(got.Unreported) != 0 {
		t.Errorf("state %d reads losses %+v, %v", got.Seq, got.Unreported, err)
	}
}
