package fuse

import (
	"bytes"
	"os"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A mount's state reads back as written, and one cut short, as by a crash in its write, or with a
// byte changed, is refused rather than misread.
func TestAStateReadsBackAndACutOrChangedOneIsRefused(t *testing.T) {
	st := State{Seq: 4, Session: 7, Params: fuseproto.Params{Kernel: fuseproto.InitIn{Major: 7, Minor: 45}}, Handles: []fsclient.Handle{{Fh: 3, Ino: 9, Open: 12, Lost: true}, {Fh: 1 << 40, Ino: 2}, {Fh: 5, Ino: 9, Fenced: true}}}
	b := AppendState(nil, &st)
	got, err := DecodeState(append(b, "an older, longer state's tail"...))
	if err != nil || got.Seq != st.Seq || got.Session != st.Session || got.Params != st.Params || !slices.Equal(got.Handles, st.Handles) {
		t.Fatalf("read back %+v, %v", got, err)
	}
	if _, err := DecodeState(b[:len(b)-1]); err == nil {
		t.Fatal("a cut state read back")
	}
	b[20]++
	if _, err := DecodeState(b); err == nil {
		t.Fatal("a changed state read back")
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

// A state write that fails is reported as itself, not as a reply the kernel refused: the mount's
// successor would adopt an older list.
func TestAFailedStateWriteIsReportedAsItself(t *testing.T) {
	k := newFakeKernel(t)
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	k.d.state = int(f.Fd())
	k.call(&fuseproto.Request{Opcode: fuseproto.OpOpen, Unique: 4, NodeID: meta.RootInode})
	if err := k.d.Refused(); err != nil {
		t.Fatalf("refused %v", err)
	}
	if err := k.d.StateFailed(); err == nil {
		t.Fatal("the failed state write went unreported")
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
	f.Add(AppendState(nil, &State{Session: 7, Handles: []fsclient.Handle{{Fh: 3, Ino: 9, Lost: true}, {Fh: 4, Ino: 9, Fenced: true}}}))
	f.Fuzz(func(t *testing.T, b []byte) {
		st, err := DecodeState(b)
		if err != nil {
			return
		}
		if again := AppendState(nil, &st); !bytes.HasPrefix(b, again) {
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
