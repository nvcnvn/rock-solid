package fuse

import (
	"bytes"
	"os"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A mount's state reads back as written, and one cut short, as by a crash in its write, or with a
// byte changed, is refused rather than misread.
func TestAStateReadsBackAndACutOrChangedOneIsRefused(t *testing.T) {
	st := State{Session: 7, Params: fuseproto.Params{Kernel: fuseproto.InitIn{Major: 7, Minor: 45}}, Handles: []fsclient.Handle{{Fh: 3, Ino: 9, Lost: true}, {Fh: 1 << 40, Ino: 2}, {Fh: 5, Ino: 9, Fenced: true}}}
	b := AppendState(nil, &st)
	got, err := DecodeState(append(b, "an older, longer state's tail"...))
	if err != nil || got.Session != st.Session || got.Params != st.Params || !slices.Equal(got.Handles, st.Handles) {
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
	f, err := os.CreateTemp(t.TempDir(), "state")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	k.d.state = int(f.Fd())
	k.d.writeState()
	want := func(hs ...fsclient.Handle) {
		t.Helper()
		b, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		st, err := DecodeState(b)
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
	want(fsclient.Handle{Fh: o.Fh, Ino: meta.RootInode})
	k.call(&fuseproto.Request{Opcode: fuseproto.OpRelease, Unique: 6, NodeID: meta.RootInode, Fh: o.Fh})
	want()
}
