package disklog

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Two sectors of a header are damaged in ways that make each other's traces: the same bits, one sector's bytes in the other's place, both
// zeros, a stale header of the same place. Nothing is set right to a header that the log did not write there.
func TestReviewTwoDamagedSectorsAreNeverSetRightToAnotherHeader(t *testing.T) {
	r := core.NewRand(94261)
	place := Place{LogID: testLogID, Seq: 7, Offset: 40}
	named := func(h []byte) bool {
		p, ok := peekRecord(h)
		return ok && p.logID == place.LogID && p.offset == place.Offset && p.seq == place.Seq && p.headerBlocks > 0 && p.headerBlocks <= 256
	}
	header := func(n int, lsn uint64) []byte {
		es := make([]Entry, n)
		for i := range es {
			es[i] = PunchEntry(1, randomChunk(r), r.Uint64(), uint16(i), 1)
		}
		b, err := AppendHeader(nil, Record{Place: place, LSN: lsn, Durable: lsn - 1}, es, nil)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	healed, other := 0, 0
	for i := range 200000 {
		n := []int{1, 5, 12, 30, 100, 130, 250}[r.Below(7)]
		sent := header(n, 9)
		stale := header([]int{1, 12, n, 130}[r.Below(4)], 8)
		img := append(bytes.Clone(sent), make([]byte, 2*core.BlockSize)...)
		if r.Chance(1, 2) {
			r.Fill(img[len(sent):])
		}
		sectors := uint64(len(sent) / sectorSize)
		a, b := int(r.Below(sectors))*sectorSize, int(r.Below(sectors))*sectorSize
		if a == b {
			continue
		}
		sa, sb := img[a:a+sectorSize], img[b:b+sectorSize]
		switch r.Below(6) {
		case 0:
			at, bit := r.Below(sectorSize), byte(1)<<r.Below(8)
			sa[at] ^= bit
			sb[at] ^= bit
		case 1:
			copy(sb, sa)
		case 2:
			clear(sa)
			clear(sb)
		case 3:
			tmp := bytes.Clone(sa)
			copy(sa, sb)
			copy(sb, tmp)
		case 4:
			for s := range int(sectors) {
				if at := s * sectorSize; at < len(stale) && r.Chance(1, 2) {
					copy(img[at:at+sectorSize], stale[at:])
				}
			}
		case 5:
			sa[r.Below(sectorSize)] ^= 1 << r.Below(8)
			sb[r.Below(sectorSize)] ^= 1 << r.Below(8)
		}
		was := bytes.Clone(img)
		if _, ok := heal(img, named, false); !ok {
			if !bytes.Equal(img, was) {
				t.Fatalf("case %d: a header that is not set right changed", i)
			}
			continue
		}
		healed++
		hlen := int(binary.LittleEndian.Uint16(img[recHeaderBlocks:])) * core.BlockSize
		used := func(h []byte) []byte { return h[:len(h)-sectorSize] }
		switch got := img[:hlen]; {
		case bytes.Equal(used(got), used(sent)):
		case hlen == len(stale) && bytes.Equal(used(got), used(stale)):
			other++
		default:
			t.Fatalf("case %d: %d entries, sectors %d and %d: set right to a header that was never written", i, n, a/sectorSize, b/sectorSize)
		}
	}
	t.Logf("%d set right, %d of them to the stale header", healed, other)
}
