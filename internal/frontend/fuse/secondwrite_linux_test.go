package fuse

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A changed lock whose second copy could not be written goes to StateFailed as any failed write
// does: the copy an older release may adopt still lacks the lock.
func TestALockWhoseSecondCopyFailsGoesToStateFailed(t *testing.T) {
	fd, err := unix.MemfdCreate("sealed", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	failed := 0
	d := New(Config{Volume: 1, Pool: 1, Inc: 1, StateFailed: func(error) error { failed++; return errors.New("the holder keeps the mount") }})
	d.state, d.st.Seq, d.sbuf = fd, 1, AppendState(nil, &State{Session: 7})
	if err := unix.Ftruncate(fd, 4096); err != nil {
		t.Fatal(err)
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS, unix.F_SEAL_GROW); err != nil {
		t.Fatal(err)
	}
	st := State{Session: 7, Handles: []fsclient.Handle{{Fh: 3, Ino: 9}}, Locks: []fsclient.Lock{{Ino: 9, Owner: 5, Fh: 3, End: 9, Mode: meta.LockExclusive}}, Floor: 2}
	if save(d, &st); failed != 1 || d.broken == nil {
		t.Fatalf("StateFailed called %d times, the mount broken by %v", failed, d.broken)
	}
	if got, err := readSlot(fd, 0); err != nil || len(got.Locks) != 1 {
		t.Fatalf("the first copy holds %+v, %v", got, err)
	}
}
