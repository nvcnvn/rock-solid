package chunkstore

import (
	"errors"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// RepairStats is read repair's work: blocks rewritten from another member's copy since the store
// opened, and the blocks Unrepaired lists.
type RepairStats struct {
	Repaired, Unrepaired uint64
}

// UnrepairedBlock is a block of a chunk's live map, or of its frozen map at version Map, whose copy here is bad and that no other member
// could give: each was asked and answered with a bad copy of its own or one that is not the block.
type UnrepairedBlock struct {
	Pool    core.PoolID
	Chunk   core.ChunkID
	Block   uint16
	Version uint64
	Map     uint64
	LBA     core.LBA
}

// MaxUnrepaired bounds the blocks Unrepaired lists; past it, more are lost than it says.
const MaxUnrepaired = 4096

// errNoCopy ends a base fetch every other member was asked for and none could give.
var errNoCopy = errors.New("chunkstore: no member holds a good copy of the block")

// errOlderCopy ends one that members answered only with an older version of the block, which may be a write they did not map yet.
var errOlderCopy = errors.New("chunkstore: the members hold an older version of the block")

// BaseFetch asks the caller for block Block of a chunk at version Version from another member, for SupplyBase: the store's copy at LBA failed its checksum or its read, and request ID waits for it, 0 for none. Sum is the checksum the copy's record header gives, when Summed; Map is the frozen map's version the copy was read from, 0 for the live map.
type BaseFetch struct {
	ID      uint64
	Pool    core.PoolID
	Chunk   core.ChunkID
	Block   uint16
	Version uint64
	Map     uint64
	LBA     core.LBA
	Sum     uint32
	Summed  bool
}

// repairs is read repair's state: the bad blocks of the fetch being verified, with the checksum
// their record header gives when it is sound, the copies sent to the log, and the blocks lost here.
type repairs struct {
	bad  []badBlock
	sent []disklog.Ticket
	lost []UnrepairedBlock
	// behind is the blocks whose last fetch ended with errOlderCopy.
	behind []UnrepairedBlock
	done   []repaired
	stats  RepairStats
}

// repaired is a repair's copy made durable, for the replica's Repaired trace record: the version of
// its bytes and the version the live map stores the block at in the copy, 0 when it mapped nothing.
type repaired struct {
	chunk           core.ChunkID
	block           uint16
	version, mapped uint64
}

// baseFetch is a block the replica asks the PG's other members for in turn, from member tried,
// under read ID rid, of the loop at asked; unsure once a member was skipped, lost or refused for a
// reason but a bad copy of its own, or sent a copy at another version or that cannot be told from
// the block, so the fetch's end does not prove the block lost.
type baseFetch struct {
	BaseFetch
	pg       core.PGID
	tried    int
	interval uint32
	rid      core.RequestID
	asked    core.NodeID
	unsure   bool
	older    bool
}

// entry is table t's entry of f's PG. A new interval since f's last ask may order the members
// otherwise, so the count tried no longer names whom f asked: f is then unsure.
func (f *baseFetch) entry(t *Table) *PGEntry {
	_, e := t.entry(f.pg)
	if e != nil {
		f.unsure = f.unsure || f.tried > 0 && e.Interval != f.interval
		f.interval = e.Interval
	}
	return e
}

// answered takes a member's answer to f, reporting whether buf is the block f lost.
func (f *baseFetch) answered(ctx *core.Context, rp *Response, buf core.IOBuf) bool {
	if rp.Status == StatusOK && f.accepts(ctx, rp.Version, buf) {
		return true
	}
	older := rp.Status == StatusOK && f.Summed && rp.Version < f.Version
	f.older = f.older || older
	f.unsure = f.unsure || !older && rp.Status != StatusUnfound && (rp.Status != StatusOK || !f.Summed || rp.Version != f.Version)
	return false
}

// failure is the error f ends with once no member is left to ask, gone when its PG left the table.
func (f *baseFetch) failure(gone bool) error {
	switch {
	case f.unsure || gone:
		return disklog.ErrBadChecksum
	case f.older:
		return errOlderCopy
	}
	return errNoCopy
}

type badBlock struct {
	k      uint16
	sum    uint32
	summed bool
}

// RepairStats is read repair's counts.
func (s *Store) RepairStats() RepairStats {
	st := s.rep.stats
	st.Unrepaired = uint64(len(s.Unrepaired()))
	return st
}

// Unrepaired is the blocks a fetch found bad here and no member could give, in the order found,
// while the map it was found in stores each where and at the version it was found: a repair, a write, a punch
// or a delete of the chunk clears one, and a restart all, which the scrub's next pass finds again.
// The caller does not keep it. While the store does not serve it is the list as it stood, unchecked.
func (s *Store) Unrepaired() []UnrepairedBlock {
	if s.unavailable() != nil {
		return s.rep.lost
	}
	s.rep.lost = s.stillMapped(s.rep.lost)
	return s.rep.lost
}

// stillMapped is us but for the blocks the map each was found in stores elsewhere or at another version by now.
func (s *Store) stillMapped(us []UnrepairedBlock) []UnrepairedBlock {
	return slices.DeleteFunc(us, func(u UnrepairedBlock) bool {
		e, _ := s.ix.lookup(u.Pool, u.Chunk, u.Map, u.Block)
		return e.Version != u.Version || e.BlockLBA(u.Block) != u.LBA
	})
}

// unrepaired reports whether the live map of chunk c holds a block found bad that each other member was asked for and none could give, a
// member that holds an older version of it too, whose write in flight, if it has one, peering counts as a copy of its own.
func (s *Store) unrepaired(pool core.PoolID, c core.ChunkID) bool {
	s.rep.behind = s.stillMapped(s.rep.behind)
	return slices.ContainsFunc(slices.Concat(s.Unrepaired(), s.rep.behind), func(u UnrepairedBlock) bool {
		return u.Pool == pool && u.Chunk == c && u.Map == 0
	})
}

// noteLost lists f's block in us as one no fetch got a good copy of, or no longer.
func noteLost(us []UnrepairedBlock, f BaseFetch, lost bool) []UnrepairedBlock {
	u := UnrepairedBlock{Pool: f.Pool, Chunk: f.Chunk, Block: f.Block, Version: f.Version, Map: f.Map, LBA: f.LBA}
	switch i := slices.Index(us, u); {
	case lost && i < 0 && len(us) < MaxUnrepaired:
		return append(us, u)
	case !lost && i >= 0:
		return slices.Delete(us, i, i+1)
	}
	return us
}

// verify checks fetch fi's data against the checksums its record header gives, and lists in
// s.rep.bad each block that fails, with its checksum. Every block is listed after a failed data read, and, with no
// checksum, where the header is not sound or names other blocks than the index does: the blocks
// were given to another chunk, and their own checksums hold.
func (s *Store) verify(ctx *core.Context, fi int32, failed bool) error {
	f := &s.fetches[fi]
	s.rep.bad = s.rep.bad[:0]
	offset := uint32(uint64(f.header) % uint64(s.sb.SegmentBlocks))
	hdr, data := ctx.Pool.Bytes(f.hdr)[:f.hdrLen*core.BlockSize], ctx.Pool.Bytes(f.data)
	r := &s.ops[f.op].req
	want := disklog.Entry{Kind: disklog.EntryWrite, Pool: r.Pool, Chunk: r.Chunk, Version: f.version, First: f.first, Count: f.n}
	if slot, ok := s.ix.slotOf(Extent{First: f.first, LBA: f.lba, Header: f.header}); ok {
		want.Kind = disklog.EntrySlot
		want.Segment, want.Slot, _ = s.sb.SlotOf(slot)
	}
	crcs, hb, err := disklog.BlocksCRCs(hdr, s.sb.LogID, offset, &want, uint32(f.lba-f.header))
	if errors.Is(err, disklog.ErrTruncated) && hb > f.hdrLen {
		return s.rereadHeader(ctx, fi, hb)
	}
	if err != nil {
		for k := range f.n {
			s.rep.bad = append(s.rep.bad, badBlock{k: k})
		}
		return disklog.ErrBadChecksum
	}
	for k := range f.n {
		crc := core.GetCRC32C(crcs[int(k)*core.CRC32CSize:])
		if failed || core.CRC32C(data[int(k)*core.BlockSize:][:core.BlockSize]) != crc {
			s.rep.bad = append(s.rep.bad, badBlock{k: k, sum: crc, summed: true})
		}
	}
	if len(s.rep.bad) > 0 {
		return disklog.ErrBadChecksum
	}
	return nil
}

// repair asks the caller for each bad block of fetch f, which failed its checksum or its read,
// from another member, and reports whether op o waits for them: a primary's gated write or client
// read whose earlier fetches all succeeded. A read served for another member asks for nothing, so
// members whose copies are all bad never ask one another in turn.
func (s *Store) repair(f *fetch, o *op, out *Output) bool {
	checksum := errors.Is(f.err, disklog.ErrBadChecksum)
	if !checksum && !errors.Is(f.err, core.DiskIO) || o.req.Base || len(s.rep.bad) == 0 && checksum {
		return false
	}
	if !checksum && len(s.rep.bad) == 0 {
		for k := range f.n {
			s.rep.bad = append(s.rep.bad, badBlock{k: k})
		}
	}
	wait := o.req.Gated && !o.req.Recover && o.err == nil
	for _, b := range s.rep.bad {
		bf := BaseFetch{Pool: o.req.Pool, Chunk: o.req.Chunk, Block: f.first + b.k, Version: f.version, Map: f.mapVer, LBA: f.lba + core.LBA(b.k), Sum: b.sum, Summed: b.summed}
		if wait {
			bf.ID = o.req.ID
			o.remote++
		}
		out.Bases = append(out.Bases, bf)
	}
	if wait {
		o.reads += len(s.rep.bad) - 1
	}
	return wait
}

// baseReadable is the map a base read r reads its one block from: the frozen map at r.Ver when it
// stores the block, as members freeze alike, else the live map at whatever version holds it. A
// member that recovery refilled labels each block with the chunk's version, one that took the
// writes with the write's, so the asker, not the label, decides whether the bytes are its.
func (s *Store) baseReadable(r Request) (uint64, error) {
	first, last := spanOf(r.Off, r.Len)
	if first != last {
		return 0, ErrNoVersion
	}
	if e, ok := s.ix.lookup(r.Pool, r.Chunk, r.Ver, first); r.Ver != 0 && ok && e.LBA != 0 {
		return r.Ver, nil
	}
	if _, ok := s.ix.Lookup(r.Pool, r.Chunk, first); !ok {
		return 0, ErrNoVersion
	}
	return 0, nil
}

// unmapped reports whether the store has a write or punch of block b of chunk c ordered and neither
// mapped nor dropped: one in flight, or one a restart holds back for the next decision. Its map is
// then not its last word on the block, so a bad copy there does not show it holds no good copy.
func (s *Store) unmapped(pool core.PoolID, c core.ChunkID, b uint16) bool {
	ci, ok := s.chunkOf[PoolChunk{pool, c}]
	return ok && slices.ContainsFunc(s.chunks[ci].pending, func(oi int32) bool {
		return slices.ContainsFunc(s.ops[oi].items, func(it item) bool {
			return it.entry.Kind != disklog.EntryFreeze && b >= it.entry.First && int(b) < int(it.entry.First)+int(it.entry.Count)
		})
	})
}

// accepts reports whether a member's copy of f's block, which the member holds at version, is the
// one f lost: one checksum the bad block's record header gives, or, with none, the same version.
func (f *BaseFetch) accepts(ctx *core.Context, version uint64, buf core.IOBuf) bool {
	if buf == core.NoBuf || len(ctx.Pool.Bytes(buf)) < core.BlockSize {
		return false
	}
	if f.Summed {
		return core.CRC32C(ctx.Pool.Bytes(buf)[:core.BlockSize]) == f.Sum
	}
	return version == f.Version
}

// SupplyBase takes another member's copy of base fetch f's block in buf, which the store takes, or
// err when no member could send it. It hands the block to the op waiting on f.ID, if any, or fails
// that op with ErrBadChecksum, and logs a good copy as a copy entry whose source is the bad block,
// which maps it only where a map still stores the block there at f's version.
func (s *Store) SupplyBase(ctx *core.Context, f BaseFetch, buf core.IOBuf, err error, out *Output) {
	defer s.pump(ctx, out)
	good := err == nil && buf != core.NoBuf && len(ctx.Pool.Bytes(buf)) >= core.BlockSize
	for oi := range s.ops {
		o := &s.ops[oi]
		if f.ID == 0 || o.kind == 0 || o.req.ID != f.ID || o.remote == 0 {
			continue
		}
		o.remote--
		if good {
			s.deliver(ctx, &fetch{first: f.Block, n: 1, data: buf}, o)
		} else if o.err == nil {
			o.err = disklog.ErrBadChecksum
		}
		if o.reads--; o.reads > 0 {
			break
		}
		if o.kind == opRead {
			s.finishRead(ctx, int32(oi), out)
		} else {
			s.orderWaiting(ctx, o.chunk, out)
		}
		break
	}
	if good || errors.Is(err, errNoCopy) {
		s.rep.lost = noteLost(s.rep.lost, f, !good)
	}
	s.rep.behind = noteLost(s.rep.behind, f, errors.Is(err, errOlderCopy))
	if good {
		s.rewrite(ctx, f, buf)
		return
	}
	if buf != core.NoBuf {
		ctx.Pool.Free(buf)
	}
}

// rewrite logs block f.Block of buf as the cleaner's copy of its bad block at f.LBA.
func (s *Store) rewrite(ctx *core.Context, f BaseFetch, buf core.IOBuf) {
	b, err := ctx.Pool.Alloc(core.BlockSize)
	if err == nil {
		copy(ctx.Pool.Bytes(b), ctx.Pool.Bytes(buf)[:core.BlockSize])
	}
	ctx.Pool.Free(buf)
	if err != nil {
		return
	}
	sum := f.Sum
	if !f.Summed || s.plant.repairAnyVersion {
		sum = core.CRC32C(ctx.Pool.Bytes(b))
	}
	it := []disklog.Item{{Entry: disklog.CopyEntry(f.Pool, f.Chunk, f.Version, f.Block, 1, f.LBA), Buf: b, CRCs: []uint32{sum}}}
	var t []disklog.Ticket
	if s.phase == serving {
		t, _ = s.log.Copy(ctx, it, nil, &s.lout)
	}
	if len(t) == 0 {
		ctx.Pool.Free(b)
		return
	}
	s.rep.sent = append(s.rep.sent, t[0])
}

// repairResolved takes a repair's copy the log resolved, reporting whether ticket t was one:
// durable as entry i of ev, it applies as replay would, frees a chunk slot it emptied, and lets the
// cleaner read again a quarantined segment it moved the block out of.
func (s *Store) repairResolved(t disklog.Ticket, ev *disklog.Event, i int) bool {
	k := slices.Index(s.rep.sent, t)
	if k < 0 {
		return false
	}
	s.rep.sent = slices.Delete(s.rep.sent, k, k+1)
	if ev.Kind != disklog.Durable || i < 0 {
		return true
	}
	s.entry[0], s.payload[0] = ev.Entries[i], ev.Payloads[i]
	c := &s.entry[0]
	if cur, _ := s.ix.Lookup(c.Pool, c.Chunk, c.First); s.plant.repairLate && cur.LBA != 0 {
		c.Version, c.Source = cur.Version, cur.BlockLBA(c.First)
	}
	s.apply = disklog.Event{Kind: disklog.Durable, LSN: ev.LSN, LBA: ev.LBA, HeaderBlocks: ev.HeaderBlocks, Entries: s.entry[:], Payloads: s.payload[:]}
	n := len(s.ix.freed)
	if err := s.ix.Apply(&s.apply); err != nil {
		panic("chunkstore: the index refused a repair's copy: " + err.Error())
	}
	w := disklog.WriteEntry(c.Pool, c.Chunk, c.Version, c.First, c.Count)
	s.holdEmptied(n, ev.LSN, s.gates(&w))
	d := repaired{chunk: c.Chunk, block: c.First, version: ev.Entries[i].Version}
	if e, _ := s.ix.Lookup(c.Pool, c.Chunk, c.First); e.BlockLBA(c.First) == ev.LBA+core.LBA(ev.HeaderBlocks)+core.LBA(ev.Payloads[i]/core.BlockSize) {
		d.mapped = e.Version
	}
	s.rep.done = append(s.rep.done, d)
	s.reportLive()
	if s.rec == nil {
		s.freeSlots()
	}
	seg := uint32(uint64(ev.Entries[i].Source) / uint64(s.sb.SegmentBlocks))
	if u, _ := s.log.Usage(seg); u.State == disklog.SegmentQuarantined && !slices.Contains(s.cl.retry, seg) {
		s.cl.retry = append(s.cl.retry, seg)
	}
	s.rep.stats.Repaired++
	return true
}

// askBase sends the next up member of the PG whose loop it knows a read of the base block, at the frozen map's version when the bad copy was a frozen map's, or fails the fetch once none is left to ask: after a member's refusal, a copy that is not the block the fetch lost, or a lost connection.
func (r *Replica) askBase(ctx *core.Context, i int, out *ReplicaOutput) {
	f := &r.bases[i]
	e := f.entry(&r.table)
	for e != nil && f.tried < len(e.Members) {
		m := e.Members[f.tried]
		f.tried++
		if m.Mark != MarkUp || m.Disk == r.cfg.Disk || !r.reachable(m.Disk) {
			f.unsure = f.unsure || m.Disk != r.cfg.Disk
			continue
		}
		rd := Read{ID: f.rid, PG: PGFields{Epoch: r.table.Epoch, PG: f.pg, Interval: e.Interval}, Chunk: f.Chunk,
			Off: uint32(f.Block) * core.BlockSize, Len: core.BlockSize, HasAt: true, At: f.Version}
		if f.Map != 0 {
			rd.At = f.Map
		}
		r.frame = AppendRead(r.frame[:0], &rd)
		a := core.Action{Kind: core.ActNetSend, Peer: r.addr(m.Disk)}
		a.Msg.Len = uint16(copy(a.Msg.Body[:], r.frame))
		out.Actions = append(out.Actions, a)
		out.note(trace.OutBaseAsk, f.Chunk.Hash(), f.Version, uint64(f.Block), uint64(m.Disk), 0)
		f.asked = a.Peer
		return
	}
	bf, err := f.BaseFetch, f.failure(e == nil)
	var lost uint64
	if errors.Is(err, errNoCopy) {
		lost = 1
	}
	out.note(trace.OutBaseEnd, bf.Chunk.Hash(), bf.Version, uint64(bf.Block), lost, 0)
	r.bases = slices.Delete(r.bases, i, i+1)
	r.st.SupplyBase(ctx, bf, core.NoBuf, err, &r.sout)
}

// askBasesAnew asks the members again, from the first, for each base whose PG has a new interval since it was last asked for: the
// member asked may have been restarting or its disk hangs, and never answers though its link holds.
func (r *Replica) askBasesAnew(ctx *core.Context, out *ReplicaOutput) {
	for i := len(r.bases) - 1; i >= 0; i-- {
		f := &r.bases[i]
		if _, e := r.table.entry(f.pg); e == nil || e.Interval != f.interval {
			f.unsure, f.tried = true, 0
			r.askBase(ctx, i, out)
		}
	}
}

// baseReply takes the answer of the member from to a base fetch, reporting whether it was one; it
// takes buf. Every ask of a fetch carries its read ID. The block counts from any member, as askBasesAnew may have asked another since;
// anything else only from the member asked last: a repeat of an earlier member's answer is not the next member's.
func (r *Replica) baseReply(ctx *core.Context, from core.NodeID, rp *Response, buf core.IOBuf, out *ReplicaOutput) bool {
	i := slices.IndexFunc(r.bases, func(f baseFetch) bool {
		return f.rid == rp.ID && (f.asked == from || rp.Status == StatusOK && f.accepts(ctx, rp.Version, buf))
	})
	if i < 0 {
		return false
	}
	f := &r.bases[i]
	out.note(trace.OutBaseAnswer, f.Chunk.Hash(), f.Version, uint64(f.Block), uint64(from.Node), uint64(rp.Status))
	if !r.bases[i].answered(ctx, rp, buf) && !(r.st.plant.repairAnyVersion && rp.Status == StatusOK && buf != core.NoBuf) {
		freeBuf(ctx, buf)
		r.askBase(ctx, i, out)
		return true
	}
	bf := r.bases[i].BaseFetch
	out.note(trace.OutBaseEnd, bf.Chunk.Hash(), bf.Version, uint64(bf.Block), 2, 0)
	r.bases = slices.Delete(r.bases, i, i+1)
	r.st.SupplyBase(ctx, bf, buf, nil, &r.sout)
	return true
}
