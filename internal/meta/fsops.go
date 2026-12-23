package meta

import (
	"bytes"
	"encoding/binary"
	"errors"
	"unicode"
	"unicode/utf8"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// The reservation batches: a daemon reserves InodeBatch sequence numbers of a slot, or SlotBatch
// slots of a shard, with one Txn, and reserves the next batch once only InodePrefetch or
// SlotPrefetch are left, about a tenth.
const (
	InodeBatch    = 64
	InodePrefetch = 6
	SlotBatch     = 16
	SlotPrefetch  = 2
)

var (
	// ErrLocked reports a lock a live session holds in a conflicting mode.
	ErrLocked = errors.New("meta: locked")
	// ErrLoop reports a rename that would move a directory under itself.
	ErrLoop = errors.New("meta: directory moved under itself")
	// ErrAncestry reports a rename whose ancestors do not chain from the new parent to the root.
	ErrAncestry = errors.New("meta: ancestors do not reach the root")
)

// Request names a client request, whose Txn carries its replay key.
type Request struct {
	Session uint64
	Mount   uint32
	ID      uint64
	// Oldest is the mount's oldest outstanding request.
	Oldest uint64
}

// FS builds the Txns of filesystem operations on one volume, each op as the design's
// transaction table gives it. Txn and its keys and values alias FS's buffer, which the next
// operation reuses.
type FS struct {
	Volume uint32
	// CaseIndex keeps the case-folded name of every entry under c/.
	CaseIndex bool
	// Req, when set, makes the next Txn a client request's, with its replay key in the slot it changes.
	Req  *Request
	Txn  Txn
	buf  []byte
	fold []byte
	err  error
	// resetRoot is a bug a test plants: Root without its check, so a resent root creation resets the volume's counters.
	resetRoot bool
	// overwriteEntry is a bug a test plants: a new purge range replaces the pending one rather
	// than merging with it (the purge model's neg-overwrite-entry).
	overwriteEntry bool
	// truncAtChunk is a bug a test plants: a truncate's purge range starts at the chunk after the
	// new size, not at its byte (the purge model's neg-trunc-at-chunk).
	truncAtChunk bool
}

// Rename is a rename's inputs, as the daemon read them.
type Rename struct {
	SrcDir, DstDir uint64
	Src, Dst       []byte
	// Child is the moved inode and ChildMode its type.
	Child, ChildMode uint64
	// Over is the inode the destination entry names, 0 when it is absent, and OverAttr its attributes.
	Over     uint64
	OverAttr *Attr
	// Ancestors are the new parent and, for a directory, each directory above it up to the root,
	// each with the parent it read; a move across directories needs them.
	Ancestors []Ancestor
}

// Ancestor is a directory and its parent.
type Ancestor struct {
	Dir, Parent uint64
}

// Field is an attribute field and the value to set it to.
type Field struct {
	Off uint16
	V   uint64
}

// Holder is a lock key a scan of the inode's l/ found, with its value, and whether its session is
// live.
type Holder struct {
	Mode    byte
	Session uint64
	Live    bool
	Value   []byte
}

func slotOf(inode uint64) uint32 { return uint32(inode >> SeqBits) }

func (f *FS) begin(slot uint32) {
	f.Txn = Txn{Ops: f.Txn.Ops[:0]}
	f.buf, f.err = f.buf[:0], nil
	if f.Req != nil {
		f.Txn.Replay = f.appendKey(&Key{Space: SpaceFS, Volume: f.Volume, Inode: uint64(slot) << SeqBits, Tag: SlotReplay, Session: f.Req.Session, Mount: f.Req.Mount, ID: f.Req.ID})
		f.Txn.Oldest = f.Req.Oldest
	}
}

func (f *FS) end() error {
	if f.err != nil {
		f.Txn.Ops = f.Txn.Ops[:0]
	}
	return f.err
}

func (f *FS) op(o Op) { f.Txn.Ops = append(f.Txn.Ops, o) }

func (f *FS) appendKey(k *Key) []byte {
	start := len(f.buf)
	var err error
	if f.buf, err = AppendKey(f.buf, k); err != nil && f.err == nil {
		f.err = err
	}
	return f.buf[start:len(f.buf):len(f.buf)]
}

func (f *FS) key(inode uint64, tag byte, name []byte) []byte {
	return f.appendKey(&Key{Space: SpaceFS, Volume: f.Volume, Inode: inode, Tag: tag, Name: name})
}

func (f *FS) slotKey(slot uint32, tag byte, id uint64) []byte {
	return f.appendKey(&Key{Space: SpaceFS, Volume: f.Volume, Inode: uint64(slot) << SeqBits, Tag: tag, ID: id})
}

func (f *FS) lockKey(inode uint64, mode byte, session uint64) []byte {
	return f.appendKey(&Key{Space: SpaceFS, Volume: f.Volume, Inode: inode, Tag: InodeLock, Mode: mode, Session: session})
}

// bound is fs/{volume}/{inode} and the tags given, a range bound no key need equal.
func (f *FS) bound(inode uint64, tags ...byte) []byte {
	start := len(f.buf)
	f.buf = append(binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(append(f.buf, SpaceFS), f.Volume), inode), tags...)
	return f.buf[start:len(f.buf):len(f.buf)]
}

// val is what appends wrote to the buffer since start.
func (f *FS) val(start int) []byte { return f.buf[start:len(f.buf):len(f.buf)] }

func (f *FS) attr(a *Attr) []byte {
	start := len(f.buf)
	f.buf = AppendAttr(f.buf, a)
	return f.val(start)
}

// newInode puts inode's first attributes a, and its birth time, a's ctime, under a key no later Txn
// changes; an inode of a build from before that key has none.
func (f *FS) newInode(inode uint64, a *Attr) {
	f.op(Put(f.key(inode, InodeAttr, nil), f.attr(a)))
	f.op(Put(f.key(inode, InodeBirth, nil), f.u64(TimeField(a.Ctime))))
}

func (f *FS) u64(n uint64) []byte {
	start := len(f.buf)
	f.buf = binary.BigEndian.AppendUint64(f.buf, n)
	return f.val(start)
}

func (f *FS) entry(inode, mode uint64) []byte {
	start := len(f.buf)
	f.buf = AppendEntry(f.buf, inode, mode)
	return f.val(start)
}

// times moves the parent's mtime and ctime to at least now, and each by at least 1 ns.
func (f *FS) times(dir uint64, now int64) {
	a := f.key(dir, InodeAttr, nil)
	f.op(Update(a, AttrMtime, Bump, TimeField(now)))
	f.op(Update(a, AttrCtime, Bump, TimeField(now)))
}

// folded is dir's c/ key of name, case-folded: each rune of valid UTF-8 replaced by the least rune
// of its unicode.SimpleFold orbit, so two names of valid UTF-8 fold alike exactly when
// strings.EqualFold matches them; other bytes as they are; nil without CaseIndex.
func (f *FS) folded(dir uint64, name []byte) []byte {
	if !f.CaseIndex {
		return nil
	}
	f.fold = f.fold[:0]
	for len(name) > 0 {
		r, n := utf8.DecodeRune(name)
		if r == utf8.RuneError && n == 1 {
			f.fold = append(f.fold, name[0])
		} else {
			f.fold = utf8.AppendRune(f.fold, foldRune(r))
		}
		name = name[n:]
	}
	return f.key(dir, InodeFolded, f.fold)
}

func foldRune(r rune) rune {
	least := r
	for o := unicode.SimpleFold(r); o != r; o = unicode.SimpleFold(o) {
		least = min(least, o)
	}
	return least
}

// split puts value v under inode's key of tag, in pieces past MaxValue − 1 bytes, and removes
// the pieces past its own of a value that had old pieces.
func (f *FS) split(inode uint64, tag byte, name, v []byte, old int) {
	k := f.key(inode, tag, name)
	start := len(f.buf)
	var err error
	if f.buf, err = AppendHead(f.buf, v); err != nil {
		f.err = err
		return
	}
	f.op(Put(k, f.val(start)))
	m := Pieces(len(v))
	for i := 1; i <= max(m, old); i++ {
		k := f.appendKey(&Key{Space: SpaceFS, Volume: f.Volume, Inode: inode, Tag: tag | PieceBit, Piece: byte(i), Name: name})
		if i <= m {
			f.op(Put(k, Piece(v, i)))
		} else {
			f.op(Delete(k))
		}
	}
}

// purge merges add into inode's purge entry, checking that its pending entry is still the one read.
func (f *FS) purge(inode uint64, pending *Purge, add Purge) {
	k := f.slotKey(slotOf(inode), SlotPurge, inode)
	if pending != nil {
		start := len(f.buf)
		f.buf = AppendPurge(f.buf, *pending)
		f.op(Check(k, f.val(start), false))
		if !f.overwriteEntry {
			add = add.Merge(*pending)
		}
	} else {
		f.op(CheckAbsent(k, false))
	}
	if add.empty() {
		return
	}
	start := len(f.buf)
	f.buf = AppendPurge(f.buf, add)
	f.op(Put(k, f.val(start)))
}

// used adds delta to the byte counter of inode's slot and to the shard's sum of them.
func (f *FS) used(inode uint64, delta uint64) {
	if delta != 0 {
		f.op(Update(f.slotKey(slotOf(inode), SlotUsed, 0), 0, Add, delta))
		f.op(Update(f.slotKey(0, SlotSum, 0), 0, Add, delta))
	}
}

// remove ends inode's last link: its keys go, its chunks join its purge entry, and its slot's
// byte counter drops by a file's size. The check on its attributes fails if a link or a write raced.
func (f *FS) remove(inode uint64, a *Attr, pending *Purge) {
	f.op(Check(f.key(inode, InodeAttr, nil), f.attr(a), false))
	f.op(DeleteRange(f.bound(inode), f.bound(inode+1)))
	if pending != nil || a.AllocEnd > 0 {
		f.purge(inode, pending, a.Allocated(0))
	}
	if a.Mode&ModeType == ModeFile {
		f.used(inode, -a.Size)
	}
}

// unlink drops one of inode's links, which it had when read as a: the last makes it an orphan,
// which its owner frees once no mount has it open.
func (f *FS) unlink(inode uint64, a *Attr, now int64) {
	k := f.key(inode, InodeAttr, nil)
	f.op(Check(k, f.attr(a), false))
	b := *a
	b.Nlink, b.Ctime = b.Nlink-1, Ctime(a, now)
	f.op(Put(k, f.attr(&b)))
	if b.Nlink == 0 {
		f.op(Put(f.slotKey(slotOf(inode), SlotOrphan, inode), nil))
	}
}

// Free moves orphan inode, read as a with its purge entry pending, nil when it has none, to the
// purge list: remove's Txn, which also deletes its orphan entry.
func (f *FS) Free(inode uint64, a *Attr, pending *Purge) error {
	f.begin(slotOf(inode))
	f.remove(inode, a, pending)
	f.op(Delete(f.slotKey(slotOf(inode), SlotOrphan, inode)))
	return f.end()
}

// Root creates a volume's root directory and its slot counters, once.
func (f *FS) Root(a *Attr) error {
	f.begin(0)
	f.root(a)
	return f.end()
}

func (f *FS) root(a *Attr) {
	n := f.slotKey(0, SlotNext, 0)
	if !f.resetRoot {
		f.op(CheckAbsent(n, true))
	}
	f.newInode(RootInode, a)
	f.op(Put(n, f.u64(2)))
	f.op(Put(f.slotKey(0, SlotFree, 0), f.u64(1)))
	f.op(Put(f.slotKey(0, SlotSum, 0), f.u64(0)))
}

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

// ClaimClient claims client node ID id for owner, the Kubernetes node and volume CSI drew it from:
// a check that its key is absent, which fails answering the owner holding it, then the key.
func (f *FS) ClaimClient(id uint64, owner []byte) error {
	f.internal(0)
	key := f.appendKey(&Key{Space: SpaceVolume, Tag: VolumeClient, ID: id})
	f.op(CheckAbsent(key, false))
	start := len(f.buf)
	f.buf = append(f.buf, owner...)
	f.op(Put(key, f.val(start)))
	return f.end()
}

// ReleaseClient removes client node ID id's key if owner holds it: a check of owner, then the
// delete.
func (f *FS) ReleaseClient(id uint64, owner []byte) error {
	f.internal(0)
	key := f.appendKey(&Key{Space: SpaceVolume, Tag: VolumeClient, ID: id})
	start := len(f.buf)
	f.buf = append(f.buf, owner...)
	f.op(Check(key, f.val(start), false))
	f.op(Delete(key))
	return f.end()
}

// internal begins an internal Txn, one without a replay key.
func (f *FS) internal(slot uint32) {
	req := f.Req
	f.Req = nil
	f.begin(slot)
	f.Req = req
}

// ReserveInodes reserves InodeBatch sequence numbers of slot, an internal Txn whose Updated end
// the Allocator takes.
func (f *FS) ReserveInodes(slot uint32) error {
	f.internal(slot)
	f.op(Update(f.slotKey(slot, SlotNext, 0), 0, Add, InodeBatch))
	return f.end()
}

// ReserveSlots reserves SlotBatch slots from the f key at lowest, the shard's lowest slot.
func (f *FS) ReserveSlots(lowest uint32) error {
	f.internal(lowest)
	f.op(Update(f.slotKey(lowest, SlotFree, 0), 0, Add, SlotBatch))
	return f.end()
}

// live checks that directory dir still has up, its parent as read, which rmdir deletes and the
// root never has.
func (f *FS) live(dir, up uint64) {
	if dir != RootInode {
		f.op(Check(f.key(dir, InodeParent, nil), f.u64(up), false))
	}
}

// Create makes name in dir, whose parent was read as up, an entry of child, a new file, or a
// symlink to target when a's mode says so.
func (f *FS) Create(dir, up uint64, name []byte, child uint64, a *Attr, target []byte, now int64) error {
	f.begin(slotOf(dir))
	f.create(dir, up, name, child, a.Mode, now)
	f.newInode(child, a)
	if a.Mode&ModeType == ModeSymlink {
		f.split(child, InodeTarget, nil, target, 0)
	}
	f.made(dir, name, child)
	return f.end()
}

// made ends a Txn that makes child as name in dir with a Set of the entry's inode field to child,
// which it already holds, so that the replay record's last Updated value names the inode made.
func (f *FS) made(dir uint64, name []byte, child uint64) {
	f.op(Update(f.key(dir, InodeEntry, name), 0, Set, child))
}

func (f *FS) create(dir, up uint64, name []byte, child, mode uint64, now int64) {
	d := f.key(dir, InodeEntry, name)
	f.op(CheckAbsent(d, true))
	f.live(dir, up)
	f.op(Put(d, f.entry(child, mode)))
	if c := f.folded(dir, name); c != nil {
		f.op(CheckAbsent(c, true))
		f.op(Put(c, name))
	}
	f.times(dir, now)
}

// Mkdir makes name in dir, whose parent was read as up, the directory child: a sequence of dir's
// slot or, when fresh, the first of a slot from the daemon's reservation (Allocator.Directory), whose
// next InodeBatch sequences the daemon keeps.
func (f *FS) Mkdir(dir, up uint64, name []byte, child uint64, a *Attr, fresh bool, now int64) error {
	f.begin(slotOf(dir))
	f.create(dir, up, name, child, a.Mode, now)
	f.op(Update(f.key(dir, InodeAttr, nil), AttrNlink, Add, 1))
	if fresh {
		n := f.slotKey(slotOf(child), SlotNext, 0)
		f.op(CheckAbsent(n, false))
		f.op(Put(n, f.u64(child&seqMask+1+InodeBatch)))
	}
	f.newInode(child, a)
	f.op(Put(f.key(child, InodeParent, nil), f.u64(dir)))
	f.made(dir, name, child)
	return f.end()
}

// Link makes name in dir, whose parent was read as up, a further entry of child, read as a.
func (f *FS) Link(dir, up uint64, name []byte, child uint64, a *Attr, now int64) error {
	f.begin(slotOf(dir))
	f.create(dir, up, name, child, a.Mode, now)
	k := f.key(child, InodeAttr, nil)
	f.op(Check(k, f.attr(a), false))
	b := *a
	b.Nlink, b.Ctime = b.Nlink+1, Ctime(a, now)
	f.op(Put(k, f.attr(&b)))
	return f.end()
}

// Unlink removes name, child's entry in dir; child was read as a. The last link's removal makes
// child an orphan, which its owner frees once no mount has it open.
func (f *FS) Unlink(dir uint64, name []byte, child uint64, a *Attr, now int64) error {
	f.begin(slotOf(dir))
	f.drop(dir, name, child, a.Mode, now)
	f.unlink(child, a, now)
	return f.end()
}

// named checks that name in dir still is child's entry, as read, and returns its key. It is not final, as it
// also fails once another node gave the name to another inode: only a read that finds no entry is ENOENT.
func (f *FS) named(dir uint64, name []byte, child, mode uint64) []byte {
	d := f.key(dir, InodeEntry, name)
	f.op(Check(d, f.entry(child, mode), false))
	return d
}

func (f *FS) drop(dir uint64, name []byte, child, mode uint64, now int64) {
	d := f.named(dir, name, child, mode)
	f.op(Delete(d))
	if c := f.folded(dir, name); c != nil {
		f.op(Delete(c))
	}
	f.times(dir, now)
}

// Rmdir removes name, the empty directory child in dir.
func (f *FS) Rmdir(dir uint64, name []byte, child uint64, now int64) error {
	f.begin(slotOf(dir))
	f.drop(dir, name, child, ModeDir, now)
	f.op(CheckEmpty(f.bound(child, InodeEntry), f.bound(child, InodeEntry+1), true))
	f.op(DeleteRange(f.bound(child), f.bound(child+1)))
	f.op(Update(f.key(dir, InodeAttr, nil), AttrNlink, Add, 1<<64-1))
	return f.end()
}

// Rename moves r.Src in r.SrcDir to r.Dst in r.DstDir, replacing what the destination named; when
// both name the same inode, it changes nothing, as POSIX says.
func (f *FS) Rename(r *Rename, now int64) error {
	dir := r.ChildMode&ModeType == ModeDir
	across := r.SrcDir != r.DstDir
	switch {
	case dir && across:
		if err := ancestry(r); err != nil {
			return err
		}
	case across && r.DstDir != RootInode && (len(r.Ancestors) == 0 || r.Ancestors[0].Dir != r.DstDir):
		return ErrAncestry
	}
	f.begin(slotOf(r.DstDir))
	src := f.named(r.SrcDir, r.Src, r.Child, r.ChildMode)
	if r.Over == r.Child {
		f.named(r.DstDir, r.Dst, r.Child, r.ChildMode)
		return f.end()
	}
	f.op(Delete(src))
	cs := f.folded(r.SrcDir, r.Src)
	if cs != nil {
		f.op(Delete(cs))
	}
	c := f.folded(r.DstDir, r.Dst)
	var dst []byte
	switch {
	case r.Over == 0:
		dst = f.key(r.DstDir, InodeEntry, r.Dst)
		f.op(CheckAbsent(dst, false))
		switch {
		case c == nil:
		case bytes.Equal(c, cs):
			f.op(Check(c, r.Src, true))
		default:
			f.op(CheckAbsent(c, true))
		}
	case r.OverAttr.Mode&ModeType == ModeDir:
		dst = f.named(r.DstDir, r.Dst, r.Over, r.OverAttr.Mode)
		f.op(CheckEmpty(f.bound(r.Over, InodeEntry), f.bound(r.Over, InodeEntry+1), true))
		f.op(DeleteRange(f.bound(r.Over), f.bound(r.Over+1)))
		f.op(Update(f.key(r.DstDir, InodeAttr, nil), AttrNlink, Add, 1<<64-1))
	default:
		dst = f.named(r.DstDir, r.Dst, r.Over, r.OverAttr.Mode)
		f.unlink(r.Over, r.OverAttr, now)
	}
	f.op(Put(dst, f.entry(r.Child, r.ChildMode)))
	f.op(Update(f.key(r.Child, InodeAttr, nil), AttrCtime, Bump, TimeField(now)))
	if c != nil {
		f.op(Put(c, r.Dst))
	}
	f.times(r.SrcDir, now)
	if !across {
		return f.end()
	}
	f.times(r.DstDir, now)
	if dir {
		f.op(Update(f.key(r.SrcDir, InodeAttr, nil), AttrNlink, Add, 1<<64-1))
		f.op(Update(f.key(r.DstDir, InodeAttr, nil), AttrNlink, Add, 1))
		f.op(Put(f.key(r.Child, InodeParent, nil), f.u64(r.DstDir)))
	}
	for _, a := range r.Ancestors {
		f.live(a.Dir, a.Parent)
	}
	return f.end()
}

// Resent is the Txn of a resent request whose own lookups now fail, so it cannot be built again:
// with the replay key of the slot of dir, the directory it changed, and a final check that its
// entry name in src holds a value no entry has, which fails unless the record answers.
func (f *FS) Resent(dir, src uint64, name []byte) error {
	f.begin(slotOf(dir))
	f.op(Check(f.key(src, InodeEntry, name), nil, true))
	return f.end()
}

// ancestry checks that r's ancestors chain from its new parent to the root without the moved directory.
func ancestry(r *Rename) error {
	next := r.DstDir
	for _, a := range r.Ancestors {
		if a.Dir == r.Child {
			return ErrLoop
		}
		if a.Dir != next {
			return ErrAncestry
		}
		next = a.Parent
	}
	switch {
	case next == r.Child || r.Child == RootInode:
		return ErrLoop
	case next != RootInode:
		return ErrAncestry
	}
	return nil
}

// SetDirAttr sets fields of directory dir's attributes, whose parent was read as up, and moves its
// ctime to at least now, by Updates alone, since every create in it changes them.
func (f *FS) SetDirAttr(dir, up uint64, now int64, set ...Field) error {
	f.begin(slotOf(dir))
	f.live(dir, up)
	k := f.key(dir, InodeAttr, nil)
	for _, s := range set {
		f.op(Update(k, s.Off, Set, s.V))
	}
	f.op(Update(k, AttrCtime, Bump, TimeField(now)))
	return f.end()
}

// SetAttr replaces inode's attributes, read as old, with b: a close, fsync, size change,
// alloc_end raise or setattr of a file, or a shrink, which Truncate makes.
func (f *FS) SetAttr(inode uint64, old, b *Attr, pending *Purge) error {
	return f.setAttr(inode, old, b, pending, b.Size < old.Size, false)
}

// Extend is SetAttr of a larger size, or of a raise of alloc_end, that commits only while no
// purge of inode is pending, as the purge would zero bytes the new size covers. When b changes
// only the size, the allocation and later times, it compares only old's size, allocation and
// ctime, which every truncate moves, and Bumps the times, so another node's Touch, which moves
// mtime alone, never fails it.
func (f *FS) Extend(inode uint64, old, b *Attr) error {
	n, o := *b, *old
	n.Size, n.AllocEnd, n.HoleLo, n.HoleHi, n.Mtime, n.Ctime = o.Size, o.AllocEnd, o.HoleLo, o.HoleHi, o.Mtime, o.Ctime
	if n != o || b.Mtime < old.Mtime || b.Ctime < old.Ctime || old.HoleLo < old.HoleHi && b.HoleLo >= b.HoleHi {
		return f.setAttr(inode, old, b, nil, false, true)
	}
	f.begin(slotOf(inode))
	k := f.key(inode, InodeAttr, nil)
	f.op(CheckField(k, AttrSize, old.Size))
	f.op(CheckField(k, AttrAllocEnd, old.AllocEnd))
	f.op(CheckField(k, AttrCtime, TimeField(old.Ctime)))
	if old.HoleLo < old.HoleHi {
		f.op(CheckField(k, attrHoleLo, old.HoleLo))
		f.op(CheckField(k, attrHoleHi, old.HoleHi))
	}
	f.op(CheckAbsent(f.slotKey(slotOf(inode), SlotPurge, inode), false))
	moved := func(off uint16, mode Mode, was, now uint64) {
		if now != was {
			f.op(Update(k, off, mode, now))
		}
	}
	moved(AttrSize, Set, old.Size, b.Size)
	moved(AttrAllocEnd, Set, old.AllocEnd, b.AllocEnd)
	moved(AttrMtime, Bump, TimeField(old.Mtime), TimeField(b.Mtime))
	moved(AttrCtime, Bump, TimeField(old.Ctime), TimeField(b.Ctime))
	if b.HoleLo != old.HoleLo || b.HoleHi != old.HoleHi {
		f.op(Update(k, attrHoleLo, Set, b.HoleLo))
		f.op(Update(k, attrHoleHi, Set, b.HoleHi))
	}
	f.used(inode, b.Size-old.Size)
	return f.end()
}

// Touch moves inode's mtime to at least t and 1 ns past the stored one while its size is still
// size: a commit of writes inside the file, which nodes writing it at once all make, so it
// compares the size alone, and fails once the inode is gone. It leaves ctime, which Extend
// compares, so a node shows ctime as at least mtime.
func (f *FS) Touch(inode, size uint64, t int64) error {
	f.begin(slotOf(inode))
	k := f.key(inode, InodeAttr, nil)
	f.op(CheckField(k, AttrSize, size))
	f.op(Update(k, AttrMtime, Bump, TimeField(t)))
	return f.end()
}

// Truncate sets inode's size, its attributes read as old, to b's, lowering alloc_end to the new
// size's chunks and merging the bytes from the new size on into the purge entry, pending as read:
// those a mount wrote past old's size before committing it are cut as well. A size above old's
// commits only while no purge is pending, as Extend's does. It cuts b's allocation too, so b is what
// the inode then holds: a mount that kept the old one would write a chunk it cut with no raise.
func (f *FS) Truncate(inode uint64, old, b *Attr, pending *Purge) error {
	return f.setAttr(inode, old, b, pending, true, false)
}

// Names adds to a Txn that leaves inode the attributes a: its replay record's last Updated value
// then names inode, as made's names the inode made. The Put restores the field the Update took.
func (f *FS) Names(inode uint64, a *Attr) error {
	k := f.key(inode, InodeAttr, nil)
	f.op(Update(k, 0, Set, inode))
	f.op(Put(k, f.attr(a)))
	return f.end()
}

// Cuts reports whether Truncate, given the same, leaves the inode a purge entry.
func (f *FS) Cuts(old *Attr, size uint64, pending *Purge) bool {
	_, due := f.cuts(old, size, pending)
	return due
}

func (f *FS) cuts(old *Attr, size uint64, pending *Purge) (Purge, bool) {
	r := old.Allocated(size)
	if f.truncAtChunk {
		r = old.Allocated(Chunks(size) * core.ChunkSize)
	}
	return r, pending != nil || !r.empty() || size > old.Size
}

func (f *FS) setAttr(inode uint64, old, b *Attr, pending *Purge, cut, extend bool) error {
	f.begin(slotOf(inode))
	k := f.key(inode, InodeAttr, nil)
	f.op(Check(k, f.attr(old), false))
	if extend {
		f.op(CheckAbsent(f.slotKey(slotOf(inode), SlotPurge, inode), false))
	}
	if cut {
		if r, due := f.cuts(old, b.Size, pending); due {
			f.purge(inode, pending, r)
		}
		b.cut(Chunks(b.Size))
	}
	f.op(Put(k, f.attr(b)))
	f.used(inode, b.Size-old.Size)
	return f.end()
}

// Settle has the bytes of inode's allocation past its size purged, but for those below the highest
// mark of a mount that has it open: a purge entry that Settles, put while none is pending and the
// attributes are still a, whose ctime it moves so that every node that reads them next sees them
// changed and reads the entry before it extends the file.
func (f *FS) Settle(inode uint64, a *Attr, now int64) error {
	b := *a
	b.Ctime = Ctime(a, now)
	if err := f.Extend(inode, a, &b); err != nil {
		return err
	}
	e := a.Allocated(a.Size)
	e.Settles = true
	k := f.slotKey(slotOf(inode), SlotPurge, inode)
	start := len(f.buf)
	f.buf = AppendPurge(f.buf, e)
	f.op(Put(k, f.val(start)))
	return f.end()
}

// Lock takes a lock of mode on inode for session, its key holding value, given the holders a scan
// of the inode's l/ keys of mode's kind (LockFlock) found, in key order; a shared lock needs only
// the kind's exclusive keys. The keys of dead sessions and session's own go in the same Txn, each
// checked on the value scanned, and one a live session holds in a conflicting mode is ErrLocked.
// Keys of the other kind are neither read nor checked. A Txn that deletes another session's key
// raises the kind's floor key to floor, the acknowledged session-table version that showed the
// key free (LockFloor); one that lowers session's own exclusive key to shared raises it to own,
// for a restarted daemon's successor the version of a session table listing its incarnation, as
// its Unlock does, since the readers it lets in may otherwise read before its predecessor's late
// writes land (the sessions model's DowngradeKeepsFloor); others pass own 0.
func (f *FS) Lock(inode uint64, mode byte, session uint64, held []Holder, value []byte, floor, own uint64) error {
	f.begin(slotOf(inode))
	kind := mode & LockFlock
	from := f.bound(inode, InodeLock, kind|LockShared)
	if mode == kind|LockShared {
		from = f.bound(inode, InodeLock, kind|LockExclusive)
	}
	raise := uint64(0)
	for _, h := range held {
		if h.Mode&LockFlock != kind || h.Mode == kind|LockFloorMode || mode == kind|LockShared && h.Mode != kind|LockExclusive {
			continue
		}
		if h.Live && h.Session != session {
			f.Txn.Ops = f.Txn.Ops[:0]
			return ErrLocked
		}
		k := f.lockKey(inode, h.Mode, h.Session)
		if bytes.Compare(from, k) < 0 {
			f.op(CheckEmpty(from, k, false))
		}
		start := len(f.buf)
		f.buf = append(f.buf, h.Value...)
		f.op(Check(k, f.val(start), false))
		f.op(Delete(k))
		switch {
		case h.Session != session:
			raise = max(raise, floor)
		case mode == kind|LockShared:
			raise = max(raise, own)
		}
		start = len(f.buf)
		f.buf = append(append(f.buf, k...), 0)
		from = f.val(start)
	}
	f.op(CheckEmpty(from, f.bound(inode, InodeLock, (kind|LockExclusive)+1), false))
	f.raiseFloor(inode, kind, held, raise)
	start := len(f.buf)
	f.buf = append(f.buf, value...)
	v := f.val(start)
	f.op(Put(f.lockKey(inode, mode, session), v))
	return f.end()
}

// LockFloor is the version in the floor key of kind's lock keys among held, or 0: the newest
// acknowledged session-table version under which a lock of the kind freed another session's key.
// A lock's holder names at least it as the floor of its chunk writes and reads, so that a holder
// after the next, its node's table older, is not ordered before the late write of the session
// whose key was freed (the sessions model's LockKeepsFloor).
func LockFloor(held []Holder, kind byte) uint64 {
	v, _ := lockFloor(held, kind)
	return v
}

// lockFloor is kind's floor among held and its holder, nil for none; a value that does not decode
// reads as 0.
func lockFloor(held []Holder, kind byte) (uint64, *Holder) {
	for i := range held {
		if h := &held[i]; h.Mode == kind|LockFloorMode {
			if len(h.Value) != 8 {
				return 0, h
			}
			return binary.BigEndian.Uint64(h.Value), h
		}
	}
	return 0, nil
}

// raiseFloor raises kind's floor key on inode to floor, if above the one among held, checking
// the value scanned (or its absence), so that a racing raise fails the non-final check.
func (f *FS) raiseFloor(inode uint64, kind byte, held []Holder, floor uint64) {
	kept, h := lockFloor(held, kind)
	if floor <= kept {
		return
	}
	k := f.lockKey(inode, kind|LockFloorMode, 0)
	if h != nil {
		start := len(f.buf)
		f.buf = append(f.buf, h.Value...)
		f.op(Check(k, f.val(start), false))
	} else {
		f.op(CheckAbsent(k, false))
	}
	f.op(Put(k, f.u64(floor)))
}

// Unlock drops session's lock of mode on inode if its key holds value, as the writer it names
// wrote it: a dead writer's late unlock leaves its successor's key alone. Otherwise the non-final
// check fails. A restarted daemon's successor giving back its predecessor's lock raises the
// floor key to floor, the version of a session table listing its incarnation, given held, the
// keys of mode's kind a scan found: the predecessor's writes may still land on a storage node
// counted as acknowledging that version through its down mark, and the next holder's floor
// makes the node hold it, refusing them, before it orders the holder's writes (the sessions
// model's ReleaseKeepsFloor). Others pass held nil and floor 0.
func (f *FS) Unlock(inode uint64, mode byte, session uint64, value []byte, held []Holder, floor uint64) error {
	f.begin(slotOf(inode))
	k := f.lockKey(inode, mode, session)
	start := len(f.buf)
	f.buf = append(f.buf, value...)
	f.op(Check(k, f.val(start), false))
	f.op(Delete(k))
	f.raiseFloor(inode, mode&LockFlock, held, floor)
	return f.end()
}

// SetXattr sets inode's xattr name to v, in pieces past MaxValue − 1 bytes, and moves inode's
// ctime to now. head is the head read under name, nil for none, which the Txn checks, not final,
// so the old pieces past v's it deletes are exactly the old value's; create, for XATTR_CREATE,
// makes a name there a final failure. inode was read as a, with up as its parent if a directory.
func (f *FS) SetXattr(inode uint64, a *Attr, up uint64, name, v, head []byte, create bool, now int64) error {
	f.begin(slotOf(inode))
	old := f.head(inode, name, head, create)
	f.split(inode, InodeXattr, name, v, old)
	f.exists(inode, a, up, now)
	return f.end()
}

// RemoveXattr removes inode's xattr name, read as head, as SetXattr sets one.
func (f *FS) RemoveXattr(inode uint64, a *Attr, up uint64, name, head []byte, now int64) error {
	f.begin(slotOf(inode))
	old := f.head(inode, name, head, false)
	f.split(inode, InodeXattr, name, nil, old)
	f.Txn.Ops[1] = Delete(f.Txn.Ops[1].Key)
	f.exists(inode, a, up, now)
	return f.end()
}

// head checks that inode's xattr name holds head, or nothing when nil or create, finally when
// create, and returns head's piece count: every piece when it does not decode, so a set clears them.
func (f *FS) head(inode uint64, name, head []byte, create bool) int {
	k := f.key(inode, InodeXattr, name)
	if head == nil || create {
		f.op(CheckAbsent(k, create))
		return 0
	}
	f.op(Check(k, head, false))
	n, _, err := DecodeHead(head)
	if err != nil {
		return maxPieces
	}
	return n
}

// exists checks that inode, read as a with up as its parent if a directory, was not removed: a
// directory by its P, a file by its attributes, so a write racing a setxattr makes it retry; and
// moves its ctime to now.
func (f *FS) exists(inode uint64, a *Attr, up uint64, now int64) {
	k := f.key(inode, InodeAttr, nil)
	if a.Mode&ModeType == ModeDir {
		f.live(inode, up)
	} else {
		f.op(Check(k, f.attr(a), false))
	}
	f.op(Update(k, AttrCtime, Bump, TimeField(now)))
}
