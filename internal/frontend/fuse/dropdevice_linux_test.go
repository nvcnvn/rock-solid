package fuse

import (
	"bytes"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

// pipeDevice is a pipe in a device's place: what is written to the device is read from r.
func pipeDevice(t *testing.T) (dev Device, r int) {
	var fds [2]int
	if err := unix.Pipe2(fds[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fds[0]) })
	return Device{Fd: fds[1]}, fds[0]
}

func written(t *testing.T, r int) []byte {
	b := make([]byte, 4096)
	n, err := unix.Read(r, b)
	if err != nil && err != unix.EAGAIN {
		t.Fatal(err)
	}
	return b[:max(n, 0)]
}

func dropNow(t *testing.T, d *Dropper) {
	done, fails := make(chan struct{}), make(chan error, 100)
	d.Drop(fsclient.Drop{Ino: 2}, func(err error) { fails <- err }, func(fsclient.DropEnd) { close(done) })
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("the drop did not end: %d tries failed, the first %v", len(fails), <-fails)
	}
}

// A drop asked once the daemon closed the device, as after an abort of the mount, is written to no file
// that has the device's number by then.
func TestADropAfterTheDeviceClosedWritesToNoOtherFile(t *testing.T) {
	dev, r := pipeDevice(t)
	d := dropperOf(t, dev, "", "k")
	other, or := pipeDevice(t)
	if err := unix.Dup3(other.Fd, dev.Fd, unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	dropNow(t, d)
	if got := written(t, or); len(got) != 0 {
		t.Errorf("the file with the closed device's number was written %x", got)
	}
	if want := (fsclient.Drop{Ino: 2}).AppendDrop(nil); !bytes.Equal(written(t, r), want) {
		t.Error("the mount's own device was not written the drop")
	}
}

// A drop asked while the process has no descriptor free is made all the same.
func TestADropWithNoDescriptorFreeIsMade(t *testing.T) {
	dev, r := pipeDevice(t)
	d := dropperOf(t, dev, "", "k")
	var was unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &was); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Cur: 3, Max: was.Max}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &was); err != nil {
			t.Error(err)
		}
	}()
	dropNow(t, d)
	if len(written(t, r)) == 0 {
		t.Error("no drop was written")
	}
}

// Once the holder restarted and holds the mount again, it makes the drops, also where the daemon has
// connections to the old holder left: a drop the daemon makes itself would keep it from exiting.
// Needs root, as the holder answers no other peer.
func TestADropAfterTheHoldersRestartIsMadeByTheHolder(t *testing.T) {
	if unix.Geteuid() != 0 {
		t.Skip("needs root")
	}
	held, r := pipeDevice(t)
	own, or := pipeDevice(t)
	d := dropperOf(t, own, heldAt(t, held, "k"), "k")
	d.Held.Store(true)
	dropNow(t, d)
	for range 2 {
		c, err := dial(d.sock)
		if err != nil {
			t.Fatal(err)
		}
		d.idle <- c
	}
	for range len(d.idle) { // The old holder's exit.
		c := <-d.idle
		c.Close()
		d.idle <- c
	}
	_ = written(t, r)
	dropNow(t, d)
	if len(written(t, r)) == 0 || len(written(t, or)) != 0 {
		t.Error("a thread of the daemon made the drop beside a holder that holds the mount")
	}
}
