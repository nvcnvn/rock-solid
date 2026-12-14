package fuse

import (
	"encoding/hex"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A state the previous build (main at 187a5fac1, version 4) wrote reads back with its handles and
// locks, each handle with no AttrLost.
func TestAStateMainWroteReadsBack(t *testing.T) {
	b, _ := hex.DecodeString("0400000004000000000000000700000000000000070000002d0000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000004000000030000000000000009000000000000000c0000000000000021000000000000000100000000000100000200000000000000000000000000000000000000000000000205000000000000000900000000000000000000000000000000000000000000000406000000000000000900000000000000000000000000000000000000000000000302000000090000000000000000000000000000100500000000000000ffffffffffffffff4d0000000203000000000000000b000000000000000000000000000000000000000000000000000000000000000000000010000000000000000098793686")
	got, err := DecodeState(append(b, "an older, longer state's tail"...))
	want := []fsclient.Handle{{Fh: 3, Ino: 9, Open: 12, Failed: 33, Lost: true}, {Fh: 1 << 40, Ino: 2, Fenced: true}, {Fh: 5, Ino: 9, Unheld: true}, {Fh: 6, Ino: 9, Wrote: true}}
	locks := []fsclient.Lock{{Ino: 9, Owner: 1 << 60, Fh: 3, Start: 5, End: 1<<64 - 1, PID: 77, Mode: meta.LockExclusive}, {Ino: 11, Mode: meta.LockFlock}}
	if err != nil || got.Seq != 4 || got.Session != 7 || got.Params.Kernel.Minor != 45 || !slices.Equal(got.Handles, want) || !slices.Equal(got.Locks, locks) {
		t.Fatalf("main's state read back %+v, %v", got, err)
	}
}
