package fuse

import (
	"encoding/binary"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

// What a state that names a generation ends with, after its losses: keptLead, the generation, the
// layout of the kept area, the volume's pool, a byte of marks for each handle and a CRC-32C from the state's own checksum on, which
// ties it to that state. The release before takes keptLead for a count of losses no state has
// (lossesEnd), and so reads past it all.
const (
	keptLead = 1<<32 - 1
	keptHead = 4 + 8 + 4 + 4
)

// The marks of a handle.
const (
	keptUntold = 1 << iota
	keptUnkept
	keptODirect
	keptUndoes
)

func marksOf(h *fsclient.Handle) (m byte) {
	for mark, set := range [...]bool{h.Untold, h.Unkept, h.ODirect, h.Undoes} {
		if set {
			m |= 1 << mark
		}
	}
	return m
}

// appendKept appends what follows the losses of st, the state that starts at start; nothing without a generation.
func appendKept(b []byte, start int, st *State) []byte {
	if st.Generation == 0 {
		return b
	}
	b = binary.LittleEndian.AppendUint32(b, keptLead)
	b = binary.LittleEndian.AppendUint64(b, st.Generation)
	b = binary.LittleEndian.AppendUint32(b, keptLayout)
	b = binary.LittleEndian.AppendUint32(b, uint32(st.Pool))
	for _, h := range st.Handles {
		b = append(b, marksOf(&h))
	}
	return binary.LittleEndian.AppendUint32(b, core.CRC32C(b[start+int(stateEnd(b[start:])):]))
}

// keptEnd is where what appendKept wrote at off of b ends: past b's end when b is cut short of it, off
// where nothing of the kind is.
func keptEnd(b []byte, off uint64) uint64 {
	if uint64(len(b)) < off+4 {
		return off + 4
	}
	if binary.LittleEndian.Uint32(b[off:]) != keptLead {
		return off
	}
	return off + keptHead + uint64(binary.LittleEndian.Uint32(b[stateHead-4:])) + 4
}

// decodeKept is the generation at off of b, whose state's checksum lies at end, the pool and its handles' marks: 0 for a
// state that names none, one cut short, or one of a layout this release does not know, whose entries it
// can't read.
func decodeKept(b []byte, end, off uint64) (generation uint64, pool core.PoolID, marks []byte) {
	to := keptEnd(b, off)
	if to == off || uint64(len(b)) < to || core.CRC32C(b[end:to-4]) != binary.LittleEndian.Uint32(b[to-4:]) ||
		binary.LittleEndian.Uint32(b[off+12:]) != keptLayout {
		return 0, 0, nil
	}
	return binary.LittleEndian.Uint64(b[off+4:]), core.PoolID(binary.LittleEndian.Uint32(b[off+16:])), b[off+keptHead : to-4]
}
