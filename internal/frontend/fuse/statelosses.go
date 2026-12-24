package fuse

import (
	"encoding/binary"
	"fmt"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

const (
	stateLoss = 8 + 8
	// maxStateLosses bounds the losses a state is read for, those of handles beside the files'
	// (fsclient.MaxUnreported), so a stale tail's count sizes no huge read.
	maxStateLosses = 4 * fsclient.MaxUnreported
)

// appendLosses appends the losses no FSYNC reported past the state that starts at start and the Sleep
// that may follow it: their count, each one's inode and handle, and a CRC-32C of all before it. As
// the Sleep, they are no part of the state, so a release that reads none adopts it, and forgets them.
func appendLosses(b []byte, start int, ls []fsclient.Unreported) []byte {
	if ls = ls[:min(len(ls), maxStateLosses)]; len(ls) == 0 {
		return b
	}
	b = binary.LittleEndian.AppendUint32(b, uint32(len(ls)))
	for _, l := range ls {
		b = binary.LittleEndian.AppendUint64(b, l.Ino)
		b = binary.LittleEndian.AppendUint64(b, l.Fh)
	}
	return binary.LittleEndian.AppendUint32(b, core.CRC32C(b[start:]))
}

// lossesEnd is where the losses at off of b end, their checksum included; past b's end when b is cut
// short of them, off when their count is no state's.
func lossesEnd(b []byte, off uint64) uint64 {
	if uint64(len(b)) < off+4 {
		return off + 4
	}
	k := uint64(binary.LittleEndian.Uint32(b[off:]))
	if k == 0 || k > maxStateLosses {
		return off
	}
	return off + 4 + k*stateLoss + 4
}

// decodeLosses is the losses at off of b, none if a crash cut them short or none were written.
func decodeLosses(b []byte, off uint64) []fsclient.Unreported {
	end := lossesEnd(b, off)
	if end == off || uint64(len(b)) < end || core.CRC32C(b[:end-4]) != binary.LittleEndian.Uint32(b[end-4:]) {
		return nil
	}
	var ls []fsclient.Unreported
	for l := b[off+4 : end-4]; len(l) > 0; l = l[stateLoss:] {
		ls = append(ls, fsclient.Unreported{Ino: binary.LittleEndian.Uint64(l), Fh: binary.LittleEndian.Uint64(l[8:])})
	}
	return ls
}

// sleepAt reports whether a Sleep whose checksum holds lies at off of b.
func sleepAt(b []byte, off uint64) bool {
	return uint64(len(b)) >= off+stateSleep && core.CRC32C(b[:off+16]) == binary.LittleEndian.Uint32(b[off+16:])
}

// tailEnd is where what follows the state b starts with, which ends at n, ends: past b's end when b
// is cut short of it.
func tailEnd(b []byte, n uint64) uint64 {
	if uint64(len(b)) < n+stateSleep {
		return n + stateSleep
	}
	off := n
	if sleepAt(b, n) {
		off += stateSleep
	}
	return max(n+stateSleep, keptEnd(b, lossesEnd(b, off)))
}

// pwriteState writes state b at off of the memfd fd, what follows the state first when first (tailFirst): a
// crash between the two leaves no whole state here, and the slot before holds the newest, where one
// that cut the losses alone would leave a state that forgot them, and one that cut the generation would void
// every kept buffer.
func pwriteState(fd int, b []byte, off int64, first bool) error {
	for _, w := range stateWrites(b, first) {
		if w.from == w.to {
			continue
		}
		if n, err := unix.Pwrite(fd, b[w.from:w.to], off+int64(w.from)); err != nil {
			return fmt.Errorf("fuse: the mount's state: %w", err)
		} else if n != w.to-w.from {
			return fmt.Errorf("fuse: the mount's state: wrote %d of %d bytes", n, w.to-w.from)
		}
	}
	return nil
}

// tailFirst reports that what follows st says what st alone would leave out.
func tailFirst(st *State) bool { return len(st.Unreported) > 0 || st.Generation != 0 }

type span struct{ from, to int }

// stateWrites are the parts of state b in the order pwriteState writes them.
func stateWrites(b []byte, first bool) [2]span {
	state := len(b)
	if first {
		state = int(stateEnd(b)) + 4
	}
	return [...]span{{state, len(b)}, {0, state}}
}
