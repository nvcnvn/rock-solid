package sim

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// PageSize is the size of a page of a mount's page cache.
const PageSize = 4096

// File operations a mount's processes record, the low byte of an operation's first input word;
// the rest of that word is the file's node ID, which an open reports in its second output word.
// Inputs: open (flags, name), create (flags, name), unlink (0, name), rename (0, name, new name), a
// name as PackName packs it, read and mapped read (offset, length), write (offset, length, the data's
// first 8 bytes as a little-endian word), fsync, close, truncate (size), copy (source offset,
// length, destination offset), lock (the lock's type) and append (0, then as a write). Outputs
// begin with the errno; a write's, an append's and a copy's go on with the bytes written, a
// write's then with 1 if a page it filled whole left the page cache before its WRITE went out, so
// that a READ may have put the old bytes back as current, a race of fuse_fill_write_pages no
// daemon sees, and with 1 if it is one that syncs (WriteSynced), failed or not, and an append's fourth word with the offset it wrote at; a read's with the bytes
// returned, then with what its 8-byte words say when each holds id<<32 | its offset/8: the least
// ID among the words that are not zero, a word holding another offset counting as ID 0, and the
// offset of the first zero word, or of the read's end if none is.
const (
	FileOpen = iota + 1
	FileRead
	FileMapRead
	FileWrite
	FileFsync
	FileClose
	FileTruncate
	FileCopy
	FileLock
	FileAppend
	FileCreate
	FileUnlink
	FileRename
	FilePunch
	FileLink
)

const (
	enoent  = 2
	eio     = 5
	enodev  = 19
	enosys  = 38
	enodata = 61
	estale  = 116

	// maxPagesLimit is fuse_max_pages_limit's default.
	maxPagesLimit = 256
)

// ErrNoInode is a write of inval_inode for a node the kernel does not hold, which it refuses
// with ENOENT (fuse_reverse_inval_inode, inode.c).
var ErrNoInode = errors.New("sim: inval_inode of a node the kernel does not hold")

// ErrWedged is a write of inval_inode dropping a page that a request the daemon has not answered
// holds locked. invalidate_inode_pages2_range waits for the page's lock in the writer, so a daemon
// that answers its requests from the loop that wrote it blocks for good.
var ErrWedged = errors.New("sim: inval_inode waits on a page locked by a request only its writer can answer")

var (
	errUnique    = errors.New("sim: reply to no request the kernel is waiting on")
	errUnhandled = errors.New("sim: frame the kernel model does not handle")
)

// Mount is the kernel side of one FUSE mount, as fs/fuse of its Kernel runs a mount without
// writeback_cache, for the simulator's file clients: its processes open, read, write, fsync and
// close files, recording each operation in a History, and it talks to its daemon only through
// /dev/fuse frames, Read giving the daemon the next request and Write taking a reply or
// notification. It holds the root directory's files; a process holds one of them open at a time.
// Each rule cites the function of fs/fuse (or mm/filemap.c) it follows.
type Mount struct {
	k       Kernel
	adv     *core.Rand
	now     func() core.Tick
	hist    *History
	unique  uint64
	queue   [][]byte
	replies map[uint64]func(errno int32, body []byte) error
	blocked []func()
	// processing are the requests the daemon read and has not answered, in the order read, which
	// FUSE_NOTIFY_RESEND requeues.
	processing []sent
	// closing are the file handles a close let go of whose RELEASE is not yet answered.
	closing map[uint64]bool
	// undoing are the processes whose failed direct call the kernel undoes (Undoing).
	undoing map[uint32]undo
	// late are the page drops of reads that stored an answer's new size or mtime and of opens answered
	// without FOPEN_KEEP_CACHE, each yet to drop the pages, which run at the daemon's next Read, or later
	// (Lag): other processes read those pages meanwhile (issues #676 and #681). ponytail: a LOOKUP's drop is at
	// once; the kernel has the gap there too.
	late []lateDrop
	lag  *core.Rand
	// NoGap is a kernel that lets no reader in between, for tests of what the daemon alone decides.
	NoGap bool
	// AskOnce has a Grant take the first answer for good, for tests of the rule that it does not.
	AskOnce bool
	asks    uint32
	// resends counts the daemons that adopted the mount, each of which had the kernel resend its requests.
	resends int

	ready, autoInval, bigWrites, noFlush, noFsync, posixLocks, noCopy64 bool
	maxWrite, maxPages                                                  int64
	attrVersion                                                         uint64
	longest                                                             core.Tick
	dentries                                                            map[string]dentry
	inodes                                                              map[uint64]*inode
	// dirLocked is set while a call holds the root directory's inode lock (lockDir).
	dirLocked bool
	// ids and names are the nodes and names the kernel took, in the order taken.
	ids   []uint64
	names []string
}

// undo is the kernel's truncate after a failed direct call, by an io_uring or not, which began after so many adoptions.
type undo struct {
	ring    bool
	resends int
}

type sent struct {
	unique      uint64
	frame       []byte
	interrupted bool
}

type dentry struct {
	ino    uint64
	expiry core.Tick
}

type inode struct {
	id, size     uint64
	mtime        uint64
	mtimeNsec    uint32
	expiry       core.Tick
	stale        bool
	sizeUnstable bool
	appending    bool
	attrVersion  uint64
	opens        int
	pages        []*page
}

// A page that is not uptodate and not locked holds nothing a read uses, as if it were absent.
type page struct {
	data     [PageSize]byte
	uptodate bool
	locked   bool
	drop     bool
	// owed says that the kernel holds an answer's new size or mtime and has yet to drop the page (Mount.late).
	owed bool
	// read is the number of the READ that filled the page, if one did, and got when it was answered.
	read uint64
	got  core.Tick
	// writes counts the cached WRITEs out that hold the page, until their replies.
	writes int
}

// NewMount mounts a FUSE filesystem on Linux6_18 (Kernel.Mount).
func NewMount(now func() core.Tick, h *History) *Mount { return Linux6_18.Mount(now, h) }

// initReply follows process_init_reply (inode.c).
func (m *Mount) initReply(errno int32, body []byte) error {
	o, err := fuseproto.DecodeInitOut(body)
	switch {
	case errno != 0 || err != nil || o.Major != 7:
		return fmt.Errorf("sim: INIT refused: errno %d, %+v, %v", errno, o, err)
	case o.Flags&fuseproto.FlagWritebackCache != 0:
		return fmt.Errorf("sim: INIT answered with writeback_cache, which the kernel model does not run: %w", errUnhandled)
	}
	m.ready = true
	m.autoInval = o.Flags&fuseproto.FlagAutoInvalData != 0
	m.bigWrites = o.Flags&fuseproto.FlagBigWrites != 0
	m.posixLocks = o.Flags&fuseproto.FlagPosixLocks != 0
	m.maxWrite = max(4096, int64(o.MaxWrite))
	m.maxPages = 32
	if o.Flags&fuseproto.FlagMaxPages != 0 {
		m.maxPages = min(maxPagesLimit, max(int64(o.MaxPages), 1))
	}
	return nil
}

// Read takes the oldest request the daemon has not read, as a read of /dev/fuse does, or under
// the adversary the one it picks (Mount.Adversary).
func (m *Mount) Read() ([]byte, bool) {
	m.DropLate()
	if len(m.queue) == 0 {
		return nil, false
	}
	i := m.pick()
	f := m.queue[i]
	m.queue = slices.Delete(m.queue, i, i+1)
	if u := binary.LittleEndian.Uint64(f[8:]); m.replies[u] != nil {
		m.processing = append(m.processing, sent{unique: u, frame: f})
	}
	return f, true
}

// Write hands the kernel a reply or notification, as a write to /dev/fuse does (fuse_dev_do_write,
// dev.c), and reports what such a write would fail with: a malformed frame, a reply to no request
// waiting, or a notification other than inval_inode, which the model does not handle.
func (m *Mount) Write(frame []byte) error {
	h, body, err := fuseproto.DecodeReply(frame)
	if err != nil {
		return err
	}
	if h.Unique == 0 {
		return m.notify(h.Error, body)
	}
	if h.Error > 0 || h.Error <= -512 || h.Error != 0 && len(body) != 0 {
		return fuseproto.ErrReply
	}
	then, ok := m.replies[h.Unique]
	if !ok {
		return errUnique
	}
	delete(m.replies, h.Unique)
	m.answered(h.Unique)
	err = then(-h.Error, body)
	// Only a reply unlocks a page or completes INIT, which the blocked operations wait on.
	b := m.blocked
	m.blocked = nil
	for _, f := range b {
		f()
	}
	return err
}

// notify follows fuse_notify (dev.c) for resend (fuse_resend) and for inval_inode,
// fuse_reverse_inval_inode (inode.c): the attributes go stale, and the pages from off, all of them
// for a length of 0 or less, are dropped, the write waiting for each locked one (ErrWedged).
func (m *Mount) notify(code int32, body []byte) error {
	if code == fuseproto.NotifyResend && m.k.Resends() {
		m.resend()
		return nil
	}
	if code != fuseproto.NotifyInvalInode {
		return errUnhandled
	}
	ino, off, n, err := fuseproto.DecodeInvalInode(body)
	if err != nil {
		return err
	}
	in := m.inodes[ino]
	if in == nil {
		return ErrNoInode
	}
	last := int64(-1)
	if n > 0 {
		last = (off + n - 1) / PageSize
	}
	if off >= 0 && in.locked(off/PageSize, last) {
		return ErrWedged
	}
	m.attrVersion++
	in.attrVersion = m.attrVersion
	in.stale = true
	if off >= 0 {
		in.invalidate(off/PageSize, last)
	}
	return nil
}

// resend follows fuse_resend (dev.c): every request the daemon read and has not answered goes
// back ahead of those it has not read, its unique marked with UniqueResend, which its reply must
// carry, in the order of the processing hash's buckets and, within one, the order read. The kernel
// does so per device, each clone with its own processing hash; the sim's mount has one device.
func (m *Mount) resend() {
	m.resends++
	slices.SortStableFunc(m.processing, func(a, b sent) int { return cmp.Compare(pqHash(a.unique), pqHash(b.unique)) })
	q := make([][]byte, 0, len(m.processing)+len(m.queue))
	for _, r := range m.processing {
		u := r.unique | fuseproto.UniqueResend
		f := slices.Clone(r.frame)
		binary.LittleEndian.PutUint64(f[8:], u)
		then := m.replies[r.unique]
		delete(m.replies, r.unique)
		m.replies[u] = then
		q = append(q, f)
	}
	m.queue = append(q, m.queue...)
	m.processing = m.processing[:0]
}

// pqHash is fuse_req_hash (dev.c): hash_long of the unique, its interrupt bit cleared, into
// FUSE_PQ_HASH_BITS of 8.
func pqHash(unique uint64) uint64 { return (unique &^ 1) * 0x61C8864680B583EB >> 56 }

func (m *Mount) send(r *fuseproto.Request, then func(errno int32, body []byte) error) {
	r.Unique = m.Number() // fuse_get_unique_locked (dev.c): FUSE_REQ_ID_STEP
	m.queue = append(m.queue, fuseproto.AppendRequest(nil, r))
	m.replies[r.Unique] = then
}

// Number takes the next request ID for a request the run makes in the kernel's place, which it hands
// the daemon after those the kernel holds.
func (m *Mount) Number() uint64 {
	m.unique += 2
	return m.unique
}

func (m *Mount) block(f func()) { m.blocked = append(m.blocked, f) }

// expiry follows fuse_time_to_jiffies (dir.c): 0 for a timeout of 0, which has always expired.
func (m *Mount) expiry(sec uint64, nsec uint32) core.Tick {
	if sec == 0 && nsec == 0 {
		return 0
	}
	t := core.Tick(sec)*second + core.Tick(min(nsec, 999_999_999)/1000)
	m.longest = max(m.longest, t)
	return m.now() + t
}

// Closing reports whether a close let go of file handle fh and its RELEASE is not yet answered.
func (m *Mount) Closing(fh uint64) bool { return m.closing[fh] }

// Longest is the longest entry or attribute timeout a reply gave since the last call.
func (m *Mount) Longest() core.Tick {
	t := m.longest
	m.longest = 0
	return t
}

// Trusts reports whether the kernel holds node ino's attributes unexpired, so it serves the node's
// cached pages without asking.
func (m *Mount) Trusts(ino uint64) bool {
	in := m.inodes[ino]
	return in != nil && !in.stale && !m.expired(in.expiry)
}

// Mtime is the mtime the kernel holds of ino, which it knows.
func (m *Mount) Mtime(ino uint64) int64 {
	in := m.inodes[ino]
	return int64(in.mtime)*1e9 + int64(in.mtimeNsec)
}

// expired follows time_before64(expiry, jiffies); jiffies are never 0.
func (m *Mount) expired(expiry core.Tick) bool { return expiry == 0 || expiry < m.now() }

// changeAttributes follows fuse_change_attributes_i and fuse_change_attributes_common (inode.c):
// attributes from a request sent before a later local change are dropped, and a changed size, or
// with auto_inval_data a changed mtime, drops every page.
func (p *Process) changeAttributes(in *inode, a *fuseproto.Attr, expiry core.Tick, version uint64) {
	if p.storeAttributes(in, a, expiry, version) {
		in.invalidate(0, -1)
	}
}

// storeAttributes is changeAttributes up to where fuse_change_attributes_i lets go of fi->lock, and
// reports whether the caller has the pages still to drop.
func (p *Process) storeAttributes(in *inode, a *fuseproto.Attr, expiry core.Tick, version uint64) bool {
	m := p.m
	inval := in.size != a.Size || m.autoInval && (in.mtime != a.Mtime || in.mtimeNsec != a.MtimeNsec)
	if version != 0 && in.attrVersion > version || in.sizeUnstable {
		if inval && m.hist != nil {
			p.attrDrop = m.hist.s.Time()
		}
		return false
	}
	in.stale = false
	m.attrVersion++
	in.attrVersion = m.attrVersion
	in.expiry = expiry
	in.size, in.mtime, in.mtimeNsec = a.Size, a.Mtime, a.MtimeNsec
	return inval
}

// updateSize follows fuse_write_update_attr (file.c), after a write of written bytes ending at end.
func (m *Mount) updateSize(in *inode, end uint64, written int64) {
	if m.k.bumpsAtWrite(written) {
		m.attrVersion++
		in.attrVersion = m.attrVersion
	}
	if written > 0 && end > in.size {
		in.size = end
	}
	in.stale = true
}

// invalidate drops pages first to last, to the end if last is negative, as
// invalidate_inode_pages2_range does. That waits for a locked page, so a locked page is dropped as
// it unlocks instead, and the operation that locked it still gets its bytes.
func (in *inode) invalidate(first, last int64) {
	for i := first; i < int64(len(in.pages)) && (last < 0 || i <= last); i++ {
		if pg := in.pages[i]; pg != nil && pg.locked {
			pg.drop = true
		} else {
			in.pages[i] = nil
		}
	}
}

// locked reports a locked page among first to last, to the end if last is negative.
func (in *inode) locked(first, last int64) bool {
	for i := first; i < int64(len(in.pages)) && (last < 0 || i <= last); i++ {
		if pg := in.pages[i]; pg != nil && pg.locked {
			return true
		}
	}
	return false
}

func (in *inode) page(i int64) *page {
	if i < int64(len(in.pages)) {
		return in.pages[i]
	}
	return nil
}

func (in *inode) setPage(i int64, pg *page) {
	for int64(len(in.pages)) <= i {
		in.pages = append(in.pages, nil)
	}
	in.pages[i] = pg
}

func (in *inode) unlock(i int64, pg *page) {
	pg.locked = false
	if pg.drop {
		in.pages[i] = nil
	}
}

// Process is a process of a mount, doing one system call at a time on the file it holds open.
type Process struct {
	m      *Mount
	client uint32
	busy   bool
	op     int
	file   *handle
	// released is the handle of a CloseSilent whose RELEASE was answered (Released).
	released uint64

	// Data is what the last read returned, Errno the last operation's error and AttrErrno its
	// attribute request's.
	Data             []byte
	Errno, AttrErrno int32
	// AttrDropped is whether the file's attributes changed or were dropped while that attribute request was out, so that its answer would have been discarded.
	AttrDropped bool

	rbase              int64
	pos, end           int64
	wdata              []byte
	wbase              int64
	written            int64
	req                []*page
	lockedLast         bool
	attrDrop           core.Tick
	appending, syncing bool
	reqStart, reqCount int64
}

type handle struct {
	in     *inode
	fh     uint64
	flags  uint32
	direct bool
	mapped bool
	// locked is the process's lock of the file.
	locked bool
}

// Process starts a process recorded in the history as client.
func (m *Mount) Process(client uint32) *Process { return &Process{m: m, client: client} }

// Busy reports whether the process's system call has not returned.
func (p *Process) Busy() bool { return p.busy }

// Fh is the handle of the process's open file, zero when it has none.
func (p *Process) Fh() uint64 {
	if p.file == nil {
		return 0
	}
	return p.file.fh
}

// Open opens the root directory's file name with open(2) flags, which the daemon gets as they are.
func (p *Process) Open(name string, flags uint32) {
	if p.file != nil {
		panic("sim: process opens a second file")
	}
	p.start([OpWords]uint64{FileOpen, uint64(flags), PackName(name)})
	p.whenReady(func() {
		p.lookup(name, func(in *inode) {
			p.open(in, flags, func() {
				delete(p.m.dentries, name)
				p.lookup(name, func(in *inode) { p.open(in, flags, nil) })
			})
		})
	})
}

// OpenInode opens the file the kernel holds as node ino without a LOOKUP, as a reopen through
// /proc/self/fd/N or open_by_handle_at does: a path that jumps through /proc is only weakly
// revalidated (complete_walk, fs/namei.c), which FUSE does not define, and fuse_get_dentry
// (inode.c) takes a held inode as it is. A node the kernel does not hold fails with ESTALE:
// the simulated kernel looks no "." up.
func (p *Process) OpenInode(ino uint64, flags uint32) {
	if p.file != nil {
		panic("sim: process opens a second file")
	}
	p.start([OpWords]uint64{FileOpen, uint64(flags)})
	p.whenReady(func() {
		if in := p.m.inodes[ino]; in != nil {
			p.open(in, flags, func() { p.open(in, flags, nil) })
		} else {
			p.finish([OpWords]uint64{estale})
		}
	})
}

// Read reads n bytes at off, through the page cache unless the handle was opened for direct I/O.
func (p *Process) Read(off int64, n int) { p.read(FileRead, off, n) }

// MapRead reads n bytes at off through a shared mapping of the file, whose pages are never
// revalidated (filemap_fault, mm/filemap.c, takes a page in the cache as it is). The handle's first
// mapped read maps the file after an fstat, as a process sizing its mapping does (fuse_getattr,
// dir.c), and the mapping lasts until close. A read is clamped to the size the kernel holds.
func (p *Process) MapRead(off int64, n int) { p.read(FileMapRead, off, n) }

// Write writes data at off.
func (p *Process) Write(off int64, data []byte) {
	var first [8]byte
	copy(first[:], data)
	p.start([OpWords]uint64{FileWrite | p.held(), uint64(off), uint64(len(data)), binary.LittleEndian.Uint64(first[:])})
	p.write(off, data)
}

func (p *Process) write(off int64, data []byte) {
	p.wdata, p.wbase, p.written = data, off, 0
	if p.file.direct {
		p.writeDirect(math.MaxInt64, 0)
		return
	}
	// fuse_perform_write (file.c): a write past the size holds off attribute changes until done.
	if in := p.file.in; in.size < uint64(off)+uint64(len(data)) {
		in.sizeUnstable = true
	}
	p.reqStart, p.reqCount = off, 0
	p.fill()
}

// CopyRange copies n bytes of the file at src to dst with copy_file_range(2), both through the
// handle it holds, the ranges apart (generic_copy_file_checks, fs/read_write.c): COPY_FILE_RANGE,
// or first COPY_FILE_RANGE_64 where the kernel has it, with attribute changes held off while it
// may raise the size, then the pages it copied over
// dropped and the size taken (__fuse_copy_file_range, file.c), a short copy returned as it is.
func (p *Process) CopyRange(src, dst int64, n int) {
	p.start([OpWords]uint64{FileCopy | p.held(), uint64(src), uint64(n), uint64(dst)})
	h := p.file
	in := h.in
	if in.size < uint64(dst)+uint64(n) {
		in.sizeUnstable = true
	}
	r := &fuseproto.Request{Opcode: fuseproto.OpCopyFileRange, NodeID: in.id, PID: p.client, Fh: h.fh, Offset: uint64(src),
		OutNodeID: in.id, OutFh: h.fh, OutOffset: uint64(dst), Length: uint64(n)}
	if p.m.k.copies64() && !p.m.noCopy64 {
		r.Opcode = fuseproto.OpCopyFileRange64
	}
	var reply func(errno int32, body []byte) error
	reply = func(errno int32, body []byte) error {
		if errno == enosys && r.Opcode == fuseproto.OpCopyFileRange64 {
			p.m.noCopy64, r.Opcode = true, fuseproto.OpCopyFileRange
			p.m.send(r, reply)
			return nil
		}
		in.sizeUnstable = false
		size, err := fuseproto.DecodeWrite(body)
		switch {
		case errno != 0:
			p.finish([OpWords]uint64{uint64(errno)})
			return nil
		case err != nil || int(size) > n:
			p.finish([OpWords]uint64{eio})
			return cmp.Or(err, fuseproto.ErrReply)
		}
		in.invalidate(dst/PageSize, (dst+int64(size)+PageSize-1)/PageSize-1)
		p.m.updateSize(in, uint64(dst)+uint64(size), int64(size))
		p.finish([OpWords]uint64{0, uint64(size)})
		return nil
	}
	p.m.send(r, reply)
}

func (p *Process) held() uint64 { return p.file.in.id << 8 }

func (p *Process) start(in [OpWords]uint64) {
	if p.busy {
		panic("sim: process starts a system call before its last returned")
	}
	p.busy, p.Data, p.AttrErrno = true, p.Data[:0], 0
	p.op = p.m.hist.Invoke(p.client, in)
}

func (p *Process) finish(out [OpWords]uint64) {
	p.busy, p.Errno = false, int32(out[0])
	p.m.hist.Complete(p.op, out)
}

func (p *Process) whenReady(f func()) {
	if p.m.ready {
		f()
		return
	}
	p.m.block(func() { p.whenReady(f) })
}

// open follows fuse_open (file.c): the reply's FOPEN_DIRECT_IO is the handle's for its life, and
// an open without FOPEN_KEEP_CACHE drops every page of the file. An ESTALE answer runs stale, the
// walk again with LOOKUP_REVAL, as do_filp_open (fs/namei.c) does once; nil fails the open.
func (p *Process) open(in *inode, flags uint32, stale func()) {
	p.m.send(&fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: in.id, PID: p.client, Flags: flags}, func(errno int32, body []byte) error {
		o, err := fuseproto.DecodeOpen(body)
		switch {
		case errno == estale && stale != nil:
			stale()
			return nil
		case errno != 0:
			p.finish([OpWords]uint64{uint64(errno)})
			return nil
		case err != nil:
			p.finish([OpWords]uint64{eio})
			return err
		}
		p.opened(in, o, flags)
		return nil
	})
}

// opened holds in open as the reply o has it and ends the call.
func (p *Process) opened(in *inode, o fuseproto.Open, flags uint32) {
	p.file, in.opens = &handle{in: in, fh: o.Fh, flags: flags, direct: o.Flags&fuseproto.OpenDirectIO != 0}, in.opens+1
	done := func() { p.finish([OpWords]uint64{0, in.id, uint64(o.Flags)}) }
	if o.Flags&fuseproto.OpenKeepCache != 0 {
		done()
		return
	}
	p.m.dropLate(in, false, done)
}

// read follows fuse_file_read_iter (file.c): a direct handle reads from the daemon, a cached one
// through the page cache, first revalidating the attributes as fuse_cache_read_iter does, with
// auto_inval_data on every read and otherwise on a read past the size.
func (p *Process) read(kind uint64, off int64, n int) {
	p.start([OpWords]uint64{kind | p.held(), uint64(off), uint64(n)})
	p.rbase, p.pos, p.end = off, off, off+int64(n)
	in := p.file.in
	switch {
	case p.file.direct && kind == FileMapRead:
		// fuse_file_mmap (file.c): no shared mapping of a direct handle without FUSE_DIRECT_IO_ALLOW_MMAP.
		p.finishRead(enodev)
	case p.file.direct:
		p.readDirect()
	case kind == FileMapRead && !p.file.mapped:
		p.file.mapped = true
		p.updateAttributes(false, p.readCached)
	case kind == FileRead && (p.m.autoInval || uint64(p.end) > in.size):
		p.updateAttributes(true, p.readCached)
	default:
		p.readCached()
	}
}

// updateAttributes follows fuse_update_get_attr (dir.c): GETATTR when the attributes have expired
// or a local change marked them stale, naming the handle (FUSE_GETATTR_FH) for a read, not for the
// fstat that sizes a mapping, which vfs_getattr sends with no file.
func (p *Process) updateAttributes(fh bool, then func()) {
	m, in := p.m, p.file.in
	if !in.stale && !m.expired(in.expiry) {
		then()
		return
	}
	version := m.attrVersion
	r := fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: in.id, PID: p.client}
	if fh {
		r.OpFlags, r.Fh = fuseproto.GetattrFh, p.file.fh
	}
	m.send(&r,
		func(errno int32, body []byte) error {
			valid, nsec, a, err := fuseproto.DecodeAttrOut(body)
			switch {
			case errno != 0:
				p.AttrErrno, p.AttrDropped = errno, in.attrVersion > version
				p.finishRead(errno)
				return nil
			case err != nil:
				p.finishRead(eio)
				return err
			}
			was := in.size
			if !p.storeAttributes(in, &a, m.expiry(valid, nsec), version) {
				then()
				return nil
			}
			m.dropLate(in, was != a.Size, then)
			return nil
		})
}

// readCached follows filemap_read (mm/filemap.c): page by page, never past the size, which it
// reads again once each page is uptodate; a locked page is waited for, and a page not uptodate
// read from the daemon, with the pages readahead takes after it (Mount.readahead).
func (p *Process) readCached() {
	in := p.file.in
	for p.pos < p.end && uint64(p.pos) < in.size {
		i := p.pos / PageSize
		pg := in.page(i)
		switch {
		case pg != nil && pg.locked:
			p.m.block(p.readCached)
			return
		case pg == nil || !pg.uptodate:
			p.readPage(i, p.m.readahead(in, i))
			return
		}
		if pg.owed && !p.file.locked {
			p.m.hist.beside(p.op, i, pg)
		}
		p.copyPage(&pg.data)
	}
	p.finishRead(0)
}

func (p *Process) copyPage(data *[PageSize]byte) {
	i := p.pos / PageSize
	stop := min(p.end, int64(p.file.in.size), (i+1)*PageSize)
	if p.pos >= stop {
		p.end = p.pos
		return
	}
	p.Data = append(p.Data, data[p.pos-i*PageSize:stop-i*PageSize]...)
	p.pos = stop
}

// readPage follows fuse_read_folio and fuse_do_readfolio (file.c) for n pages from page i: they
// are locked while their READ is out, a short reply leaves zeros after it and, unless the
// attributes changed since the READ was sent, cuts the size there (fuse_short_read,
// fuse_read_update_size).
func (p *Process) readPage(i, n int64) {
	m, h := p.m, p.file
	in := h.in
	pgs := make([]*page, n)
	for k := range pgs {
		pgs[k] = &page{locked: true, read: m.unique + 2}
		in.setPage(i+int64(k), pgs[k])
	}
	version := m.attrVersion
	m.send(&fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: in.id, PID: p.client, Fh: h.fh, Offset: uint64(i * PageSize), Size: uint32(n * PageSize), Flags: h.flags},
		func(errno int32, body []byte) error {
			var err error
			if errno == 0 && int64(len(body)) > n*PageSize {
				errno, err = eio, fuseproto.ErrReply
			}
			if errno == 0 {
				for k, pg := range pgs {
					copy(pg.data[:], body[min(len(body), k*PageSize):])
					pg.uptodate, pg.got = true, m.hist.s.Time()
				}
				if end := uint64(i*PageSize) + uint64(len(body)); int64(len(body)) < n*PageSize &&
					m.k.cutsAtShortRead(version, in.attrVersion) && end < in.size && !in.sizeUnstable {
					m.attrVersion++
					in.attrVersion = m.attrVersion
					in.size = end
				}
			}
			for k, pg := range pgs {
				in.unlock(i+int64(k), pg)
			}
			if errno != 0 {
				p.finishRead(errno)
				return err
			}
			p.copyPage(&pgs[0].data)
			p.readCached()
			return err
		})
}

// readDirect follows fuse_direct_io (file.c) for a read: READs of up to max_pages pages, ending at
// a short one, past the page cache and the size.
func (p *Process) readDirect() {
	if p.pos >= p.end {
		p.finishRead(0)
		return
	}
	n := p.m.piece(min(p.end-p.pos, p.m.maxPages*PageSize))
	h := p.file
	p.m.send(&fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: h.in.id, PID: p.client, Fh: h.fh, Offset: uint64(p.pos), Size: uint32(n), Flags: h.flags},
		func(errno int32, body []byte) error {
			if errno == 0 && int64(len(body)) > n {
				p.finishRead(eio)
				return fuseproto.ErrReply
			}
			if errno != 0 {
				p.finishRead(errno)
				return nil
			}
			p.Data = append(p.Data, body...)
			p.pos += int64(len(body))
			if int64(len(body)) < n {
				p.end = p.pos
			}
			p.readDirect()
			return nil
		})
}

// finishRead returns what was read, or errno if nothing was.
func (p *Process) finishRead(errno int32) {
	if len(p.Data) > 0 && errno != 0 {
		if p.m.hist.short == nil {
			p.m.hist.short = map[int]int32{}
		}
		p.m.hist.short[p.op], errno = errno, 0
	}
	least, leastAt, zero := ^uint64(0), uint64(0), uint64(p.rbase)+uint64(len(p.Data))
	for i := 0; i < len(p.Data); i += 8 {
		var w [8]byte
		copy(w[:], p.Data[i:])
		at := uint64(p.rbase) + uint64(i)
		switch v := binary.LittleEndian.Uint64(w[:]); {
		case v == 0:
			zero = min(zero, at)
		case uint32(v) != uint32(at/8):
			least, leastAt = 0, at
		case v>>32 < least:
			least, leastAt = v>>32, at
		}
	}
	if b := p.m.hist.owed[p.op]; b != nil {
		b.leastAt = leastAt
	}
	p.finish([OpWords]uint64{uint64(errno), uint64(len(p.Data)), least, zero})
}

// fill follows fuse_fill_write_pages (file.c): one WRITE's pages, at most max_write bytes, each
// copied into the page cache before it is sent. A whole page becomes uptodate; a part of a page
// not uptodate ends the WRITE there, the page locked until the reply. Without big_writes a WRITE
// holds one page. A locked page is waited for.
func (p *Process) fill() {
	m, in := p.m, p.file.in
	num := min(int64(len(p.wdata))-(p.reqStart-p.wbase), m.maxWrite) - p.reqCount
	for num > 0 && int64(len(p.req)) < m.maxPages && (len(p.req) == 0 || !m.split()) {
		pos := p.reqStart + p.reqCount
		i, off := pos/PageSize, pos%PageSize
		n := min(PageSize-off, num)
		pg := in.page(i)
		if pg != nil && pg.locked {
			m.block(p.fill)
			return
		}
		if pg == nil {
			pg = &page{}
			in.setPage(i, pg)
		}
		copy(pg.data[off:off+n], p.wdata[pos-p.wbase:])
		if n == PageSize {
			pg.uptodate = true
		}
		p.req, pg.writes = append(p.req, pg), pg.writes+1
		p.reqCount += n
		num -= n
		if !pg.uptodate {
			pg.locked, p.lockedLast = true, true
			break
		}
		if !m.bigWrites || (off+n)%PageSize != 0 {
			break
		}
	}
	p.sendWrite()
}

// sendWrite follows fuse_send_write_pages (file.c): a failed WRITE leaves its pages not uptodate,
// a short one the page it stopped in.
func (p *Process) sendWrite() {
	m, h := p.m, p.file
	in := h.in
	start, count := p.reqStart, p.reqCount
	m.hist.writes(p.op, lastWrite{m.unique + 2, m.hist.ops[p.op].Invoke})
	m.send(&fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: in.id, PID: p.client, Fh: h.fh, Offset: uint64(start),
		Size: uint32(count), Flags: h.flags, Data: p.wdata[start-p.wbase : start-p.wbase+count]}, func(errno int32, body []byte) error {
		size, err := fuseproto.DecodeWrite(body)
		switch {
		case errno != 0:
			err = nil
		case err != nil || int64(size) > count:
			errno = eio
		}
		left, off := int64(size), start%PageSize
		for k, pg := range p.req {
			pg.writes--
			if errno != 0 {
				pg.uptodate = pg.uptodate && m.k.keepsFailedWrite()
			} else if left >= PageSize-off {
				left -= PageSize - off
			} else {
				pg.uptodate = pg.uptodate && (int64(size) == count || m.k.keepsFailedWrite())
				left = 0
			}
			off = 0
			if p.lockedLast && k == len(p.req)-1 {
				in.unlock((start+count-1)/PageSize, pg)
			}
		}
		p.req, p.lockedLast = p.req[:0], false
		if errno != 0 {
			p.finishWrite(errno)
			return err
		}
		p.written += int64(size)
		switch {
		case int64(size) != count:
			p.finishWrite(eio)
		case p.written < int64(len(p.wdata)):
			p.reqStart, p.reqCount = start+count, 0
			p.fill()
		default:
			p.finishWrite(0)
		}
		return nil
	})
}

// writeDirect follows fuse_direct_write_iter and fuse_direct_io (file.c): WRITEs past the page
// cache, up to max_write bytes and max_pages pages each, ending at a short one, with the pages
// written over dropped before and after them as the kernel's release does (Kernel.directDrops),
// the drop after them dropping what a cached read filled meanwhile.
func (p *Process) writeDirect(most int64, flags uint32) {
	in, h := p.file.in, p.file
	in.invalidate(p.m.k.directDrops(p.wbase, int64(len(p.wdata)), 0, false))
	finish := func(errno int32) {
		in.invalidate(p.m.k.directDrops(p.wbase, int64(len(p.wdata)), p.written, true))
		p.finishWrite(errno)
	}
	var next func()
	next = func() {
		left := int64(len(p.wdata)) - p.written
		if left == 0 {
			finish(0)
			return
		}
		n := p.m.piece(min(left, p.m.maxWrite, p.m.maxPages*PageSize, most))
		pos := p.wbase + p.written
		p.sendsDirect()
		p.m.send(&fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: in.id, PID: p.client, Fh: h.fh, Offset: uint64(pos),
			Size: uint32(n), Flags: h.flags | flags, Data: p.wdata[p.written : p.written+n]}, func(errno int32, body []byte) error {
			size, err := fuseproto.DecodeWrite(body)
			switch {
			case errno != 0:
				err = nil
			case err != nil || int64(size) > n:
				errno = eio
			}
			if errno != 0 {
				finish(errno)
				return err
			}
			p.written += int64(size)
			if int64(size) < n {
				finish(0)
				return nil
			}
			next()
			return nil
		})
	}
	next()
}

// finishWrite returns the bytes written, or errno if none were, after fuse_write_update_attr.
func (p *Process) finishWrite(errno int32) {
	in := p.file.in
	p.m.updateSize(in, uint64(p.wbase+p.written), p.written)
	in.sizeUnstable = false
	if p.written > 0 {
		errno = 0
	}
	if p.appending {
		p.appending, in.appending = false, false
		p.finish([OpWords]uint64{uint64(errno), uint64(p.written), 0, uint64(p.wbase)})
		return
	}
	synced := uint64(0)
	if p.syncing {
		synced = 1
	}
	p.syncing = false
	p.finish([OpWords]uint64{uint64(errno), uint64(p.written), 0, synced})
}
