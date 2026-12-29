package disklog_test

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const indexOwner = 1

// blockData is the content a write of chunk version gives block: any mapped extent can be
// checked by reading it back.
func blockData(chunk core.ChunkID, version uint64, block uint16) []byte {
	seed := chunk.Hash() ^ version*0x9e3779b97f4a7c15 ^ uint64(block)<<48
	return pattern(seed, core.BlockSize)
}

func chunkOf(idx uint32) core.ChunkID {
	c := testChunk
	c.Index = idx
	return c
}

// chunkWrite builds a write of count blocks from block first of a chunk version, filled
// with blockData.
func (h *harness) chunkWrite(idx uint32, first, count uint16, version uint64) disklog.Item {
	buf := h.alloc(int(count) * core.BlockSize)
	b := h.pool.Bytes(buf)
	chunk := chunkOf(idx)
	for i := range count {
		copy(b[int(i)*core.BlockSize:], blockData(chunk, version, first+i))
	}
	return disklog.Item{Entry: disklog.WriteEntry(1, chunk, version, first, count), Buf: buf}
}

type blockKey struct {
	chunk core.ChunkID
	block uint16
}

type mapping struct {
	lba     core.LBA
	version uint64
	pool    core.PoolID
}

// model is a stand-in for the chunk index: where each live block of each chunk sits.
type model map[blockKey]mapping

// Apply maps a Durable or Replayed record's writes and drops its punched blocks.
func (m model) Apply(ev disklog.Event) {
	for i, e := range ev.Entries {
		switch e.Kind {
		case disklog.EntryWrite:
			base := ev.LBA + core.LBA(ev.HeaderBlocks) + core.LBA(ev.Payloads[i]/core.BlockSize)
			for b := range e.Count {
				m[blockKey{e.Chunk, e.First + b}] = mapping{base + core.LBA(b), e.Version, e.Pool}
			}
		case disklog.EntryPunch:
			for b := range e.Count {
				delete(m, blockKey{e.Chunk, e.First + b})
			}
		}
	}
}

func (m model) keys() []blockKey {
	keys := slices.Collect(maps.Keys(m))
	slices.SortFunc(keys, func(a, b blockKey) int {
		return cmp.Or(bytes.Compare(a.chunk.AppendTo(nil), b.chunk.AppendTo(nil)), cmp.Compare(a.block, b.block))
	})
	return keys
}

func (m model) encode() []byte {
	var b []byte
	for _, k := range m.keys() {
		v := m[k]
		b = k.chunk.AppendTo(b)
		b = binary.LittleEndian.AppendUint16(b, k.block)
		b = binary.LittleEndian.AppendUint64(b, uint64(v.lba))
		b = binary.LittleEndian.AppendUint64(b, v.version)
		b = binary.LittleEndian.AppendUint32(b, uint32(v.pool))
	}
	return b
}

func decodeModel(b []byte) model {
	m := model{}
	for ; len(b) >= core.ChunkIDSize+22; b = b[core.ChunkIDSize+22:] {
		k := blockKey{core.ChunkIDFromBytes([core.ChunkIDSize]byte(b)), binary.LittleEndian.Uint16(b[core.ChunkIDSize:])}
		m[k] = mapping{
			lba:     core.LBA(binary.LittleEndian.Uint64(b[core.ChunkIDSize+2:])),
			version: binary.LittleEndian.Uint64(b[core.ChunkIDSize+10:]),
			pool:    core.PoolID(binary.LittleEndian.Uint32(b[core.ChunkIDSize+18:])),
		}
	}
	return m
}

// Clone copies the model.
func (m model) Clone() model { return maps.Clone(m) }

// readBack checks that every mapped block reads back the data its version wrote.
func (h *harness) readBack(m model) {
	h.t.Helper()
	for _, k := range m.keys() {
		v := m[k]
		if !bytes.Equal(h.read(v.lba, 1), blockData(k.chunk, v.version, k.block)) {
			h.t.Fatalf("chunk %v block %d (version %d) at LBA %d does not read back", k.chunk, k.block, v.version, v.lba)
		}
	}
}

func (h *harness) wantModel(name string, got, want model) {
	h.t.Helper()
	if !maps.Equal(got, want) {
		h.t.Fatalf("%s: index of %d blocks, want %d", name, len(got), len(want))
	}
}

// node stands in for the chunk store that owns a disk log: it applies every durable record
// to its index and checkpoints the index whenever one is due, as a chain of run pieces
// each naming the one before, handing a piece only once the previous one is durable. After
// a failed checkpoint it begins the next once a record has become durable since.
type node struct {
	h          *harness
	live       model
	pieceLimit int
	failed     bool
	failedAt   uint64

	running bool
	body    []byte
	off     int
	prev    *disklog.BlobRef
	ticket  disklog.Ticket
	// pieces is the running checkpoint's durable pieces, and named those of the run the newest
	// durable manifest names, which the node reports dead once a later one replaces it.
	pieces, named []disklog.BlobRef
	log           *disklog.Log

	checkpoints, failedCheckpoints int
	// begun is the snapshot the running checkpoint would write, its run filled in once durable;
	// expect holds it for every finished checkpoint by where its manifest's last piece sits.
	begun  disklog.Manifest
	expect map[disklog.ManifestPos]disklog.Manifest
	// stale plants RocksDB #11148: a checkpoint's run is the index from before the newest
	// durable record, which its replay LSN still counts as in the run.
	stale  bool
	before model
	// mergeAt, when positive, makes the node's mergeAt-th checkpoint carry a merge step of index
	// runOwner, one root piece on merge worker 1's lane, whose run every later checkpoint names.
	mergeAt     int
	mergeTicket disklog.Ticket
	mergeRef    *disklog.BlobRef
	mergeRuns   []disklog.BlobRef
}

func newNode(h *harness, pieceLimit int) *node {
	n := &node{h: h, live: model{}, pieceLimit: pieceLimit, expect: map[disklog.ManifestPos]disklog.Manifest{}}
	h.onEvent = n.onEvent
	return n
}

func (n *node) onEvent(ev disklog.Event) {
	if n.log != n.h.log {
		n.log, n.pieces, n.named = n.h.log, nil, nil
	}
	switch ev.Kind {
	case disklog.Durable:
		if n.stale {
			n.before = n.live.Clone()
		}
		n.live.Apply(ev)
		for i, t := range ev.Tickets {
			if n.running && n.ticket != disklog.NoTicket && t == n.ticket {
				n.prev = &disklog.BlobRef{Segment: ev.Segment, Block: ev.Block, LSN: ev.LSN, Entry: uint16(i)}
				n.pieces = append(n.pieces, *n.prev)
				n.ticket = 0
			}
			if n.running && n.mergeTicket != disklog.NoTicket && t == n.mergeTicket {
				n.mergeRef = &disklog.BlobRef{Segment: ev.Segment, Block: ev.Block, LSN: ev.LSN, Entry: uint16(i)}
				n.mergeTicket = 0
			}
		}
	case disklog.CheckpointDone:
		if n.mergeRef != nil {
			n.mergeRuns, n.mergeRef = []disklog.BlobRef{*n.mergeRef}, nil
		}
		if n.running {
			n.begun.Indexes[0].Runs = []disklog.BlobRef{*n.prev}
			if len(n.begun.Indexes) > 1 {
				n.begun.Indexes[1].Runs = n.mergeRuns
			}
			n.expect[ev.Manifest] = n.begun
		}
		n.retire(n.named)
		n.named, n.pieces = n.pieces, nil
		n.running = false
		n.checkpoints++
	case disklog.CheckpointFailed:
		n.retire(n.pieces)
		n.pieces = nil
		if n.mergeRef != nil {
			n.retire([]disklog.BlobRef{*n.mergeRef})
			n.mergeRef = nil
		}
		n.mergeTicket = 0
		n.running, n.failed, n.failedAt = false, true, n.h.log.DurableLSN()
		n.failedCheckpoints++
	}
}

// retire reports pieces no manifest will name again dead, as an index owner does.
func (n *node) retire(refs []disklog.BlobRef) {
	if len(refs) == 0 || n.h.log == nil {
		return
	}
	if err := n.h.log.PiecesDead(refs); err != nil {
		n.h.t.Fatalf("pieces dead %v: %v", refs, err)
	}
}

// step begins a checkpoint when one is due and hands its next piece once the previous one
// is durable; it reports whether it did anything.
func (n *node) step() bool {
	h := n.h
	if h.log.Err() != nil || n.failed && h.log.DurableLSN() == n.failedAt {
		return false
	}
	if !n.running {
		if !h.log.CheckpointDue() {
			return false
		}
		base := h.log.DurableLSN()
		merging := n.mergeAt > 0 && n.checkpoints+1 == n.mergeAt
		n.begun = disklog.Manifest{BaseLSN: base, NextSeq: disklog.NextSeqOf(h.log), Indexes: []disklog.ManifestIndex{{Owner: indexOwner, ReplayLSN: base}}, Segments: disklog.SegmentUsageOf(h.log)}
		indexes := []disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: base}}
		if merging || len(n.mergeRuns) > 0 {
			n.begun.Indexes = append(n.begun.Indexes, disklog.ManifestIndex{Owner: runOwner, ReplayLSN: base, Runs: n.mergeRuns})
			indexes = append(indexes, disklog.CheckpointIndex{Owner: runOwner, ReplayLSN: base, Runs: n.mergeRuns})
		}
		if err := h.log.BeginCheckpoint(indexes); err != nil {
			h.t.Fatalf("begin checkpoint: %v", err)
		}
		if merging {
			n.mergeStep()
		}
		n.running, n.body, n.off, n.prev, n.ticket = true, n.live.encode(), 0, nil, 0
		if n.stale && n.before != nil {
			n.body = n.before.encode()
		}
	}
	if n.ticket != 0 || n.off > len(n.body) {
		return false
	}
	limit := int(h.log.MaxBlobBytes()) - 1 - disklog.BlobRefSize
	if n.pieceLimit > 0 {
		limit = min(limit, n.pieceLimit)
	}
	chunk := n.body[n.off:min(len(n.body), n.off+limit)]
	piece := []byte{0}
	if n.prev != nil {
		piece[0] = 1
		piece = appendRef(piece, *n.prev)
	}
	piece = append(piece, chunk...)
	buf, err := h.pool.Alloc(len(piece))
	if err != nil {
		return false
	}
	copy(h.pool.Bytes(buf), piece)
	root := n.off+len(chunk) == len(n.body)
	t, err := h.log.CheckpointPiece(&h.ctx, indexOwner, buf, uint64(len(piece)), root, &h.out)
	if err != nil {
		h.pool.Free(buf)
		h.t.Fatalf("checkpoint piece: %v", err)
	}
	h.track(t, disklog.BlobEntry(disklog.BlobRun, indexOwner, uint64(len(piece))))
	n.ticket = t
	n.off += len(chunk)
	h.absorb()
	if root && n.running {
		n.off++
		if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
			h.t.Fatalf("end checkpoint: %v", err)
		}
		h.absorb()
	}
	return true
}

// mergeStep hands a merge step's one piece, a root of 600 bytes, to merge worker 1's lane.
func (n *node) mergeStep() {
	h := n.h
	const size = 600
	buf := h.alloc(size)
	copy(h.pool.Bytes(buf), pattern(size, size))
	t, err := h.log.MergePiece(&h.ctx, 1, runOwner, buf, size, true, &h.out)
	if err != nil {
		h.t.Fatalf("merge piece: %v", err)
	}
	h.track(t, disklog.BlobEntry(disklog.BlobRun, runOwner, size))
	n.mergeTicket = t
	h.absorb()
}

func appendRef(b []byte, r disklog.BlobRef) []byte {
	b = binary.LittleEndian.AppendUint32(b, r.Segment)
	b = binary.LittleEndian.AppendUint32(b, r.Block)
	b = binary.LittleEndian.AppendUint64(b, r.LSN)
	return binary.LittleEndian.AppendUint16(b, r.Entry)
}

func decodeRef(b []byte) disklog.BlobRef {
	return disklog.BlobRef{
		Segment: binary.LittleEndian.Uint32(b),
		Block:   binary.LittleEndian.Uint32(b[4:]),
		LSN:     binary.LittleEndian.Uint64(b[8:]),
		Entry:   binary.LittleEndian.Uint16(b[16:]),
	}
}

// readsOf reports a block of a record the index of res sends reads to: one it maps, one of the header of a record that holds one, or one of h.inUse,
// and whose header lies at from or later.
func (h *harness) readsOf(res *recovered) func(from, at core.LBA) bool {
	of, heads := map[core.LBA]core.LBA{}, map[core.LBA]int{}
	for _, ev := range slices.Concat(h.eventsOf(disklog.Durable), res.replayed) {
		heads[ev.LBA] = int(ev.HeaderBlocks)
		for i, e := range ev.Entries {
			if e.Kind == disklog.EntryWrite {
				for b := range core.LBA(e.Count) {
					of[ev.LBA+core.LBA(ev.HeaderBlocks)+core.LBA(ev.Payloads[i]/core.BlockSize)+b] = ev.LBA
				}
			}
		}
	}
	used := map[core.LBA]bool{}
	inUse := h.inUse
	if h.holds != nil {
		inUse = slices.Concat(inUse, h.holds(res.replayLSN))
	}
	for _, at := range inUse {
		used[at] = true
	}
	for _, v := range res.index {
		used[v.lba] = true
		for b := range heads[of[v.lba]] {
			used[of[v.lba]+core.LBA(b)] = true
		}
	}
	return func(from, at core.LBA) bool {
		return used[at] && (from < at || heads[at] > 0 || bytes.HasPrefix(h.disk.Durable(at), []byte("RSRC")))
	}
}

// recovered is what one recovery delivered.
type recovered struct {
	// raw and opened are what replayed and durable are, by the log's own LSNs and with the first record of each start (harness.view).
	raw       []disklog.Event
	opened    uint64
	err       error
	index     model
	replayLSN uint64
	pieces    int
	replayed  []disklog.Event
	manifest  disklog.ManifestPos
	durable   uint64
	taken     []disklog.TakenDecision
	takenAt   []uint64 // The LSN replayed next, MaxUint64 for none.

	replayedBytes uint64
	trace         []string
	quarantined   []uint32
	slotHeads     []uint32
	erased        int
	headerless    uint64
	doubted       []disklog.Entry
	lost          uint64
	lostRecords   []disklog.LostRecord
	outranked     []disklog.LostRecord
	loaded        disklog.Manifest
	replayReads   uint64
	// expect is what the harness's crash oracle holds at the recovered LSN, or why it holds nothing.
	expect    model
	oracleErr error
	// wrote is each block write the recovery issued, and cut that a crash ended it.
	wrote []string
	cut   bool
	// asked is set where the owner was asked about the log (LostFound).
	asked bool
}

// noteLast keeps res, whose actions h traced, among the last recoveries.
func (h *harness) noteLast(res *recovered) {
	for _, l := range h.trace {
		if strings.HasPrefix(l, "write ") {
			res.wrote = append(res.wrote, l)
		}
	}
	if h.last = append(h.last, res); len(h.last) > 6 {
		h.last = h.last[1:]
	}
}

// said is what each of the last recoveries wrote, replayed and called lost, a line each.
func (h *harness) said() string {
	var b strings.Builder
	for i, res := range h.last {
		fmt.Fprintf(&b, "\nrecovery %d of the last %d: %v", i+1, len(h.last), res)
	}
	return b.String()
}

// sayStarts, deferred by a random run, logs what its last recoveries did if it failed.
func (h *harness) sayStarts() {
	if h.t.Failed() {
		h.t.Log("the run's last recoveries:" + h.said())
	}
}

func (r *recovered) lsns() []uint64 {
	var lsns []uint64
	for _, ev := range r.replayed {
		lsns = append(lsns, ev.LSN)
	}
	return lsns
}

// resetIO forgets everything in flight and starts a fresh pool, as a restarted process does;
// on a scheduler it restarts the node, crashing it first, if it is up, with every write landing.
// A watched log's tickets must all be answered or held when it is dropped, and its rounds in
// flight wait for the next recovery to settle them.
func (h *harness) resetIO() {
	if h.log != nil {
		h.tickets.log = h.log
		if h.oracle != nil {
			h.tickets.mismatch(h.tickets.unheld())
		}
		h.crashed = crashedRounds{rounds: h.noted, submitted: h.tickets.submitted}
		h.noted, h.tickets.submitted = map[uint64]notedRound{}, map[disklog.Ticket]disklog.Entry{}
		clear(h.tickets.unanswered)
		h.tickets.log = nil
	}
	h.calls.ForgetAll()
	h.pending, h.looks = nil, nil
	h.trace = nil
	h.events = nil
	h.completed = map[core.IOID]bool{}
	h.durable = map[core.IOID]bool{}
	h.writeAt = map[core.LBA]core.IOID{}
	h.done = nil
	h.writes, h.fsyncs, h.unlinked, h.maxPending = 0, 0, 0, 0
	h.log, h.rec = nil, nil
	if h.sched == nil {
		if h.poolMem != nil {
			h.pool = &sim.Pool{Pool: core.NewPool([][]byte{h.poolMem}, 0)}
		} else {
			h.pool = sim.NewPool(cmp.Or(h.poolBytes, 64<<20), 0)
		}
		h.ctx.Pool = h.pool
		return
	}
	if h.node.Up() {
		h.sched.Crash(h.node.ID(), func(int, int, core.LBA) bool { return true })
	}
	h.roundOf = map[core.IOID]uint64{}
	h.sched.Restart(h.node.ID())
}

// crashRandom crashes the disk with each sector of an unflushed block write landing with probability
// 1/2 from r; on a scheduler it crashes the node, from the scheduler's source, and writes issued but
// not completed are decided too.
func (h *harness) crashRandom(r *core.Rand) {
	if h.sched == nil {
		h.disk.CrashRandom(r)
		return
	}
	h.sched.CrashRandom(h.node.ID())
}

// recover runs a recovery to its end, loading the index's run from the manifest in open
// mode and applying the records after its replay point, and resumes the log when it
// succeeds. Whatever is in flight is dropped first.
func (h *harness) recover(mode disklog.Mode) *recovered {
	h.t.Helper()
	return h.recoverCrashing(mode, nil)
}

// recoverCrashing is recover where crash, consulted before each of recovery's actions, may
// crash the disk instead; recovery then starts over.
func (h *harness) recoverCrashing(mode disklog.Mode, crash func(core.Action) bool) *recovered {
	h.t.Helper()
	for {
		if res, crashed := h.recoverOnce(mode, crash); !crashed {
			return res
		}
	}
}

func (h *harness) recoverOnce(mode disklog.Mode, crash func(core.Action) bool) (*recovered, bool) {
	h.t.Helper()
	h.resetIO()
	res := &recovered{index: model{}}
	var chain [][]byte
	replay := func() {
		if err := h.rec.Replay(&h.ctx, &h.out); err != nil {
			h.t.Fatalf("replay: %v", err)
		}
		h.absorb()
	}
	saved := h.onEvent
	h.onEvent = func(ev disklog.Event) {
		switch ev.Kind {
		case disklog.ManifestLoaded:
			res.manifest = ev.Manifest
			res.replayReads = h.readBytes
			m, ok := h.rec.Manifest()
			res.loaded = m
			if ok {
				for _, ix := range m.Indexes {
					if ix.Owner != indexOwner {
						continue
					}
					res.replayLSN = ix.ReplayLSN
					if len(ix.Runs) > 0 {
						if err := h.rec.ReadBlob(&h.ctx, ix.Runs[len(ix.Runs)-1], &h.out); err != nil {
							h.t.Fatalf("read run: %v", err)
						}
						h.absorb()
						return
					}
				}
			}
			replay()
		case disklog.BlobRead:
			res.pieces++
			chain = append(chain, ev.Data)
			if ev.Data[0] == 1 {
				if err := h.rec.ReadBlob(&h.ctx, decodeRef(ev.Data[1:]), &h.out); err != nil {
					h.t.Fatalf("read piece: %v", err)
				}
				h.absorb()
				return
			}
			var body []byte
			for i := len(chain) - 1; i >= 0; i-- {
				p := chain[i]
				if p[0] == 1 {
					p = p[1+disklog.BlobRefSize:]
				} else {
					p = p[1:]
				}
				body = append(body, p...)
			}
			res.index = decodeModel(body)
			replay()
		case disklog.Replayed:
			h.takeDecisions(res, ev.LSN)
			res.replayed = append(res.replayed, ev)
			if ev.LSN > res.replayLSN {
				res.index.Apply(ev)
			}
		case disklog.LostFound:
			res.asked = true
			if err := h.refuses(ev.LSN, res.replayLSN); err != nil {
				h.refuseLost, res.err = false, err
				if err := h.rec.Close(&h.ctx); err != nil {
					h.t.Fatalf("refuse the log: %v", err)
				}
				return
			}
			if err := h.rec.PassLost(&h.ctx, res.replayLSN, h.readsOf(res), &h.out); err != nil {
				res.err = err
				if err := h.rec.Close(&h.ctx); err != nil {
					h.t.Fatalf("refuse the log: %v", err)
				}
				return
			}
			h.absorb()
		case disklog.Recovered:
			res.durable, res.opened = ev.LSN, ev.LSN
		case disklog.RecoveryFailed:
			res.err = ev.Err
		}
	}
	rec, err := disklog.Recover(&h.ctx, h.cfg, cmp.Or(h.resized, h.disk.Blocks()), mode, firstIO, &h.out)
	if err != nil {
		h.t.Fatalf("recover: %v", err)
	}
	h.rec = rec
	if h.plant != nil {
		h.plant(rec)
	}
	h.readBytes = 0
	h.timerAt = 0
	h.absorb()
	cut := func() bool {
		for len(h.pending) > 0 || h.reread() {
			i := 0
			if h.ioRand != nil {
				var ready []int
				for j := range h.pending {
					if h.eligible(j) {
						ready = append(ready, j)
					}
				}
				i = ready[h.ioRand.Below(uint64(len(ready)))]
			}
			if crash != nil && crash(h.pending[i].act) {
				return true
			}
			h.step(i)
		}
		return false
	}
	if cut() {
		h.onEvent = saved
		res.cut = true
		h.noteLast(res)
		return nil, true
	}
	h.onEvent = saved
	res.replayReads = h.readBytes - res.replayReads
	if len(h.trace) == 0 || !strings.HasPrefix(h.trace[0], "fsync ") || !strings.HasSuffix(h.trace[0], " settling") {
		h.t.Fatalf("recovery began with %q, want a settling flush", h.trace)
	}
	res.trace = h.trace[1:]
	h.noteLast(res)
	if res.err != nil {
		if h.pool.Live() != 0 {
			h.t.Fatalf("%d buffers live after a failed recovery", h.pool.Live())
		}
		return res, false
	}
	res.replayedBytes = h.rec.ReplayedBytes()
	res.quarantined = h.rec.Quarantined()
	res.slotHeads = h.rec.SlotHeads()
	res.erased, res.headerless = h.rec.Erased(), h.rec.Headerless()
	res.doubted = h.rec.Doubted()
	h.takeDecisions(res, math.MaxUint64)
	res.lost = h.rec.Lost()
	res.lostRecords, res.outranked = h.rec.LostRecords(), h.rec.Outranked()
	if res.opened != h.rec.DurableLSN() {
		h.t.Fatalf("recovered LSN %d, recovery says %d", res.opened, h.rec.DurableLSN())
	}
	if o, ok := h.oracle.(*diskOracle); ok {
		res.expect, res.oracleErr = o.Recovered(res.opened)
		if res.oracleErr != nil {
			h.oracle = sim.NewOracle[disklog.Event](res.opened, res.index.Clone())
		}
	}
	h.settle(res.opened)
	h.log, err = h.rec.Log(&h.ctx)
	if err != nil {
		h.t.Fatalf("resume: %v", err)
	}
	h.rec = nil
	h.viewed(res)
	if !h.unbegun {
		h.log.Begin(&h.ctx, &h.out)
		h.absorb()
	}
	if cut() {
		return nil, true
	}
	if d := h.log.DurableLSN(); d > res.opened {
		h.firsts[d] = true
	}
	h.own = h.pool.Live()
	h.trace = nil
	return res, false
}

// view is lsn as tests count LSNs: without those before it that a start gave its own first record, so that what was written has the LSN it would
// have had without any restart.
func (h *harness) view(lsn uint64) uint64 {
	n := lsn
	if h.byLog {
		return n
	}
	for f := range h.firsts {
		if f < lsn {
			n--
		}
	}
	return n
}

// acked is the newest LSN the log has made durable, by view, but for the first record of a start.
func (h *harness) acked() uint64 {
	d := h.log.DurableLSN()
	for h.firsts[d] && !h.byLog {
		d--
	}
	return h.view(d)
}

// viewed has res name LSNs by view, and leaves the first record of each start out of what it replayed.
func (h *harness) viewed(res *recovered) {
	res.raw = res.replayed
	maps.DeleteFunc(h.firsts, func(l uint64, _ bool) bool { return l > res.opened })
	for _, ev := range res.raw {
		if delete(h.firsts, ev.LSN); len(ev.Entries) == 0 {
			h.firsts[ev.LSN] = true
		}
	}
	if h.byLog {
		return
	}
	res.replayed = nil
	for _, ev := range res.raw {
		if !h.firsts[ev.LSN] {
			ev.LSN = h.view(ev.LSN)
			res.replayed = append(res.replayed, ev)
		}
	}
	for h.firsts[res.durable] && !slices.ContainsFunc(res.lostRecords, func(l disklog.LostRecord) bool { return l.LSN == res.durable }) {
		res.durable--
	}
	res.durable, res.lost, res.headerless = h.view(res.durable), h.view(res.lost), h.view(res.headerless)
	res.lostRecords = slices.Clone(res.lostRecords)
	for i := range res.lostRecords {
		res.lostRecords[i].LSN = h.view(res.lostRecords[i].LSN)
	}
}

// sameUsage reports whether a and b are the same usage rows, but for a segment's newest LSN that a start took for its first record, and for one
// that holds no more than such records.
func (h *harness) sameUsage(a, b []disklog.SegmentUsage) bool {
	rows := map[uint32][2]*disklog.SegmentUsage{}
	for side, l := range [][]disklog.SegmentUsage{a, b} {
		for _, u := range l {
			r := rows[u.Segment]
			r[side] = &u
			rows[u.Segment] = r
		}
	}
	for _, r := range rows {
		x, y := r[0], r[1]
		if x == nil {
			x, y = y, x
		}
		switch {
		case y == nil && (x.Live != 0 || x.Newest != 0 && !h.firsts[x.Newest]):
			return false
		case y != nil && (x.State != y.State || x.Live != y.Live || x.Newest != y.Newest && !h.firsts[x.Newest] && !h.firsts[y.Newest]):
			return false
		}
	}
	return true
}

// refuses is why the owner of a recovery that passed lost records, the first of LSN first, opens no log past them, as chunkstore's Store.passLost.
func (h *harness) refuses(first, replayLSN uint64) error {
	lost := h.rec.LostRecords()
	if h.refuseLost || h.hostsRaft && slices.ContainsFunc(lost, func(l disklog.LostRecord) bool { return l.Entries == nil }) {
		return &disklog.CorruptError{LSN: first}
	}
	unhalted := func(owner uint32) bool {
		return !slices.ContainsFunc(lost, func(l disklog.LostRecord) bool {
			return slices.ContainsFunc(l.Entries, func(e disklog.Entry) bool { return e.IsRaft() && e.Owner == owner })
		})
	}
	if slices.ContainsFunc(h.shards, unhalted) {
		if err := h.rec.Forgets(true); err != nil {
			return err
		}
	}
	if !slices.ContainsFunc(lost, func(l disklog.LostRecord) bool { return l.LSN > replayLSN && !l.OnlyBlobs() }) {
		return h.rec.Forgets(false)
	}
	return nil
}

// reread fires the timer recovery waits on to read a block that failed again, and reports whether it now does.
func (h *harness) reread() bool {
	h.t.Helper()
	for len(h.pending) == 0 && h.timerAt != 0 {
		if h.sched != nil {
			i := slices.IndexFunc(h.sched.Choices(), func(c sim.Choice) bool { return c.Kind == sim.ChooseTimer && c.Node == h.node.ID() })
			if i < 0 {
				h.t.Fatal("recovery waits on a timer the scheduler does not hold")
			}
			h.timerAt = 0
			h.sched.Take(h.sched.Choices()[i])
			continue
		}
		h.ctx.Now, h.timerAt = max(h.ctx.Now, h.timerAt), 0
		h.feed(core.Event{Kind: core.EvTimer, Timer: disklog.TrimTimer})
	}
	return len(h.pending) > 0
}

// reopen recovers in open mode and fails the test unless recovery succeeds.
func (h *harness) reopen() *recovered {
	h.t.Helper()
	res := h.recover(disklog.ModeOpen)
	if res.err != nil {
		h.t.Fatalf("recovery: %v", res.err)
	}
	return res
}

// crashLanding crashes the disk with only the unflushed blocks at the given LBAs landing.
func (h *harness) crashLanding(lbas ...core.LBA) {
	h.disk.Crash(func(_ int, lba core.LBA) bool { return slices.Contains(lbas, lba) })
}

func lsnRange(from, to uint64) []uint64 {
	var l []uint64
	for i := from; i <= to; i++ {
		l = append(l, i)
	}
	return l
}

func (h *harness) takeDecisions(res *recovered, before uint64) {
	for _, t := range h.rec.Taken(before) {
		res.taken, res.takenAt = append(res.taken, t), append(res.takenAt, before)
	}
}
