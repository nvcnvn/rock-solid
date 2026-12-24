package fuse

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

// The release before, which knows no generation, adopts a state that names one behind its losses, as it is led by a
// count no losses have (docs/design/kept-buffers.md, "Upgrade and rollback"): state in, the losses, the Sleep and
// what appendKept writes; state out, the same losses and Sleep, with the lead read as that release does, by lossesEnd.
func TestAGenerationBehindTheLossesIsReadPast(t *testing.T) {
	losses := []fsclient.Unreported{{Ino: 9}, {Ino: 11, Fh: 3}}
	for _, st := range []State{{}, {Unreported: losses}, {Sleep: fsclient.Sleep{Slept: 9, Known: true}}, {Unreported: losses, Sleep: fsclient.Sleep{Slept: 9, Known: true}}} {
		for slot := range int64(2) {
			st.Seq, st.Session, st.Handles = 4+uint64(slot), 7, make([]fsclient.Handle, 2)
			st.Generation = 0
			plain := uint64(len(AppendState(nil, &st)))
			st.Generation = 12345
			b := AppendState(nil, &st)
			if uint64(len(b)) == plain || lossesEnd(b, plain) != plain || decodeLosses(b, plain) != nil || sleepAt(b, plain) {
				t.Fatalf("the release before takes something of its own for what follows byte %d of %d", plain, len(b))
			}
			fd := tempState(t)
			if err := pwriteState(fd, b, slot*stateSlot, true); err != nil {
				t.Fatal(err)
			}
			got, err := ReadState(fd)
			if err != nil || got.Seq != st.Seq || !slices.Equal(got.Unreported, st.Unreported) || got.Sleep != st.Sleep || got.Generation != 12345 || len(got.Handles) != 2 {
				t.Errorf("slot %d: read back %+v, %v; want %+v", slot, got, err, st)
			}
		}
	}
}
