package chunkstore

import (
	"errors"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

type fetch struct {
	op      int32
	first   uint16
	n       uint16
	version uint64
	mapVer  uint64
	lba     core.LBA
	header  core.LBA
	data    core.IOBuf
	hdr     core.IOBuf
	hdrLen  uint32
	waiting int
	err     error
	// hdrFailed is set once the read of the record header failed, leaving no checksum to repair by.
	hdrFailed bool
}

// DefaultHeaderCache is the record header cache of a store: 1,024 headers, 4 MiB per disk.
const DefaultHeaderCache = 1024

// startFetch reads blocks [first, first+n) of extent e of map version mapVer, 0 the live map, for op oi.
func (s *Store) startFetch(ctx *core.Context, oi int32, first, n uint16, e Extent, mapVer uint64) error {
	fi := s.queueFetch(oi, first, n, e, mapVer)
	if err := s.issueFetch(ctx, fi); err != nil {
		s.dropFetch(fi)
		return err
	}
	return nil
}

// queueFetch takes a fetch of blocks [first, first+n) of extent e for op oi, counted in its reads,
// without reading yet; the log frees no slot or segment it names meanwhile (reading, readsFrom).
func (s *Store) queueFetch(oi int32, first, n uint16, e Extent, mapVer uint64) int32 {
	var fi int32
	if k := len(s.freeFetch); k > 0 {
		fi = s.freeFetch[k-1]
		s.freeFetch = s.freeFetch[:k-1]
	} else {
		s.fetches = append(s.fetches, fetch{})
		fi = int32(len(s.fetches) - 1)
	}
	s.fetches[fi] = fetch{op: oi, first: first, n: n, version: e.Version, mapVer: mapVer, lba: e.BlockLBA(first), header: e.Header, hdrLen: 1}
	s.ops[oi].reads++
	return fi
}

// dropFetch gives back queued fetch fi, which never read.
func (s *Store) dropFetch(fi int32) {
	s.ops[s.fetches[fi].op].reads--
	s.fetches[fi].lba = 0
	s.freeFetch = append(s.freeFetch, fi)
}

// issueFetch takes queued fetch fi's buffers and reads its blocks and their record header, unless
// the header is kept.
func (s *Store) issueFetch(ctx *core.Context, fi int32) error {
	f := &s.fetches[fi]
	data, err := s.fetchAlloc(ctx, f.op, int(f.n)*core.BlockSize)
	if err != nil {
		return err
	}
	hdr, err := s.fetchAlloc(ctx, f.op, core.BlockSize)
	if err != nil {
		ctx.Pool.Free(data)
		return err
	}
	f.data, f.hdr, f.waiting = data, hdr, 2
	s.lout.Actions = append(s.lout.Actions, core.Action{Kind: core.ActDiskRead, IO: fetchIO(fi, 0), LBA: f.lba, Buf: data, Len: uint64(f.n) * core.BlockSize})
	if k := s.kept(f.header); k >= 0 {
		copy(ctx.Pool.Bytes(hdr), ctx.Pool.Bytes(s.hdrBuf)[k*core.BlockSize:][:core.BlockSize])
		f.waiting = 1
		return nil
	}
	s.lout.Actions = append(s.lout.Actions, core.Action{Kind: core.ActDiskRead, IO: fetchIO(fi, 1), LBA: f.header, Buf: hdr, Len: core.BlockSize})
	return nil
}

// nextFetch issues the next fetch recovery read oi queued; once the read failed, or the fetch
// cannot take its buffers, it gives back every queued one instead.
// ponytail: a scan of every fetch per completion of a recovery read's; keep the op's queue if it shows in profiles.
func (s *Store) nextFetch(ctx *core.Context, oi int32) {
	o := &s.ops[oi]
	for fi := range s.fetches {
		if f := &s.fetches[fi]; f.op != oi || f.lba == 0 || f.data != core.NoBuf {
			continue
		}
		if o.err == nil {
			if o.err = s.issueFetch(ctx, int32(fi)); o.err == nil {
				return
			}
		}
		s.dropFetch(int32(fi))
	}
}

// fetchAlloc takes a buffer for op oi's fetch, from the pool's reserve too for the recovery read
// holding it.
func (s *Store) fetchAlloc(ctx *core.Context, oi int32, n int) (core.IOBuf, error) {
	if s.ops[oi].reserve {
		return ctx.Pool.AllocReserved(n)
	}
	return ctx.Pool.Alloc(n)
}

// HeaderCache is how many record headers the store keeps: Config.HeaderCache, or 0 once its pool
// could not hold them.
func (s *Store) HeaderCache() int { return s.cfg.HeaderCache }

// kept is the slot of hdrBuf that holds the record header at lba, -1 if none.
func (s *Store) kept(lba core.LBA) int {
	if len(s.hdrs) == 0 {
		return -1
	}
	if k := int(uint64(lba) % uint64(len(s.hdrs))); s.hdrs[k] == lba {
		return k
	}
	return -1
}

// keep keeps fetch f's record header, verified, when it is one block long, in place of the one
// its slot held. The cache's buffer comes from the pool at the first header kept; a pool that
// cannot hold it turns the cache off rather than scan for it again at every read.
func (s *Store) keep(ctx *core.Context, f *fetch) {
	if s.cfg.HeaderCache == 0 || f.hdrLen != 1 || s.kept(f.header) >= 0 {
		return
	}
	if s.hdrBuf == core.NoBuf {
		buf, err := ctx.Pool.Alloc(s.cfg.HeaderCache * core.BlockSize)
		if err != nil {
			s.cfg.HeaderCache = 0
			return
		}
		s.hdrBuf, s.hdrs = buf, make([]core.LBA, s.cfg.HeaderCache)
	}
	k := int(uint64(f.header) % uint64(len(s.hdrs)))
	s.hdrs[k] = f.header
	copy(ctx.Pool.Bytes(s.hdrBuf)[k*core.BlockSize:][:core.BlockSize], ctx.Pool.Bytes(f.hdr))
}

// free frees log segment seg and drops the record headers kept from it, which its next records
// overwrite, waking a resting cleaner: the room freed can fit a victim's copies.
func (s *Store) free(ctx *core.Context, seg uint32) error {
	if s.replayRemaps(seg) && !s.plant.freePastFloor {
		return disklog.ErrNotCleanable
	}
	if err := s.log.Free(ctx, seg, &s.lout); err != nil {
		return err
	}
	s.cl.wakes++
	n := core.LBA(s.sb.SegmentBlocks)
	for k, lba := range s.hdrs {
		if uint32(lba/n) == seg {
			s.hdrs[k] = 0
		}
	}
	return nil
}

func fetchIO(fi int32, part uint64) core.IOID {
	return core.IOID(fetchIOBit | uint64(fi)<<1 | part)
}

// fetchDone takes the completion of part of fetch fi, 0 its data and 1 its record header. A data
// read that fails still has its header read, so the checksums it gives decide which member's copy
// repairs each block, as after a checksum failure.
func (s *Store) fetchDone(ctx *core.Context, fi int32, part uint64, derr core.DiskError, out *Output) {
	f := &s.fetches[fi]
	if derr != core.DiskOK {
		if f.err == nil {
			f.err = derr
			s.ioErrs.add(ctx.Now)
		}
		f.hdrFailed = f.hdrFailed || part == 1
	}
	if f.waiting--; f.waiting > 0 {
		return
	}
	switch {
	case f.err == nil:
		f.err = s.verify(ctx, fi, false)
		if f.waiting > 0 {
			return
		}
		if errors.Is(f.err, disklog.ErrBadChecksum) {
			s.sumErrs.add(ctx.Now)
		}
	case f.hdrFailed:
		s.rep.bad = s.rep.bad[:0]
	default:
		_ = s.verify(ctx, fi, true)
		if f.waiting > 0 {
			return
		}
	}
	oi := f.op
	o := &s.ops[oi]
	if s.plant.mergeOnRot && o.kind != opRead && errors.Is(f.err, disklog.ErrBadChecksum) {
		f.err = nil
	}
	if f.err == nil {
		s.keep(ctx, f)
	}
	remote := s.repair(f, o, out)
	if f.err != nil && o.err == nil && !remote {
		o.err = f.err
	}
	if f.err == nil || remote {
		s.deliver(ctx, f, o)
	}
	ctx.Pool.Free(f.data)
	ctx.Pool.Free(f.hdr)
	f.lba = 0
	s.freeFetch = append(s.freeFetch, fi)
	if len(s.freed) > 0 && s.rec == nil {
		s.freeSlots()
	}
	if o.kind == opRead && o.req.Recover {
		s.nextFetch(ctx, oi)
	}
	if remote {
		return
	}
	if o.reads--; o.reads > 0 {
		return
	}
	if o.kind == opRead {
		s.finishRead(ctx, oi, out)
		return
	}
	s.orderWaiting(ctx, o.chunk, out)
}

func (s *Store) rereadHeader(ctx *core.Context, fi int32, blocks uint32) error {
	f := &s.fetches[fi]
	hdr, err := s.fetchAlloc(ctx, f.op, int(blocks)*core.BlockSize)
	if err != nil {
		return err
	}
	ctx.Pool.Free(f.hdr)
	f.hdr, f.hdrLen, f.waiting = hdr, blocks, 1
	s.lout.Actions = append(s.lout.Actions, core.Action{Kind: core.ActDiskRead, IO: fetchIO(fi, 1), LBA: f.header, Buf: hdr, Len: uint64(blocks) * core.BlockSize})
	return nil
}

// reading reports whether a read in flight reads from the chunk slot starting at slot.
func (s *Store) reading(slot core.LBA) bool {
	for i := range s.fetches {
		f := &s.fetches[i]
		if at, ok := s.ix.slotOf(Extent{First: f.first, LBA: f.lba, Header: f.header}); f.lba != 0 && ok && at == slot {
			return true
		}
	}
	return false
}

// readsFrom reports whether a read in flight reads data or a record header from segment seg.
func (s *Store) readsFrom(seg uint32) bool {
	n := core.LBA(s.sb.SegmentBlocks)
	for i := range s.fetches {
		if f := &s.fetches[i]; f.lba != 0 && (uint32(f.lba/n) == seg || uint32(f.header/n) == seg) {
			return true
		}
	}
	return false
}
