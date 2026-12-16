package fuse

import (
	"bytes"
	"encoding/hex"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A state the previous build (main at 96eb1bca5, version 5) wrote reads back with its handles and
// locks, none of them direct, and this build writes the same state as the same bytes, which that
// build reads: a rollback while no handle is direct adopts the mounts.
func TestAStateMainWroteReadsBack(t *testing.T) {
	b, _ := hex.DecodeString("0500000004000000000000000700000000000000070000002d0000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000005000000030000000000000009000000000000000c000000000000002100000000000000280000000000000001000000000001000002000000000000000000000000000000000000000000000000000000000000000205000000000000000900000000000000000000000000000000000000000000000000000000000000040600000000000000090000000000000000000000000000000000000000000000000000000000000003070000000000000009000000000000000000000000000000000000000000000000000000000000000002000000090000000000000000000000000000100500000000000000ffffffffffffffff4d0000000203000000000000000b000000000000000000000000000000000000000000000000000000000000000000000010000000000000000021922de3")
	got, err := DecodeState(append(b, "an older, longer state's tail"...))
	want := []fsclient.Handle{{Fh: 3, Ino: 9, Open: 12, Failed: 33, Lost: true, AttrLost: 40}, {Fh: 1 << 40, Ino: 2, Fenced: true}, {Fh: 5, Ino: 9, Unheld: true}, {Fh: 6, Ino: 9, Wrote: true}, {Fh: 7, Ino: 9}}
	locks := []fsclient.Lock{{Ino: 9, Owner: 1 << 60, Fh: 3, Start: 5, End: 1<<64 - 1, PID: 77, Mode: meta.LockExclusive}, {Ino: 11, Mode: meta.LockFlock}}
	if err != nil || got.Seq != 4 || got.Session != 7 || got.Params.Kernel.Minor != 45 || !slices.Equal(got.Handles, want) || !slices.Equal(got.Locks, locks) {
		t.Fatalf("main's state read back %+v, %v", got, err)
	}
	if again := AppendState(nil, &got); !bytes.Equal(again, b) {
		t.Fatalf("the state main wrote is written back as %x", again)
	}
}
