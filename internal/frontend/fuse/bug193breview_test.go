package fuse

import (
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

// A version 5 state, whose writer never marks a handle direct, with the direct bit set in a mark
// is refused, as the version 5 decoder refused a mark above 4, rather than read as direct.
func TestReviewBug193bAPreviousStateWithTheDirectBitIsRefused(t *testing.T) {
	st := State{Seq: 4, Session: 7, Handles: []fsclient.Handle{{Fh: 3, Ino: 9, Lost: true}}}
	b := AppendState(nil, &st)
	binary.LittleEndian.PutUint32(b, statePrev)
	b[stateHead+stateHandle-1] |= markDirect
	b = binary.LittleEndian.AppendUint32(b[:len(b)-4], core.CRC32C(b[:len(b)-4]))
	if got, err := DecodeState(b); err == nil {
		t.Fatalf("a version 5 state with mark %#x read back %+v", b[stateHead+stateHandle-1], got.Handles)
	}
}
