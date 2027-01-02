package fuse

import (
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

func memfdBlocks(t *testing.T, fd int) int64 {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatal(err)
	}
	return st.Blocks
}

// TestOwnerProcess is the first daemon of TestASuccessorWaitsForItsPredecessorsExit.
func TestOwnerProcess(t *testing.T) {
	if os.Getenv("RS_OWNER") == "" {
		return
	}
	if err := Own(3, 0); err != nil {
		t.Fatal(err)
	}
	_, _ = os.NewFile(4, "up").Write([]byte("x"))
	select {}
}

// A daemon takes a mount's state only once the one before has exited, however it got the memfd.
func TestASuccessorWaitsForItsPredecessorsExit(t *testing.T) {
	fd, err := NewState(&State{Session: 7})
	if err != nil {
		t.Fatal(err)
	}
	up, upW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(os.Args[0], "-test.run=^TestOwnerProcess$")
	c.Env, c.ExtraFiles = append(os.Environ(), "RS_OWNER=1"), []*os.File{os.NewFile(uintptr(fd), "state"), upW}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
	if _, err := up.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if err := Own(fd, 50*time.Millisecond); !errors.Is(err, ErrServed) {
		t.Fatalf("a second daemon beside the first: %v", err)
	}
	time.AfterFunc(100*time.Millisecond, func() { _ = c.Process.Kill() })
	if err := Own(fd, 10*time.Second); err != nil {
		t.Fatalf("once the first was killed: %v", err)
	}
}

// An area nobody goes on with holds no page: one whose session ended, once its last buffer is free, and one a state names no generation of.
func TestADroppedAreaGivesItsMemoryBack(t *testing.T) {
	const buffers = 1 << 20
	fill := func(d *Daemon) fsclient.Entry {
		b, err := d.kept.Alloc(buffers)
		if err != nil {
			t.Fatal(err)
		}
		for i := range d.kept.Bytes(b) {
			d.kept.Bytes(b)[i] = 1
		}
		e := fsclient.Entry{Ino: 2, End: buffers, Spans: [fsclient.KeptSpans]fsclient.Span{{Buf: b, Size: buffers, Hi: buffers}}}
		if !d.kept.Set(&e) {
			t.Fatal("the index is full")
		}
		return e
	}
	d := New(Config{Volume: 1, Pool: 1, Inc: 1})
	if err := d.Keep(buffers, 5); err != nil {
		t.Fatal(err)
	}
	e := fill(d)
	if n := memfdBlocks(t, d.memfd); n < buffers/512 {
		t.Fatalf("a full area holds %d blocks", n)
	}
	d.kept.NewGeneration()
	if err := d.kept.giveBack(); err != nil || memfdBlocks(t, d.memfd) == 0 {
		t.Fatalf("the area went with a buffer in use: %v", err)
	}
	b := e.Spans[0].Buf
	d.kept.Clear(&e)
	d.kept.Free(b)
	if err := d.kept.giveBack(); err != nil || memfdBlocks(t, d.memfd) != 0 {
		t.Fatalf("a dropped area holds %d blocks, %v", memfdBlocks(t, d.memfd), err)
	}

	fill(d)
	next := New(Config{Volume: 1, Pool: 1, Inc: 2})
	files, err := next.KeepOn(&State{Session: 7}, d.memfd, buffers, 9)
	if err != nil || files != 0 || memfdBlocks(t, d.memfd) != 0 || next.kept.Generation() != 9 {
		t.Fatalf("an area no state counts: %d files taken, %d blocks, %v", files, memfdBlocks(t, d.memfd), err)
	}

	fill(next)
	last := New(Config{Volume: 1, Pool: 1, Inc: 3})
	if files, err := last.KeepOn(&State{Session: 7, Generation: 9, Pool: core.PoolID(1)}, d.memfd, buffers, 11); err != nil || files != 1 || last.kept.Generation() != 9 {
		t.Fatalf("an area its state counts: %d files taken, generation %d, %v", files, last.kept.Generation(), err)
	}
}

// An entry that can't be read may have held the writes of any file called lost that has no entry: KeepOn marks those files' handles, and no others.
func TestAnEntryThatCannotBeReadIsToldOf(t *testing.T) {
	const buffers = 1 << 20
	d := New(Config{Volume: 1, Pool: 1, Inc: 1})
	if err := d.Keep(buffers, 5); err != nil {
		t.Fatal(err)
	}
	whole, broken := fsclient.Entry{Ino: 2, End: 9}, fsclient.Entry{Ino: 3, End: 9}
	d.kept.Set(&whole)
	d.kept.Set(&broken)
	d.kept.index[int(broken.Index-1)*2*keptCopy+keptCopy+copyEnd]++
	st := State{Session: 7, Generation: 5, Pool: 1, Handles: []fsclient.Handle{{Fh: 1, Ino: 2, Lost: true}, {Fh: 2, Ino: 3, Lost: true}, {Fh: 3, Ino: 4}}}
	next := New(Config{Volume: 1, Pool: 1, Inc: 2})
	files, err := next.KeepOn(&st, d.memfd, buffers, 9)
	if err != nil || files != 1 || st.Handles[0].Unkept || !st.Handles[1].Unkept || st.Handles[2].Unkept {
		t.Fatalf("%d files taken, %v, handles %+v", files, err, st.Handles)
	}
}
