package disklog_test

import (
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

const (
	testLogID = 0x0123456789abcdef
	gib       = 1 << 30
	firstIO   = 100
)

type pendingIO struct {
	act    core.Action
	linked bool
	link   core.IOID
}

// harness drives a Log, or a Recovery, against a simulated disk: it executes their actions
// when told to, feeds back the completions, and records the action trace and every event.
type harness struct {
	// firsts is the LSNs starts gave their own first records, which the LSNs tests name leave out but with byLog, for one that keys on the log's.
	firsts map[uint64]bool
	// unbegun ends each start before its first record, as a power cut there does.
	unbegun bool
	byLog   bool
	t       testing.TB
	pool    *sim.Pool
	ctx     core.Context
	geo     disklog.Geometry
	cfg     disklog.Config
	logID   uint64
	log     *disklog.Log
	rec     *disklog.Recovery
	out     disklog.Output
	disk    *sim.Disk
	pending []pendingIO
	trace   []string
	// last holds what the last few recoveries did, for a run that fails.
	last    []*recovered
	events  []disklog.Event
	failIO  map[core.IOID]core.DiskError
	own     int
	onEvent func(disklog.Event)
	onWrite func(core.Action)
	// failWhen, when set, chooses the result of each action instead of executing it.
	failWhen func(core.Action) core.DiskError
	// looks is the second looks in flight of a log that is open: run completes them last, and lookNow while something waits for one.
	looks []pendingIO
	// wrong is blocks the drive reads as other bytes, with no error, until it writes them.
	wrong map[core.LBA][]byte
	// unwinds has a log that stops at its second look unwind the test to where it recovers a *disklog.MisreadError.
	unwinds bool
	// ioRand, when set, makes recovery complete its actions in random order.
	ioRand     *core.Rand
	readBytes  uint64
	maxPending int
	// raw sets ctx.Raw from ctx.Now at every completion.
	raw func(now core.Tick) core.Tick

	completed map[core.IOID]bool
	done      []core.IOID
	durable   map[core.IOID]bool
	writeAt   map[core.LBA]core.IOID
	writes    int
	fsyncs    int
	unlinked  int

	// sched, when set, executes the actions on node's loop instead, each when step chooses it.
	sched   *sim.Scheduler
	node    *sim.Node
	loop    core.NodeID
	inPass  bool
	passOut []core.Action
	roundOf map[core.IOID]uint64
	// ignoreErrors hands the log every completion as a success, as a log without its error path would see it.
	ignoreErrors bool
	// victim stands for a cleaner with a victim, so stalled items wait; otherwise the harness
	// reports no victim and they fail with NoSpace.
	victim bool
	// plant, when set, plants a bug in every recovery the harness starts.
	plant func(*disklog.Recovery)
	// poolBytes, when set, sizes the pool of every recovery the harness starts.
	poolBytes int
	// poolMem, when set, is the memory of the pool of every recovery the harness starts, in place of new memory for each.
	poolMem []byte
	// resized, when set, is the size in blocks recovery is told the disk has, as of a device resized since its format.
	resized uint64
	// oracle, when set, is handed every round the log writes and every LSN it reports durable.
	oracle oracleFeed
	// opened is each segment's open sequence, from the write that opened it.
	opened map[uint32]uint64
	// tickets is the items submitted through the harness.
	tickets *ticketBook
	// calls is the same items for the liveness check, allAnswered, at a run's end.
	calls sim.Calls
	// noted is each round in flight that the oracle was handed, by LSN.
	noted map[uint64]notedRound
	// crashed is what was in flight when the last log was dropped, until a recovery settles it.
	crashed crashedRounds
	// trims is every TRIM the log issued, trimAt the time it issued each, and timerAt the time its
	// TRIM timer was last armed for.
	trims   []core.Action
	trimAt  []core.Tick
	timerAt core.Tick
	// refuseLost has the next recovery's owner refuse a log past a lost record.
	refuseLost bool
	// inUse is headers the owner's index sends reads to, beside those of the blocks it maps.
	inUse []core.LBA
	// holds, unless nil, is more of them: those of an index that holds what the log wrote up to LSN after.
	holds func(after uint64) []core.LBA
	// hostsRaft has the owner of every recovery refuse a log past a record lost with its header, as a store hosting Raft shards does.
	hostsRaft bool
	// shards are the Raft shards it hosts beside those a lost record names: it opens past no block that may have held a round of one none halts.
	shards    []uint32
	holdTrims bool
}

func newHarness(t testing.TB, diskBytes uint64, poolBytes int, cfg disklog.Config) *harness {
	t.Helper()
	h := blankHarness(t, diskBytes, poolBytes, cfg)
	var err error
	h.log, err = disklog.Format(&h.ctx, h.cfg, disklog.Superblock{LogID: testLogID, Geometry: h.geo}, h.formatIO(), &h.out)
	if err != nil {
		t.Fatal(err)
	}
	h.own = h.pool.Live()
	h.absorb()
	return h
}

// tearing is the harness's disk settings: a random crash lands any sectors of a block write.
func tearing() sim.DiskSettings {
	s := sim.DefaultDiskSettings()
	s.TearSectors = true
	return s
}

// schedHarness is newHarness on a node of a scheduler made from seed, whose disk fails the
// actions failIO names.
func schedHarness(t testing.TB, seed, diskBytes uint64, poolBytes int, cfg disklog.Config) *harness {
	t.Helper()
	h := blankHarness(t, diskBytes, poolBytes, cfg)
	set := sim.DefaultSettings()
	set.PoolBytes = poolBytes
	h.sched = sim.New(seed, set)
	h.node = h.sched.AddNode(sim.DefaultClock, []sim.DiskSpec{{Blocks: diskBytes / core.BlockSize, Settings: tearing()}}, func(n *sim.Node) {
		h.loop = n.Start(logMachine{h}, n.Disk(0))
		h.pool = n.Pool()
		h.ctx = n.Context()
	})
	h.disk = h.node.Disk(0)
	h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool { return h.failIO[op.IO] != core.DiskOK }})
	h.roundOf = map[core.IOID]uint64{}
	var err error
	h.log, err = disklog.Format(&h.ctx, h.cfg, disklog.Superblock{LogID: testLogID, Geometry: h.geo}, h.formatIO(), &h.out)
	if err != nil {
		t.Fatal(err)
	}
	h.own = h.pool.Live()
	h.absorb()
	return h
}

// logMachine runs the harness's Log or Recovery as a scheduler's machine.
type logMachine struct{ h *harness }

func (m logMachine) OnEvent(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action {
	h := m.h
	h.ctx = *ctx
	h.inPass, h.passOut = true, out
	if ev.Kind == core.EvTimer {
		if h.rec != nil {
			h.rec.OnEvent(ctx, ev, &h.out)
		} else {
			h.log.OnEvent(ctx, ev, &h.out)
		}
		h.absorb()
		h.inPass = false
		return h.passOut
	}
	i := slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.IO == ev.IO })
	if ev.Kind != core.EvDiskDone || i < 0 {
		h.t.Fatalf("event %+v for no pending action", *ev)
	}
	h.finish(i, *ev)
	h.inPass = false
	return h.passOut
}

func (m logMachine) Round(a *core.Action) uint64 { return m.h.roundOf[a.IO] }

// blankHarness is a harness over an all-zero disk with no log on it.
func blankHarness(t testing.TB, diskBytes uint64, poolBytes int, cfg disklog.Config) *harness {
	t.Helper()
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Check = true
	h := &harness{
		t:         t,
		pool:      sim.NewPool(poolBytes, 0),
		geo:       geo,
		cfg:       cfg,
		logID:     testLogID,
		disk:      sim.NewDiskWith(diskBytes/core.BlockSize, tearing()),
		failIO:    map[core.IOID]core.DiskError{},
		completed: map[core.IOID]bool{},
		durable:   map[core.IOID]bool{},
		writeAt:   map[core.LBA]core.IOID{},
		opened:    map[uint32]uint64{},
		noted:     map[uint64]notedRound{},
		firsts:    map[uint64]bool{},
	}
	h.tickets = &ticketBook{t: t, submitted: map[disklog.Ticket]disklog.Entry{}, unanswered: map[disklog.Ticket]bool{}}
	h.raw = func(now core.Tick) core.Tick { return now*1226/1000 + 7 }
	h.ctx = core.Context{Now: 1000, Raw: h.raw(1000), Pool: h.pool}
	return h
}

// formatIO is the first IO of a Format whose superblock zeros, trims and their flush end just
// below firstIO, so the log's IO IDs after format are the same with TRIM on or off. It wraps below
// zero.
func (h *harness) formatIO() core.IOID {
	if h.cfg.NoTrim {
		return firstIO
	}
	trims := h.formatTrims()
	if trims == 0 {
		return firstIO - 4
	}
	return firstIO - core.IOID(trims) - 5
}

// formatTrims is how many segments a Format of the harness's disk trims.
func (h *harness) formatTrims() uint32 { return h.geo.SegmentCount - disklog.FirstTrimmed(h.geo) }

// clearStart writes zeros over the disk's first 64 MiB, as an operator who gives a used disk to a node does.
func (h *harness) clearStart() {
	h.disk.ClearStart(disklog.StartBytes / core.BlockSize)
}

func testConfig(maxRecordBlocks uint64) disklog.Config {
	cfg := disklog.DefaultConfig()
	cfg.NoReserve = true
	if maxRecordBlocks > 0 {
		cfg.MaxRecordBytes = maxRecordBlocks * core.BlockSize
	}
	return cfg
}

// older is cfg for a disk of a release before #595, whose starts wrote no first record of their own.
func older(cfg disklog.Config) disklog.Config {
	cfg.Plants.LSNsGivenAgain = true
	return cfg
}

// formatted is a harness whose format writes have completed and been dropped from the trace.
func formatted(t testing.TB, diskBytes uint64, cfg disklog.Config) *harness {
	t.Helper()
	h := newHarness(t, diskBytes, 64<<20, cfg)
	h.run()
	h.trace, h.trims, h.trimAt = nil, nil, nil
	return h
}

// noteOwn counts among firsts an empty record, which a log writes as a start's own: a second one goes out once a segment is free to name the manifest.
func (h *harness) noteOwn(a core.Action) {
	if h.log == nil || h.rec != nil || isSlotWrite(a) || len(a.Vec) == 0 {
		return
	}
	var b []byte
	for _, v := range a.Vec {
		b = append(b, h.pool.Bytes(v.Buf)[:v.Len]...)
	}
	if uint64(a.LBA)%uint64(h.geo.SegmentBlocks) == 0 {
		b = b[core.BlockSize:]
	}
	if len(b) > entriesByte+4 && string(b[:4]) == "RSRC" && binary.LittleEndian.Uint32(b[entriesByte:]) == 0 {
		h.firsts[binary.LittleEndian.Uint64(b[lsnByte:])] = true
	}
}

func (h *harness) absorb() {
	if !h.victim && h.rec == nil && h.log != nil && h.log.Stalled() {
		h.log.FailStalled(&h.ctx, &h.out)
	}
	if h.sched != nil {
		h.noteRounds()
	}
	for i, a := range h.out.Actions {
		switch a.Kind {
		case core.ActDiskRead:
			if h.sched == nil && h.rec == nil && h.log.IsOpen() {
				h.looks = append(h.looks, pendingIO{act: a})
				continue
			}
			h.pending = append(h.pending, pendingIO{act: a})
			h.trace = append(h.trace, fmt.Sprintf("read %d+%d io%d", a.LBA, a.Len/core.BlockSize, a.IO))
			h.readBytes += a.Len
			h.maxPending = max(h.maxPending, len(h.pending))
		case core.ActDiskWrite:
			p := pendingIO{act: a}
			p.act.Vec = slices.Clone(a.Vec)
			h.pending = append(h.pending, p)
			blocks := a.Len / core.BlockSize
			h.trace = append(h.trace, fmt.Sprintf("write %d+%d io%d", a.LBA, blocks, a.IO))
			h.writeAt[a.LBA] = a.IO
			h.writes++
			if h.onWrite != nil {
				h.onWrite(a)
			}
			h.noteOpen(a)
			h.noteOwn(a)
			if h.oracle != nil && h.log != nil && h.rec == nil {
				h.noteRound(a)
			}
		case core.ActDiskTrim:
			h.pending = append(h.pending, pendingIO{act: a})
			h.trace = append(h.trace, fmt.Sprintf("trim %d+%d io%d", a.LBA, a.Len/core.BlockSize, a.IO))
			h.trims = append(h.trims, a)
			h.trimAt = append(h.trimAt, h.ctx.Now)
		case core.ActSetTimer:
			h.timerAt = a.At
		case core.ActDiskFsync:
			p := pendingIO{act: a}
			switch {
			case a.IO == firstIO-1 && !a.Linked:
				// Format's flush behind its trims, which the counts of rounds' flushes leave out.
			case a.Linked:
				if i == 0 || h.out.Actions[i-1].Kind != core.ActDiskWrite {
					h.t.Fatalf("linked flush io%d does not follow a write", a.IO)
				}
				p.linked, p.link = true, h.out.Actions[i-1].IO
				h.fsyncs++
			default:
				h.unlinked++
				h.fsyncs++
			}
			h.pending = append(h.pending, p)
			line := fmt.Sprintf("fsync io%d", a.IO)
			if a.Settle {
				line += " settling"
			}
			h.trace = append(h.trace, line)
		default:
			h.t.Fatalf("unexpected action %+v", a)
		}
	}
	if h.sched != nil {
		h.handOver()
	}
	if h.rec == nil {
		h.tickets.log = h.log
		if h.log != nil {
			if err := disklog.CheckMetaLive(h.log); err != nil {
				h.t.Fatal(err)
			}
		}
	}
	from := len(h.events)
	for _, ev := range h.out.Events {
		ev.Entries = slices.Clone(ev.Entries)
		ev.Tickets = slices.Clone(ev.Tickets)
		ev.Payloads = slices.Clone(ev.Payloads)
		ev.Data = slices.Clone(ev.Data)
		h.events = append(h.events, ev)
		h.tickets.answer(ev, h.oracle != nil)
		switch ev.Kind {
		case disklog.Durable, disklog.InDoubt, disklog.Failed:
			for _, t := range ev.Tickets {
				h.calls.Answer(uint64(t))
			}
		}
		if h.oracle != nil && ev.Kind == disklog.Durable {
			n := h.noted[ev.LSN]
			delete(h.noted, ev.LSN)
			h.tickets.mismatch(checkTickets(ev.LSN, n.entries, ev.Tickets, h.tickets.submitted))
			if err := h.oracle.Acked(ev.LSN); err != nil {
				h.t.Fatalf("oracle: %v", err)
			}
		}
		if h.sched != nil && ev.Kind == disklog.Durable {
			h.node.Output(h.loop, trace.Record{Name: trace.OutDurable, Fields: [trace.MaxFields]uint64{ev.LSN, ev.LSN}})
		}
	}
	h.out.Reset()
	to := len(h.events)
	if h.onEvent != nil {
		for i := from; i < to; i++ {
			h.onEvent(h.events[i])
		}
	}
}

// noteRounds numbers the log's round writes and flushes by their record's LSN: the record writes
// a call emits start its newest rounds, a chunk slot's write goes just before its round's record
// write, and a round's flush takes the IO after its record write's.
func (h *harness) noteRounds() {
	if h.rec != nil || h.log == nil {
		return
	}
	writes := 0
	for _, a := range h.out.Actions {
		if a.Kind == core.ActDiskWrite && !isSlotWrite(a) && !disklog.ZeroesASegment(h.log, a.IO) {
			writes++
		}
	}
	if writes > h.log.InFlight() {
		return
	}
	next := h.log.DurableLSN() + uint64(h.log.InFlight()-writes) + 1
	for _, a := range h.out.Actions {
		switch a.Kind {
		case core.ActDiskWrite:
			if disklog.ZeroesASegment(h.log, a.IO) {
				continue
			}
			h.roundOf[a.IO] = next
			if !isSlotWrite(a) {
				next++
			}
		case core.ActDiskFsync:
			h.roundOf[a.IO] = h.roundOf[a.IO-1]
		}
	}
}

// handOver gives the scheduler the actions absorbed: as the current pass's when an event is
// being handled, otherwise as a pass of their own.
func (h *harness) handOver() {
	if len(h.out.Actions) == 0 {
		return
	}
	if h.inPass {
		for _, a := range h.out.Actions {
			a.Vec = slices.Clone(a.Vec)
			h.passOut = append(h.passOut, a)
		}
		return
	}
	acts := slices.Clone(h.out.Actions)
	h.node.Call(h.loop, func(_ *core.Context, out []core.Action) []core.Action { return append(out, acts...) })
}

func (h *harness) eligible(i int) bool {
	p := h.pending[i]
	return !p.linked || h.completed[p.link]
}

// step executes pending action i and feeds its completion to the log.
func (h *harness) step(i int) {
	h.t.Helper()
	if !h.eligible(i) {
		h.t.Fatalf("action %+v runs before its linked write", h.pending[i].act)
	}
	p := h.pending[i]
	if h.sched != nil {
		h.take(p.act.IO)
		return
	}
	ev := core.Event{Kind: core.EvDiskDone, IO: p.act.IO, Err: h.failIO[p.act.IO]}
	if h.failWhen != nil && ev.Err == core.DiskOK {
		ev.Err = h.failWhen(p.act)
	}
	if ev.Err == core.DiskOK {
		ev = h.disk.Execute(h.pool, &p.act)
		h.misread(&p.act)
	}
	h.finish(i, ev)
}

func (h *harness) misread(a *core.Action) {
	for at, b := range h.wrong {
		switch {
		case at < a.LBA || at >= a.LBA+core.LBA(a.Len/core.BlockSize):
		case a.Kind == core.ActDiskWrite:
			delete(h.wrong, at)
		case a.Kind == core.ActDiskRead:
			copy(h.pool.Bytes(a.Buf)[(at-a.LBA)*core.BlockSize:], b)
		}
	}
}

func (h *harness) take(io core.IOID) {
	h.t.Helper()
	for _, c := range h.sched.Choices() {
		if c.Kind == sim.ChooseDisk && c.Node == h.node.ID() && c.Action.IO == io {
			h.sched.Take(c)
			return
		}
	}
	h.t.Fatalf("io%d is not among the scheduler's choices", io)
}

// finish records pending action i's completion ev and feeds it to the log.
func (h *harness) finish(i int, ev core.Event) {
	p := h.pending[i]
	h.pending = slices.Delete(h.pending, i, i+1)
	switch p.act.Kind {
	case core.ActDiskWrite:
		h.completed[p.act.IO] = true
		h.done = append(h.done, p.act.IO)
	case core.ActDiskFsync:
		if ev.Err == core.DiskOK {
			for _, io := range h.done {
				h.durable[io] = true
			}
		}
	}
	h.feed(ev)
}

func (h *harness) feed(ev core.Event) {
	if h.sched == nil {
		h.ctx.Now += 10
		h.ctx.Raw = h.raw(h.ctx.Now)
	}
	if h.ignoreErrors {
		ev.Err = core.DiskOK
	}
	if h.rec != nil {
		h.rec.OnEvent(&h.ctx, &ev, &h.out)
	} else {
		h.log.OnEvent(&h.ctx, &ev, &h.out)
	}
	h.absorb()
}

// run executes pending actions oldest first until none is left, but TRIMs while holdTrims is set.
func (h *harness) run() {
	h.t.Helper()
	for len(h.pending) > 0 || h.lookOne() {
		i := 0
		for h.holdTrims && i < len(h.pending) && h.pending[i].act.Kind == core.ActDiskTrim {
			i++
		}
		if i < len(h.pending) {
			h.step(i)
		} else if !h.lookOne() {
			return
		}
	}
	h.unwindMisread()
}

// round executes the oldest round's write and flush.
func (h *harness) round() {
	h.t.Helper()
	h.step(0)
	h.step(0)
}

func (h *harness) read(lba core.LBA, n uint64) []byte { return h.disk.Read(lba, n) }

// record reads back and decodes the record a Durable event names.
func (h *harness) record(ev disklog.Event) disklog.DecodedRecord {
	h.t.Helper()
	seq := h.segmentSeq(ev.Segment)
	left := h.geo.SegmentBlocks - ev.Block
	place := disklog.Place{LogID: h.logID, Seq: seq, Offset: ev.Block}
	headerBlocks := uint64(ev.HeaderBlocks)
	if headerBlocks == 0 {
		headerBlocks = uint64(binary.LittleEndian.Uint16(h.read(ev.LBA, 1)[6:]))
	}
	hdr, err := disklog.DecodeHeader(h.read(ev.LBA, headerBlocks), place, left, nil)
	if err != nil {
		h.t.Fatalf("LSN %d header at LBA %d: %v", ev.LSN, ev.LBA, err)
	}
	if ev.HeaderBlocks != 0 && ev.HeaderBlocks != hdr.Layout.HeaderBlocks {
		h.t.Fatalf("LSN %d has %d header blocks, event says %d", ev.LSN, hdr.Layout.HeaderBlocks, ev.HeaderBlocks)
	}
	d, err := disklog.DecodeRecord(h.read(ev.LBA, hdr.Layout.Blocks()), place, left, nil)
	if err != nil {
		h.t.Fatalf("LSN %d at LBA %d: %v", ev.LSN, ev.LBA, err)
	}
	if d.Record.LSN != ev.LSN {
		h.t.Fatalf("record at LBA %d has LSN %d, event says %d", ev.LBA, d.Record.LSN, ev.LSN)
	}
	return d
}

func (h *harness) segmentHeader(seg uint32) disklog.SegmentHeader {
	h.t.Helper()
	sh, err := disklog.DecodeSegmentHeader(h.read(h.geo.LBA(seg, 0), 1))
	if err != nil {
		h.t.Fatalf("segment %d header: %v", seg, err)
	}
	return sh
}

func (h *harness) segmentSeq(seg uint32) uint64 { return h.segmentHeader(seg).Seq }

func (h *harness) eventsOf(kind disklog.EventKind) []disklog.Event {
	var evs []disklog.Event
	for _, ev := range h.events {
		if ev.Kind == kind {
			evs = append(evs, ev)
		}
	}
	return evs
}

func (h *harness) alloc(n int) core.IOBuf {
	h.t.Helper()
	b, err := h.pool.Alloc(n)
	if err != nil {
		h.t.Fatal(err)
	}
	return b
}

func pattern(seed uint64, n int) []byte {
	b := make([]byte, n)
	core.NewRand(seed).Fill(b)
	return b
}

var testChunk = core.ChunkID{Volume: 2, Inode: 3, Index: 4}

// write builds a write item of count blocks of chunk index idx, filled from seed.
func (h *harness) write(idx uint32, count uint16, seed uint64) disklog.Item {
	buf := h.alloc(int(count) * core.BlockSize)
	copy(h.pool.Bytes(buf), pattern(seed, int(count)*core.BlockSize))
	chunk := testChunk
	chunk.Index = idx
	return disklog.Item{Entry: disklog.WriteEntry(1, chunk, uint64(seed), 0, count), Buf: buf}
}

func (h *harness) blob(kind disklog.BlobKind, owner uint32, n int, seed uint64) disklog.Item {
	buf := h.alloc(n)
	copy(h.pool.Bytes(buf), pattern(seed, n))
	return disklog.Item{Entry: disklog.BlobEntry(kind, owner, uint64(n)), Buf: buf}
}

func (h *harness) submit(s disklog.Stream, it disklog.Item) disklog.Ticket {
	h.t.Helper()
	if s == disklog.Hot && it.Entry.Kind == disklog.EntryWrite && it.Entry.Count == core.BlocksPerChunk {
		h.slotReady(it.Buf)
	}
	t, err := h.log.Submit(&h.ctx, s, it, &h.out)
	if err != nil {
		h.t.Fatalf("submit %+v: %v", it.Entry, err)
	}
	h.track(t, it.Entry)
	h.absorb()
	h.lookNow()
	h.unwindMisread()
	return t
}

// track records an item submitted under ticket t, which an event must answer.
func (h *harness) track(t disklog.Ticket, e disklog.Entry) {
	h.tickets.track(t, e)
	h.calls.Open(uint64(t), "ticket", h.ctx.Now)
}

// allAnswered completes every action, and each checkpoint of n, unless nil, that items wait behind,
// and reports the items still unanswered: with the disk idle nothing is left to answer them.
func (h *harness) allAnswered(n *node) error {
	for h.run(); n != nil && h.log.Queued() > 0 && n.step(); h.run() {
	}
	return h.calls.Unanswered(h.ctx.Now)
}

func (h *harness) wantTrace(want ...string) {
	h.t.Helper()
	if !slices.Equal(h.trace, want) {
		h.t.Fatalf("trace\n got %q\nwant %q", h.trace, want)
	}
}

// wantLive checks the pool buffers live besides the log's own.
func (h *harness) wantLive(n int) {
	h.t.Helper()
	if got := h.pool.Live() - h.own; got != n {
		h.t.Fatalf("%d pool buffers live besides the log's %d, want %d", got, h.own, n)
	}
}

// close closes the log, which finds no item waiting, and checks every buffer is back in the pool.
func (h *harness) close() {
	h.t.Helper()
	for h.lookOne() {
	}
	if err := h.log.Close(&h.ctx, &h.out); err != nil {
		h.t.Fatalf("close: %v", err)
	}
	if i := slices.IndexFunc(h.out.Events, func(ev disklog.Event) bool { return ev.Kind == disklog.Failed }); i >= 0 {
		h.t.Fatalf("close failed items still waiting: %+v", h.out.Events[i])
	}
	h.out.Reset()
	if h.pool.Live() != 0 {
		h.t.Fatalf("%d pool buffers live after close", h.pool.Live())
	}
}

func isSlotWrite(a core.Action) bool { return a.Len == core.ChunkSize && len(a.Vec) == 1 }
