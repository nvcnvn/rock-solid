package disklog

import (
	"crypto/subtle"
	"encoding/binary"
	"math/bits"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// recordCRC is the checksum of record header h, whole in its blocks: every byte but the parity sector's, which h's last sector holds.
func recordCRC(h []byte) uint32 { return headerCRC(h[:len(h)-sectorSize], recCRC) }

// setParity makes the last sector of record header h the parity of the ones before it: any one sector of the header is then the XOR
// of the others, whatever a rotted one reads as and whatever lay there before a torn one.
func setParity(h []byte) {
	p := h[len(h)-sectorSize:]
	copy(p, h[:sectorSize])
	for at := sectorSize; at < len(h)-sectorSize; at += sectorSize {
		subtle.XORBytes(p, p, h[at:at+sectorSize])
	}
}

// maskOf is what the 8-byte words of sector s of a header with tag are XORed with on the disk. The tag is a checksum of what the header
// holds, so the sectors two rounds write at one place differ even where both hold zeros or the same blocks' checksums: what a dropped
// round left there and the sectors a later one landed never add up to a header.
func maskOf(tag uint32, s int) uint64 {
	x := (uint64(tag)<<32 | uint64(s)) + 0x9e3779b97f4a7c15
	x = (x ^ x>>30) * 0xbf58476d1ce4e5b9
	x = (x ^ x>>27) * 0x94d049bb133111eb
	return x ^ x>>31
}

// maskSectors masks, or unmasks, the sectors of record header h between its first and its parity.
func maskSectors(h []byte) {
	tag := core.GetCRC32C(h[recTag:])
	for s := 1; s < len(h)/sectorSize-1; s++ {
		m, sector := maskOf(tag, s), h[s*sectorSize:][:sectorSize]
		for at := 0; at < sectorSize; at += 8 {
			binary.LittleEndian.PutUint64(sector[at:], binary.LittleEndian.Uint64(sector[at:])^m)
		}
	}
}

// plainByte is byte at of record header h, unmasked.
func plainByte(h []byte, at int) byte {
	if at < sectorSize {
		return h[at]
	}
	return h[at] ^ byte(maskOf(core.GetCRC32C(h[recTag:]), at/sectorSize)>>(at%8*8))
}

// plain is the bytes of record header h from at on, unmasked, at most an entry's, which it copies to buf past the first sector.
func plain(h []byte, at int, buf *[maxEntrySize]byte) []byte {
	if at+len(buf) <= sectorSize {
		return h[at:][:len(buf)]
	}
	n := copy(buf[:], h[min(at, len(h)):])
	tag := core.GetCRC32C(h[recTag:])
	for i := max(0, sectorSize-at); i < n; {
		m, end := maskOf(tag, (at+i)/sectorSize), min(n, i+sectorSize-(at+i)%sectorSize)
		for ; i < end; i++ {
			buf[i] ^= byte(m >> ((at + i) % 8 * 8))
		}
	}
	return buf[:n]
}

// plainCRC is the checksum at byte at of record header h, unmasked.
func plainCRC(h []byte, at int) uint32 {
	s := at / sectorSize
	switch {
	case (at+core.CRC32CSize-1)/sectorSize != s:
		return uint32(plainByte(h, at)) | uint32(plainByte(h, at+1))<<8 | uint32(plainByte(h, at+2))<<16 | uint32(plainByte(h, at+3))<<24
	case s == 0:
		return core.GetCRC32C(h[at:])
	}
	return core.GetCRC32C(h[at:]) ^ uint32(bits.RotateLeft64(maskOf(core.GetCRC32C(h[recTag:]), s), -(at%8*8)))
}

// plainZero reports that record header h holds zeros from byte at to its parity sector, unmasked.
func plainZero(h []byte, at int) bool {
	tag, end := core.GetCRC32C(h[recTag:]), len(h)-sectorSize
	for at < end {
		s, m := at/sectorSize, uint64(0)
		if s > 0 {
			m = maskOf(tag, s)
		}
		next := (s + 1) * sectorSize
		for ; at < next && at%8 != 0; at++ {
			if h[at] != byte(m>>(at%8*8)) {
				return false
			}
		}
		for ; at < next; at += 8 {
			if binary.LittleEndian.Uint64(h[at:]) != m {
				return false
			}
		}
	}
	return true
}

// heal sets right in img the one damaged sector of the record header at its start, whose length need not read, and reports whether
// that header checks now and names its place, with the sector's offset. The checksum and the place lie in the first sector, so a
// header with that one damaged is rebuilt at each length img holds; img stays as it was where that gives another place's header, as
// the remains of an older one can.
func heal(img []byte, named func(h []byte) bool) (at int, ok bool) {
	if len(img) < core.BlockSize {
		return 0, false
	}
	if hlen := int(binary.LittleEndian.Uint16(img[recHeaderBlocks:])) * core.BlockSize; hlen > 0 && hlen <= len(img) && named(img) {
		if at, ok := healLater(img[:hlen]); ok {
			return at, true
		}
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
