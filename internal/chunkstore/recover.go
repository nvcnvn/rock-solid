package chunkstore

import (
	"encoding/binary"
	"errors"
	"math/bits"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// PoolChunk names a chunk on a disk the pools share: a chunk's identity is its pool and its ID.
type PoolChunk struct {
	Pool  core.PoolID
	Chunk core.ChunkID
}

// blockWords is the 64-bit words of a bitmap over a chunk's blocks.
const blockWords = core.BlocksPerChunk / 64

// blockBits is a bitmap over a chunk's blocks.
type blockBits [blockWords]uint64

func (b *blockBits) has(i uint16) bool { return b[i/64]&(1<<(i%64)) != 0 }
func (b *blockBits) set(i uint16)      { b[i/64] |= 1 << (i % 64) }

// setRange sets blocks [first, last].
func (b *blockBits) setRange(first, last uint16) {
	for i := first; i <= last; i++ {
		b.set(i)
	}
}

func (b *blockBits) count() int {
	n := 0
	for _, w := range b {
		n += bits.OnesCount64(w)
	}
	return n
}

// rank is how many blocks below i are set.
func (b *blockBits) rank(i uint16) int {
	n := 0
	for w := range int(i / 64) {
		n += bits.OnesCount64(b[w])
	}
	return n + bits.OnesCount64(b[i/64]&(1<<(i%64)-1))
}

// runs calls f for each run of set blocks [first, first+n).
func (b *blockBits) runs(f func(first, n uint16)) {
	for i := 0; i < core.BlocksPerChunk; {
		if !b.has(uint16(i)) {
			i++
			continue
		}
		j := i
		for j < core.BlocksPerChunk && b.has(uint16(j)) {
			j++
		}
		f(uint16(i), uint16(j-i))
		i = j
	}
}

// blockMap opens a recovery buffer: the chunk's blocks the buffer carries, whose bytes follow its
// head in block order, and those that are holes. A recovery write writes the one and punches the
// other, leaving every block in neither alone. The head goes on with a u32 count of resend records,
// the u64 session table version of the source, whose fences may have dropped records, and the
// records, zero to the end of its last block; a zero record is one the primary left out.
type blockMap struct {
	data, holes blockBits
}

func (m *blockMap) empty() bool { return m.data == blockBits{} && m.holes == blockBits{} }

// strip leaves out the blocks set in cover.
func (m *blockMap) strip(cover *blockBits) {
	for w := range blockWords {
		m.data[w] &^= cover[w]
		m.holes[w] &^= cover[w]
	}
}

// put writes m into the first block of buf, zero past it.
func (m *blockMap) put(buf []byte) {
	clear(buf[:core.BlockSize])
	m.putMaps(buf)
}

func (m *blockMap) putMaps(buf []byte) {
	for w := range blockWords {
		binary.LittleEndian.PutUint64(buf[8*w:], m.data[w])
		binary.LittleEndian.PutUint64(buf[8*(blockWords+w):], m.holes[w])
	}
}

// decodeBlockMap reads a recovery buffer's map: no block both written and punched, the head zero
// past its records, and exactly the blocks it writes after it.
func decodeBlockMap(buf []byte, m *blockMap) error {
	if len(buf) < core.BlockSize || len(buf)%core.BlockSize != 0 {
		return ErrMalformed
	}
	for w := range blockWords {
		m.data[w] = binary.LittleEndian.Uint64(buf[8*w:])
		m.holes[w] = binary.LittleEndian.Uint64(buf[8*(blockWords+w):])
		if m.data[w]&m.holes[w] != 0 {
			return ErrMalformed
		}
	}
	n := recoveryRecords(buf)
	h := recoveryHead(n) * core.BlockSize
	if len(buf) < h || !allZero(buf[recordsAt+n*resendRecordSize:h]) || len(buf) != h+m.data.count()*core.BlockSize {
		return ErrMalformed
	}
	return nil
}

// errNoSessions fails a recovery read at a store holding no session table yet.
var errNoSessions = errors.New("chunkstore: no session table yet")

// fenceFloor is the newest session table version a recovery write's source held or copied under,
// whose fences may have dropped resend entries the copy lacks, and ask, the session table fetch
// asked since it last rose, 0 for none.
type fenceFloor struct {
	version, ask uint64
}

// recordsAt is where a recovery buffer's resend records start, after their count and the session
// table version they rest on.
const recordsAt = 16*blockWords + 12

// recoveryHead is the blocks a recovery buffer's map and its n resend records take.
func recoveryHead(n int) int {
	return (recordsAt + n*resendRecordSize + core.BlockSize - 1) / core.BlockSize
}

// recoveryFetches is how many fetches a recovery read has in flight at most.
const recoveryFetches = 4

// errImageTooLarge fails a recovery read whose image no message could carry.
var errImageTooLarge = errors.New("chunkstore: a recovery image past core.MaxMsgData")

// RecoveryReserve is the pool reserve a store with settings cfg keeps for recovery images and
// their copies, sized for what one recovery read holds at once at most.
func RecoveryReserve(cfg Config) int {
	record := int(min(cfg.Log.MaxRecordBytes, disklog.MaxSegmentBytes)) &^ (core.BlockSize - 1)
	return core.MaxMsgData + core.ChunkSize + recoveryFetches*(core.BlockSize+record) + maxRecoveries*core.BlockSize
}

// recoveryRecords is the count of resend records recovery buffer buf gives.
func recoveryRecords(buf []byte) int { return int(binary.LittleEndian.Uint32(buf[16*blockWords:])) }

// resendRecord is record i of recovery buffer buf.
func resendRecord(buf []byte, i int) []byte {
	return buf[recordsAt+i*resendRecordSize:][:resendRecordSize]
}

// cover is the blocks of a chunk that the gated writes and punches of an interval have covered so
// far, which a recovery write of the chunk in that interval leaves out.
type cover struct {
	interval uint32
	blocks   blockBits
	// frozen stops the cover growing, as the coverAtRead plant has it at the read.
	frozen bool
}

// Cover starts tracking the blocks of chunk c of pool that the gated writes and punches of interval
// ordered from now on cover, which the chunk's recovery writes in that interval leave out. A
// primary starts it, for each chunk its peering left a member lacking, before it orders any write
// of the interval, and ends it with Uncover once no member lacks the chunk: each may get it by a
// recovery write of its own.
func (s *Store) Cover(pool core.PoolID, c core.ChunkID, interval uint32) {
	if s.covers == nil {
		s.covers = map[PoolChunk]cover{}
	}
	s.covers[PoolChunk{pool, c}] = cover{interval: interval}
}

// Uncover stops tracking chunk c of pool's covered blocks.
func (s *Store) Uncover(pool core.PoolID, c core.ChunkID) { delete(s.covers, PoolChunk{pool, c}) }

// freezeCover stops chunk c's cover growing, for the coverAtRead plant.
func (s *Store) freezeCover(c PoolChunk) {
	if cv, ok := s.covers[c]; ok {
		cv.frozen = true
		s.covers[c] = cv
	}
}

// covered adds the blocks of gated op o to its chunk's cover, if tracked in the op's interval.
func (s *Store) covered(c PoolChunk, o *op) {
	cv, ok := s.covers[c]
	if !ok || cv.interval != uint32(o.version>>32) || cv.frozen {
		return
	}
	first, last := spanOf(o.req.Off, o.req.Len)
	cv.blocks.setRange(first, last)
	s.covers[c] = cv
}

// recoveryBlocks is the blocks a recovery write's buffer carries.
func recoveryBlocks(pool core.BufPool, buf core.IOBuf) int {
	if buf == core.NoBuf {
		return 0
	}
	b := pool.Bytes(buf)
	return len(b)/core.BlockSize - recoveryHead(recoveryRecords(b))
}

// copyShortAfter is how long the store refuses recovery copies for room before it reports itself
// full, and copyShortGap the longest time between two refusals of one such run: a copy a client
// write waits on comes again within fillHeld and that client's ClientRetryMax.
const (
	copyShortAfter = 2 * fillHeld
	copyShortGap   = 3 * fillHeld
)

// copyFullHold is how long a store first counts as full for want of room for a copy, each time after twice as
// long as the last up to copyFullMax, unless its free segments hold the copy sooner: a down disk is sent
// no delete, so it has to come back to be given room.
const (
	copyFullHold = 5 * 60 * core.Tick(1_000_000)
	copyFullMax  = 12 * copyFullHold
)

// copyShort is a run of recovery copies refused for room with none as large landing between: its
// first refusal and its last, the blocks of the largest, and whether it lasted copyShortAfter,
// when the store counts as full until its free segments hold that copy, or for hold since last. hold
// outlives the run until a copy as large lands or has room.
type copyShort struct {
	since, last core.Tick
	blocks      int
	full        bool
	hold        core.Tick
}

// copyFits reports whether the log has room for a recovery copy of n blocks whole, or would once every
// used segment worth cleaning is clean; index segments are left out, as cleaning one rewrites whole runs
// elsewhere. One that does not fit is refused before any of it is logged: a member maps the part logged
// before room ran out, which then takes the room the next try needs, and a try or two more leave
// the log no room for a PG's decision.
func (s *Store) copyFits(n int) bool {
	need, room := s.log.CopyCost(uint64(n)), s.log.WriteRoom()
	for seg := uint32(1); seg < s.sb.SegmentCount && room < need; seg++ {
		if u, stream := s.log.Usage(seg); u.State == disklog.SegmentUsed && stream != disklog.Meta {
			room += uint64(s.sb.SegmentBlocks-1) - min(s.log.CopyCost(uint64(u.Live)), uint64(s.sb.SegmentBlocks-1))
		}
	}
	return room >= need
}

// copyRefused notes a recovery copy of n blocks refused for room, at the time cl.refusedAt has; one of none
// says nothing of the room a copy needs.
func (s *Store) copyRefused(n int) {
	if n == 0 {
		return
	}
	c, at := &s.copies, max(s.cl.refusedAt, 1)
	if c.since == 0 || !c.full && at-c.last > copyShortGap {
		*c = copyShort{since: at, hold: c.hold}
	}
	c.last, c.blocks = at, max(c.blocks, n)
	if !c.full && at-c.since >= copyShortAfter {
		c.full, c.hold = true, min(max(2*c.hold, copyFullHold), copyFullMax)
	}
}

// copyEnded notes how recovery write o ended once all its items are resolved.
func (s *Store) copyEnded(o *op) {
	n := 0
	for i := range o.items {
		if e := &o.items[i].entry; e.Kind == disklog.EntryWrite {
			n += int(e.Count)
		}
	}
	switch {
	case errors.Is(o.err, disklog.ErrNoSpace):
		s.copyRefused(n)
	case o.err == nil && n > 0 && n >= s.copies.blocks:
		s.copies = copyShort{}
	}
}

// checkCopyRoom ends the store's count as full for want of room for a copy once its free segments
// hold that copy, or for now once it lasted its hold: cleaning yet to be done is not counted, so that a disk
// marked down comes back to take the copy rather than to be marked down again.
func (s *Store) checkCopyRoom(now core.Tick) {
	switch c := &s.copies; {
	case !c.full || s.unavailable() != nil:
	case s.log.CopyCost(uint64(c.blocks)) <= s.log.WriteRoom():
		*c = copyShort{}
	case now-min(c.last, now) >= c.hold:
		*c = copyShort{blocks: c.blocks, hold: c.hold}
	}
}

// recoverItems builds a recovery write's items: unless it relays, a write of each run of the blocks
// its buffer carries, copied into buffers from the pool's reserve, and a punch of each run of holes,
// and then the entry that ends it. At the primary the blocks a gated write of the interval ordered before it covers are left out first,
// and the buffer, cut in place to what remains, is kept in o.buf for the members: its head, with
// the source's resend records and session table version, even when no block is left.
func (s *Store) recoverItems(ctx *core.Context, o *op) error {
	pool, c := s.chunks[o.chunk].pool, s.chunks[o.chunk].id
	var m blockMap
	var src []byte
	if o.req.Buf != core.NoBuf {
		src = ctx.Pool.Bytes(o.req.Buf)
		if err := decodeBlockMap(src, &m); err != nil {
			return err
		}
		for i := range recoveryRecords(src) {
			if r := resendRecord(src, i); core.ChunkIDFromBytes([core.ChunkIDSize]byte(r[32:])) != c {
				return ErrMalformed
			}
		}
		if v := binary.LittleEndian.Uint64(src[16*blockWords+4:]); v > s.sessionFloor.version && !s.plant.fenceNotCarried {
			s.sessionFloor = fenceFloor{version: v}
		}
	}
	orig, head := m.data, 1
	if src != nil {
		head = recoveryHead(recoveryRecords(src))
	}
	if o.req.Gated {
		cv, ok := s.covers[PoolChunk{pool, c}]
		if !ok || cv.interval != o.req.Interval {
			panic("chunkstore: a recovery write of a chunk whose covered blocks are not tracked")
		}
		m.strip(&cv.blocks)
	}
	at := func(b uint16) []byte { return src[(head+orig.rank(b))*core.BlockSize:][:core.BlockSize] }
	var err error
	if !o.req.Relay {
		m.data.runs(func(first, n uint16) {
			for b := first; b < first+n && err == nil; b += s.maxWrite {
				k := min(s.maxWrite, first+n-b)
				var buf core.IOBuf
				if buf, err = ctx.Pool.AllocReserved(int(k) * core.BlockSize); err != nil {
					return
				}
				dst := ctx.Pool.Bytes(buf)
				for i := range k {
					copy(dst[int(i)*core.BlockSize:], at(b+i))
				}
				o.items = append(o.items, item{entry: disklog.WriteEntry(pool, c, o.version, b, k), buf: buf})
			}
		})
		m.holes.runs(func(first, n uint16) {
			o.items = append(o.items, item{entry: disklog.PunchEntry(pool, c, o.version, first, n)})
		})
	}
	if err != nil {
		return err
	}
	if !o.req.Relay && src != nil {
		for i := range recoveryRecords(src) {
			if r := resendRecord(src, i); o.req.PGs != 0 {
				f := func(k int) uint64 { return binary.LittleEndian.Uint64(r[8*k:]) }
				o.items = append(o.items, item{entry: disklog.ResendEntry(pool, c, o.version, o.req.PGs, f(0), f(1), f(2), f(3))})
			}
		}
	}
	if !o.req.Relay {
		o.items = append(o.items, item{entry: disklog.RecoveredEntry(pool, c, o.version, o.req.Interval)})
	}
	if !o.req.Gated || src == nil {
		return nil
	}
	m.putMaps(src)
	k := head
	m.data.runs(func(first, n uint16) {
		for b := first; b < first+n; b++ {
			copy(src[k*core.BlockSize:], at(b))
			k++
		}
	})
	ctx.Pool.Shrink(o.req.Buf, k*core.BlockSize)
	o.buf, o.req.Buf = o.req.Buf, core.NoBuf
	return nil
}

// recoveryRead starts read op oi of the chunk's live image as a recovery buffer: the map of its
// written blocks and holes, then the written blocks' bytes, fetched into place recoveryFetches at a
// time. The first such read while no other holds it takes the pool's reserve, for its image and
// fetches; the others take only ordinary room. A store holding no session table yet reads none: it
// cannot name the fences its copy's records rest on.
func (s *Store) recoveryRead(ctx *core.Context, oi int32) error {
	o := &s.ops[oi]
	if s.fence.Next == 0 {
		return errNoSessions
	}
	s.rexts = s.ix.Extents(s.rexts[:0], o.req.Pool, o.req.Chunk, 0)
	gated := o.req.HasVer && o.req.Ver != o.version && s.gatedImage(o.req.Pool, o.req.Chunk, o.req.Ver)
	if gated {
		o.version = o.req.Ver
	}
	var m blockMap
	for i := range m.holes {
		m.holes[i] = ^uint64(0)
	}
	for _, e := range s.rexts {
		if e.LBA != 0 {
			for b := e.First; int(b) < e.end(); b++ {
				m.data.set(b)
				m.holes[b/64] &^= 1 << (b % 64)
			}
		}
	}
	s.recs = s.ix.appendResendRecords(s.recs[:0], o.req.Pool, o.req.Chunk, s.rexts)
	if gated {
		s.recs = s.gatedWriters(s.recs, o.req.Pool, o.req.Chunk, o.req.Ver)
	}
	n := len(s.recs) / resendRecordSize
	size := (recoveryHead(n) + m.data.count()) * core.BlockSize
	if size > core.MaxMsgData {
		return errImageTooLarge
	}
	o.reserve = !slices.ContainsFunc(s.ops, func(x op) bool { return x.kind == opRead && x.reserve })
	alloc := ctx.Pool.Alloc
	if o.reserve {
		alloc = ctx.Pool.AllocReserved
	}
	buf, err := alloc(size)
	if err != nil {
		return err
	}
	b := ctx.Pool.Bytes(buf)
	clear(b[:recoveryHead(n)*core.BlockSize])
	m.putMaps(b)
	binary.LittleEndian.PutUint32(b[16*blockWords:], uint32(n))
	binary.LittleEndian.PutUint64(b[16*blockWords+4:], max(s.fence.Version, s.sessionFloor.version))
	copy(b[recordsAt:], s.recs)
	o.buf = buf
	for _, e := range s.rexts {
		if e.LBA != 0 {
			s.queueFetch(oi, e.First, e.Count, e, 0)
		}
	}
	for range recoveryFetches {
		s.nextFetch(ctx, oi)
	}
	return nil
}

// gatedImage lays the chunk's gated versions up to v over the live map in s.rexts, when the disk holds v whole as the
// newest version it logged any of, its replay having gated it; otherwise it reports false and leaves s.rexts alone.
func (s *Store) gatedImage(pool core.PoolID, c core.ChunkID, v uint64) bool {
	ci, ok := s.chunkOf[PoolChunk{pool, c}]
	if !ok {
		return false
	}
	cs := &s.chunks[ci]
	ch, _ := s.ix.Chunk(pool, c)
	if whole, logged := s.gatedHeld(cs, ch.Whole, ch.Version); whole != v || logged != v || slices.ContainsFunc(cs.pending, func(oi int32) bool { return !s.ops[oi].dropped && s.ops[oi].req.Recover }) {
		return false
	}
	for _, oi := range cs.pending {
		if o := &s.ops[oi]; !o.dropped && o.version <= v {
			for j := range o.items {
				it := &o.items[j]
				e := Extent{First: it.entry.First, Count: it.entry.Count, Version: it.entry.Version, Header: it.lba}
				switch it.entry.Kind {
				case disklog.EntryWrite:
					e.LBA = it.lba + core.LBA(it.headerBlocks) + core.LBA(it.payload/core.BlockSize)
				case disklog.EntrySlot:
					e.LBA = s.ix.slotLBA(&it.entry)
				case disklog.EntryPunch:
				default:
					continue
				}
				s.rexts = overlay(s.rexts, e)
			}
		}
	}
	return true
}

// gatedWriters appends to dst the resend records of the chunk's gated writer entries up to version v.
func (s *Store) gatedWriters(dst []byte, pool core.PoolID, c core.ChunkID, v uint64) []byte {
	for _, oi := range s.chunks[s.chunkOf[PoolChunk{pool, c}]].pending {
		if o := &s.ops[oi]; !o.dropped && o.version <= v {
			for j := range o.items {
				if e := &o.items[j].entry; e.Kind == disklog.EntryWriter {
					dst = appendResendRecord(dst, e.Session, e.Incarnation, e.Request, e.Version, c)
				}
			}
		}
	}
	return dst
}

// overlay puts extent n over exts, cutting what it covers from the extents there.
func overlay(exts []Extent, n Extent) []Extent {
	for i := range exts {
		e := exts[i]
		if max(int(e.First), int(n.First)) >= min(e.end(), n.end()) {
			continue
		}
		if e.First < n.First {
			exts = append(exts, Extent{First: e.First, Count: n.First - e.First, Version: e.Version, LBA: e.LBA, Header: e.Header})
		}
		if e.end() > n.end() {
			exts = append(exts, Extent{First: uint16(n.end()), Count: uint16(e.end() - n.end()), Version: e.Version, LBA: e.BlockLBA(uint16(n.end())), Header: e.Header})
		}
		exts[i].Count = 0
	}
	return append(slices.DeleteFunc(exts, func(e Extent) bool { return e.Count == 0 }), n)
}

// recoveryAt is where block b's bytes go in recovery buffer buf.
func recoveryAt(buf []byte, b uint16) int {
	var m blockBits
	for w := range blockWords {
		m[w] = binary.LittleEndian.Uint64(buf[8*w:])
	}
	return (recoveryHead(recoveryRecords(buf)) + m.rank(b)) * core.BlockSize
}

// recoveredHeld marks the last held entry of recovery e's write as its version's last: a recovery
// write's entries carry no such mark, its recovered entry, logged after them, saying it is whole. Those of a marked version
// wait for no decision and are mapped.
func (s *Store) recoveredHeld(e *disklog.Entry) {
	s.mapRefill(e)
	at := s.heldOf(PoolChunk{e.Pool, e.Chunk})
	for j := len(at) - 1; j >= 0; j-- {
		s.heldSteps++
		if h := &s.held[at[j]].entry; h.Version == e.Version {
			h.Last = true
			return
		}
	}
}

// refillFailed drops what failed recovery write o of cs's chunk logged: it maps none of it, as replay maps none without the
// recovered entry, so the disk still holds the version it had.
func (s *Store) refillFailed(cs *chunkState, o *op) {
	s.ix.dropCopies(cs.pool, cs.id)
	for j := range o.items {
		if it := &o.items[j]; it.state == itemDurable && !o.req.Gated {
			s.unmappedLive(it, -1)
			s.dropSlot(it)
		}
	}
}
