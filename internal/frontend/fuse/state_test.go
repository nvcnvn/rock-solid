package fuse

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A mount's state, with a lock floor and the sessions its requests were first sent under in the
// current version, reads back as written, and one cut short, as by a crash in its write, or with a
// byte changed, is refused rather than misread.
func TestAStateReadsBackAndACutOrChangedOneIsRefused(t *testing.T) {
	st := State{Seq: 4, Session: 7, Params: fuseproto.Params{Kernel: fuseproto.InitIn{Major: 7, Minor: 45}}, Handles: []fsclient.Handle{{Fh: 3, Ino: 9, Open: 12, Lost: true, AttrLost: 1<<63 - 1}, {Fh: 1 << 40, Ino: 2}, {Fh: 5, Ino: 9, Fenced: true}, {Fh: 6, Ino: 9, Unheld: true}, {Fh: 7, Ino: 9, Lost: true, Direct: true}, {Fh: 8, Ino: 9, Direct: true}},
		Locks: []fsclient.Lock{{Ino: 9, Owner: 1 << 60, Fh: 3, Start: 5, End: 1<<64 - 1, PID: 77, Mode: meta.LockExclusive}, {Ino: 10}, {Ino: 10, Owner: 3, Fh: 1 << 40, PID: 77, Mode: meta.LockFlock | meta.LockShared}, {Ino: 11, Mode: meta.LockFlock},
			{Ino: 12, Owner: 4, Fh: 9, PID: 78, End: 1<<64 - 1, Mode: meta.LockFlock | meta.LockExclusive, Left: true}}, Floor: 1<<50 + 3, FirstSent: []fsclient.FirstSent{{Session: 5, Last: 40}, {Session: 6, Last: 1<<63 - 2}}}
	b := AppendState(nil, &st)
	got, err := DecodeState(append(b, "an older, longer state's tail"...))
	if binary.LittleEndian.Uint32(b) != stateVersion || err != nil || got.Seq != st.Seq || got.Session != st.Session || got.Params != st.Params || !slices.Equal(got.Handles, st.Handles) || !slices.Equal(got.Locks, st.Locks) || got.Floor != st.Floor || !slices.Equal(got.FirstSent, st.FirstSent) {
		t.Fatalf("read back %+v, %v", got, err)
	}
	for n := range b {
		if _, err := DecodeState(b[:n]); err == nil {
			t.Fatalf("a state cut at byte %d of %d read back", n, len(b))
		}
	}
	fd := tempState(t)
	if _, err := unix.Pwrite(fd, b, 0); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadState(fd); err != nil || !slices.Equal(got.FirstSent, st.FirstSent) || got.Floor != st.Floor {
		t.Fatalf("read back from the memfd %+v, %v", got, err)
	}
	b[20]++
	if _, err := DecodeState(b); err == nil {
		t.Fatal("a changed state read back")
	}
}

// A state with no direct handle is written as the previous release's, which reads back here with
// its handles and locks: a daemon upgraded in place adopts its predecessor's mounts, and one rolled
// back adopts its successor's while no handle is direct.
func TestAPreviousReleasesStateReadsBack(t *testing.T) {
	st := State{Seq: 4, Session: 7, Params: fuseproto.Params{Kernel: fuseproto.InitIn{Major: 7, Minor: 45}}, Handles: []fsclient.Handle{{Fh: 3, Ino: 9, Open: 12, Lost: true, AttrLost: 5}, {Fh: 1 << 40, Ino: 2}},
		Locks: []fsclient.Lock{{Ino: 9, Owner: 5, Fh: 3, Start: 5, End: 9, PID: 77, Mode: meta.LockExclusive}, {Ino: 10, Mode: meta.LockFlock}}}
	b := AppendState(nil, &st)
	got, err := DecodeState(append(b, "an older, longer state's tail"...))
	if binary.LittleEndian.Uint32(b) != statePrev || err != nil || got.Seq != st.Seq || got.Session != st.Session || !slices.Equal(got.Handles, st.Handles) || !slices.Equal(got.Locks, st.Locks) {
		t.Fatalf("a state of version %d read back %+v, %v", binary.LittleEndian.Uint32(b), got, err)
	}
}

// A state with a direct handle and no lock floor is written as the previous release writes it,
// which reads it back: a rollback adopts every mount whose locks hold no floor.
func TestAStateWithNoFloorIsWrittenAsThePreviousRelease(t *testing.T) {
	st := State{Seq: 4, Session: 7, Handles: []fsclient.Handle{{Fh: 3, Ino: 9, Direct: true}}, Locks: []fsclient.Lock{{Ino: 9, Owner: 5, Fh: 3, End: 9, PID: 77, Mode: meta.LockShared}}}
	b := AppendState(nil, &st)
	got, err := DecodeState(b)
	if binary.LittleEndian.Uint32(b) != stateDirect || len(b) != stateHead+stateHandle+4+stateLock+4 || err != nil || !slices.Equal(got.Handles, st.Handles) || !slices.Equal(got.Locks, st.Locks) || got.Floor != 0 {
		t.Fatalf("a state of version %d, %d bytes, read back %+v, %v", binary.LittleEndian.Uint32(b), len(b), got, err)
	}
}

// A state's Sleep reads back from the memfd, and a release that reads none adopts the state all
// the same, taking the Sleep for an older state's tail: the state less it is what the previous
// release decodes.
func TestAStatesSleepReadsBackAndAnOlderReleaseIgnoresIt(t *testing.T) {
	without := State{Seq: 4, Session: 7, Handles: []fsclient.Handle{{Fh: 3, Ino: 9, AttrLost: 5}}, Locks: []fsclient.Lock{{Ino: 9, Owner: 5, Fh: 3, End: 9, PID: 77, Mode: meta.LockShared}}, Floor: 3}
	with := without
	with.Sleep = fsclient.Sleep{Slept: 1 << 40, Marker: 9, Known: true}
	b := AppendState(nil, &with)
	old := AppendState(nil, &without)
	got, err := DecodeState(b[:len(old)])
	if !bytes.HasPrefix(b, old) || err != nil || got.Sleep.Known || !slices.Equal(got.Handles, without.Handles) {
		t.Fatalf("the state less its Sleep read back %+v, %v", got, err)
	}
	fd := tempState(t)
	if _, err := unix.Pwrite(fd, b, 0); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadState(fd); err != nil || got.Sleep != with.Sleep || got.Floor != 3 || !slices.Equal(got.Handles, with.Handles) {
		t.Fatalf("read back %+v, %v", got, err)
	}
	b[len(b)-5]++
	if got, err := DecodeState(b); err != nil || got.Sleep.Known {
		t.Fatalf("a changed Sleep read back %+v, %v", got, err)
	}
}

// A crash that cuts the write of a state leaves the one before it, in the other slot, to adopt.
func TestACutStateLeavesTheLastWholeOne(t *testing.T) {
	k := newFakeKernel(t)
	k.d.state = tempState(t)
	k.d.writeState()
	k.d.writeState()
	for slot, seq := range []uint64{2, 1} {
		if st, err := readSlot(k.d.state, int64(slot)*stateSlot); err != nil || st.Seq != seq {
			t.Fatalf("slot %d holds %+v, %v, want seq %d", slot, st, err, seq)
		}
	}
	b := AppendState(nil, &State{Seq: 3, Session: 7, Handles: []fsclient.Handle{{Fh: 1, Ino: 2}}})
	if _, err := unix.Pwrite(k.d.state, b[:len(b)-5], stateSlot); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadState(k.d.state); err != nil || got.Seq != 2 || got.Session != 7 {
		t.Fatalf("after a cut write read %+v, %v", got, err)
	}
}

// A failed state write goes to Config.StateFailed before the reply that state would have covered,
// and a mount that cannot make sure no successor adopts it sends no reply after it: the successor
// would adopt an older list of the handles the kernel holds.
func TestAFailedStateWriteGoesToStateFailedBeforeItsReply(t *testing.T) {
	for _, unheld := range []error{nil, errors.New("the holder keeps the mount")} {
		k := newFakeKernel(t)
		f, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		k.d.state = int(f.Fd())
		var failed, early bool
		k.d.cfg.StateFailed = func(error) error {
			_, _, err := unix.Recvfrom(k.fd, k.buf, unix.MSG_DONTWAIT)
			failed, early = true, err == nil
			return unheld
		}
		k.send(&fuseproto.Request{Opcode: fuseproto.OpOpen, Unique: 4, NodeID: meta.RootInode})
		if !failed || early {
			t.Fatalf("StateFailed called %v, after the reply %v", failed, early)
		}
		_, _, err = unix.Recvfrom(k.fd, k.buf, unix.MSG_DONTWAIT)
		if replied := err == nil; replied != (unheld == nil) {
			t.Fatalf("with StateFailed's %v the reply went out %v", unheld, replied)
		}
		if _, err := k.d.Serve(&k.ctx, nil); !errors.Is(err, unheld) {
			t.Fatalf("with StateFailed's %v the mount serves on with %v", unheld, err)
		}
		if err := k.d.Refused(); err != nil {
			t.Fatalf("refused %v", err)
		}
	}
}

func tempState(t *testing.T) int {
	f, err := os.CreateTemp(t.TempDir(), "state")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return int(f.Fd())
}

func FuzzDecodeState(f *testing.F) {
	f.Add(AppendState(nil, &State{Session: 7, Handles: []fsclient.Handle{{Fh: 3, Ino: 9, Lost: true}, {Fh: 4, Ino: 9, Fenced: true}, {Fh: 5, Ino: 9, AttrLost: 12}, {Fh: 6, Ino: 9, Wrote: true, Direct: true}}, Locks: []fsclient.Lock{{Ino: 9, Owner: 3, End: 9, Mode: meta.LockShared}, {Ino: 9}}, Floor: 4}))
	f.Add(AppendState(nil, &State{Session: 7, Handles: []fsclient.Handle{{Fh: 3, Ino: 9}}, Sleep: fsclient.Sleep{Slept: 3_000_000, Marker: 2, Known: true}}))
	f.Add(AppendState(nil, &State{Session: 7, Floor: 4, FirstSent: []fsclient.FirstSent{{Session: 5, Last: 6}, {Session: 6, Last: 8}}}))
	f.Fuzz(func(t *testing.T, b []byte) {
		st, err := DecodeState(b)
		if err != nil {
			return
		}
		if again := AppendState(nil, &st); !bytes.HasPrefix(b[4:], again[4:]) {
			t.Fatalf("%x decoded to %+v, which encodes to %x", b, st, again)
		}
	})
}

// The daemon's state names each file the kernel holds open and the session, rewritten before the
// reply that changes it, so a successor that adopts the mount after any reply knows every handle.
func TestTheDaemonsStateNamesEachOpenFile(t *testing.T) {
	k := newFakeKernel(t)
	k.d.state = tempState(t)
	k.d.writeState()
	want := func(hs ...fsclient.Handle) {
		t.Helper()
		st, err := ReadState(k.d.state)
		if err != nil || st.Session != 7 || !slices.Equal(st.Handles, hs) {
			t.Fatalf("state %+v, %v, want session 7 and handles %+v", st, err, hs)
		}
	}
	k.call(&fuseproto.Request{Opcode: fuseproto.OpGetattr, Unique: 2, NodeID: meta.RootInode})
	want()
	_, body := k.call(&fuseproto.Request{Opcode: fuseproto.OpOpen, Unique: 4, NodeID: meta.RootInode})
	o, err := fuseproto.DecodeOpen(body)
	if err != nil {
		t.Fatal(err)
	}
	want(fsclient.Handle{Fh: o.Fh, Ino: meta.RootInode, Open: 4})
	k.call(&fuseproto.Request{Opcode: fuseproto.OpRelease, Unique: 6, NodeID: meta.RootInode, Fh: o.Fh})
	want()
}
