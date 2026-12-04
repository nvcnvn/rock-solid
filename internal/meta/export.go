package meta

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
)

// An export file is ExportMagic, then frames: a big-endian 32-bit payload length of at most
// MaxExportBlock, the payload, and its big-endian CRC32C. A payload is a block: its kind byte, then
// for ExportGroup the group ID, the applied index it was read at and a byte that is 1 for the
// control-plane group; for ExportKVs pairs of uvarint-length key and value to its end; for
// ExportGroupEnd the group's pair count; for ExportEnd the group count and the export's time in
// Unix nanoseconds, every integer a uvarint. Nothing here is shared with the disk log or the Txn
// encoding a log entry holds, so a bug in one cannot reach the other.
const ExportMagic = "rsmeta\x00\x01"

// MaxExportBlock is the longest payload a frame holds.
const MaxExportBlock = 1 << 20

// The blocks' kinds.
const (
	ExportGroup    byte = 'G'
	ExportKVs      byte = 'K'
	ExportGroupEnd byte = 'E'
	ExportEnd      byte = 'Z'
)

// ErrBadExport reports an export that does not decode, or whose blocks are out of order or miscounted.
var ErrBadExport = errors.New("meta: bad export")

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// ExportBlock is one block: Group, Index and Ctl of ExportGroup, KVs of ExportKVs, Count of
// ExportGroupEnd (pairs) and ExportEnd (groups), At of ExportEnd. A decoded block's KVs alias the frame.
type ExportBlock struct {
	Kind  byte
	Group uint64
	Index uint64
	Ctl   bool
	KVs   []KV
	Count uint64
	At    int64
}

// AppendExportBlock appends b's frame to dst; ErrTooLarge, and dst unchanged, past MaxExportBlock.
func AppendExportBlock(dst []byte, b *ExportBlock) ([]byte, error) {
	start := len(dst)
	dst = append(dst, 0, 0, 0, 0, b.Kind)
	switch b.Kind {
	case ExportGroup:
		var ctl byte
		if b.Ctl {
			ctl = 1
		}
		dst = append(binary.AppendUvarint(binary.AppendUvarint(dst, b.Group), b.Index), ctl)
	case ExportKVs:
		for _, kv := range b.KVs {
			dst = append(binary.AppendUvarint(dst, uint64(len(kv.Key))), kv.Key...)
			dst = append(binary.AppendUvarint(dst, uint64(len(kv.Value))), kv.Value...)
		}
	case ExportGroupEnd:
		dst = binary.AppendUvarint(dst, b.Count)
	case ExportEnd:
		dst = binary.AppendUvarint(binary.AppendUvarint(dst, b.Count), uint64(b.At))
	}
	n := len(dst) - start - 4
	if n > MaxExportBlock {
		return dst[:start], ErrTooLarge
	}
	binary.BigEndian.PutUint32(dst[start:], uint32(n))
	return binary.BigEndian.AppendUint32(dst, crc32.Checksum(dst[start+4:], castagnoli)), nil
}

// ExportFrameLen is the length of the frame whose first four bytes are head, or ErrBadExport.
func ExportFrameLen(head []byte) (int, error) {
	if len(head) < 4 {
		return 0, ErrBadExport
	}
	n := binary.BigEndian.Uint32(head)
	if n == 0 || n > MaxExportBlock {
		return 0, ErrBadExport
	}
	return int(n) + 8, nil
}

// DecodeExportBlock decodes the frame at the start of f into b and returns its length; ErrBadExport
// for a frame cut short, a checksum that does not match or a payload that is no block.
func DecodeExportBlock(f []byte, b *ExportBlock) (int, error) {
	n, err := ExportFrameLen(f)
	if err != nil || len(f) < n {
		return 0, ErrBadExport
	}
	p := f[4 : n-4]
	if crc32.Checksum(p, castagnoli) != binary.BigEndian.Uint32(f[n-4:]) {
		return 0, ErrBadExport
	}
	*b = ExportBlock{Kind: p[0], KVs: b.KVs[:0]}
	d := exportDecoder{b: p[1:]}
	switch b.Kind {
	case ExportGroup:
		b.Group, b.Index = d.uvarint(), d.uvarint()
		ctl := d.byte()
		d.bad = d.bad || ctl > 1
		b.Ctl = ctl == 1
	case ExportKVs:
		for !d.bad && len(d.b) > 0 {
			k, v := d.bytes(), d.bytes()
			d.bad = d.bad || len(k) == 0 || len(k) > MaxKey || len(v) > MaxValue
			b.KVs = append(b.KVs, KV{Key: k, Value: v})
		}
		d.bad = d.bad || len(b.KVs) == 0
	case ExportGroupEnd:
		b.Count = d.uvarint()
	case ExportEnd:
		b.Count = d.uvarint()
		at := d.uvarint()
		b.At = int64(at)
	default:
		d.bad = true
	}
	if d.bad || len(d.b) != 0 {
		return 0, ErrBadExport
	}
	return n, nil
}

// ExportOrder checks that an export's blocks, fed in file order, come in the order a whole export
// has: each group's start, its pairs in ascending key order, its end with their count, then the
// end with the group count; and that no group comes twice.
type ExportOrder struct {
	inGroup, ended bool
	groups         []uint64
	pairs          uint64
	last           []byte
}

// Feed checks b against the blocks before it; ErrBadExport when it is out of place.
func (o *ExportOrder) Feed(b *ExportBlock) error {
	ok := !o.ended
	switch b.Kind {
	case ExportGroup:
		for _, g := range o.groups {
			ok = ok && g != b.Group
		}
		ok = ok && !o.inGroup
		o.inGroup, o.pairs, o.last = true, 0, o.last[:0]
		o.groups = append(o.groups, b.Group)
	case ExportKVs:
		ok = ok && o.inGroup
		for _, kv := range b.KVs {
			ok = ok && (o.pairs == 0 || bytes.Compare(o.last, kv.Key) < 0)
			o.last = append(o.last[:0], kv.Key...)
			o.pairs++
		}
	case ExportGroupEnd:
		ok = ok && o.inGroup && b.Count == o.pairs
		o.inGroup = false
	case ExportEnd:
		ok = ok && !o.inGroup && b.Count == uint64(len(o.groups)) && b.At >= 0
		o.ended = true
	}
	if !ok {
		return ErrBadExport
	}
	return nil
}

// Ended reports whether the export's end block was fed: an export without one was cut short.
func (o *ExportOrder) Ended() bool { return o.ended }

// exportDecoder reads an export block's fields; bad is set once one does not decode.
type exportDecoder struct {
	b   []byte
	bad bool
}

func (d *exportDecoder) uvarint() uint64 {
	v, n := binary.Uvarint(d.b)
	if n <= 0 {
		d.bad, d.b = true, nil
		return 0
	}
	d.b = d.b[n:]
	return v
}

func (d *exportDecoder) byte() byte {
	if len(d.b) == 0 {
		d.bad = true
		return 0
	}
	c := d.b[0]
	d.b = d.b[1:]
	return c
}

func (d *exportDecoder) bytes() []byte {
	n := d.uvarint()
	if d.bad || n > uint64(len(d.b)) {
		d.bad, d.b = true, nil
		return nil
	}
	v := d.b[:n:n]
	d.b = d.b[n:]
	return v
}
