package node

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// The write-back run: the purge run's cluster, its filesystem group holding volume 1 in pool 1
// with wbFiles empty files, and a FUSE mount of the volume that node 4 serves on its loop 0
// beside its node, its process's wiring node.Process as a node started with a mount runs it: the
// mount buffers its processes' writes under node 4's space grants, which the node's session
// heartbeats ask the control-plane leader for, and the devices refuse what is written through
// past write_limit. wbProcs processes write the files whole, each writer growing its file until
// the disks pass write_limit, fsync and read them, first until node 4 holds a grant, since a new
// leader grants nothing until its fills are fresh and a pool copying grows no grant, so faults
// from the start leave most runs no grant to buffer under; then while faults run: the leader or another voter
// crashed, storage node 5 or 6 crashed, a link between a voter and a storage node cut, and node
// 4's session evicted, so it starts a new one, whose grant starts at none. Then the faults stop
// and the processes go on reading, writing what they still owe, for wbQuiet: long enough for a
// session evicted again under a leader elected as the faults stop, which waits dead_wait from that
// leader's start, to be fenced and the mount to start a new one. Last, every file is read back
// whole past the page cache (readBack).
const (
	wbFiles     = 4
	wbProcs     = 4
	wbWriteBack = 32 << 20

	invWbLost     = "a read in a handle opened after a clean close sees the bytes that close covers"
	invWbGranted  = "no granted flush is refused for space"
	invWbAnswered = "no flush goes granted under a session before an answer gave that session a grant"
	invWbBudget   = "node 4 buffers no write past the grant the leader's last answer taken gave it, none for an answer to a heartbeat older than its last MaxUnanswered, nor once flushes since that answer's heartbeat and what is buffered reach (1+ReuseBudget) grants"
	invWbErrno    = "every system call succeeds, but a write fails ENOSPC while a device refuses a write through for space, and an fsync or close fails after a flush of its file failed or its node took a new session since its handle opened or last failed, and a read or fsync while its file has a loss no fsync reported, and a read whose attribute request was in hand as its node resumed from a stop, and neither a read nor an fsync passes over a loss of before its handle's open"
	invWbKernel   = "the kernel takes every reply"
	invWbLacks    = "each primary's facts count a member lacking chunk copies at its place exactly where short has its bit, adding up to lacking, and each recovery read out names another disk"
	invWbHeld     = "once the quiet time's give-ups are made, some disk holds whole each chunk's newest acknowledged version or a later one"
)

// wbDisk gives the run's 256 MiB disks a log reserve that leaves the grants room above write_limit,
// and a write_limit its writers pass within the run on a seed in five (newWbRun).
var wbDisk = runDisk{writeLimit: 15, replay: 4 << 20}

var (
	wbGrantWithin = 15 * Interval
	wbFaultFor    = 20 * Interval
	wbQuiet       = meta.DeadWait + 10*Interval
)

type wbRun struct {
	*purgeRun
	*simMount
	sr      *storeRep
	hist    *sim.History
	procs   []*wbProc
	sizes   [wbFiles]int64
	writers [wbFiles]*wbProc
	ids     uint64
	// started is set once the files exist, quiet once the faults
	// stop, after which no writer grows its file, draining once the quiet time ends, after which each
	// process closes its file and opens none, and readingBack once all are closed (readBack).
	started, quiet, draining, readingBack bool
	// gaveUp counts the give-ups the quiet time made, giveUpAt when it next looks for one; backNext
	// is the next file the read-back reads, backBytes the bytes it read.
	gaveUp, giveUpAt, backNext, backBytes int
	upd                                   chunkstore.Update
	rp                                    chunkstore.Response
	// granted is the inode of each granted chunk write sent and not yet answered, by ID; failedAt when each inode's flushes failed; taken node 4's session
	// and takenAt when it took each; sentBeats each heartbeat node 4 sent in its session, by
	// request, and grantedUnder the sessions an answer to one of their heartbeats granted space.
	granted  map[core.RequestID]uint64
	failedAt map[uint64][]core.Tick
	// writing is the chunk of each chunk write sent and not yet answered OK, by ID, and acked each
	// version a write was answered OK with.
	writing      map[core.RequestID]core.ChunkID
	acked        map[chunkstore.ChunkVersion]bool
	taken        uint64
	takenAt      []core.Tick
	sentBeats    map[uint64]wbBeat
	grantedUnder map[uint64]bool
	beat         meta.SessionBeat
	answer       meta.SessionAnswer
	// grant is pool 1's grant from the last answer node 4 took, as GrantClient.Answer takes one
	// (the newest request from an issuer not older, and none for a heartbeat older than the last
	// MaxUnanswered reporting pool 1), base the flush count its heartbeat reported, charged node 4's
	// flushed and buffered blocks at the last check of invWbBudget, and poolBeats the heartbeats
	// reporting pool 1 sent in the session.
	grant, base, charged, answeredReq, beatSession uint64
	poolBeats                                      int
	issuer                                         meta.Issuer
	// leaseOf is the issuer seeLease saw last, and leaseStarts when it saw each new one since the test cleared it.
	leaseOf     meta.Issuer
	leaseStarts []core.Tick
	// cut is the reads that returned less than they asked, with no error, when a page past those
	// bytes may have failed EIO (cutShort): the kernel returns what it copied first.
	cut []int
	// noSpaceAt is when a device refused a write sent through for space.
	noSpaceAt []core.Tick
	// wasDue is whether a heartbeat was due early after node 4's last pass.
	wasDue                                                      bool
	grantErr, answerErr, budgetErr, errnoErr, lacksErr, heldErr error
	// lacksAt is when lacks next reads the primaries' facts, into members.
	lacksAt core.Tick
	members []ops.Member
	wbCounts
	wbResume
	wbLosses
	// dropAnswer plants a lost answer (sim.Calls.Drop).
	dropAnswer int
}

// wbBeat is a heartbeat of node 4: its session, and whether it reported pool 1, that pool's
// flush count and which of the session's heartbeats reporting it it was.
type wbBeat struct {
	session, flushed uint64
	pool             bool
	nth              int
}

// wbCounts is what a write-back run saw: flushes sent granted, writes sent through and of them
// while the observed grant's budget was used up, answers that gave a used-up budget back, grants that shrank,
// heartbeats and of them those sent early, sessions taken after the first, writes refused
// ENOSPC past write_limit, and reads of a primary's facts counting a member lacking two chunk copies or more
// and naming a recovery read out.
type wbCounts struct {
	flushes, throughs, spentThroughs, refills, shrinks, beats, early, newSessions, enospc, lagged, reading int
}

func (c *wbCounts) add(o wbCounts) {
	c.flushes, c.throughs, c.spentThroughs, c.refills = c.flushes+o.flushes, c.throughs+o.throughs, c.spentThroughs+o.spentThroughs, c.refills+o.refills
	c.shrinks, c.beats, c.early, c.newSessions, c.enospc = c.shrinks+o.shrinks, c.beats+o.beats, c.early+o.early, c.newSessions+o.newSessions, c.enospc+o.enospc
	c.lagged, c.reading = c.lagged+o.lagged, c.reading+o.reading
}

// newWbRun is seed's run. In one seed of four writes may hold little of a storage node's pool, room for one chunk and its work, so that many wait on their links.
func newWbRun(t testing.TB, seed uint64) *wbRun {
	disk := wbDisk
	if seed%4 == 3 {
		disk.writeRoom = 2 * core.ChunkSize
	}
	if seed%5 == 0 {
		disk.writeLimit = 11
	}
	w := &wbRun{purgeRun: newPurgeRunOf(t, seed, purgePlants{}, disk), granted: map[core.RequestID]uint64{}, writing: map[core.RequestID]core.ChunkID{}, acked: map[chunkstore.ChunkVersion]bool{}, failedAt: map[uint64][]core.Tick{}, grantedUnder: map[uint64]bool{}, sentBeats: map[uint64]wbBeat{}}
	w.sr = w.ns[0]
	w.hist = sim.NewHistory(w.s, 1<<14)
	n := w.s.Node(w.sr.id)
	w.simMount = &simMount{tb: t, sch: w.s, node: w.sr.id, g: fsclient.NewMount(fsclient.Config{Volume: 1, Mount: 1, SlotLimit: 1 << 20}, 1), write: func() {},
		handed: w.wasHanded, replied: w.answeredWrite, flushed: w.noteFlush, asked: w.seeRead, answers: w.failRead}
	w.sr.wb = w
	w.sr.nl.Mount, w.sr.nl.WriteBack = w, wbWriteBack
	w.kern = sim.NewMount(func() core.Tick { return n.Clock().Read(w.s.Time()).Mono }, w.hist)
	l0 := core.NodeID{Node: w.sr.id}
	n.AddActor(l0, &mountServer{w.simMount, w.sr})
	for i := range wbProcs + 1 {
		pr := &wbProc{w: w, p: w.kern.Process(uint32(i)), client: uint32(i), op: -1, reader: i == wbProcs}
		w.procs = append(w.procs, pr)
		n.AddActor(l0, pr)
	}
	w.inv.Register(invWbLost, func() error {
		ops := slices.Clone(w.hist.Ops())
		for _, i := range w.cut {
			ops[i].Input[2] = ops[i].Output[1]
		}
		for i := range ops {
			ops[i].Done = ops[i].Done && !w.hist.BesideDrop(i) // Issue #681.
		}
		if b, bad := sim.CloseToOpen(ops, nil); bad {
			return fmt.Errorf("read %+v", ops[b.Read])
		}
		return nil
	})
	w.inv.Record(invWbGranted, &w.grantErr)
	w.inv.Record(invWbAnswered, &w.answerErr)
	w.inv.Record(invWbBudget, &w.budgetErr)
	w.inv.Record(invWbErrno, &w.errnoErr)
	w.inv.Record(invWbKernel, &w.kernErr)
	w.inv.Record(invWbLacks, &w.lacksErr)
	w.inv.Record(invWbHeld, &w.heldErr)
	w.inv.Record(invWbNewBeat, &w.newBeatErr)
	w.planted = w.lacks
	return w
}

// lacks checks invWbLacks every 5 ms over each storage disk's facts of the PGs it leads.
func (w *wbRun) lacks() {
	if w.s.Time() < w.lacksAt || w.lacksErr != nil {
		return
	}
	w.lacksAt = w.s.Time() + 5_000
	for _, sr := range w.ns {
		n := w.s.Node(sr.id)
		if !n.Up() || n.Paused() {
			continue
		}
		ctx := n.Context()
		for _, dm := range sr.dms {
			if dm.dl.D == nil || dm.dl.D.rep == nil {
				continue
			}
			w.members = members(&ctx, dm.dl.D.rep, &dm.dl.D.reads, w.members[:0], func(core.PGID) bool { return true })
			for _, m := range w.members {
				var sum, most uint32
				var short uint8
				for p, c := range m.Lacks {
					sum, most = sum+c, max(most, c)
					if c > 0 {
						short |= 1 << p
					}
				}
				if most > 1 {
					w.lagged++
				}
				for _, rr := range m.RecoveryReads {
					if rr.Disk == m.Disk || rr.Reads == 0 {
						w.lacksErr = fmt.Errorf("at %d disk %d's primary of PG %d.%d gives recovery reads %+v", w.s.Time(), m.Disk, m.Pool, m.PG, m.RecoveryReads)
					}
					w.reading++
				}
				if m.Role == "primary" && (short != m.Short || sum != m.Lacking) {
					w.lacksErr = fmt.Errorf("at %d disk %d's primary of PG %d.%d gives short %b lacking %d, by place %v", w.s.Time(), m.Disk, m.Pool, m.PG, m.Short, m.Lacking, m.Lacks)
				}
			}
		}
	}
}

// faults runs d of faults, each up to two heartbeats after the last: a voter crashed, the leader
// among them, storage node 5 or 6 crashed, a link between a voter and a storage node cut, or node
// 4's session evicted.
func (w *wbRun) faults(d core.Tick) {
	end := w.s.Time() + d
	for w.s.Time() < end && w.errnoErr == nil && !w.stopped() {
		w.until(core.Tick(w.rng.Below(uint64(2*Interval))), func() bool { return false })
		down := 0
		for i := range w.vs {
			if !w.s.Node(uint32(i) + firstVoter).Up() {
				down++
			}
		}
		kinds := uint64(5)
		if w.pauses {
			kinds++
		}
		switch w.rng.Below(kinds) {
		case 0:
			if l := w.nodesRun.leader(); l >= 0 && down == 0 {
				w.crash(uint32(l)+firstVoter, 300_000+core.Tick(w.rng.Below(uint64(5*Interval))), end)
			}
		case 1:
			if down == 0 {
				w.crash(firstVoter+uint32(w.rng.Below(3)), 300_000+core.Tick(w.rng.Below(uint64(5*Interval))), end)
			}
		case 2:
			a, b := firstVoter+uint32(w.rng.Below(3)), firstStore+uint32(w.rng.Below(uint64(len(devicesOn))))
			w.s.Partition(a, b, false)
			w.cuts = append(w.cuts, cut{a, b, w.s.Time() + 500_000 + core.Tick(w.rng.Below(uint64(8*Interval)))})
		case 3:
			if w.pauseStores {
				w.pauseStore()
				break
			}
			w.crash(firstStore+1+uint32(w.rng.Below(2)), 100_000+core.Tick(w.rng.Below(uint64(12*Interval))), end)
		case 4:
			w.evict()
		case 5:
			w.pause()
		}
	}
	w.stopAtEnd()
}

// run commits the volume and its files, starts the processes once the mount is ready, runs the
// faults once node 4 holds a grant or wbGrantWithin passed, then, once no node stands still, the quiet
// time, and checks every invariant.
func (w *wbRun) run() (wbCounts, error) {
	if err := w.volumes(); err != nil {
		return w.wbCounts, err
	}
	for i := range wbFiles + w.lockFile {
		if err := w.commit(fmt.Sprintf("file %d's create", i), 1, func(a *meta.RoundShard) bool { _, ok := attrOf(a, 1, fileIno(i)); return ok }, func(fs *meta.FS, _ *meta.RoundShard) error {
			return fs.Create(meta.RootInode, meta.RootInode, fileName(i), fileIno(i), &meta.Attr{Mode: meta.ModeFile | 0o644, Nlink: 1}, nil, 1)
		}); err != nil {
			return w.wbCounts, err
		}
	}
	if !w.until(setupWithin, func() bool { return w.mounted }) {
		return w.wbCounts, fmt.Errorf("at %d the mount is not ready: %q", w.s.Time(), w.g.VolumeMissing())
	}
	w.started = true
	w.until(wbGrantWithin, func() bool { return w.grant > 0 })
	if w.behind != nil {
		k := 1 + int(w.behind.Below(2))
		if err := w.leaveBehind(w.ns[k], w.ns[3-k]); err != nil {
			return w.wbCounts, errors.Join(err, w.inv.Check())
		}
	}
	w.faults(wbFaultFor)
	for i := range w.cuts {
		w.cuts[i].healAt = 0
	}
	w.until(3*meta.SessionLease, w.running)
	w.quiet = true
	w.until(wbQuiet, func() bool { w.giveUpUnfound(); return w.errnoErr != nil })
	w.heldErr = unheld(w.acked, w.whole)
	if err := w.readBack(); err != nil {
		return w.wbCounts, err
	}
	w.t.Logf("at %d: %+v, sizes %v, %d give-ups, %d bytes read back", w.s.Time(), w.wbCounts, w.sizes, w.gaveUp, w.backBytes)
	if err := w.inv.Check(); err != nil {
		return w.wbCounts, err
	}
	return w.wbCounts, w.stuck()
}

// giveUpUnfound gives up, as an operator would, every interval whose primary reports chunks unfound once no candidate
// is left, which the leader checks: a wipe can leave a chunk unfound for good though a member holds an acknowledged
// version of it whole (#187), and the give-up keeps that version, so the run still reads every acknowledged write.
func (w *wbRun) giveUpUnfound() {
	if now := int(w.s.Time()); now >= w.giveUpAt {
		w.giveUpAt = now + int(Interval)
	} else {
		return
	}
	l := w.nodesRun.leader()
	if l < 0 {
		return
	}
	c := w.vs[l].h.Control()
	ctx := w.s.Node(uint32(l) + firstVoter).Context()
	for _, p := range c.Table().Pools {
		for i := range p.PGs {
			pg := core.PGID{Pool: p.ID, Index: uint32(i)}
			x := chunkstore.PGInterval{PG: pg, Interval: p.PGs[i].Interval}
			if ld := c.Lead(pg); ld != nil && ld.Active && ld.Interval == x.Interval && len(ld.Chunks) > 0 && c.GiveUp(ctx.Now, pg, x.Interval) == nil {
				if _, done := c.GivenUp(x); !done {
					w.gaveUp++
				}
			}
		}
	}
}

// running reports whether no node of the run stands still: a pause drawn near the faults' end
// outlasts them.
func (w *wbRun) running() bool {
	return !slices.ContainsFunc(w.ns, func(sr *storeRep) bool { return w.s.Node(sr.id).Paused() })
}

// wbSeeds is how many seeds TestMountsWriteBackUnderTheLeadersGrants runs from wbFirstSeed; it runs more until they showed each of
// wbCounts.short's counts, the rarest, a recovery read out, at 2 to 4 of 22 seeds.
const wbFirstSeed, wbSeeds = 0, 11

// short names the counts that show nothing a write-back run's seeds should show together.
func (c *wbCounts) short() []string {
	var s []string
	for _, n := range []struct {
		name string
		n    int
	}{{"flushes", c.flushes}, {"shrinks", c.shrinks}, {"spentThroughs", c.spentThroughs}, {"refills", c.refills}, {"early", c.early}, {"enospc", c.enospc}, {"lagged", c.lagged}, {"reading", c.reading}, {"newSessions", c.newSessions}} {
		if n.n == 0 {
			s = append(s, n.name)
		}
	}
	return s
}

// Over its seeds, the write-back run's mount buffers under the leader's grants with nothing
// acknowledged lost across a storage disk wiped, which rejoins as a new disk, no granted flush refused for space, no flush granted under a session no
// answer granted, each flush's failure reported at a FSYNC or FLUSH of each handle, and each
// primary's facts counting the chunk copies each member lacks; and the runs show grants shrinking
// as the pool fills, budgets used up with writes sent through until the next answer, which gives
// the budget back, early heartbeats, writes refused past write_limit, a member lacking two
// chunk copies or more, and a primary with a recovery read out. Node 4 stops past its session lease
// as the faults end, so its mount takes a new session, whose first heartbeat holds no grant.
func TestMountsWriteBackUnderTheLeadersGrants(t *testing.T) {
	var all wbCounts
	wiped, behinds := 0, 0
	run := func(seed uint64) {
		w := newWbRun(t, seed)
		w.drawStoreWipes(seed)
		w.drawBehind(seed)
		w.wipeOne, w.mayWipe, w.endPause = true, w.hadThreeVoters, 2*meta.SessionLease
		c, err := w.run()
		if err == nil {
			err = w.rejoined()
		}
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		all.add(c)
		wiped, behinds = wiped+len(w.wiped), behinds+w.behinds
	}
	seeds.Run(t, wbFirstSeed, wbSeeds, run)
	met := seeds.Meet(t, wbFirstSeed+wbSeeds, seeds.For(3, 22), func() bool { return len(all.short()) == 0 }, run)
	t.Logf("%+v, %d disks wiped, %d nodes restarted beside a leader left behind", all, wiped, behinds)
	if !met {
		t.Errorf("over the seeds no run showed %v", all.short())
	}
}

// A daemon whose Buffer drops its reuse budget, reusing its grant for the whole session lease,
// buffers past the budget the leader's last answer gave, which fails a write-back run, and the
// node's facts at the first sight of it show the grant used past its budget.
func TestAPlantedGrantClientBugFailsTheWriteBackRun(t *testing.T) {
	for seed := range uint64(wbSeeds) {
		w := newWbRun(t, wbFirstSeed+seed)
		w.sr.nl.N.Grants().PlantWholeLease()
		if _, err := w.run(); err != nil && strings.Contains(err.Error(), invWbBudget) {
			if over := w.ring.firstGrants(w.sr.id); over == "" {
				t.Errorf("seed %d: node %d's facts at the first sight of the break show no grant past its budget:\n%v", wbFirstSeed+seed, w.sr.id, err)
			}
			return
		}
	}
	t.Errorf("no planted run of seeds %d to %d broke %q", wbFirstSeed, wbFirstSeed+wbSeeds-1, invWbBudget)
}
