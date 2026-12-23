package chunkstore

import (
	"cmp"
	"errors"
	"math"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

const (
	// DefaultCleanFree is clean_free, the free segments outside the reserve the cleaner keeps.
	DefaultCleanFree = 16
	cleanIOBit       = 1 << 62
	cleanReadDepth   = 16
	// cleanBatch is the live blocks past which a pass copies what it has read of its victim before it
	// reads more: a victim of a large disk holds nearly as many as its loop's whole pool.
	cleanBatch = 2 * core.BlocksPerChunk
)

// CleaningReserve is the pool blocks, in bytes, a store with settings cfg keeps for the work that
// frees log space (core.BufPool.AllocCleaning). Two checkpoint pieces, one of this loop's trees and one of a shard on
// the round driver, may lie in it anywhere, and leave a run for the oldest cleaner pass's next read, of a record at most.
func CleaningReserve(cfg Config) int {
	return 5 * int(min(cfg.Log.MaxRecordBytes, disklog.MaxSegmentBytes)) &^ (core.BlockSize - 1)
}

// cleanPiece is a run of live blocks of one chunk version that the cleaner copies: from block
// first, read from src on, their checksums at crc in the job's list.
type cleanPiece struct {
	pool    core.PoolID
	chunk   core.ChunkID
	version uint64
	first   uint16
	count   uint16
	src     core.LBA
	crc     int
	buf     core.IOBuf
}

// CleanJob is the checksum work of copying one batch of a victim: the runs of live blocks the owner
// listed and read, each in a pool buffer of its own, and the checksums their record headers hold.
// CleanDue hands it out once its reads complete and InstallClean takes it back; in between the
// store touches none of it, so its Run may go to a worker goroutine off the loop. The daemon runs
// that goroutine; this package starts none.
type CleanJob struct {
	pieces []cleanPiece
	crcs   []uint32
	bad    bool
}

// cleanJob is the owner's side of copying one victim, around the job it hands out for each batch of
// the victim's pieces: listed from copied to issued, batched blocks of them, those before copied done.
type cleanJob struct {
	CleanJob
	segment uint32
	seq     uint64
	records []RecordLive
	next    int
	reads   int
	listed  []cleanPiece
	copied  int
	issued  int
	batched int
	failed  bool
	copies  int
	phase   jobPhase
}

type jobPhase uint8

// A job reads its victim's segment header, then the headers of its live records, listing their
// live pieces, then a batch of the pieces' data; it is then due, until CleanDue hands it out, and
// running until InstallClean takes it back, and the copies go out, before the next batch is read.
const (
	jobHeader jobPhase = iota
	jobRecords
	jobData
	jobDue
	jobRunning
	jobCopies
)

// Run checks every block the job read against the checksum its record header stored, and sorts
// the pieces into the index's key order, so a chunk's blocks go out side by side and its moves
// apply together; a failing block marks the job bad, and nothing of it is copied. It reads only
// the job and the bytes of its buffers in pool.
func (j *CleanJob) Run(pool core.BufPool) {
	for _, p := range j.pieces {
		b := pool.Bytes(p.buf)
		for k := range int(p.count) {
			if core.CRC32C(b[k*core.BlockSize:][:core.BlockSize]) != j.crcs[p.crc+k] {
				j.bad = true
				return
			}
		}
	}
	slices.SortFunc(j.pieces, func(a, b cleanPiece) int {
		ab, bb := a.chunk.Bytes(), b.chunk.Bytes()
		return cmp.Or(cmp.Compare(a.pool, b.pool), cmp.Compare(a.chunk.Hash(), b.chunk.Hash()),
			slices.Compare(ab[:], bb[:]), cmp.Compare(a.first, b.first))
	})
}

// cleanPass cleans its victims one after another.
type cleanPass struct {
	victims []uint32
	cur     int
	freed   int
	// lsnAt, seqAt and wakesAt are the durable LSN, next open sequence and cleaner's wakes when
	// the pass chose its victims, own the wakes its copies caused.
	lsnAt, seqAt, wakesAt, own uint64
	job                        cleanJob
}

type cleanRead struct {
	pass   *cleanPass
	record int
	piece  int
	buf    core.IOBuf
	blocks uint32
	used   bool
}

type cleanSent struct {
	ticket disklog.Ticket
	pass   *cleanPass
	piece  int
}

// CleanStats counts the cleaner's work: passes begun, victims freed or quarantined, runs marked
// for a rewrite, the blocks it copied, and the most passes run at once.
type CleanStats struct {
	Passes      int
	Freed       int
	Quarantined int
	Rewrites    int
	Copied      uint64
	PeakPasses  int
}

// CleanStats is what the store's cleaner has done since the store started.
func (s *Store) CleanStats() CleanStats { return s.cl.stats }

// cleaner is the store's cleaner state machine: its passes, their reads and the copies sent, in
// ticket order from sentHead on, a resolved one's pass nil.
type cleaner struct {
	stats     CleanStats
	passes    []*cleanPass
	reads     []cleanRead
	freeReads []int
	sent      []cleanSent
	sentHead  int
	triedAt   uint64
	triedSeq  uint64
	tried     bool
	// wakes counts the times blocks or run pieces died or a segment was freed, any of which can
	// make a segment a victim, and triedWakes its value the cleaner rests at.
	wakes, triedWakes uint64
	ents              []disklog.Entry
	candidate         []victimScore
	// floorSegs are the segments the last pass found cleanable but for the replay floor.
	floorSegs []uint32
	// victim is the first victim of the last pass begun, at victimAt, 0 for none; refused is why
	// admission last refused a write, at refusedAt, "" for never.
	victim              uint32
	victimAt, refusedAt core.Tick
	refused             string
	// floorName names floorOf, the index FillView last found holding the replay floor, so the
	// facts build its name once per change, not per call.
	floorOf   disklog.CheckpointIndex
	floorName string
	pieces    []disklog.BlobRef
	items     []disklog.Item
	tickets   []disklog.Ticket
	relog     relog
	// retry is the quarantined chunk segments worth reading again: those a repair moved a block
	// out of, and every one quarantined when the store opened, which seeded marks done.
	retry  []uint32
	seeded bool
	// noVictim, when set, sees each time the store fails the items waiting for room for want of
	// a victim, before it fails them, as the test of that invariant does.
	noVictim func()
}

// failStalled fails the items waiting for room with NoSpace.
func (s *Store) failStalled(ctx *core.Context) {
	if s.cl.noVictim != nil {
		s.cl.noVictim()
	}
	s.cl.refused, s.cl.refusedAt, s.retried = RefusedRoom, ctx.Now, false
	s.log.FailStalled(ctx, &s.lout)
}

type victimScore struct {
	segment uint32
	score   float64
}

func (c *Config) cleanFree() int {
	switch {
	case c.CleanFree < 0:
		return 0
	case c.CleanFree == 0:
		return DefaultCleanFree
	}
	return c.CleanFree
}

// roomShort reports whether free segments outside the reserve are short of clean_free or items
// wait for room.
func (s *Store) roomShort() bool {
	return s.log.FreeOutsideReserve() < s.cfg.cleanFree() || s.log.Stalled()
}

// cleanWorkers is how many passes run at once: one, and a second once the free segments
// outside the reserve fall two below clean_free, 14 of the default 16.
func (s *Store) cleanWorkers() int {
	if s.log.FreeOutsideReserve() <= s.cfg.cleanFree()-2 {
		return 2
	}
	return 1
}

// clean starts passes while free segments outside the reserve are short of clean_free, or while
// items wait for room, and drives the running ones, starting more as passes finish. After a pass
// that frees nothing, as after finding no victim, it starts none until the durable LSN moves, a
// lane opens a segment or a block dies. It reports whether the cleaner has a victim: whether a pass
// is still running.
func (s *Store) clean(ctx *core.Context) bool {
	s.relogHeld(ctx, false)
	before := s.cl.stats.Passes
	for s.cleanRound(ctx) {
	}
	if s.plant.newPassOnly {
		return s.cl.stats.Passes > before
	}
	return len(s.cl.passes) > 0
}

// cleanRound starts passes as clean does and drives every running one, reporting whether one
// finished.
func (s *Store) cleanRound(ctx *core.Context) bool {
	for len(s.cl.passes) < s.cleanWorkers() && s.roomShort() {
		if s.cleanerIdle() {
			break
		}
		victims, snapshot := s.pickVictims()
		if snapshot {
			s.log.RequestSnapshot()
		}
		if len(victims) == 0 {
			s.rest()
			s.relogHeld(ctx, true)
			break
		}
		s.cl.tried, s.cl.victim, s.cl.victimAt = false, victims[0], ctx.Now
		s.cl.stats.Passes++
		s.cl.passes = append(s.cl.passes, &cleanPass{victims: victims, lsnAt: s.log.DurableLSN(), seqAt: s.log.NextOpenSeq(), wakesAt: s.cl.wakes})
		s.cl.stats.PeakPasses = max(s.cl.stats.PeakPasses, len(s.cl.passes))
	}
	finished := false
	for i := 0; i < len(s.cl.passes); {
		p := s.cl.passes[i]
		s.advancePass(ctx, p)
		if p.cur == len(p.victims) {
			if p.freed == 0 {
				s.restAt(p.lsnAt, p.seqAt, p.wakesAt+p.own)
			}
			s.cl.passes = slices.Delete(s.cl.passes, i, i+1)
			finished = true
			continue
		}
		i++
	}
	return finished
}

// rest makes the cleaner start no pass until the durable LSN moves, a lane opens a segment, which
// closes the one it filled, blocks or run pieces die, as when a write failed for room maps the
// records of it already durable, or another pass frees a segment, which gives copies room: each can
// make a segment a victim.
func (s *Store) rest() { s.restAt(s.log.DurableLSN(), s.log.NextOpenSeq(), s.cl.wakes) }

// restAt rests the cleaner as of durable LSN lsn, next open sequence seq and wakes: a pass that
// frees nothing rests it as of when it chose its victims, less its own copies' wakes, so that any
// other of those events while it ran keeps it awake.
func (s *Store) restAt(lsn, seq, wakes uint64) {
	s.cl.tried, s.cl.triedAt, s.cl.triedSeq, s.cl.triedWakes = true, lsn, seq, wakes
}

// cleanerIdle reports whether the cleaner starts no pass yet, having found no victim, or freed
// nothing, since the durable LSN last moved, a lane last opened a segment and the last wake.
func (s *Store) cleanerIdle() bool {
	return s.cl.tried && s.cl.triedAt == s.log.DurableLSN() && s.cl.triedSeq == s.log.NextOpenSeq() && s.cl.triedWakes == s.cl.wakes
}

func (s *Store) isVictim(seg uint32) bool {
	for _, p := range s.cl.passes {
		if slices.Contains(p.victims[p.cur:], seg) {
			return true
		}
	}
	return false
}

// pickVictims picks up to VictimsPerPass segments, those with nothing live first, then by
// cost-benefit, (1 − u) × age ÷ (1 + u) with u the live share and age capped at a disk's worth of
// writes, among those whose copy costs less than a segment less the header of the segment it lands
// in, header blocks and the index entries its moves write included, charging live run pieces at
// the records of the whole runs a rewrite writes again and what each of its steps writes beside
// them, a shard on the round driver's runs as it last replied them; a chunk segment's copies must
// also fit the room the cleaner's lane can reach, and it must hold no header of a live slot write.
// A segment holding a piece of a manifest recovery may load waits for the next snapshot, which
// snapshot reports is wanted, and one holding only pieces about to die waits for them.
func (s *Store) pickVictims() (victims []uint32, snapshot bool) {
	room := s.log.CleanerRoom()
	s.cl.candidate, s.cl.floorSegs = s.cl.candidate[:0], s.cl.floorSegs[:0]
	for seg := uint32(1); seg < s.sb.Geometry.SegmentCount; seg++ {
		if u, _ := s.log.Usage(seg); !s.cl.seeded && u.State == disklog.SegmentQuarantined {
			s.cl.retry = append(s.cl.retry, seg)
		}
		switch why, _, score := s.judge(seg, room); why {
		case whyFloor:
			s.cl.floorSegs = append(s.cl.floorSegs, seg)
		case whyManifest:
			snapshot = true
		case whyCandidate:
			s.cl.candidate = append(s.cl.candidate, victimScore{seg, score})
		}
	}
	s.cl.seeded = true
	slices.SortStableFunc(s.cl.candidate, func(a, b victimScore) int { return cmp.Compare(b.score, a.score) })
	for _, c := range s.cl.candidate[:min(len(s.cl.candidate), disklog.VictimsPerPass)] {
		victims = append(victims, c.segment)
	}
	return victims, snapshot
}

// Why the cleaner would not take a segment, as judge and CleanerView report it.
const (
	whyCandidate    = "candidate"
	whyNotCleanable = "not cleanable"
	whyHeld         = "held for a lost record or doubt mark"
	whyVictim       = "victim of a pass"
	whyFloor        = "held by the replay floor"
	whyManifest     = "manifest piece"
	whyPiece        = "live piece"
	whyRoom         = "copies past the cleaner's room"
	whySlot         = "live slot header"
	whyGain         = "net-gain guard"
)

// judge is why pickVictims would or would not take segment seg with room blocks the cleaner's
// lane can reach, what copying or rewriting it costs once that is known, and a candidate's score.
func (s *Store) judge(seg uint32, room uint64) (why string, cost uint64, score float64) {
	geo := s.sb.Geometry
	u, stream := s.log.Usage(seg)
	switch {
	case u.State == disklog.SegmentQuarantined && (stream == disklog.Meta || !slices.Contains(s.cl.retry, seg)):
		return whyNotCleanable, 0, 0
	case !s.log.Cleanable(seg):
		return whyNotCleanable, 0, 0
	case s.isVictim(seg):
		return whyVictim, 0, 0
	case s.replayRemaps(seg) && !s.plant.freePastFloor:
		return whyFloor, 0, 0
	case s.log.HoldsManifestPiece(seg):
		return whyManifest, 0, 0
	}
	if stream == disklog.Meta {
		held, steps, extra := false, 0, uint64(0)
		s.cl.pieces = s.cl.pieces[:0]
		for k := range len(s.shards) + 1 {
			t, _ := s.tree(k)
			var h bool
			s.cl.pieces, h = t.RunsIn(seg, s.cl.pieces)
			n, x := t.RewriteSteps(seg)
			held, steps, extra = held || h, steps+n, max(extra, x)
		}
		if s.raft != nil {
			var h bool
			s.cl.pieces, h, steps, extra = s.raft.RewriteIn(seg, s.cl.pieces, steps, extra)
			held = held || h
		}
		if held || len(s.cl.pieces) == 0 && s.log.HoldsPiece(seg) {
			return whyPiece, 0, 0
		}
		if s.plant.rewriteNoSteps {
			steps = 0
		}
		cost = s.log.RewriteCost(s.cl.pieces, steps, extra)
	} else if cost = s.copyCost(uint64(u.Live)); cost > room {
		return whyRoom, cost, 0
	} else if s.ix.SlotHeld(seg) > 0 {
		return whySlot, cost, 0
	} else {
		cost += moveCost(uint64(u.Live))
	}
	if cost+1 >= uint64(geo.SegmentBlocks) && !s.plant.noGainGuard {
		return whyGain, cost, 0
	}
	share := min(float64(u.Live)/float64(geo.SegmentBlocks-1), 1)
	return whyCandidate, cost, costBenefit(share, s.log.Age(seg))
}

// copyCost is what the cleaner's copies of live blocks cost the log at most: each batch past the
// first may end a record early.
func (s *Store) copyCost(live uint64) uint64 {
	return s.log.CopyCost(live) + (max(live, 1)-1)/cleanBatch*s.log.CopyCost(1)
}

// movedEntryBytes estimates what a moved block costs the index: its extent's key and value with
// a run block's three length varints, written by the flush and again by one merge. It is no
// bound: deeper merges write the entry again, and a copy's edge splits an extent; charging those
// would cap victims below the 92.7% live a disk 95% full cleans.
const movedEntryBytes = 2 * (KeySize + extentSize + 3)

// moveCost estimates the blocks the index entries of live moved blocks take; a segment's live
// count holds a block once per map referring to it, so every map's entry is charged.
func moveCost(live uint64) uint64 {
	return (live*movedEntryBytes + core.BlockSize - 1) / core.BlockSize
}

// costBenefit is a victim's score, free space times age over copy cost, as the original
// log-structured file system scores it: (1 − u) × age ÷ (1 + u) for live share u. A segment with
// nothing live scores +Inf whatever its age, since freeing it costs nothing; age counts only
// ordinary writes, so a metadata segment written while they wait stays at age 0.
func costBenefit(u float64, age uint64) float64 {
	if u == 0 {
		return math.Inf(1)
	}
	return (1 - u) * float64(age) / (1 + u)
}

// startVictim begins the pass's current victim: a metadata segment marks the runs holding live
// pieces in it for a rewrite, mailing a shard on the round driver to mark its own, and asks for a
// snapshot when it holds a manifest's piece, and is freed once nothing it holds is live; a chunk
// segment's live records are listed for copying.
func (s *Store) startVictim(ctx *core.Context, p *cleanPass) bool {
	seg := p.victims[p.cur]
	u, stream := s.log.Usage(seg)
	if stream == disklog.Meta {
		if s.metaVictim != nil {
			s.metaVictim(seg)
		}
		for k := range len(s.shards) + 1 {
			t, _ := s.tree(k)
			s.cl.stats.Rewrites += t.MarkRewrite(seg)
		}
		if s.raft != nil {
			s.cl.stats.Rewrites += s.raft.MarkRewrite(seg)
		}
		if s.free(ctx, seg) == nil {
			s.cl.stats.Freed++
			p.freed++
		}
		p.cur++
		return false
	}
	p.job = cleanJob{CleanJob: CleanJob{crcs: p.job.crcs[:0]}, segment: seg, records: p.job.records[:0], listed: p.job.listed[:0]}
	if s.plant.freeLive && u.Live > 0 {
		_ = s.log.AddLive(seg, -int(u.Live))
		u.Live = 0
	}
	if u.Live == 0 {
		p.job.phase = jobCopies
		return true
	}
	lo := s.sb.LBA(seg, 0)
	p.job.records = s.ix.Records(p.job.records, lo, lo+core.LBA(s.sb.SegmentBlocks))
	return true
}

func (s *Store) advancePass(ctx *core.Context, p *cleanPass) {
	for p.cur < len(p.victims) {
		j := &p.job
		if j.segment != p.victims[p.cur] && !s.startVictim(ctx, p) {
			continue
		}
		switch j.phase {
		case jobHeader:
			if j.seq == 0 && j.reads == 0 && !j.failed && !s.cleanRead(ctx, p, -1, -1, s.sb.LBA(j.segment, 0), 1) {
				return
			}
			if j.reads > 0 {
				return
			}
			j.phase = jobRecords
		case jobRecords:
			for j.next < len(j.records) && j.reads < cleanReadDepth && !j.failed && !j.bad {
				if !s.cleanRead(ctx, p, j.next, -1, j.records[j.next].Header, 1) {
					return
				}
				j.next++
			}
			if j.reads > 0 || j.next < len(j.records) && !j.failed && !j.bad {
				return
			}
			j.phase = jobData
		case jobData:
			short := false
			for j.issued < len(j.listed) && j.reads < cleanReadDepth && j.batched < cleanBatch && !j.failed && !j.bad {
				pc := &j.listed[j.issued]
				if short = !s.cleanRead(ctx, p, -1, j.issued, pc.src, uint32(pc.count)); short {
					break
				}
				j.batched += int(pc.count)
				j.issued++
			}
			// Short of a buffer, the pass copies what it read, which frees its buffers: another pass may wait for them.
			if j.reads > 0 || short && j.issued == j.copied {
				return
			}
			j.pieces = j.listed[j.copied:j.issued]
			if !j.failed && !j.bad {
				j.phase = jobDue
				return
			}
			s.endJob(ctx, p)
		case jobDue, jobRunning:
			return
		case jobCopies:
			if j.copies > 0 {
				return
			}
			if !j.failed && !j.bad && j.issued < len(j.listed) {
				j.copied, j.batched, j.phase = j.issued, 0, jobData
				continue
			}
			if s.readsFrom(j.segment) {
				return
			}
			s.finishVictim(ctx, p)
		}
	}
}

// CleanDue returns a cleaner job whose reads have completed, whose Run may go to a worker off the
// loop, or nil; its pass waits until InstallClean takes it back.
func (s *Store) CleanDue() *CleanJob {
	if s.phase != serving {
		return nil
	}
	for _, p := range s.cl.passes {
		if p.job.phase == jobDue {
			p.job.phase = jobRunning
			return &p.job.CleanJob
		}
	}
	return nil
}

// CleanWaiting is the cleaner passes whose job is due or out with a worker: one that stays
// waiting is a cleaner that has stopped.
func (s *Store) CleanWaiting() int {
	n := 0
	for _, p := range s.cl.passes {
		if p.job.phase == jobDue || p.job.phase == jobRunning {
			n++
		}
	}
	return n
}

// InstallClean takes back a job CleanDue returned, once its Run has finished, and sends its copies
// to the log, or quarantines its victim if Run found a damaged block. A job whose pass the store
// dropped since, as a rebuild of its index or a stop does, only frees its buffers.
func (s *Store) InstallClean(ctx *core.Context, j *CleanJob, out *Output) {
	var p *cleanPass
	for _, q := range s.cl.passes {
		if &q.job.CleanJob == j && q.job.phase == jobRunning && s.phase == serving {
			p = q
		}
	}
	if p == nil {
		freePieces(ctx, j.pieces)
		return
	}
	s.endJob(ctx, p)
	s.pump(ctx, out)
}

// endJob ends the reading and checking of a batch of the current victim: a bad victim is quarantined,
// and a sound batch's copies go to the log.
func (s *Store) endJob(ctx *core.Context, p *cleanPass) {
	j := &p.job
	if u, _ := s.log.Usage(j.segment); j.bad && u.State != disklog.SegmentQuarantined {
		if err := s.log.Quarantine(j.segment); err != nil {
			panic("chunkstore: a victim the cleaner read is not used: " + err.Error())
		}
		s.cl.stats.Quarantined++
	}
	if !j.failed && !j.bad {
		s.sendCopies(ctx, p)
	}
	j.phase = jobCopies
}

// cleanRead issues a read of blocks blocks at lba, for record r's header or piece pc's data, or
// the victim's segment header with neither; it reports false when the pool has no buffer for it
// yet, and the pass tries again on a later call. The oldest pass may take the cleaning reserve.
func (s *Store) cleanRead(ctx *core.Context, p *cleanPass, r, pc int, lba core.LBA, blocks uint32) bool {
	var buf core.IOBuf
	if pc >= 0 && p.job.listed[pc].buf != core.NoBuf {
		buf = p.job.listed[pc].buf
	} else {
		alloc := ctx.Pool.Alloc
		if len(s.cl.passes) > 0 && p == s.cl.passes[0] {
			alloc = ctx.Pool.AllocCleaning
		}
		var err error
		if buf, err = alloc(int(blocks) * core.BlockSize); err != nil {
			return false
		}
		if pc >= 0 {
			p.job.listed[pc].buf = buf
		}
	}
	var i int
	if k := len(s.cl.freeReads); k > 0 {
		i = s.cl.freeReads[k-1]
		s.cl.freeReads = s.cl.freeReads[:k-1]
	} else {
		s.cl.reads = append(s.cl.reads, cleanRead{})
		i = len(s.cl.reads) - 1
	}
	s.cl.reads[i] = cleanRead{pass: p, record: r, piece: pc, buf: buf, blocks: blocks, used: true}
	p.job.reads++
	s.lout.Actions = append(s.lout.Actions, core.Action{Kind: core.ActDiskRead, IO: core.IOID(cleanIOBit | uint64(i)), LBA: lba, Buf: buf, Len: uint64(blocks) * core.BlockSize})
	return true
}

func (s *Store) cleanReadsOut() int { return len(s.cl.reads) - len(s.cl.freeReads) + s.cl.relog.reads }

// cleanReadDone takes a completed read: the victim's segment header gives its records' open
// sequence, a record header lists the record's live pieces, and a piece's data waits for Run.
func (s *Store) cleanReadDone(ctx *core.Context, i int, derr core.DiskError) {
	if i&relogIOBit != 0 {
		s.relogReadDone(ctx, derr)
		return
	}
	rd := s.cl.reads[i]
	s.cl.reads[i] = cleanRead{}
	s.cl.freeReads = append(s.cl.freeReads, i)
	j := &rd.pass.job
	j.reads--
	if derr != core.DiskOK {
		s.ioErrs.add(ctx.Now)
	}
	if derr != core.DiskOK || s.phase != serving {
		j.failed = true
	}
	if rd.piece >= 0 {
		return
	}
	defer ctx.Pool.Free(rd.buf)
	if j.failed {
		return
	}
	img := ctx.Pool.Bytes(rd.buf)[:rd.blocks*core.BlockSize]
	if rd.record < 0 {
		h, err := disklog.DecodeSegmentHeader(img)
		if err != nil || h.LogID != s.sb.LogID || h.Index != j.segment {
			j.failed = true
			return
		}
		j.seq = h.Seq
		return
	}
	header := j.records[rd.record].Header
	offset := uint32(uint64(header) % uint64(s.sb.SegmentBlocks))
	if _, hb, err := disklog.BlockCRC(img, s.sb.LogID, offset, 0); errors.Is(err, disklog.ErrTruncated) && hb > rd.blocks {
		if !s.cleanRead(ctx, rd.pass, rd.record, -1, header, hb) {
			j.failed = true
		}
		return
	}
	h, err := disklog.DecodeHeader(img, disklog.Place{LogID: s.sb.LogID, Seq: j.seq, Offset: offset}, s.sb.SegmentBlocks-offset, s.cl.ents[:0])
	if err != nil {
		j.bad = true
		return
	}
	s.cl.ents = h.Entries[:0]
	s.listPieces(j, header, &h)
}

// listPieces adds the runs of blocks of each write or copy in the record that a map still stores
// there, as pieces of at most one copy item each.
func (s *Store) listPieces(j *cleanJob, header core.LBA, h *disklog.RecordHeader) {
	maxCopy := s.log.MaxCopyBlocks()
	for i := range h.Entries {
		e := &h.Entries[i]
		if !e.HasBlocks() {
			continue
		}
		off := disklog.PayloadOffset(h.Entries, i) / core.BlockSize
		lba := header + core.LBA(h.Layout.HeaderBlocks) + core.LBA(off)
		var live [core.BlocksPerChunk / 64]uint64
		s.ix.LiveBlocks(e.Pool, e.Chunk, e.First, e.Count, lba, &live)
		for b := 0; b < int(e.Count); {
			if live[b/64]&(1<<(b%64)) == 0 {
				b++
				continue
			}
			n := 1
			for b+n < int(e.Count) && n < int(maxCopy) && live[(b+n)/64]&(1<<((b+n)%64)) != 0 {
				n++
			}
			j.listed = append(j.listed, cleanPiece{pool: e.Pool, chunk: e.Chunk, version: e.Version, first: e.First + uint16(b), count: uint16(n), src: lba + core.LBA(b), crc: len(j.crcs)})
			for k := range n {
				j.crcs = append(j.crcs, h.DataCRC(int(off)+b+k))
			}
			b += n
		}
	}
}

func freePieces(ctx *core.Context, pieces []cleanPiece) {
	for k := range pieces {
		if pieces[k].buf != core.NoBuf {
			ctx.Pool.Free(pieces[k].buf)
			pieces[k].buf = core.NoBuf
		}
	}
}

// sendCopies hands the log the batch's pieces, in key order, as copy items of the cleaner's lane.
func (s *Store) sendCopies(ctx *core.Context, p *cleanPass) {
	j := &p.job
	s.cl.items = s.cl.items[:0]
	for _, pc := range j.pieces {
		s.cl.items = append(s.cl.items, disklog.Item{Entry: disklog.CopyEntry(pc.pool, pc.chunk, pc.version, pc.first, pc.count, pc.src), Buf: pc.buf, CRCs: j.crcs[pc.crc:][:pc.count]})
	}
	var err error
	s.cl.tickets, err = s.log.Copy(ctx, s.cl.items, s.cl.tickets[:0], &s.lout)
	for k, t := range s.cl.tickets {
		pc := &j.pieces[k]
		pc.buf = core.NoBuf
		j.copies++
		s.cl.stats.Copied += uint64(pc.count)
		s.cl.sent = append(s.cl.sent, cleanSent{ticket: t, pass: p, piece: k})
	}
	if err != nil {
		j.failed = true
		freePieces(ctx, j.pieces)
	}
}

// copyResolved takes a copy item the log resolved: durable, it applies as replay would, wherever a
// map still stores the copied blocks at their source; failed, it leaves its victim used.
func (s *Store) copyResolved(t disklog.Ticket, ev *disklog.Event, i int) bool {
	if s.relogResolved(t, ev, i) || s.repairResolved(t, ev, i) {
		return true
	}
	live := s.cl.sent[s.cl.sentHead:]
	k, ok := slices.BinarySearchFunc(live, t, func(c cleanSent, t disklog.Ticket) int { return cmp.Compare(c.ticket, t) })
	if !ok || live[k].pass == nil {
		return false
	}
	c := live[k]
	live[k].pass = nil
	for s.cl.sentHead < len(s.cl.sent) && s.cl.sent[s.cl.sentHead].pass == nil {
		s.cl.sentHead++
	}
	if s.cl.sentHead > len(s.cl.sent)/2 {
		s.cl.sent = s.cl.sent[:copy(s.cl.sent, s.cl.sent[s.cl.sentHead:])]
		s.cl.sentHead = 0
	}
	j := &c.pass.job
	j.copies--
	if ev.Kind != disklog.Durable {
		j.failed = true
		return true
	}
	s.entry[0], s.payload[0] = ev.Entries[i], ev.Payloads[i]
	if e := &s.entry[0]; s.plant.moveOverWrites {
		*e = disklog.WriteEntry(e.Pool, e.Chunk, e.Version, e.First, e.Count)
	}
	s.apply = disklog.Event{Kind: disklog.Durable, LSN: ev.LSN, LBA: ev.LBA, HeaderBlocks: ev.HeaderBlocks, Entries: s.entry[:], Payloads: s.payload[:]}
	if err := s.ix.Apply(&s.apply); err != nil {
		panic("chunkstore: the index refused the cleaner's copy: " + err.Error())
	}
	wakes := s.cl.wakes
	s.reportLive()
	c.pass.own += s.cl.wakes - wakes
	return true
}

// finishVictim frees the current victim once every copy applied and nothing it holds is live,
// and moves the pass on; a victim it cannot free yet stays used and may be chosen again.
func (s *Store) finishVictim(ctx *core.Context, p *cleanPass) {
	j := &p.job
	freePieces(ctx, j.listed)
	s.cl.retry = slices.DeleteFunc(s.cl.retry, func(seg uint32) bool { return seg == j.segment })
	if !j.failed && !j.bad && s.free(ctx, j.segment) == nil {
		s.cl.stats.Freed++
		p.freed++
	}
	p.cur++
	j.segment = 0
}

// resetCleaner drops every pass and frees the blocks it read, as when the store's log stops; their
// reads have completed. A job out with a worker keeps its buffers until InstallClean frees them.
func (s *Store) resetCleaner(ctx *core.Context) {
	for _, p := range s.cl.passes {
		if p.job.phase != jobRunning {
			freePieces(ctx, p.job.listed)
		}
	}
	s.cl.passes, s.cl.sent, s.cl.sentHead, s.cl.tried = nil, s.cl.sent[:0], 0, false
	s.cl.relog.slot, s.cl.relog.lsn, s.cl.relog.sent, s.cl.relog.next, s.cl.relog.bytes, s.cl.relog.unreadable, s.cl.relog.fails = 0, 0, false, 0, 0, 0, 0
}

// Room is the live blocks the store's log holds outside its reserve while its cleaner can still
// free a segment, its disk's size less what its node reports as the log's reserve; 0 while it
// recovers.
func (s *Store) Room() uint64 {
	if s.log == nil {
		return 0
	}
	room, _ := disklog.Room(s.cfg.Log, s.log.Superblock().Geometry, movedEntryBytes)
	return room
}

// Fill is the disk's live blocks, each segment holding the header of a live slot write counted at
// its whole size beside the slot blocks it holds: no cleaner frees it, so the rest of it is no room.
// The slot lane's open segment counts so too, which keeps the fill a function of the disk alone.
func (s *Store) Fill() uint64 {
	n, whole := s.log.LiveBlocks(), uint64(s.sb.SegmentBlocks)
	for seg, held := range s.ix.slotHeld {
		u, _ := s.log.Usage(uint32(seg))
		if own := uint64(u.Live) - min(uint64(held), uint64(u.Live)); held > 0 && u.State == disklog.SegmentUsed && own < whole {
			n += whole - own
		}
	}
	return n
}
