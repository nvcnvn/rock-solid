package fuse

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

// This release adopts a state that names a generation behind its losses, as the release that keeps
// buffers will write one, led by a count no losses have (docs/design/kept-buffers.md, "Upgrade and
// rollback"): state in, the losses, the Sleep and the tail; state out, the same losses and Sleep.
func TestAGenerationBehindTheLossesIsReadPast(t *testing.T) {
	losses := []fsclient.Unreported{{Ino: 9}, {Ino: 11, Fh: 3}}
	for _, st := range []State{{}, {Unreported: losses}, {Sleep: fsclient.Sleep{Slept: 9, Known: true}}, {Unreported: losses, Sleep: fsclient.Sleep{Slept: 9, Known: true}}} {
		for slot := range int64(2) {
			st.Seq, st.Session, st.Handles = 4+uint64(slot), 7, make([]fsclient.Handle, 2)
			b := AppendState(nil, &st)
			b = binary.LittleEndian.AppendUint32(b, 1<<32-1)
			b = binary.LittleEndian.AppendUint64(b, 12345)
			b = binary.LittleEndian.AppendUint32(b, core.CRC32C(b))
			fd := tempState(t)
			if err := pwriteState(fd, b, slot*stateSlot, true); err != nil {
				t.Fatal(err)
			}
			got, err := ReadState(fd)
			if err != nil || got.Seq != st.Seq || !slices.Equal(got.Unreported, st.Unreported) || got.Sleep != st.Sleep || len(got.Handles) != 2 {
				t.Errorf("slot %d: read back %+v, %v; want %+v", slot, got, err, st)
			}
		}
	}
}
