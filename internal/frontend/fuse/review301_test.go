package fuse

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// Review #301: one flipped bit in the version of this release's own newest copy (a whole state,
// written in its slot) makes it look like a later release's, so ReadState refuses the older copy
// instead of falling back as it does for any other corrupt copy.
func TestReview301AFlippedVersionBitInThisReleasesNewestCopyFallsBack(t *testing.T) {
	fd := tempState(t)
	older := State{Seq: 4, Session: 7, Handles: []fsclient.Handle{{Fh: 3, Ino: 9}}}
	if _, err := unix.Pwrite(fd, AppendState(nil, &older), 0); err != nil {
		t.Fatal(err)
	}
	newest := AppendState(nil, &State{Seq: 5, Session: 7, Handles: []fsclient.Handle{{Fh: 3, Ino: 9}, {Fh: 4, Ino: 9}}})
	newest[3] ^= 0x80
	if _, err := unix.Pwrite(fd, newest, stateSlot); err != nil {
		t.Fatal(err)
	}
	st, err := ReadState(fd)
	var n *NewerError
	if errors.As(err, &n) || err != nil || st.Seq != 4 {
		t.Fatalf("a corrupt newest copy: read %d, %v", st.Seq, err)
	}
}

// Review #301: the release after next (version stateVersion+2) and this release's own newest
// version both behave: the first refuses, the second adopts.
func TestReview301VersionsAboveAndAtThisRelease(t *testing.T) {
	fd := tempState(t)
	if _, err := unix.Pwrite(fd, AppendState(nil, &State{Seq: 4, Session: 7}), 0); err != nil {
		t.Fatal(err)
	}
	b := AppendState(nil, &State{Seq: 5, Session: 7})
	b[0] = stateVersion + 2
	if _, err := unix.Pwrite(fd, b, stateSlot); err != nil {
		t.Fatal(err)
	}
	var n *NewerError
	if _, err := ReadState(fd); !errors.As(err, &n) || n.Version != stateVersion+2 || n.Older != 4 {
		t.Fatalf("version %d newest: %v", stateVersion+2, err)
	}
	newest := AppendState(nil, &State{Seq: 7, Session: 7, Handles: []fsclient.Handle{{Fh: 3, Ino: 9, Unheld: true, Wrote: true}}, Locks: []fsclient.Lock{{Ino: 9, Owner: 3, End: 9, Mode: meta.LockShared}}, Floor: 4, FirstSent: []fsclient.FirstSent{{Session: 5, Last: 6}}, Appends: []fsclient.Append{{Unique: 12}}})
	if newest[0] != stateVersion {
		t.Fatalf("a state with an append in hand is version %d", newest[0])
	}
	if _, err := unix.Pwrite(fd, newest, stateSlot); err != nil {
		t.Fatal(err)
	}
	if st, err := ReadState(fd); err != nil || st.Seq != 7 || st.Floor != 4 {
		t.Fatalf("this release's own newest version: %d, %v", st.Seq, err)
	}
}
