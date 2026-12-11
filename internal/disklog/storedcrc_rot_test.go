package disklog

import (
	"bytes"
	"testing"
)

// The store's reads and repairs take a block's checksum from its record header through BlockCRC
// (a slot write's header always spans sectors): it must read a header whose padding past a first sector holding it whole
// rotted as DecodeHeader does, or an intact block reads as bad.
func TestBlockCRCReadsAHeaderWhosePaddingRottedAsDecodeHeaderDoes(t *testing.T) {
	for name, tr := range map[string]testRecord{"write": goldenRecord(t)} {
		if tr.layout.HeaderBytes > sectorSize {
			t.Fatalf("%s: header of %d bytes", name, tr.layout.HeaderBytes)
		}
		img := bytes.Clone(tr.image)
		img[sectorSize+100] ^= 0x10
		if _, err := DecodeHeader(bytes.Clone(img), testPlace, manyLeft, nil); err != nil {
			t.Fatalf("%s: DecodeHeader: %v", name, err)
		}
		want, _, err := BlockCRC(tr.image, testPlace.LogID, testPlace.Offset, 0)
		if err != nil {
			t.Fatalf("%s: intact: %v", name, err)
		}
		if got, _, err := BlockCRC(img, testPlace.LogID, testPlace.Offset, 0); err != nil || got != want {
			t.Errorf("%s: BlockCRC of a header with rotted padding: %08x, %v; DecodeHeader reads it, want %08x", name, got, err, want)
		}
	}
}
