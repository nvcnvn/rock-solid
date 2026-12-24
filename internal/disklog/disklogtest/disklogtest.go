// Package disklogtest damages the headers of a log on a simulated disk for the tests of its owners.
package disklogtest

import (
	"crypto/subtle"
	"encoding/binary"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const (
	// magics is what the magic of every record header starts with, one marked in doubt too.
	magics         = "RSR"
	headerBlocksAt = 6
	checksumAt     = 8
	segmentMagic   = "RSOLIDSG"
)

// RotHeader flips bits of one byte of block lba and spoils the parity of the record header, or the copy of the segment header,
// that starts there, if one does, so that nothing sets the byte right again.
func RotHeader(d *sim.Disk, lba core.LBA, off int, mask byte) {
	SpoilParity(d, lba)
	d.FlipBit(lba, off, mask)
}

// SpoilParity damages the parity sector of the record header at lba, or the copy of a segment header there, unless it is damaged
// already: the header still checks, but one more damaged sector of it stays so. It leaves any other block alone.
func SpoilParity(d *sim.Disk, lba core.LBA) {
	first := d.Read(lba, 1)
	if string(first[:len(segmentMagic)]) == segmentMagic && first[0] == first[core.BlockSize-sim.SectorSize] {
		d.FlipBit(lba, core.BlockSize-sim.SectorSize, 0xff)
	}
	if string(first[:len(magics)]) != magics {
		return
	}
	n := uint64(binary.LittleEndian.Uint16(first[headerBlocksAt:]))
	var sum byte
	for i, b := range d.Read(lba, n) {
		if i%sim.SectorSize == sim.SectorSize-1 {
			sum ^= b
		}
	}
	if sum == 0 {
		d.FlipBit(lba+core.LBA(n-1), core.BlockSize-1, 0xff)
	}
}

// Seal makes good the checksum and the parity of the record header b, whole in its blocks, after a change to it.
func Seal(b []byte) {
	parity := b[len(b)-sim.SectorSize:]
	clear(b[checksumAt : checksumAt+core.CRC32CSize])
	core.PutCRC32C(b[checksumAt:], core.CRC32C(b[:len(b)-sim.SectorSize]))
	clear(parity)
	for at := 0; at < len(b)-sim.SectorSize; at += sim.SectorSize {
		subtle.XORBytes(parity, parity, b[at:at+sim.SectorSize])
	}
}
