package disklog

import (
	"bytes"
	"math/bits"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Every subset of the sectors of a header's write that a power cut can land, over each kind of older content: what decodes is the header
// written, whole but for at most one sector, or the header that lay there, never a third one. Headers of 1 and 2 blocks are tried in full,
// of 3 blocks at every subset that lands or lacks at most 3 sectors and at 200,000 drawn ones.
func TestReviewEveryTornHeaderDecodesAsWrittenOrAsBefore(t *testing.T) {
	r := core.NewRand(21)
	for _, n := range []int{1, 13, 40, 95, 120, 230} {
		tr := spanningRecord(t, r, n)
		size := int(tr.layout.HeaderBlocks) * core.BlockSize
		written, sectors := tr.image[:size], size/sectorSize
		other := func(place Place, lsn uint64, n int, mark bool) []byte {
			o := spanningRecord(t, r, n)
			h, err := AppendHeader(nil, Record{Place: place, LSN: lsn, Durable: lsn - 1}, o.entries, crcsOf(o))
			if err != nil {
				t.Fatal(err)
			}
			if mark {
				d, err := DecodeHeader(h, place, manyLeft, nil)
				if err != nil {
					t.Fatal(err)
				}
				h = d.marked(doubtMagic)
			}
			b := randomBytes(r, size)
			copy(b, h)
			return b
		}
		earlier := testPlace
		earlier.Seq--
		same, err := DecodeHeader(bytes.Clone(written), testPlace, manyLeft, nil)
		if err != nil {
			t.Fatal(err)
		}
		erased := bytes.Clone(written)
		clear(erased[:core.BlockSize])
		for kind, before := range map[string][]byte{
			"zeros": make([]byte, size), "chunk data": randomBytes(r, size),
			"a dropped header of the place, as long": other(testPlace, 11, n, false),
			"a dropped header of the place, short":   other(testPlace, 9, 1, false),
			"a mark of the place":                    other(testPlace, 9, n, true),
			"this record's own mark":                 same.marked(doubtMagic),
			"this record erased":                     erased,
			"an earlier pass's header":               other(earlier, 3, n, false),
		} {
			old, oldErr := DecodeHeader(bytes.Clone(before), testPlace, manyLeft, nil)
			var differ uint64
			for s := range sectors {
				if !bytes.Equal(before[s*sectorSize:][:sectorSize], written[s*sectorSize:][:sectorSize]) {
					differ |= 1 << s
				}
			}
			img, news, olds, healedNew := make([]byte, size), 0, 0, 0
			try := func(landed uint64) {
				for s := range sectors {
					from := before
					if landed>>s&1 != 0 {
						from = written
					}
					copy(img[s*sectorSize:], from[s*sectorSize:][:sectorSize])
				}
				d, err := DecodeHeader(img, testPlace, manyLeft, nil)
				missing := bits.OnesCount64(differ &^ landed)
				if tr.layout.HeaderBytes <= sectorSize && (landed|^differ)&1 != 0 {
					missing = 0 // the first sector holds all of the header, and the rest is cleared (clearsPastSector)
				}
				switch {
				case err != nil && missing <= 1 && kind != "an earlier pass's header":
					t.Fatalf("%d entries over %s, %b landed: %d sectors missing and %v", n, kind, landed, missing, err)
				case err != nil:
				case d.Record == tr.rec && bytes.Equal(d.raw[:size-sectorSize], written[:size-sectorSize]):
					if news++; missing > 0 {
						healedNew++
					}
					if missing > 1 {
						t.Fatalf("%d entries over %s, %b landed: whole with %d sectors missing", n, kind, landed, missing)
					}
				case oldErr == nil && d.Record == old.Record && d.Doubt == old.Doubt && bytes.Equal(d.raw[:len(d.raw)-sectorSize], old.raw[:len(old.raw)-sectorSize]):
					olds++
				default:
					t.Fatalf("%d entries over %s, %b landed: decodes as a third header: %+v", n, kind, landed, d.Record)
				}
			}
			all := uint64(1)<<sectors - 1
			if sectors <= 16 {
				for l := range all + 1 {
					try(l)
				}
			} else {
				for a := range sectors {
					for b := range sectors {
						for c := range sectors {
							m := uint64(1)<<a | 1<<b | 1<<c
							try(m)
							try(all &^ m)
						}
					}
				}
				for range 200_000 {
					try(r.Uint64() & all)
				}
			}
			t.Logf("%d entries, %d blocks over %s: %d as written (%d lacking a sector), %d as before", n, sectors/8, kind, news, healedNew, olds)
		}
	}
}

func crcsOf(tr testRecord) (crcs []uint32) {
	data := tr.image[int(tr.layout.HeaderBlocks)*core.BlockSize:]
	for i := 0; i < len(data); i += core.BlockSize {
		crcs = append(crcs, core.CRC32C(data[i:i+core.BlockSize]))
	}
	return crcs
}
