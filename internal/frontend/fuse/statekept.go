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
	keptReadOnly
	keptGone
)

func marksOf(h *fsclient.Handle) (m byte) {
	for mark, set := range [...]bool{h.Untold, h.Unkept, h.ODirect, h.Undoes, h.ReadOnly, h.Gone} {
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

// endLead leads what a slot ends with, behind all else that follows its state: a CRC-32C from the state's own checksum
// on, which ties that to the state as appendKept's does. A release that knows none takes it for a count no state has.
const (
	endLead = 1<<32 - 2
	slotEnd = 4 + 4
)

// inSlot is state b as a slot holds it. The checksums of the Sleep and the losses tie them to no state: a CRC over bytes
// that end with their own CRC is a constant, so those a slot held before hold behind any state as long as theirs.
func inSlot(b []byte) []byte {
	b = binary.LittleEndian.AppendUint32(b, endLead)
	return binary.LittleEndian.AppendUint32(b, core.CRC32C(b[stateEnd(b):]))
}

// keptEnd is where what appendKept or inSlot wrote at off of b ends: past b's end when b is cut short of it, off
// where nothing of the kind is.
func keptEnd(b []byte, off uint64) uint64 {
	if uint64(len(b)) < off+4 {
		return off + 4
	}
	switch binary.LittleEndian.Uint32(b[off:]) {
	case keptLead:
		return off + keptHead + uint64(binary.LittleEndian.Uint32(b[stateHead-4:])) + 4
	case endLead:
		return off + slotEnd
	}
	return off
}

// tied reports whether what lies between end, where the checksum of b's state is, and off was written with that state.
func tied(b []byte, end, off uint64) bool {
	to := keptEnd(b, off)
	return to != off && uint64(len(b)) >= to && core.CRC32C(b[end:to-4]) == binary.LittleEndian.Uint32(b[to-4:])
}

// decodeKept is the generation at off of b, whose state's checksum lies at end, the pool and its handles' marks: 0 for a
// state that names none, one cut short, or one of a layout this release does not know, whose entries it
// can't read.
func decodeKept(b []byte, end, off uint64) (generation uint64, pool core.PoolID, marks []byte) {
	if !tied(b, end, off) || binary.LittleEndian.Uint32(b[off:]) != keptLead || binary.LittleEndian.Uint32(b[off+12:]) != keptLayout {
		return 0, 0, nil
	}
	to := keptEnd(b, off)
	return binary.LittleEndian.Uint64(b[off+4:]), core.PoolID(binary.LittleEndian.Uint32(b[off+16:])), b[off+keptHead : to-4]
}
