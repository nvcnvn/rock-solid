package meta

import (
	"encoding/binary"
	"errors"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Volume is a volume's record: its pool, its size in bytes and whether it keeps case_index.
type Volume struct {
	Pool      core.PoolID
	Size      uint64
	CaseIndex bool
	// Deleting says the volume's keys are gone and its pool's disks are sweeping its chunks.
	Deleting bool
}

// AppendVolume appends r's encoding to dst: the pool in 32 bits, the size in 64 and a flags
// byte whose low bit is CaseIndex and next bit Deleting.
func AppendVolume(dst []byte, r *Volume) []byte {
	var flags byte
	if r.CaseIndex {
		flags = 1
	}
	if r.Deleting {
		flags |= 2
	}
	return append(binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(dst, uint32(r.Pool)), r.Size), flags)
}

// ErrBadVolume is a volume record of the wrong length or with an unknown flag.
var ErrBadVolume = errors.New("meta: bad volume record")

// DecodeVolume decodes a volume record AppendVolume encoded.
func DecodeVolume(b []byte) (Volume, error) {
	if len(b) != 13 || b[12] > 3 {
		return Volume{}, ErrBadVolume
	}
	return Volume{Pool: core.PoolID(binary.BigEndian.Uint32(b)), Size: binary.BigEndian.Uint64(b[4:]), CaseIndex: b[12]&1 != 0, Deleting: b[12]&2 != 0}, nil
}

// ReadVolume reads volume f.Volume's record: a check that it is absent, which fails answering the
// record if the volume exists.
func (f *FS) ReadVolume() error {
	f.internal(0)
	f.op(CheckAbsent(f.appendKey(&Key{Space: SpaceVolume, Volume: f.Volume, Tag: VolumeRecord}), false))
	return f.end()
}

// DeleteVolume starts deleting volume f.Volume, whose record is r: it sets the record's Deleting
// and removes the volume's fs/ range, in one Txn checked on r, so the range goes only with a record
// saying deleting, which keeps the pool for the sweep of its chunks. A failed check, the first op,
// answers with the record, absent once DropVolume removed it. A record already deleting is set
// again, and its empty range removed again. Volume 0 is ErrBadKey.
func (f *FS) DeleteVolume(r *Volume) error {
	f.internal(0)
	if f.Volume == 0 {
		f.err = ErrBadKey
	}
	key := f.appendKey(&Key{Space: SpaceVolume, Volume: f.Volume, Tag: VolumeRecord})
	start := len(f.buf)
	f.buf = AppendVolume(f.buf, r)
	f.op(Check(key, f.val(start), false))
	d := *r
	d.Deleting = true
	start = len(f.buf)
	f.buf = AppendVolume(f.buf, &d)
	f.op(Put(key, f.val(start)))
	prefix := f.bound(0)[:5]
	f.op(DeleteRange(prefix, PrefixEnd(prefix)))
	return f.end()
}

// ResizeVolume sets volume f.Volume's size, whose record is r, to size: a check of r, then the
// record with the new size. A failed check, the first op, answers with the record. Volume 0, or a
// record deleting, is ErrBadKey.
func (f *FS) ResizeVolume(r *Volume, size uint64) error {
	f.internal(0)
	key := f.appendKey(&Key{Space: SpaceVolume, Volume: f.Volume, Tag: VolumeRecord})
	start := len(f.buf)
	f.buf = AppendVolume(f.buf, r)
	f.op(Check(key, f.val(start), false))
	if f.Volume == 0 || r.Deleting {
		f.err = ErrBadKey
	}
	n := *r
	n.Size = size
	start = len(f.buf)
	f.buf = AppendVolume(f.buf, &n)
	f.op(Put(key, f.val(start)))
	return f.end()
}

// DropVolume removes volume f.Volume's record r, deleting, once every disk of its pool has swept
// its chunks. Its name key stays, naming a volume with no record, which a create of that name takes
// over. A failed check, the first op, answers with the record. Volume 0, or a record not
// deleting, is ErrBadKey.
func (f *FS) DropVolume(r *Volume) error {
	f.internal(0)
	key := f.appendKey(&Key{Space: SpaceVolume, Volume: f.Volume, Tag: VolumeRecord})
	start := len(f.buf)
	f.buf = AppendVolume(f.buf, r)
	f.op(Check(key, f.val(start), false))
	if f.Volume == 0 || !r.Deleting {
		f.err = ErrBadKey
	}
	f.op(Delete(key))
	return f.end()
}

// CreateVolume creates volume f.Volume, the ID the volume ID counter holds, absent for ID 1: its
// record r, the counter past it and its root a, as Root makes it. A failed counter check, the
// first op, answers with the counter, the ID to take. A non-nil name also points the volume's name
// key at it, checked first to be absent, or to hold prev, a volume since deleted; that check, the
// second op, answers with the volume holding the name. Volume 0 is ErrBadKey.
func (f *FS) CreateVolume(r *Volume, name []byte, prev uint32, a *Attr) error {
	f.begin(0)
	if f.Volume == 0 {
		f.err = ErrBadKey
	}
	counter := f.appendKey(&Key{Space: SpaceVolume, Tag: VolumeRecord})
	if f.Volume == 1 {
		f.op(CheckAbsent(counter, false))
	} else {
		f.op(Check(counter, f.u64(uint64(f.Volume)), false))
	}
	if name != nil {
		key := f.appendKey(&Key{Space: SpaceVolume, Tag: VolumeName, Name: name})
		if prev == 0 {
			f.op(CheckAbsent(key, false))
		} else {
			f.op(Check(key, f.u64(uint64(prev)), false))
		}
		f.op(Put(key, f.u64(uint64(f.Volume))))
	}
	f.op(Put(counter, f.u64(uint64(f.Volume)+1)))
	start := len(f.buf)
	f.buf = AppendVolume(f.buf, r)
	v := f.val(start)
	f.op(Put(f.appendKey(&Key{Space: SpaceVolume, Volume: f.Volume, Tag: VolumeRecord}), v))
	f.root(a)
	return f.end()
}
