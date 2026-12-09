// Package chunkstore is the data layer of one disk: the chunk index over the disk log, and later
// the replica primary, pools, placement, peering and failure detection.
package chunkstore

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lsm"
)

// A chunk's keys are pool u32 | XXH3 of the chunk u64 | chunk ID, all big-endian, so a placement
// group's chunks are one key range. That prefix alone holds the chunk's entry; with a version
// appended (0 for the live map) and a first block, an extent of that map; a frozen version alone
// holds its freeze epoch, sorting before that version's extents. Version 0, the absent chunk, has
// no extents of its own: its marker sorts before the live map's. A PG's decision marker sits under
// DecisionPool, its pool, the base-2 log of its pool's PG count and its index, after every chunk. A
// record's live block count sits under RecordPool and its header's LBA, after every marker, and a
// chunk slot's under its first LBA, which no record header shares: a slot segment holds no records.
const (
	chunkKeySize  = 4 + 8 + core.ChunkIDSize
	frozenKeySize = chunkKeySize + 8
	// KeySize is the length of an extent's key.
	KeySize        = frozenKeySize + 2
	recordSize     = 4 + 8
	extentSize     = 8 + 8 + 2 + 8
	chunkValueSize = 8 + 8 + 8 + 8 + 4 + 8 + 1
	decisionSize   = 4 + 4 + 1 + 4
	// RecordPool is the pool ID the index keeps record counts under; no chunk may use it.
	RecordPool core.PoolID = math.MaxUint32
	// DecisionPool is the pool ID the index keeps PGs' decision markers under; no chunk may use it.
	DecisionPool core.PoolID = math.MaxUint32 - 1
)

var (
	// ErrReservedPool reports a record entry for RecordPool or DecisionPool.
	ErrReservedPool = errors.New("chunkstore: pool reserved for the index")
	// ErrFrozenLive reports a freeze of version 0, the absent chunk, of a chunk that exists.
	ErrFrozenLive = errors.New("chunkstore: freeze of version 0 of an existing chunk")
	// ErrBadKey reports a key that is not an extent's.
	ErrBadKey = errors.New("chunkstore: not an extent key")
	// ErrNoSlots reports a slot write on a disk whose segments hold no chunk slot.
	ErrNoSlots = errors.New("chunkstore: slot write on a disk without chunk slots")
)

// Key is an extent's key: the chunk, the frozen version whose map holds it (0 for the live map) and its first block.
type Key struct {
	Pool    core.PoolID
	Chunk   core.ChunkID
	Version uint64
	First   uint16
}

// AppendKey appends k's KeySize-byte encoding.
func AppendKey(dst []byte, k Key) []byte {
	dst = appendChunkPrefix(dst, k.Pool, k.Chunk)
	dst = binary.BigEndian.AppendUint64(dst, k.Version)
	return binary.BigEndian.AppendUint16(dst, k.First)
}

func appendChunkPrefix(dst []byte, pool core.PoolID, c core.ChunkID) []byte {
	dst = binary.BigEndian.AppendUint32(dst, uint32(pool))
	dst = binary.BigEndian.AppendUint64(dst, c.Hash())
	return c.AppendTo(dst)
}

// DecodeKey decodes an extent's key, checking its hash names its chunk.
func DecodeKey(b []byte) (Key, error) {
	if len(b) != KeySize || Reserved(core.PoolID(binary.BigEndian.Uint32(b))) {
		return Key{}, ErrBadKey
	}
	k := Key{
		Pool:    core.PoolID(binary.BigEndian.Uint32(b)),
		Chunk:   core.ChunkIDFromBytes([core.ChunkIDSize]byte(b[12:chunkKeySize])),
		Version: binary.BigEndian.Uint64(b[chunkKeySize:]),
		First:   binary.BigEndian.Uint16(b[frozenKeySize:]),
	}
	if k.Chunk.Hash() != binary.BigEndian.Uint64(b[4:]) {
		return Key{}, ErrBadKey
	}
	return k, nil
}

// Extent is Count blocks of a chunk from block First at Version, stored from LBA on (zeros when 0), in the record at Header.
type Extent struct {
	First   uint16
	Count   uint16
	Version uint64
	LBA     core.LBA
	Header  core.LBA
}

func (e Extent) end() int { return int(e.First) + int(e.Count) }

// BlockLBA is where block b of the chunk, which the extent covers, is stored, or 0 for zeros.
func (e Extent) BlockLBA(b uint16) core.LBA {
	if e.LBA == 0 {
		return 0
	}
	return e.LBA + core.LBA(b-e.First)
}

func (e Extent) shifted(first uint16) Extent {
	if e.LBA != 0 {
		e.LBA += core.LBA(first - e.First)
	}
	e.Count -= first - e.First
	e.First = first
	return e
}

func appendExtent(dst []byte, e Extent) []byte {
	dst = binary.LittleEndian.AppendUint64(dst, e.Version)
	dst = binary.LittleEndian.AppendUint64(dst, uint64(e.LBA))
	dst = binary.LittleEndian.AppendUint16(dst, e.Count)
	return binary.LittleEndian.AppendUint64(dst, uint64(e.Header))
}

func decodeExtent(key, v []byte) (Extent, bool) {
	if len(key) != KeySize || len(v) != extentSize {
		return Extent{}, false
	}
	return Extent{
		First:   binary.BigEndian.Uint16(key[frozenKeySize:]),
		Version: binary.LittleEndian.Uint64(v),
		LBA:     core.LBA(binary.LittleEndian.Uint64(v[8:])),
		Count:   binary.LittleEndian.Uint16(v[16:]),
		Header:  core.LBA(binary.LittleEndian.Uint64(v[18:])),
	}, true
}

// Chunk is a chunk's entry: its current version, the snapshot epoch of its last freeze, the newest
// version whose last entry the index applied, which the disk holds whole, and the kept version
// the peering of interval ListedIn put the chunk on the missing list for, ListedIn 0 when it is
// not listed, and whether that listing carries the image flag: the disk, as the PG's primary,
// holds Listed as its image and lists the chunk only for versions of its own the peering dropped.
// Recovered is the version the chunk's last recovery was logged under: the disk holds the chunk
// whole only from it up, since the blocks it copied go with that version if a peering drops it.
type Chunk struct {
	Version   uint64
	Epoch     uint64
	Whole     uint64
	Listed    uint64
	ListedIn  uint32
	Recovered uint64
	Image     bool
}

// after reports whether ch holds or lists anything later than interval, which a give-up of interval leaves alone.
func (ch Chunk) after(interval uint32) bool {
	return intervalOf(ch.Version) > interval || intervalOf(ch.Listed) > interval || ch.ListedIn > interval
}

// Index is one disk's chunk index in an LSM tree: per chunk its entry, live map and frozen maps, and per record its live blocks.
type Index struct {
	tree          *lsm.Tree
	segmentBlocks uint32
	// freed is the chunk slots whose count reached zero since the owner last took them.
	freed []core.LBA
	// slotHeld is, by segment, the blocks the maps refer to in chunk slots whose records' headers
	// lie there.
	slotHeld      []uint32
	key           []byte
	val           []byte
	lo            []byte
	hi            []byte
	exts          []Extent
	vers          []uint64
	it            lsm.Iter
	check         []recordCount
	pointRemovals bool
	track         bool
	changes       []LiveChange
	// pools is, by pool, the blocks the pool's maps refer to, kept while track is on.
	pools []PoolLive
	// unmarked is the missing-list entries applied since the last decision marker, which take effect
	// only with their PG's marker: a member persists a peering's whole list or none of it.
	unmarked []disklog.Entry
	// writers is the writer entries applied whose versions' last entries are not yet: a version's
	// entries follow its writer entry in log order, so a later entry of the chunk resolves it.
	writers []disklog.Entry
	// copies is the resend entries of recovery writes whose recovered entry is not applied yet.
	copies []disklog.Entry
	// trims is the writer entries that raised a session's watermark since the replica took them for its trace, each
	// with the oldest request ID it trimmed below.
	trims []disklog.Entry
	// dead is the resend keys a removal deletes, one after another.
	dead []byte
	// plant is the store's planted bugs, nil for none.
	plant *plants
}

// LiveChange is a change of Delta to the blocks the maps refer to in the record at Header, past
// the blocks the record itself wrote, which the log counted when it became durable.
type LiveChange struct {
	Header core.LBA
	Delta  int32
}

// PoolLive is a pool's live blocks on the disk: the blocks its maps refer to, a block a live and a frozen map share counting twice.
type PoolLive struct {
	Pool core.PoolID
	Live uint64
}

// Prefix is the length of an index key's prefix for run filters: its chunk's, or a record count's whole key.
func Prefix(k []byte) int {
	switch {
	case len(k) >= recordSize && core.PoolID(binary.BigEndian.Uint32(k)) == RecordPool:
		return recordSize
	case len(k) >= decisionSize && core.PoolID(binary.BigEndian.Uint32(k)) == DecisionPool:
		return decisionSize
	case len(k) >= resendWatermarkSize && core.PoolID(binary.BigEndian.Uint32(k)) == ResendPool:
		return len(k)
	case len(k) >= chunkKeySize:
		return chunkKeySize
	}
	return 0
}

// TreeConfig is cfg with run filters of each key's Prefix, which the index's lookups probe.
func TreeConfig(cfg lsm.Config) lsm.Config {
	cfg.Filter, cfg.Prefix = lsm.Prefixes, Prefix
	return cfg
}

// NewIndex makes an index over tree, which holds the index alone, configured by TreeConfig, of a disk of segments segments segmentBlocks long.
func NewIndex(tree *lsm.Tree, segmentBlocks, segments uint32) *Index {
	return &Index{tree: tree, segmentBlocks: segmentBlocks, slotHeld: make([]uint32, segments)}
}

// TrackLive makes the index keep a LiveChange for every change to a record's count but a write's own blocks, until TakeChanges, and each pool's live blocks, counted from its maps when tracking starts.
func (x *Index) TrackLive(on bool) {
	x.track = on
	x.changes = x.changes[:0]
	x.pools = x.CountPools(x.pools[:0])
}

// CountPools appends each pool's live blocks, counted over its maps, by pool.
func (x *Index) CountPools(dst []PoolLive) []PoolLive {
	start := len(dst)
	x.tree.Iter(&x.it)
	for ok := x.it.SeekGE(nil); ok; ok = x.it.Next() {
		k := x.it.Key()
		e, ok := decodeExtent(k, x.it.Value())
		if !ok || e.LBA == 0 {
			continue
		}
		pool := core.PoolID(binary.BigEndian.Uint32(k))
		if Reserved(pool) {
			continue
		}
		i, found := slices.BinarySearchFunc(dst[start:], pool, cmpPool)
		if !found {
			dst = slices.Insert(dst, start+i, PoolLive{Pool: pool})
		}
		dst[start+i].Live += uint64(e.Count)
	}
	return dst
}

// PoolsLive appends each pool's live blocks the index keeps, by pool, leaving out pools with none.
func (x *Index) PoolsLive(dst []PoolLive) []PoolLive {
	for _, p := range x.pools {
		if p.Live != 0 {
			dst = append(dst, p)
		}
	}
	return dst
}

func cmpPool(p PoolLive, id core.PoolID) int { return cmp.Compare(p.Pool, id) }

// addPool changes pool's live blocks by n.
func (x *Index) addPool(pool core.PoolID, n int) {
	i, found := slices.BinarySearchFunc(x.pools, pool, cmpPool)
	if !found {
		x.pools = slices.Insert(x.pools, i, PoolLive{Pool: pool})
	}
	live := int64(x.pools[i].Live) + int64(n)
	if live < 0 {
		panic(fmt.Sprintf("chunkstore: pool %d's maps refer to %d blocks", pool, live))
	}
	x.pools[i].Live = uint64(live)
}

// TakeChanges appends the LiveChanges kept since the last call to dst.
func (x *Index) TakeChanges(dst []LiveChange) []LiveChange {
	dst = append(dst, x.changes...)
	x.changes = x.changes[:0]
	return dst
}

// Tree is the LSM tree the index is in, for its owner to flush and restore.
func (x *Index) Tree() *lsm.Tree { return x.tree }

func (x *Index) extentKey(pool core.PoolID, c core.ChunkID, version uint64, first uint16) []byte {
	x.key = AppendKey(x.key[:0], Key{Pool: pool, Chunk: c, Version: version, First: first})
	return x.key
}

func (x *Index) put(key []byte, e Extent) {
	x.val = appendExtent(x.val[:0], e)
	x.must(x.tree.Put(key, x.val))
}

func (x *Index) must(err error) {
	if err != nil {
		panic(fmt.Sprintf("chunkstore: index entry rejected: %v", err))
	}
}

// Apply maps a Durable or Replayed record's entries in order: writes and punches into the live map, freezes as copies of it, copies wherever a map still stores the copied blocks at their source, missing-list entries once their PG's decision marker follows, writers into the resend table, recovery's end, and drops.
func (x *Index) Apply(ev *disklog.Event) error {
	for i := range ev.Entries {
		e := &ev.Entries[i]
		if e.Kind != disklog.EntryBlob && Reserved(e.Pool) {
			return ErrReservedPool
		}
		if e.Kind == disklog.EntrySlot && x.segmentBlocks < core.BlocksPerChunk {
			return ErrNoSlots
		}
		if e.Kind == disklog.EntryFreeze && e.Version == 0 && !x.absent(e.Pool, e.Chunk) {
			if ch, ok := x.Chunk(e.Pool, e.Chunk); ok && ch.Version != 0 {
				return ErrFrozenLive
			}
		}
	}
	for i := range ev.Entries {
		e := &ev.Entries[i]
		if e.Kind == disklog.EntryWrite || e.Kind == disklog.EntrySlot || e.Kind == disklog.EntryPunch {
			x.versionEntry(e)
		}
		switch e.Kind {
		case disklog.EntryWrite:
			lba := ev.LBA + core.LBA(ev.HeaderBlocks) + core.LBA(ev.Payloads[i]/core.BlockSize)
			x.insert(e.Pool, e.Chunk, Extent{First: e.First, Count: e.Count, Version: e.Version, LBA: lba, Header: ev.LBA}, e.Last)
		case disklog.EntryCopy:
			lba := ev.LBA + core.LBA(ev.HeaderBlocks) + core.LBA(ev.Payloads[i]/core.BlockSize)
			x.move(e.Pool, e.Chunk, e.Version, e.First, e.Count, e.Source, lba, ev.LBA)
			x.note(ev.LBA, -int(e.Count))
		case disklog.EntrySlot:
			x.insert(e.Pool, e.Chunk, Extent{First: e.First, Count: e.Count, Version: e.Version, LBA: x.slotLBA(e), Header: ev.LBA}, e.Last)
		case disklog.EntryPunch:
			if e.First == 0 && e.Count == core.BlocksPerChunk {
				x.punchWhole(e.Pool, e.Chunk, e.Version, e.Last)
				continue
			}
			x.insert(e.Pool, e.Chunk, Extent{First: e.First, Count: e.Count, Version: e.Version, Header: ev.LBA}, e.Last)
		case disklog.EntryFreeze:
			x.freeze(e.Pool, e.Chunk, e.Version, e.Epoch)
		case disklog.EntryMissing, disklog.EntryImage:
			x.unmarked = append(x.unmarked, *e)
		case disklog.EntryDecision:
			x.decide(e)
		case disklog.EntryWriter:
			x.waitWhole(e)
		case disklog.EntryResend:
			x.copies = append(x.copies, *e)
		case disklog.EntryRecovered:
			x.recovered(e)
			x.copied(e)
		case disklog.EntryDropped:
			if ch, _ := x.Chunk(e.Pool, e.Chunk); !ch.after(e.Interval) {
				x.drop(e.Pool, e.Chunk)
				x.forget(e.Pool, e.Chunk, 0, math.MaxUint32)
			}
			x.dropCopies(e.Pool, e.Chunk)
		}
	}
	return nil
}

// decide lists the chunks of the unmarked missing-list entries the decision marker e covers, those
// of its PG and interval, and records the marker.
func (x *Index) decide(e *disklog.Entry) {
	pgs := uint32(e.Length)
	x.unmarked = slices.DeleteFunc(x.unmarked, func(m disklog.Entry) bool {
		if m.Pool != e.Pool || m.Interval != e.Interval || core.PGIndexOf(m.Chunk.Hash(), pgs) != e.Owner {
			return false
		}
		ch, _ := x.Chunk(m.Pool, m.Chunk)
		recovered := ch.Recovered
		ch.Listed, ch.ListedIn, ch.Image = m.Version, m.Interval, m.Kind == disklog.EntryImage
		x.putChunk(m.Pool, m.Chunk, ch)
		above := m.Version
		if recovered > m.Version {
			// The decision drops the chunk's recovery, and with it the versions the recovery
			// brought; the index keeps no interval it was logged in, so all earlier ones go.
			above = 0
		}
		x.forget(m.Pool, m.Chunk, above, m.Interval)
		return true
	})
	k := x.decisionKey(e.Pool, e.Owner, pgs)
	if v, ok := x.tree.Get(k); ok && binary.LittleEndian.Uint32(v) >= e.Interval {
		return
	}
	x.val = binary.LittleEndian.AppendUint32(x.val[:0], e.Interval)
	x.must(x.tree.Put(k, x.val))
}

// recovered applies recovery's end: the chunk is whole at its version, and a missing-list entry
// for it from a peering no later than the version's interval is removed, recovery being the only
// thing that removes one.
func (x *Index) recovered(e *disklog.Entry) {
	ch, _ := x.Chunk(e.Pool, e.Chunk)
	ch.Version, ch.Whole, ch.Recovered = e.Version, e.Version, e.Version
	if ch.ListedIn <= e.Interval || x.plant != nil && x.plant.recoveredClearsLater {
		ch.Listed, ch.ListedIn, ch.Image = 0, 0, false
	}
	x.putChunk(e.Pool, e.Chunk, ch)
}

// recoveryDropped takes back chunk c's recovery to version, if its last was, once the store drops
// that version: replay applied the recovered entry before the decision that dropped the recovery's
// held writes, so their blocks never mapped, and the disk holds the chunk whole at no version the
// recovery reached or the blocks it replaced.
func (x *Index) recoveryDropped(pool core.PoolID, c core.ChunkID, version uint64) {
	ch, ok := x.Chunk(pool, c)
	if !ok || ch.Recovered != version {
		return
	}
	ch.Recovered = 0
	if ch.Whole == version {
		ch.Whole = 0
	}
	if ch.Version == version {
		ch.Version = 0
	}
	x.putChunk(pool, c, ch)
}

func (x *Index) decisionKey(pool core.PoolID, pg, pgs uint32) []byte {
	x.key = binary.BigEndian.AppendUint32(x.key[:0], uint32(DecisionPool))
	x.key = binary.BigEndian.AppendUint32(x.key, uint32(pool))
	x.key = append(x.key, byte(bits.TrailingZeros32(pgs)))
	x.key = binary.BigEndian.AppendUint32(x.key, pg)
	return x.key
}

// Decided is the newest interval whose peering decision the disk persisted for PG pg of the pool's
// pgs PGs, or for the PG it split from, 0 for none.
func (x *Index) Decided(pool core.PoolID, pg, pgs uint32) uint32 {
	var newest uint32
	for {
		if v, ok := x.tree.Get(x.decisionKey(pool, pg, pgs)); ok {
			newest = max(newest, binary.LittleEndian.Uint32(v))
		}
		if pgs <= 1 {
			return newest
		}
		pg, pgs = pg/2, pgs/2
	}
}

// DecidedPGCount is the largest PG count of the pool's whose PGs the disk persisted a decision of, 0 for none.
func (x *Index) DecidedPGCount(pool core.PoolID) uint32 {
	x.lo = binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(x.lo[:0], uint32(DecisionPool)), uint32(pool))
	var n uint32
	x.tree.Iter(&x.it)
	for ok := x.it.SeekGE(x.lo); ok; ok = x.it.Next() {
		k := x.it.Key()
		if len(k) != decisionSize || !bytes.HasPrefix(k, x.lo) {
			break
		}
		n = max(n, 1<<k[8])
	}
	return n
}

// EndReplay forgets the missing-list entries no decision marker followed and the resend entries
// no recovered entry did: a crash cut short the list or the recovery write they belong to.
func (x *Index) EndReplay() { x.unmarked, x.copies = x.unmarked[:0], x.copies[:0] }

// PGChunks appends to dst, in key order, each chunk of PG pg of the pool's pgs PGs that the disk
// logged or lists, seeking past each chunk's maps: a PG's chunks are one key range.
func (x *Index) PGChunks(dst []ChunkPeer, pool core.PoolID, pg, pgs uint32) []ChunkPeer {
	shift := 64 - bits.TrailingZeros32(pgs)
	x.lo = binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(x.lo[:0], uint32(pool)), uint64(pg)<<shift)
	x.tree.Iter(&x.it)
	for ok := x.it.SeekGE(x.lo); ok; {
		k := x.it.Key()
		if len(k) < chunkKeySize || core.PoolID(binary.BigEndian.Uint32(k)) != pool || binary.BigEndian.Uint64(k[4:])>>shift != uint64(pg) {
			break
		}
		if ch, ok := decodeChunk(x.it.Value()); len(k) == chunkKeySize && ok {
			if ch.Version != 0 || ch.ListedIn != 0 {
				dst = append(dst, ChunkPeer{Chunk: core.ChunkIDFromBytes([core.ChunkIDSize]byte(k[12:])), Whole: ch.Whole, Logged: ch.Version,
					Listed: ch.ListedIn != 0, Kept: ch.Listed})
			}
		}
		x.hi = append(x.hi[:0], k[:chunkKeySize]...)
		if !increment(x.hi) {
			break
		}
		ok = x.it.SeekGE(x.hi)
	}
	return dst
}

// increment makes b the next byte string of its length, reporting false when it was the last.
func increment(b []byte) bool {
	for i := len(b) - 1; i >= 0; i-- {
		if b[i]++; b[i] != 0 {
			return true
		}
	}
	return false
}

// insert maps ext into the chunk's live map, trimming and splitting the extents it covers, and
// removing the keys of those starting inside it with one range removal when there are two or more.
func (x *Index) insert(pool core.PoolID, c core.ChunkID, ext Extent, last bool) {
	x.exts = x.overlapping(x.exts[:0], pool, c, 0, ext.First, ext.end())
	inside := 0
	for _, o := range x.exts {
		if o.First > ext.First {
			inside++
		}
	}
	ranged := inside >= 2 && !x.pointRemovals
	if ranged {
		x.lo = AppendKey(x.lo[:0], Key{Pool: pool, Chunk: c, First: ext.First + 1})
		x.hi = AppendKey(x.hi[:0], Key{Pool: pool, Chunk: c, First: uint16(ext.end())})
		x.must(x.tree.DeleteRange(x.lo, x.hi))
	}
	for _, o := range x.exts {
		lo, hi := max(int(o.First), int(ext.First)), min(o.end(), ext.end())
		x.refer(pool, o, -(hi - lo), false)
		switch {
		case o.First < ext.First:
			left := o
			left.Count = ext.First - o.First
			x.put(x.extentKey(pool, c, 0, o.First), left)
		case o.First != ext.First && !ranged:
			x.must(x.tree.Delete(x.extentKey(pool, c, 0, o.First)))
		}
		if o.end() > ext.end() {
			x.put(x.extentKey(pool, c, 0, uint16(ext.end())), o.shifted(uint16(ext.end())))
		}
	}
	x.put(x.extentKey(pool, c, 0, ext.First), ext)
	x.refer(pool, ext, int(ext.Count), true)
	ch, _ := x.Chunk(pool, c)
	ch.Version = ext.Version
	if last {
		ch.Whole = ext.Version
	}
	x.putChunk(pool, c, ch)
}

// punchWhole empties the chunk's live map with one range removal, keeping its entry, at version,
// as its tombstone.
func (x *Index) punchWhole(pool core.PoolID, c core.ChunkID, version uint64, last bool) {
	x.exts = x.overlapping(x.exts[:0], pool, c, 0, 0, core.BlocksPerChunk)
	x.removeMap(pool, c, 0, x.exts)
	ch, _ := x.Chunk(pool, c)
	ch.Version = version
	if last {
		ch.Whole = version
	}
	x.putChunk(pool, c, ch)
}

// removeMap removes map version of the chunk, whose extents are exts, with one range removal:
// the live map's extents for version 0, a frozen version's epoch and extents otherwise.
func (x *Index) removeMap(pool core.PoolID, c core.ChunkID, version uint64, exts []Extent) {
	for _, e := range exts {
		x.refer(pool, e, -int(e.Count), false)
	}
	if x.pointRemovals {
		if version != 0 {
			x.must(x.tree.Delete(binary.BigEndian.AppendUint64(appendChunkPrefix(x.key[:0], pool, c), version)))
		}
		for _, e := range exts {
			x.must(x.tree.Delete(x.extentKey(pool, c, version, e.First)))
		}
		return
	}
	x.lo = binary.BigEndian.AppendUint64(appendChunkPrefix(x.lo[:0], pool, c), version)
	if version == 0 {
		x.lo = binary.BigEndian.AppendUint16(x.lo, 0)
	}
	x.hi = appendChunkPrefix(x.hi[:0], pool, c)
	if version == math.MaxUint64 {
		x.hi = binary.BigEndian.AppendUint64(x.hi, version)
		x.hi = append(x.hi, 0xff, 0xff, 0xff)
	} else {
		x.hi = binary.BigEndian.AppendUint64(x.hi, version+1)
	}
	x.must(x.tree.DeleteRange(x.lo, x.hi))
}

// drop removes the chunk's entry, with its listing, and every map of it, live and frozen.
func (x *Index) drop(pool core.PoolID, c core.ChunkID) {
	prefix := appendChunkPrefix(nil, pool, c)
	var frozen []uint64
	x.tree.Iter(&x.it)
	for ok := x.it.SeekPrefixGE(prefix); ok && bytes.HasPrefix(x.it.Key(), prefix); ok = x.it.Next() {
		if len(x.it.Key()) == frozenKeySize {
			frozen = append(frozen, binary.BigEndian.Uint64(x.it.Key()[chunkKeySize:]))
		}
	}
	for _, v := range frozen {
		if v == 0 {
			x.must(x.tree.Delete(binary.BigEndian.AppendUint64(slices.Clip(prefix), 0)))
			continue
		}
		x.exts = x.overlapping(x.exts[:0], pool, c, v, 0, core.BlocksPerChunk)
		x.removeMap(pool, c, v, x.exts)
	}
	x.exts = x.overlapping(x.exts[:0], pool, c, 0, 0, core.BlocksPerChunk)
	x.removeMap(pool, c, 0, x.exts)
	x.must(x.tree.Delete(prefix))
}

// Release removes a frozen version no snapshot reads any more with one range removal over its epoch and map; the absent version 0, whose empty map shares the live map's key range, removes no keys.
func (x *Index) Release(pool core.PoolID, c core.ChunkID, version uint64) {
	if version == 0 {
		return
	}
	x.key = binary.BigEndian.AppendUint64(appendChunkPrefix(x.key[:0], pool, c), version)
	if _, ok := x.tree.Get(x.key); !ok {
		return
	}
	x.exts = x.overlapping(x.exts[:0], pool, c, version, 0, core.BlocksPerChunk)
	x.removeMap(pool, c, version, x.exts)
}

// overlapping appends the extents of map version that cover any block in [first, end).
func (x *Index) overlapping(dst []Extent, pool core.PoolID, c core.ChunkID, version uint64, first uint16, end int) []Extent {
	k := x.extentKey(pool, c, version, first)
	if fk, v, ok := x.tree.FloorPrefix(k); ok && bytes.HasPrefix(fk, k[:frozenKeySize]) {
		if e, ok := decodeExtent(fk, v); ok && e.First < first && e.end() > int(first) {
			dst = append(dst, e)
		}
	}
	k = x.extentKey(pool, c, version, first)
	x.tree.Iter(&x.it)
	for ok := x.it.SeekPrefixGE(k); ok && bytes.HasPrefix(x.it.Key(), k[:frozenKeySize]); ok = x.it.Next() {
		e, ok := decodeExtent(x.it.Key(), x.it.Value())
		if !ok || int(e.First) >= end {
			break
		}
		dst = append(dst, e)
	}
	return dst
}

// freeze copies the live map under version, or records version 0 absent with an empty map. A
// version frozen already, which a write lost after its freeze leaves the chunk at, takes the later
// cut's epoch, since its map is the chunk at both cuts; replaying an older freeze changes nothing.
func (x *Index) freeze(pool core.PoolID, c core.ChunkID, version, epoch uint64) {
	x.key = binary.BigEndian.AppendUint64(appendChunkPrefix(x.key[:0], pool, c), version)
	v, frozen := x.tree.Get(x.key)
	if frozen && binary.LittleEndian.Uint64(v) >= epoch {
		return
	}
	if !frozen && version != 0 {
		x.exts = x.overlapping(x.exts[:0], pool, c, 0, 0, core.BlocksPerChunk)
		for _, e := range x.exts {
			x.put(x.extentKey(pool, c, version, e.First), e)
			x.refer(pool, e, int(e.Count), false)
		}
	}
	x.key = binary.BigEndian.AppendUint64(appendChunkPrefix(x.key[:0], pool, c), version)
	x.val = binary.LittleEndian.AppendUint64(x.val[:0], epoch)
	x.must(x.tree.Put(x.key, x.val))
	ch, ok := x.Chunk(pool, c)
	if !ok {
		ch.Version = version
	}
	ch.Epoch = max(ch.Epoch, epoch)
	x.putChunk(pool, c, ch)
}

func (x *Index) putChunk(pool core.PoolID, c core.ChunkID, ch Chunk) {
	x.key = appendChunkPrefix(x.key[:0], pool, c)
	x.val = appendChunk(x.val[:0], ch)
	x.must(x.tree.Put(x.key, x.val))
}

func appendChunk(dst []byte, ch Chunk) []byte {
	dst = binary.LittleEndian.AppendUint64(dst, ch.Version)
	dst = binary.LittleEndian.AppendUint64(dst, ch.Epoch)
	dst = binary.LittleEndian.AppendUint64(dst, ch.Whole)
	dst = binary.LittleEndian.AppendUint64(dst, ch.Listed)
	dst = binary.LittleEndian.AppendUint32(dst, ch.ListedIn)
	dst = binary.LittleEndian.AppendUint64(dst, ch.Recovered)
	if ch.Image {
		return append(dst, 1)
	}
	return append(dst, 0)
}

func decodeChunk(v []byte) (Chunk, bool) {
	if len(v) != chunkValueSize || v[44] > 1 {
		return Chunk{}, false
	}
	return Chunk{Version: binary.LittleEndian.Uint64(v), Epoch: binary.LittleEndian.Uint64(v[8:]), Whole: binary.LittleEndian.Uint64(v[16:]),
		Listed: binary.LittleEndian.Uint64(v[24:]), ListedIn: binary.LittleEndian.Uint32(v[32:]), Recovered: binary.LittleEndian.Uint64(v[36:]), Image: v[44] == 1}, true
}

func (x *Index) recordKey(header core.LBA) []byte {
	x.key = binary.BigEndian.AppendUint32(x.key[:0], uint32(RecordPool))
	x.key = binary.BigEndian.AppendUint64(x.key, uint64(header))
	return x.key
}

// addLive changes the record's count and keeps the change for the log's usage table.
func (x *Index) addLive(header core.LBA, delta int) {
	x.note(header, delta)
	x.count(header, delta)
}

func (x *Index) note(header core.LBA, delta int) {
	if x.track && delta != 0 {
		x.changes = append(x.changes, LiveChange{Header: header, Delta: int32(delta)})
	}
}

// refer counts n more of the extent's blocks referred to, against its record and, for blocks in
// a chunk slot, its slot. The record's change is kept for the log's usage table, which counts a
// slot write's blocks against its record's segment too, but not own, the blocks the record wrote,
// which the log counted when it became durable; a slot's count never reaches the table, whose
// slot segments the log keeps by slot.
func (x *Index) refer(pool core.PoolID, e Extent, n int, own bool) {
	if e.LBA == 0 {
		return
	}
	if x.track {
		x.addPool(pool, n)
	}
	if own {
		x.count(e.Header, n)
	} else {
		x.addLive(e.Header, n)
	}
	x.referSlot(e, n)
}

// referSlot counts n more of the extent's blocks referred to against its chunk slot, if it lies in one.
func (x *Index) referSlot(e Extent, n int) {
	if slot, ok := x.slotOf(e); ok {
		if x.countSlot(slot, e.Header, n) == 0 {
			x.freed = append(x.freed, slot)
		}
		seg := uint64(e.Header) / uint64(x.segmentBlocks)
		x.slotHeld[seg] = uint32(int(x.slotHeld[seg]) + n)
	}
}

// countSlot changes a chunk slot's count as count does a record's, keeping beside it the header
// of the record that wrote the slot, so that an open can count each segment's slot-held blocks.
func (x *Index) countSlot(slot, header core.LBA, delta int) int {
	if v, _ := x.tree.Get(x.recordKey(slot)); len(v) == 12 && delta < 0 {
		header = core.LBA(binary.LittleEndian.Uint64(v[4:]))
	}
	return x.store(slot, delta, header)
}

// SlotHeld is how many of the blocks the maps refer to in chunk slots have their record's header
// in segment: the usage table counts them live there, and no copy frees it while they are.
func (x *Index) SlotHeld(segment uint32) uint32 {
	if int(segment) < len(x.slotHeld) {
		return x.slotHeld[segment]
	}
	return 0
}

// SegmentSlotHeld adds to held[s] the blocks the maps refer to in chunk slots whose records'
// headers lie in segment s, from the slots' stored counts.
func (x *Index) SegmentSlotHeld(held []uint32) {
	x.tree.Iter(&x.it)
	for ok := x.it.SeekGE(x.recordKey(0)); ok; ok = x.it.Next() {
		k, v := x.it.Key(), x.it.Value()
		if len(k) != recordSize || core.PoolID(binary.BigEndian.Uint32(k)) != RecordPool {
			break
		}
		if len(v) == 12 {
			if s := binary.LittleEndian.Uint64(v[4:]) / uint64(x.segmentBlocks); s < uint64(len(held)) {
				held[s] += binary.LittleEndian.Uint32(v)
			}
		}
	}
}

// RecountSlotHeld takes each segment's slot-held blocks from the slots' stored counts, as after a
// recovery, whose replay counted only the records it applied.
func (x *Index) RecountSlotHeld() {
	clear(x.slotHeld)
	x.SegmentSlotHeld(x.slotHeld)
}

// slotOf is the first LBA of the chunk slot holding the extent's blocks, if they lie in one:
// outside the segment of the record that wrote them, since a record's data follows its header.
func (x *Index) slotOf(e Extent) (core.LBA, bool) {
	if x.segmentBlocks < core.BlocksPerChunk || e.LBA == 0 {
		return 0, false
	}
	seg := core.LBA(x.segmentBlocks)
	return e.LBA - core.LBA(e.First), e.LBA/seg != e.Header/seg
}

// slotLBA is the first LBA of the chunk slot slot write e writes.
func (x *Index) slotLBA(e *disklog.Entry) core.LBA {
	return core.LBA(e.Segment)*core.LBA(x.segmentBlocks) + core.LBA(e.Slot)*core.BlocksPerChunk
}

// TakeFreed appends the chunk slots no map refers to any more and forgets them; a slot freed and
// referred to again since reads as live and is left out.
func (x *Index) TakeFreed(dst []core.LBA) []core.LBA {
	for _, slot := range x.freed {
		if x.Live(slot) == 0 && !slices.Contains(dst, slot) {
			dst = append(dst, slot)
		}
	}
	x.freed = x.freed[:0]
	return dst
}

func (x *Index) count(header core.LBA, delta int) int { return x.store(header, delta, 0) }

// store changes the count kept at the record or slot at, with the header of a slot's record
// unless writer is 0.
func (x *Index) store(at core.LBA, delta int, writer core.LBA) int {
	n := int(x.Live(at)) + delta
	if n < 0 {
		panic(fmt.Sprintf("chunkstore: record at LBA %d refers to %d blocks", at, n))
	}
	k := x.recordKey(at)
	if n == 0 {
		x.must(x.tree.Delete(k))
		return 0
	}
	x.val = binary.LittleEndian.AppendUint32(x.val[:0], uint32(n))
	if writer != 0 {
		x.val = binary.LittleEndian.AppendUint64(x.val, uint64(writer))
	}
	x.must(x.tree.Put(k, x.val))
	return n
}

// Live is how many blocks of the record at header, or of the chunk slot starting there, the live and frozen maps refer to, a block both refer to counting twice.
func (x *Index) Live(header core.LBA) uint32 {
	v, ok := x.tree.Get(x.recordKey(header))
	if !ok {
		return 0
	}
	return binary.LittleEndian.Uint32(v)
}

// RecordLive is a record of the log, by its header's address, and how many blocks the maps refer to in it.
type RecordLive struct {
	Header core.LBA
	Live   uint32
}

// Records appends to dst, by address, each record whose header lies in [lo, hi) that a map refers to.
func (x *Index) Records(dst []RecordLive, lo, hi core.LBA) []RecordLive {
	x.tree.Iter(&x.it)
	for ok := x.it.SeekGE(x.recordKey(lo)); ok; ok = x.it.Next() {
		k := x.it.Key()
		if len(k) != recordSize || core.PoolID(binary.BigEndian.Uint32(k)) != RecordPool {
			break
		}
		h := core.LBA(binary.BigEndian.Uint64(k[4:]))
		if h >= hi {
			break
		}
		dst = append(dst, RecordLive{Header: h, Live: binary.LittleEndian.Uint32(x.it.Value())})
	}
	return dst
}

// LiveBlocks sets bit b − first of live for each block b of [first, first+count) of the chunk that a map, live or frozen, still stores at lba + (b − first).
func (x *Index) LiveBlocks(pool core.PoolID, c core.ChunkID, first, count uint16, lba core.LBA, live *[core.BlocksPerChunk / 64]uint64) {
	end := int(first) + int(count)
	x.vers = append(x.frozen(x.vers[:0], pool, c), 0, 0)
	for i := 0; i < len(x.vers); i += 2 {
		v := x.vers[i]
		if v == 0 && i+2 < len(x.vers) {
			continue
		}
		x.exts = x.overlapping(x.exts[:0], pool, c, v, first, end)
		for _, e := range x.exts {
			lo, hi := max(int(e.First), int(first)), min(e.end(), end)
			if e.LBA == 0 || e.BlockLBA(uint16(lo)) != lba+core.LBA(lo-int(first)) {
				continue
			}
			for b := lo - int(first); b < hi-int(first); b++ {
				live[b/64] |= 1 << (b % 64)
			}
		}
	}
}

// SegmentLive adds to live[s] the blocks the maps refer to in the records of each segment s of segmentBlocks blocks, a block a live and a frozen map share counting twice.
func (x *Index) SegmentLive(segmentBlocks uint32, live []uint32) {
	x.tree.Iter(&x.it)
	lo := x.recordKey(0)
	for ok := x.it.SeekGE(lo); ok; ok = x.it.Next() {
		k := x.it.Key()
		if len(k) != recordSize || core.PoolID(binary.BigEndian.Uint32(k)) != RecordPool {
			break
		}
		s := binary.BigEndian.Uint64(k[4:]) / uint64(segmentBlocks)
		if s < uint64(len(live)) {
			live[s] += binary.LittleEndian.Uint32(x.it.Value())
		}
	}
}

// CheckChunks reports, as lsm.ErrMalformed, the first chunk entry that does not decode.
func (x *Index) CheckChunks() error {
	x.tree.Iter(&x.it)
	for ok := x.it.SeekGE(nil); ok; ok = x.it.Next() {
		k, v := x.it.Key(), x.it.Value()
		if _, ok := decodeChunk(v); len(k) == chunkKeySize && !ok {
			return fmt.Errorf("%w: chunk %x: entry %x", lsm.ErrMalformed, k, v)
		}
	}
	return nil
}

// Chunk returns the chunk's entry.
func (x *Index) Chunk(pool core.PoolID, c core.ChunkID) (Chunk, bool) {
	x.key = appendChunkPrefix(x.key[:0], pool, c)
	v, ok := x.tree.Get(x.key)
	if !ok {
		return Chunk{}, false
	}
	ch, ok := decodeChunk(v)
	if !ok {
		x.must(fmt.Errorf("chunk %v: entry %x", c, v))
	}
	return ch, true
}

// Lookup returns the live extent holding block b of the chunk, a one-block extent of zeros at version 0 when the chunk has an entry and no extent holds b, or false when the chunk has no entry or only the absent version.
func (x *Index) Lookup(pool core.PoolID, c core.ChunkID, b uint16) (Extent, bool) {
	return x.lookup(pool, c, 0, b)
}

// lookup reads block b of map version with one floor.
func (x *Index) lookup(pool core.PoolID, c core.ChunkID, version uint64, b uint16) (Extent, bool) {
	k := x.extentKey(pool, c, version, b)
	fk, v, ok := x.tree.FloorPrefix(k)
	e, ok, entry := floorExtent(k, fk, v, ok, version, b)
	if !entry {
		return e, ok
	}
	if ch, ok := x.Chunk(pool, c); ok && ch.Version != 0 {
		return e, true
	}
	return Extent{}, false
}

// floorExtent reads block b of map version from fk and v, the floor of k, the block's extent key:
// an extent of that map, or, below its extents, the map's epoch for a frozen version and the
// chunk's entry or absent version for the live map. Below the absent version it reports entry,
// and the block reads as zeros when the chunk's entry has a version.
func floorExtent(k, fk, v []byte, ok bool, version uint64, b uint16) (Extent, bool, bool) {
	if !ok || !bytes.HasPrefix(fk, k[:chunkKeySize]) {
		return Extent{}, false, false
	}
	zeros := Extent{First: b, Count: 1}
	switch len(fk) {
	case KeySize:
		e, ok := decodeExtent(fk, v)
		if !ok || !bytes.HasPrefix(fk, k[:frozenKeySize]) {
			return Extent{}, false, false
		}
		if int(b) >= e.end() {
			return zeros, true, false
		}
		return e, true, false
	case frozenKeySize:
		if !bytes.Equal(fk, k[:frozenKeySize]) {
			return Extent{}, false, false
		}
		return zeros, version != 0, version == 0
	case chunkKeySize:
		if version != 0 || len(v) != chunkValueSize || binary.LittleEndian.Uint64(v) == 0 {
			return Extent{}, false, false
		}
		return zeros, true, false
	}
	return Extent{}, false, false
}

// LookupAt returns the extent holding block b of the chunk as the snapshot of epoch reads it.
func (x *Index) LookupAt(pool core.PoolID, c core.ChunkID, b uint16, epoch uint64) (Extent, bool) {
	if v, ok := x.FrozenAt(pool, c, epoch); ok {
		if v == 0 {
			return Extent{}, false
		}
		return x.lookup(pool, c, v, b)
	}
	return x.Lookup(pool, c, b)
}

// FrozenAt returns the frozen version a snapshot at epoch reads the chunk at, if any, 0 if the chunk was absent.
func (x *Index) FrozenAt(pool core.PoolID, c core.ChunkID, epoch uint64) (uint64, bool) {
	x.vers = x.frozen(x.vers[:0], pool, c)
	return frozenAt(x.vers, epoch)
}

// frozenAt picks from vers, as frozen lists them, the version a snapshot at epoch reads.
func frozenAt(vers []uint64, epoch uint64) (uint64, bool) {
	best, bestEpoch, found := uint64(0), uint64(0), false
	for i := 0; i < len(vers); i += 2 {
		if v, e := vers[i], vers[i+1]; e >= epoch && (!found || e < bestEpoch) {
			best, bestEpoch, found = v, e, true
		}
	}
	return best, found
}

func (x *Index) absent(pool core.PoolID, c core.ChunkID) bool {
	x.key = binary.BigEndian.AppendUint64(appendChunkPrefix(x.key[:0], pool, c), 0)
	_, ok := x.tree.Get(x.key)
	return ok
}

// frozen appends each frozen version of the chunk and its freeze epoch, the absent version 0 first.
func (x *Index) frozen(dst []uint64, pool core.PoolID, c core.ChunkID) []uint64 {
	x.tree.Iter(&x.it)
	dst, x.key = frozenIn(dst, &x.it, x.key, pool, c)
	return dst
}

// frozenIn is frozen through it, with key as its buffer, seeking from each map's first key to the
// next map's.
func frozenIn(dst []uint64, it *lsm.Iter, key []byte, pool core.PoolID, c core.ChunkID) ([]uint64, []byte) {
	key = binary.BigEndian.AppendUint64(appendChunkPrefix(key[:0], pool, c), 0)
	for ok := it.SeekPrefixGE(key); ok && bytes.HasPrefix(it.Key(), key[:chunkKeySize]); {
		k := it.Key()
		if len(k) < frozenKeySize {
			ok = it.Next()
			continue
		}
		v := binary.BigEndian.Uint64(k[chunkKeySize:])
		if len(k) == frozenKeySize {
			dst = append(dst, v, binary.LittleEndian.Uint64(it.Value()))
		}
		if v == math.MaxUint64 {
			break
		}
		key = binary.BigEndian.AppendUint64(key[:chunkKeySize], v+1)
		ok = it.SeekPrefixGE(key)
	}
	return dst, key
}

// Reader reads blocks of one chunk, ascending, until the index next changes; reuse it across reads.
type Reader struct {
	it      lsm.Iter
	key     []byte
	vers    []uint64
	pool    core.PoolID
	chunk   core.ChunkID
	version uint64
	absent  bool
}

// Open opens r on the chunk's live map, which its Lookup reads as Index.Lookup does.
func (x *Index) Open(r *Reader, pool core.PoolID, c core.ChunkID) {
	x.tree.Iter(&r.it)
	r.pool, r.chunk, r.version, r.absent = pool, c, 0, false
}

// OpenAt opens r on the chunk as the snapshot of epoch reads it, which its Lookup reads as Index.LookupAt does.
func (x *Index) OpenAt(r *Reader, pool core.PoolID, c core.ChunkID, epoch uint64) {
	x.Open(r, pool, c)
	r.vers, r.key = frozenIn(r.vers[:0], &r.it, r.key, pool, c)
	r.version, r.absent = frozenAt(r.vers, epoch)
	r.absent = r.absent && r.version == 0
}

// Lookup returns the extent holding block b of the map r was opened on.
func (r *Reader) Lookup(b uint16) (Extent, bool) {
	if r.absent {
		return Extent{}, false
	}
	r.key = AppendKey(r.key[:0], Key{Pool: r.pool, Chunk: r.chunk, Version: r.version, First: b})
	fk, v, ok := r.it.FloorPrefix(r.key)
	e, ok, entry := floorExtent(r.key, fk, v, ok, r.version, b)
	if !entry {
		return e, ok
	}
	if fk, v, ok := r.it.FloorPrefix(r.key[:chunkKeySize]); ok && len(fk) == chunkKeySize && len(v) == chunkValueSize && binary.LittleEndian.Uint64(v) != 0 {
		return e, true
	}
	return Extent{}, false
}

// Extents appends the extents of the chunk's map at version, 0 for the live map, by first block.
func (x *Index) Extents(dst []Extent, pool core.PoolID, c core.ChunkID, version uint64) []Extent {
	return x.overlapping(dst, pool, c, version, 0, core.BlocksPerChunk)
}

// Move repoints, in every map, live or frozen, the blocks of [first, first+count) of the given version still stored where they were read from, from on, to their copy at to in the record at header, and returns how many maps it changed.
func (x *Index) Move(pool core.PoolID, c core.ChunkID, version uint64, first, count uint16, from, to, header core.LBA) int {
	maps, _ := x.move(pool, c, version, first, count, from, to, header)
	return maps
}

// move is Move, also returning the blocks it moved summed over the maps.
func (x *Index) move(pool core.PoolID, c core.ChunkID, version uint64, first, count uint16, from, to, header core.LBA) (maps, blocks int) {
	if count == 0 {
		return 0, 0
	}
	end := int(first) + int(count)
	x.vers = append(x.frozen(x.vers[:0], pool, c), 0, 0)
	for i := 0; i < len(x.vers); i += 2 {
		v := x.vers[i]
		if v == 0 && i+2 < len(x.vers) {
			continue
		}
		x.exts = x.overlapping(x.exts[:0], pool, c, v, first, end)
		changed := false
		for _, e := range x.exts {
			lo, hi := max(int(e.First), int(first)), min(e.end(), end)
			if e.LBA == 0 || e.Version != version || e.BlockLBA(uint16(lo)) != from+core.LBA(lo-int(first)) {
				continue
			}
			if int(e.First) < lo {
				left := e
				left.Count = uint16(lo) - e.First
				x.put(x.extentKey(pool, c, v, e.First), left)
			}
			mid := e.shifted(uint16(lo))
			mid.Count, mid.LBA, mid.Header = uint16(hi-lo), to+core.LBA(lo-int(first)), header
			x.put(x.extentKey(pool, c, v, uint16(lo)), mid)
			if e.end() > hi {
				x.put(x.extentKey(pool, c, v, uint16(hi)), e.shifted(uint16(hi)))
			}
			x.addLive(e.Header, lo-hi)
			x.referSlot(e, lo-hi)
			x.addLive(header, hi-lo)
			blocks += hi - lo
			changed = true
		}
		if changed {
			maps++
		}
	}
	return maps, blocks
}

type recordCount struct {
	header core.LBA
	n      uint32
}

// Check verifies that no map's extents leave the chunk or share a block, that no freeze is newer than its chunk's entry, and that every record's and chunk slot's count is right.
func (x *Index) Check() error {
	x.check = x.check[:0]
	var stored []recordCount
	held := make([]uint32, len(x.slotHeld))
	var prefix []byte
	var mapVersion, marker, chunkEpoch uint64
	prevEnd := 0
	x.tree.Iter(&x.it)
	for ok := x.it.SeekGE(nil); ok; ok = x.it.Next() {
		k, v := x.it.Key(), x.it.Value()
		switch {
		case len(k) == recordSize && core.PoolID(binary.BigEndian.Uint32(k)) == RecordPool:
			if len(v) != 4 && len(v) != 12 || binary.LittleEndian.Uint32(v) == 0 {
				return fmt.Errorf("record %x: count %x", k, v)
			}
			stored = append(stored, recordCount{core.LBA(binary.BigEndian.Uint64(k[4:])), binary.LittleEndian.Uint32(v)})
		case len(k) == decisionSize && core.PoolID(binary.BigEndian.Uint32(k)) == DecisionPool:
			if len(v) != 4 || binary.LittleEndian.Uint32(v) == 0 || k[8] > 31 || binary.BigEndian.Uint32(k[9:]) >= 1<<k[8] {
				return fmt.Errorf("decision %x: interval %x", k, v)
			}
			prefix = prefix[:0]
		case (len(k) == resendWatermarkSize && len(v) == 8 || len(k) == resendKeySize && len(v) == resendValueSize) && core.PoolID(binary.BigEndian.Uint32(k)) == ResendPool:
			if k[8] > 31 || binary.BigEndian.Uint32(k[9:]) >= 1<<k[8] {
				return fmt.Errorf("resend table key %x outside its PGs", k)
			}
			prefix = prefix[:0]
		case len(k) == chunkKeySize:
			if _, ok := decodeChunk(v); !ok {
				return fmt.Errorf("chunk %x: entry %x", k, v)
			}
			prefix = append(prefix[:0], k...)
			mapVersion, marker, prevEnd = math.MaxUint64, 0, 0
			chunkEpoch = binary.LittleEndian.Uint64(v[8:])
		case len(k) == frozenKeySize && bytes.HasPrefix(k, prefix) && len(prefix) > 0:
			if len(v) != 8 || binary.LittleEndian.Uint64(v) > chunkEpoch {
				return fmt.Errorf("frozen %x: epoch %x", k, v)
			}
			marker = binary.BigEndian.Uint64(k[chunkKeySize:])
		case len(k) == KeySize && bytes.HasPrefix(k, prefix) && len(prefix) > 0:
			key, err := DecodeKey(k)
			e, ok := decodeExtent(k, v)
			if err != nil || !ok || e.Count == 0 || e.end() > core.BlocksPerChunk || key.Version != 0 && key.Version != marker {
				return fmt.Errorf("extent %x: %x", k, v)
			}
			if key.Version != mapVersion {
				mapVersion, prevEnd = key.Version, 0
			}
			if int(e.First) < prevEnd {
				return fmt.Errorf("chunk %v map %d: block %d held twice", key.Chunk, key.Version, e.First)
			}
			prevEnd = e.end()
			if e.LBA != 0 {
				x.check = append(x.check, recordCount{e.Header, uint32(e.Count)})
			}
			if slot, ok := x.slotOf(e); ok {
				x.check = append(x.check, recordCount{slot, uint32(e.Count)})
				seg := uint64(e.Header) / uint64(x.segmentBlocks)
				if seg >= uint64(len(held)) {
					return fmt.Errorf("chunk %v map %d: slot extent's header at LBA %d lies past the disk's %d segments", key.Chunk, key.Version, e.Header, len(held))
				}
				held[seg] += uint32(e.Count)
			}
		default:
			return fmt.Errorf("key %x outside any chunk", k)
		}
	}
	slices.SortFunc(x.check, func(a, b recordCount) int { return cmp.Compare(a.header, b.header) })
	var want []recordCount
	for _, rc := range x.check {
		if n := len(want); n > 0 && want[n-1].header == rc.header {
			want[n-1].n += rc.n
		} else {
			want = append(want, rc)
		}
	}
	if !slices.Equal(stored, want) {
		return fmt.Errorf("record counts %v, the maps refer to %v", stored, want)
	}
	kept := make([]uint32, len(held))
	x.SegmentSlotHeld(kept)
	for s := range held {
		if held[s] != x.SlotHeld(uint32(s)) || held[s] != kept[s] {
			return fmt.Errorf("segment %d: the maps refer to %d blocks in slots its records wrote, the index counts %d and the slots' counts %d", s, held[s], x.SlotHeld(uint32(s)), kept[s])
		}
	}
	return nil
}
