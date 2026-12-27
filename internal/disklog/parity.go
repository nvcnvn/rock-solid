package disklog

import (
	"crypto/subtle"
	"encoding/binary"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// recordCRC is the checksum of record header h, whole in its blocks: every byte but the parity sector's, which h's last sector holds.
func recordCRC(h []byte) uint32 { return headerCRC(h[:len(h)-sectorSize], recCRC) }

// setParity makes the last sector of record header h the parity of the ones before it, of which only the first used bytes are not zeros:
// any one sector of the header is then the XOR of the others, whatever a rotted one reads as and whatever lay there before a torn one.
func setParity(h []byte, used int) {
	p := h[len(h)-sectorSize:]
	copy(p, h[:sectorSize])
	for at := sectorSize; at < used; at += sectorSize {
		subtle.XORBytes(p, p, h[at:at+sectorSize])
	}
}

// heal sets right in img the one damaged sector of the record header at its start, whose length need not read, and reports whether
// that header checks now and names its place, with the sector's offset. The checksum and the place lie in the first sector, so a
// header with that one damaged is rebuilt at each length img holds, unless keepFirst; img stays as it was where that gives another
// place's header, as the remains of an older one can. A dead header is left as it is.
func heal(img []byte, named func(h []byte) bool, keepFirst bool) (at int, ok bool) {
	if len(img) < core.BlockSize || isDead(img, placeOf(img)) {
		return 0, false
	}
	if hlen := int(binary.LittleEndian.Uint16(img[recHeaderBlocks:])) * core.BlockSize; hlen > 0 && hlen <= len(img) && named(img) {
		if at, ok := healLater(img[:hlen]); ok {
			return at, true
		}
	}
	if keepFirst {
		return 0, false
	}
	var first, was [sectorSize]byte
	copy(was[:], img)
	for at := sectorSize; at+sectorSize <= len(img); at += sectorSize {
		subtle.XORBytes(first[:], first[:], img[at:at+sectorSize])
		end := at + sectorSize
		if end%core.BlockSize != 0 || !isRecordMagic(string(first[:len(recordMagic)])) || int(binary.LittleEndian.Uint16(first[recHeaderBlocks:]))*core.BlockSize != end || !named(first[:]) {
			continue
		}
		copy(img, first[:])
		if core.GetCRC32C(img[recCRC:]) == recordCRC(img[:end]) {
			return 0, true
		}
		copy(img, was[:])
	}
	return 0, false
}

// rebuildsMagic reports that the first sector of the block at the start of b, rebuilt from the block's others, begins as a record's header.
func rebuildsMagic(b []byte) bool {
	first := uint32(0)
	for at := sectorSize; at < core.BlockSize; at += sectorSize {
		first ^= binary.LittleEndian.Uint32(b[at:])
	}
	var magic [len(recordMagic)]byte
	binary.LittleEndian.PutUint32(magic[:], first)
	return isRecordMagic(string(magic[:]))
}

// sectorSum is the XOR of record header h's sectors, zeros unless one is damaged.
func sectorSum(h []byte) (sum [sectorSize]byte) {
	for at := 0; at < len(h); at += sectorSize {
		subtle.XORBytes(sum[:], sum[:], h[at:at+sectorSize])
	}
	return sum
}

// healLater sets right the one damaged sector past the first of record header h, whose checksum fails. The parity says by which bits
// that sector is off, not which sector it is: that is the one where those bits make up the difference of the checksums, a CRC's change
// depending on the changed bits and on the bytes behind them alone.
func healLater(h []byte) (at int, ok bool) {
	var zero [sectorSize]byte
	off := sectorSum(h)
	diff := core.GetCRC32C(h[recCRC:]) ^ recordCRC(h)
	a, b := core.CRC32C(off[:]), core.CRC32C(zero[:])
	for at := len(h) - 2*sectorSize; at > 0; at -= sectorSize {
		if a^b == diff && diff != 0 {
			subtle.XORBytes(h[at:at+sectorSize], h[at:at+sectorSize], off[:])
			return at, true
		}
		a, b = core.CRC32CUpdate(a, zero[:]), core.CRC32CUpdate(b, zero[:])
	}
	return 0, false
}
