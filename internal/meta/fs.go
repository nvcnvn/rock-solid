package meta

import (
	"cmp"
	"encoding/binary"
	"errors"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// The values of fs/ keys, hand-encoded with fixed widths so an Update can change one field of
// them in place. Their layouts are disk format.

// The offsets of an inode's attribute fields, each 8 bytes big-endian, under its a key.
const (
	AttrMode     uint16 = 8 * iota // file type and permission bits, as st_mode, and SetBacks in the upper 4 bytes
	AttrNlink                      // links, a directory's 2 plus its subdirectories
	AttrUID                        // owner
	AttrGID                        // group
	AttrSize                       // size in bytes
	AttrAllocEnd                   // one past the highest chunk that may hold data, or past a hole that ends the allocation
	AttrAtime                      // times as TimeField gives them
	AttrMtime
	AttrCtime
	// AttrBytes is the length of an attribute value with no hole.
	AttrBytes = int(8 * iota)
	// AttrHoleBytes is the length of one with a hole: AttrBytes, then the hole's first chunk and
	// one past its last.
	AttrHoleBytes = AttrBytes + 16
)

// The offsets of the hole's first chunk and one past its last, in a value AttrHoleBytes long.
const (
	attrHoleLo = uint16(AttrBytes)
	attrHoleHi = attrHoleLo + 8
)

// The file types of an attribute's mode, as st_mode's S_IFMT bits; a directory entry carries
// the type shifted right by 12, as d_type does.
const (
	ModeType    uint64 = 0o170000
	ModeDir     uint64 = 0o040000
	ModeFile    uint64 = 0o100000
	ModeSymlink uint64 = 0o120000
)

// RootInode is a volume's root directory, sequence 1 of slot 0.
const RootInode uint64 = 1

// EntryBytes is the length of a directory entry's value: the inode, then its type.
const EntryBytes = 9

// PurgeBytes is the length of a purge entry's value with no hole: its start byte, then its end
// chunk; PurgeHoleBytes, with one, then the hole's first chunk and one past its last. A settle's
// has one byte more, purgeSettle.
const (
	PurgeBytes     = 16
	PurgeHoleBytes = 32
	purgeSettle    = 1
)

// ErrBadValue reports an fs/ value that does not decode.
var ErrBadValue = errors.New("meta: bad fs value")

// Attr is an inode's attributes. Times are nanoseconds since the Unix epoch. Chunks HoleLo up to
// HoleHi, below AllocEnd, hold no data either, and a write there raises as one past AllocEnd does.
// SetBacks counts the calls that set a file's Mtime no later than it was, the only way a change of
// its bytes can leave Mtime where it was, as every commit of bytes moves it on.
type Attr struct {
	Mode, Nlink, UID, GID, Size, AllocEnd uint64
	Atime, Mtime, Ctime                   int64
	HoleLo, HoleHi                        uint64
	SetBacks                              uint32
}

// Holds reports that chunks first … last may hold data without a raise: below AllocEnd and
// outside the hole.
func (a *Attr) Holds(first, last uint64) bool {
	return last < a.AllocEnd && (last < a.HoleLo || first >= a.HoleHi)
}

// Raise makes chunks first … last of a write that a does not hold part of its allocation, and
// End at least step past where it was when the write reaches past it. The chunks a write past
// End skips, with a hole that ends there, become the hole, and a write into the hole splits it.
// ponytail: one hole, the largest gap, the others allocated and so punched by a purge; keep a
// list of holes if files with many large gaps show up.
func (a *Attr) Raise(first, last, step uint64) {
	had := a.HoleLo < a.HoleHi
	top := a.End()
	gaps := [3]span{{top, first}}
	if had {
		gaps[1], gaps[2] = span{a.HoleLo, min(a.HoleHi, first)}, span{max(a.HoleLo, last+1), a.HoleHi}
	}
	if last >= top {
		a.AllocEnd = max(a.AllocEnd, last+1, top+step)
	}
	a.HoleLo, a.HoleHi = widest(gaps[:])
	if had && a.HoleLo >= a.HoleHi {
		// The same chunks as no hole, kept so the stored value keeps its length: field Updates
		// cannot shorten it, and a whole-value Put fails on every other node's Touch (#285).
		a.HoleLo, a.HoleHi = a.AllocEnd, a.AllocEnd+1
		a.AllocEnd++
	}
}

// End is one past the highest chunk that may hold data: AllocEnd, or the hole's start when the
// hole ends there.
func (a *Attr) End() uint64 {
	if a.HoleLo < a.HoleHi && a.HoleHi == a.AllocEnd {
		return a.HoleLo
	}
	return a.AllocEnd
}

// cut is a's allocation below end chunks, as a truncate leaves it.
func (a *Attr) cut(end uint64) {
	a.AllocEnd = min(a.AllocEnd, end)
	if a.HoleHi = min(a.HoleHi, a.AllocEnd); a.HoleLo >= a.HoleHi {
		a.HoleLo, a.HoleHi = 0, 0
	}
}

// span is chunks lo up to hi, none when hi <= lo.
type span struct{ lo, hi uint64 }

func (s span) and(t span) span { return span{max(s.lo, t.lo), min(s.hi, t.hi)} }

func (s span) len() uint64 { return s.hi - min(s.lo, s.hi) }

// widest is the longest of spans, 0, 0 when all are empty.
func widest(spans []span) (lo, hi uint64) {
	var w span
	for _, s := range spans {
		if s.len() > w.len() {
			w = s
		}
	}
	return w.lo, w.hi
}

// TimeField is the stored form of time t: biased by 2^63, so times before 1970 order below later
// ones as unsigned fields, which Bump compares.
func TimeField(t int64) uint64 { return uint64(t) ^ 1<<63 }

// TimeOf is the time stored as field f.
func TimeOf(f uint64) int64 { return int64(f ^ 1<<63) }

// AppendAttr appends a's encoding to dst.
func AppendAttr(dst []byte, a *Attr) []byte {
	be := binary.BigEndian
	for _, f := range [...]uint64{uint64(a.SetBacks)<<32 | a.Mode, a.Nlink, a.UID, a.GID, a.Size, a.AllocEnd, TimeField(a.Atime), TimeField(a.Mtime), TimeField(a.Ctime)} {
		dst = be.AppendUint64(dst, f)
	}
	if a.HoleLo < a.HoleHi {
		dst = be.AppendUint64(be.AppendUint64(dst, a.HoleLo), a.HoleHi)
	}
	return dst
}

// DecodeAttr decodes b into a; ErrBadValue when b is neither AttrBytes nor AttrHoleBytes long, or
// its hole is empty or reaches past AllocEnd.
func DecodeAttr(b []byte, a *Attr) error {
	if len(b) != AttrBytes && len(b) != AttrHoleBytes {
		return ErrBadValue
	}
	be := binary.BigEndian
	*a = Attr{
		Mode: uint64(be.Uint32(b[4:])), SetBacks: be.Uint32(b), Nlink: be.Uint64(b[AttrNlink:]), UID: be.Uint64(b[AttrUID:]), GID: be.Uint64(b[AttrGID:]),
		Size: be.Uint64(b[AttrSize:]), AllocEnd: be.Uint64(b[AttrAllocEnd:]),
		Atime: TimeOf(be.Uint64(b[AttrAtime:])), Mtime: TimeOf(be.Uint64(b[AttrMtime:])), Ctime: TimeOf(be.Uint64(b[AttrCtime:])),
	}
	if len(b) == AttrHoleBytes {
		a.HoleLo, a.HoleHi = be.Uint64(b[AttrBytes:]), be.Uint64(b[AttrBytes+8:])
		if a.HoleLo >= a.HoleHi || a.HoleHi > a.AllocEnd {
			return ErrBadValue
		}
	}
	return nil
}

// AppendEntry appends a directory entry's value, inode and the type of mode, to dst.
func AppendEntry(dst []byte, inode, mode uint64) []byte {
	return append(binary.BigEndian.AppendUint64(dst, inode), byte(mode&ModeType>>12))
}

// DecodeEntry is a directory entry's inode and file type as mode bits; ErrBadValue when b is none.
func DecodeEntry(b []byte) (inode, mode uint64, err error) {
	if len(b) != EntryBytes || b[8] > byte(ModeType>>12) {
		return 0, 0, ErrBadValue
	}
	return binary.BigEndian.Uint64(b), uint64(b[8]) << 12, nil
}

// DecodeParent is a P key's value, the directory's parent; ErrBadValue when b is none.
func DecodeParent(b []byte) (uint64, error) {
	if len(b) != 8 {
		return 0, ErrBadValue
	}
	return binary.BigEndian.Uint64(b), nil
}

// DecodeBirth is a b key's value, the inode's birth time as TimeField gives it; ErrBadValue when b
// is none.
func DecodeBirth(b []byte) (int64, error) {
	if len(b) != 8 {
		return 0, ErrBadValue
	}
	return TimeOf(binary.BigEndian.Uint64(b)), nil
}

// Purge is a purge entry: every byte from Start to the end of chunk End - 1 is to be freed, but
// for chunks HoleLo up to HoleHi, which hold no data; the hole, if any, lies within the entry. One
// that Settles spares the bytes below the highest mark a mount answers its drain with.
type Purge struct {
	Start, End, HoleLo, HoleHi uint64
	Settles                    bool
}

// Chunks is the number of chunks that hold bytes 0 … size − 1.
func Chunks(size uint64) uint64 { return size/core.ChunkSize + min(size%core.ChunkSize, 1) }

// Allocated is the bytes from byte from on that a's allocation may hold.
func (a *Attr) Allocated(from uint64) Purge {
	return Purge{Start: from, End: a.AllocEnd, HoleLo: a.HoleLo, HoleHi: a.HoleHi}.trim()
}

// span is the chunks p's range reaches, its hole included.
func (p Purge) span() span { return span{p.Start / core.ChunkSize, p.End} }

// Count is the number of chunks p punches.
func (p Purge) Count() uint64 { return p.span().len() - p.span().and(span{p.HoleLo, p.HoleHi}).len() }

// Chunk is the chunk p's punch k reaches, counting from 0.
func (p Purge) Chunk(k uint64) uint64 {
	if c := p.Start/core.ChunkSize + k; c < p.HoleLo || p.HoleLo == p.HoleHi {
		return c
	}
	return p.Start/core.ChunkSize + k + p.HoleHi - p.HoleLo
}

// From is p as it stands once its first k punches are done: starting at the next one's chunk.
func (p Purge) From(k uint64) Purge {
	p.Start = p.Chunk(k) * core.ChunkSize
	return p.trim()
}

// past is what of p lies at or past byte mark.
func (p Purge) past(mark uint64) Purge {
	p.Start = max(p.Start, mark)
	p.End = max(p.End, p.Start/core.ChunkSize)
	return p.trim()
}

// trim is p with its hole cut to the chunks its range reaches.
func (p Purge) trim() Purge {
	if h := p.span().and(span{p.HoleLo, p.HoleHi}); h.len() > 0 {
		p.HoleLo, p.HoleHi = h.lo, h.hi
	} else {
		p.HoleLo, p.HoleHi = 0, 0
	}
	return p
}

// empty reports a range that frees nothing.
func (p Purge) empty() bool { return p.Count() == 0 }

// Merge is the union of p and q. Every pending range lies past the file's size and every new one
// starts at or below it, so the union is one range; its hole is the widest run of chunks that
// neither p nor q punches. The other runs are punched whole, which frees nothing in a chunk
// that holds no data, but a punch from inside one writes a zero block there: so when the union
// starts inside a chunk neither punches, the run from that chunk is the hole instead. It settles
// only if both do: a truncate cuts what a pending settle would spare.
func (p Purge) Merge(q Purge) Purge {
	m := Purge{Start: min(p.Start, q.Start), End: max(p.End, q.End), Settles: p.Settles && q.Settles}
	var rs [4]span
	rs[0], rs[1] = p.punched()
	rs[2], rs[3] = q.punched()
	slices.SortFunc(rs[:], func(a, b span) int { return cmp.Compare(a.lo, b.lo) })
	var lead span
	if i := slices.IndexFunc(rs[:], func(r span) bool { return r.len() > 0 }); i >= 0 && m.Start%core.ChunkSize != 0 {
		lead = span{m.span().lo, rs[i].lo}
	}
	var gaps [5]span
	cur := m.span().lo
	for i, r := range rs {
		if r.len() > 0 {
			gaps[i], cur = span{cur, r.lo}, max(cur, r.hi)
		}
	}
	gaps[4] = span{cur, m.End}
	m.HoleLo, m.HoleHi = widest(gaps[:])
	if lead.len() > 0 {
		m.HoleLo, m.HoleHi = lead.lo, lead.hi
	}
	return m.trim()
}

// punched is the runs of chunks p punches.
func (p Purge) punched() (span, span) {
	s := p.span()
	if p.HoleLo < p.HoleHi {
		return span{s.lo, p.HoleLo}, span{p.HoleHi, s.hi}
	}
	return s, span{}
}

// AppendPurge appends p's encoding to dst.
func AppendPurge(dst []byte, p Purge) []byte {
	dst = binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(dst, p.Start), p.End)
	if p.HoleLo < p.HoleHi {
		dst = binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(dst, p.HoleLo), p.HoleHi)
	}
	if p.Settles {
		dst = append(dst, purgeSettle)
	}
	return dst
}

// DecodePurge decodes a purge entry; ErrBadValue when b is none, frees nothing, or has a hole
// that is empty or reaches past its range. A settle that frees nothing decodes: releases before
// #501's fix put them, and the purger, a truncate or an unlink then handles one as any other.
func DecodePurge(b []byte) (Purge, error) {
	settles := len(b)%2 == 1
	if settles && b[len(b)-1] == purgeSettle {
		b = b[:len(b)-1]
	}
	if len(b) != PurgeBytes && len(b) != PurgeHoleBytes {
		return Purge{}, ErrBadValue
	}
	p := Purge{Start: binary.BigEndian.Uint64(b), End: binary.BigEndian.Uint64(b[8:]), Settles: settles}
	if p.End > (1<<64-1)/core.ChunkSize {
		return Purge{}, ErrBadValue
	}
	if len(b) == PurgeHoleBytes {
		p.HoleLo, p.HoleHi = binary.BigEndian.Uint64(b[16:]), binary.BigEndian.Uint64(b[24:])
		if p.trim() != p || p.HoleLo == p.HoleHi {
			return Purge{}, ErrBadValue
		}
	}
	if p.empty() && !p.Settles {
		return Purge{}, ErrBadValue
	}
	return p, nil
}

// Mtime is what a close or fsync stores: the latest of the writer's time of its last write, the
// stored mtime plus 1 ns, and 1 ns past the largest mtime the node reported past the stored one: its
// kernel holds that one, and would take the commit's for no change.
func Mtime(stored, write, reported int64) int64 { return max(write, stored+1, reported+1) }

// Ctime is what a change of a stores as its ctime at now: past a's ctime and mtime, so ctime never
// returns to a value it had, which an extension's check relies on, and a node shows it moving.
func Ctime(a *Attr, now int64) int64 { return max(now, max(a.Ctime, a.Mtime)+1) }
