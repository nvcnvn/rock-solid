package fuse

import (
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// ReadState reads each state's Sleep back, a state at the newest version with a lock floor but no
// locks among them.
func TestReadStateKeepsEachStatesSleep(t *testing.T) {
	sl := fsclient.Sleep{Slept: 1<<40 + 7, Marker: 3, Known: true}
	for name, st := range map[string]State{
		"prev":           {Seq: 5, Session: 7, Handles: []fsclient.Handle{{Fh: 3, Ino: 9}}},
		"empty":          {Seq: 5, Session: 7},
		"floor":          {Seq: 5, Session: 7, Locks: []fsclient.Lock{{Ino: 9, Owner: 5, Fh: 3, End: 9, PID: 77, Mode: meta.LockShared}}, Floor: 3},
		"floor no locks": {Seq: 5, Session: 7, Floor: 3},
		"many handles":   {Seq: 5, Session: 7, Handles: make([]fsclient.Handle, 1000)},
	} {
		st.Sleep = sl
		fd := tempState(t)
		if _, err := unix.Pwrite(fd, AppendState(nil, &st), stateSlot); err != nil {
			t.Fatal(err)
		}
		got, err := ReadState(fd)
		if err != nil || got.Sleep != sl {
			t.Errorf("%s: read back sleep %+v, %v", name, got.Sleep, err)
		}
	}
}
