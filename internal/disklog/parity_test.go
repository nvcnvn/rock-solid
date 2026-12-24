package disklog

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// spanningRecord is a record of n one-block writes and punches, whose header is longer with n.
func spanningRecord(t testing.TB, r *core.Rand, n int) testRecord {
	entries, payloads := make([]Entry, n), make([][]byte, n)
	for i := range entries {
		entries[i] = PunchEntry(1, randomChunk(r), r.Uint64(), uint16(i), 1)
		if i%8 == 0 {
			entries[i], payloads[i] = WriteEntry(1, randomChunk(r), r.Uint64(), uint16(i), 1), randomBytes(r, core.BlockSize)
		}
	}
	return encodeRecord(t, Record{Place: testPlace, LSN: 10, Durable: 9}, entries, payloads)
}

// Any one sector of a header, whatever it reads as, is set right: the header of a sector, of several, or of several blocks. Two
// damaged ones are not, and never decode as another record.
func TestAnyOneDamagedSectorOfAHeaderIsSetRight(t *testing.T) {
	r := core.NewRand(11)
	for _, n := range []int{1, 13, 14, 40, 98, 99, 230, 700} {
		tr := spanningRecord(t, r, n)
		sectors := int(tr.layout.HeaderBlocks) * core.BlockSize / sectorSize
		for s := range sectors {
			for kind, damage := range map[string]func(b []byte){
				"a bit":       func(b []byte) { b[r.Below(sectorSize)] ^= 1 << r.Below(8) },
				"zeros":       func(b []byte) { clear(b) },
				"other bytes": func(b []byte) { copy(b, randomBytes(r, sectorSize)) },
			} {
				img := bytes.Clone(tr.image)
				damage(img[s*sectorSize:][:sectorSize])
				d, err := DecodeRecord(img, testPlace, manyLeft, nil)
				if err != nil || !sameRecord(d, tr) {
					t.Fatalf("%d entries, sector %d of %d reads %s: %v", n, s, sectors, kind, err)
				}
				other := (s + 1 + int(r.Below(uint64(sectors-1)))) % sectors
				img = bytes.Clone(tr.image)
				copy(img[s*sectorSize:], randomBytes(r, sectorSize))
				copy(img[other*sectorSize:], randomBytes(r, sectorSize))
				if d, err := DecodeRecord(img, testPlace, manyLeft, nil); err == nil && !sameRecord(d, tr) {
					t.Fatalf("%d entries, sectors %d and %d of %d damaged: decodes as another record", n, s, other, sectors)
				}
			}
		}
	}
}
