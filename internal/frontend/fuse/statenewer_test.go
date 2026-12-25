package fuse

import (
	"encoding/binary"
	"errors"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

// A rollback finds the newest state slot written by a later release: ReadState refuses it, naming
// both writes and the version, and returns the older copy for a daemon told to adopt it. A slot
// whose header is not a later release's write in its place, or not the newest, falls back as a
// corrupt one does.
func TestReadStateRefusesAnOlderCopyBelowALaterReleasesState(t *testing.T) {
	older := State{Seq: 4, Session: 7, Handles: []fsclient.Handle{{Fh: 3, Ino: 9, AttrLost: 2}}}
	later := func(version uint32, seq uint64) []byte {
		b := binary.LittleEndian.AppendUint32(nil, version)
		b = binary.LittleEndian.AppendUint64(b, seq)
		return append(b, make([]byte, 200)...)
	}
	for name, c := range map[string]struct {
		slot1  []byte
		newer  *NewerError
		adopts uint64
	}{
		"later release newest":   {slot1: later(stateVersion+1, 5), newer: &NewerError{Version: stateVersion + 1, Seq: 5, Older: 4, HasOlder: true}, adopts: 4},
		"later release older":    {slot1: later(stateVersion+1, 3), adopts: 4},
		"wrong slot for its seq": {slot1: later(stateVersion+1, 6), adopts: 4},
		"never written":          {slot1: make([]byte, 64), adopts: 4},
		"cut write":              {slot1: AppendState(nil, &State{Seq: 5, Session: 7})[:stateHead+2], adopts: 4},
	} {
		fd := tempState(t)
		if _, err := unix.Pwrite(fd, AppendState(nil, &older), 0); err != nil {
			t.Fatal(err)
		}
		if _, err := unix.Pwrite(fd, c.slot1, stateSlot); err != nil {
			t.Fatal(err)
		}
		got, err := ReadState(fd)
		var n *NewerError
		if errors.As(err, &n) != (c.newer != nil) || c.newer != nil && *n != *c.newer || c.newer == nil && err != nil {
			t.Errorf("%s: err %v, want newer %+v", name, err, c.newer)
		}
		if got.Older != (c.newer != nil) {
			t.Errorf("%s: marked older %v", name, got.Older)
		}
		if got.Seq != c.adopts || len(got.Handles) != 1 || got.Handles[0].AttrLost != 2 {
			t.Errorf("%s: read %+v, want the copy of write %d", name, got, c.adopts)
		}
	}
	fd := tempState(t)
	for slot, seq := range []uint64{6, 5} {
		if _, err := unix.Pwrite(fd, later(stateVersion+1, seq), int64(slot)*stateSlot); err != nil {
			t.Fatal(err)
		}
	}
	var n *NewerError
	if _, err := ReadState(fd); !errors.As(err, &n) || n.HasOlder {
		t.Errorf("both slots a later release's: %v", err)
	}
}
