package disklog

import (
	"encoding/binary"

	"github.com/nvcnvn/rock-solid/internal/core"
)

const (
	segmentMagic      = "RSOLIDSG"
	segmentHeaderSize = 52

	sgVersion         = 8
	sgStream          = 10
	sgLane            = 11
	sgCRC             = 12
	sgLogID           = 16
	sgSeq             = 24
	sgManifestLSN     = 32
	sgIndex           = 40
	sgManifestSegment = 44
	sgManifestBlock   = 48
)

// zeroSectors stands for the rest of a segment header's block in its checksum.
var zeroSectors [core.BlockSize - sectorSize]byte

// Stream tags which of the three streams a segment belongs to.
type Stream uint8

// Streams.
const (
	Hot  Stream = 0
	Cold Stream = 1
	Meta Stream = 2
)

// ManifestPos is where the newest manifest piece sits; Segment 0 means there is none.
type ManifestPos struct {
	Segment uint32
	Block   uint32
	LSN     uint64
}

// IsNone reports whether no manifest is named.
func (p ManifestPos) IsNone() bool { return p.Segment == 0 }

// SegmentHeader is the first block of every segment but segment 0.
type SegmentHeader struct {
	LogID    uint64
	Seq      uint64
	Index    uint32
	Stream   Stream
	Lane     uint8
	Manifest ManifestPos
}

func (h SegmentHeader) check() error {
	if h.Stream > Meta || h.Stream < Meta && h.Lane > 1 || h.Index == 0 {
		return ErrMalformed
	}
	if h.Manifest.IsNone() {
		if h.Manifest.Block != 0 || h.Manifest.LSN != 0 {
			return ErrMalformed
		}
	} else if h.Manifest.Block == 0 {
		return ErrMalformed
	}
	return nil
}

// AppendSegmentHeader appends the header encoded as one block: its first sector holds it, its last sector the same bytes again, zeros between.
func AppendSegmentHeader(dst []byte, h SegmentHeader) ([]byte, error) {
	if err := h.check(); err != nil {
		return dst, err
	}
	dst = appendZeros(dst, core.BlockSize)
	b := dst[len(dst)-core.BlockSize:]
	copy(b, segmentMagic)
	binary.LittleEndian.PutUint16(b[sgVersion:], FormatVersion)
	b[sgStream] = byte(h.Stream)
	b[sgLane] = h.Lane
	binary.LittleEndian.PutUint64(b[sgLogID:], h.LogID)
	binary.LittleEndian.PutUint64(b[sgSeq:], h.Seq)
	binary.LittleEndian.PutUint64(b[sgManifestLSN:], h.Manifest.LSN)
	binary.LittleEndian.PutUint32(b[sgIndex:], h.Index)
	binary.LittleEndian.PutUint32(b[sgManifestSegment:], h.Manifest.Segment)
	binary.LittleEndian.PutUint32(b[sgManifestBlock:], h.Manifest.Block)
	core.PutCRC32C(b[sgCRC:], headerCRC(b, sgCRC))
	copy(b[core.BlockSize-sectorSize:], b[:sectorSize])
	return dst, nil
}

// DecodeSegmentHeader decodes the block at the start of b by its first sector, which a write lands whole or not at all, or by its
// last one, the copy, where the first is damaged.
func DecodeSegmentHeader(b []byte) (SegmentHeader, error) {
	if len(b) < core.BlockSize {
		return SegmentHeader{}, ErrTruncated
	}
	h, err := decodeSegmentSector(b[:sectorSize])
	if err == ErrBadMagic || err == ErrBadChecksum {
		if c, cerr := decodeSegmentSector(b[core.BlockSize-sectorSize : core.BlockSize]); cerr == nil {
			return c, nil
		}
	}
	return h, err
}

func decodeSegmentSector(b []byte) (SegmentHeader, error) {
	if string(b[:len(segmentMagic)]) != segmentMagic {
		return SegmentHeader{}, ErrBadMagic
	}
	if core.GetCRC32C(b[sgCRC:]) != core.CRC32CUpdate(headerCRC(b, sgCRC), zeroSectors[:]) {
		return SegmentHeader{}, ErrBadChecksum
	}
	if binary.LittleEndian.Uint16(b[sgVersion:]) != FormatVersion {
		return SegmentHeader{}, ErrBadVersion
	}
	if !isZero(b[segmentHeaderSize:]) {
		return SegmentHeader{}, ErrMalformed
	}
	h := SegmentHeader{
		LogID:  binary.LittleEndian.Uint64(b[sgLogID:]),
		Seq:    binary.LittleEndian.Uint64(b[sgSeq:]),
		Index:  binary.LittleEndian.Uint32(b[sgIndex:]),
		Stream: Stream(b[sgStream]),
		Lane:   b[sgLane],
		Manifest: ManifestPos{
			Segment: binary.LittleEndian.Uint32(b[sgManifestSegment:]),
			Block:   binary.LittleEndian.Uint32(b[sgManifestBlock:]),
			LSN:     binary.LittleEndian.Uint64(b[sgManifestLSN:]),
		},
	}
	if err := h.check(); err != nil {
		return SegmentHeader{}, err
	}
	return h, nil
}
