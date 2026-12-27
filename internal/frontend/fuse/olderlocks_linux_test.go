package fuse

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A fresh mount's first state, which State writes, is a copy an older release may adopt too.
func TestAFreshMountsFirstCopyGoesOnceALockItLacksIsTaken(t *testing.T) {
	d := New(Config{Volume: 1, Pool: 1, Inc: 1})
	fd, err := d.State()
	if err != nil {
		t.Fatal(err)
	}
	st := State{Session: 7, Handles: []fsclient.Handle{{Fh: 3, Ino: 9}}, Locks: []fsclient.Lock{{Ino: 9, Owner: 5, Fh: 3, End: 9, Mode: meta.LockExclusive}}, Floor: 2}
	if save(d, &st); d.broken != nil {
		t.Fatal(d.broken)
	}
	if older, _, ok := olderCopy(t, fd, stateDirect); ok {
		t.Fatalf("an older release adopts %+v", older)
	}
}
