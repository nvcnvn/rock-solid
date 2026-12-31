package node

import (
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// #508: a program writes 4 KiB every 20 ms to a pool of 256 MiB disks that holds a few MiB, while the control plane's
// leader crashes, or its disk holds the write of a change to the pool for longer than its lease stands, twice, or it crashes just after a mount
// that never speaks again took a session. Each new lease counts a whole write-back buffer for every mount it has not
// heard from, more than the disks may hold, so a write waits meanwhile: it fails never, and waits no longer than until
// the mount is heard from, or its session is fenced, and what the client's last wait between two sends adds, all counted
// again from each lease a leader takes past those the fault itself costs.
func TestNoWriteFailsForSpaceWhileAPoolWithRoomCountsMountsNotHeardFrom(t *testing.T) {
	// A failover ends within 7.5 s (ops.Failover).
	const failoverWithin, retry = 8 * Interval, 4 * Interval
	for _, c := range []struct {
		name   string
		within core.Tick
		// leases is how many leader leases the fault begins at most.
		leases int
		// fault begins the fault, and gives what goes on with it before each write.
		fault func(w *wbRun) func()
	}{
		{"the leader crashes", failoverWithin + 3*Interval + retry, 1, func(w *wbRun) func() {
			w.s.CrashFor(uint32(w.nodesRun.leader())+firstVoter, 30*Interval)
			return func() {}
		}},
		{"the leader's disk hangs", 2*failoverWithin + 3*Interval + retry, 2, func(w *wbRun) func() {
			var d *sim.Disk
			var next core.Tick
			hangs := 0
			return func() {
				switch l := w.nodesRun.leader(); {
				case w.s.Time() < next:
				case d != nil:
					d.Hang(false)
					d, next = nil, w.s.Time()+3*Interval
				case l >= 0 && hangs < 2:
					d, next = w.hangLeader(t, uint8(11+hangs)), w.s.Time()+2*Interval
					hangs++
				}
			}
		}},
		{"a mount died before", failoverWithin + meta.DeadWait + 3*Interval + retry, 1, func(w *wbRun) func() {
			w.crashLeaderAfterADeadMount(t)
			return func() {}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var longest core.Tick
			met := 0
			// When the leader crashes, a write waits at 62 of 100 seeds.
			seeds.Run(t, 0, 10, func(seed uint64) {
				w := newWbRun(t, seed)
				w.sr.nl.WriteBack = 0
				counted := false
				write := w.writer(t, func() { counted = counted || w.unheard() })
				for end := w.s.Time() + 5*Interval; w.s.Time() < end; {
					if e, _ := write(); e != 0 {
						t.Fatalf("seed %d: a write before the fault failed with errno %d", seed, e)
					}
				}
				w.leaseStarts = nil
				goOn, waited := c.fault(w), core.Tick(0)
				counted = false
				for end := w.s.Time() + c.within + 5*Interval; w.s.Time() < end; {
					goOn()
					e, d := write()
					waited = max(waited, waitOf(w.s.Time(), d, w.leaseStarts, c.leases))
					if e != 0 {
						t.Fatalf("seed %d: at %d a write to a pool with room failed with errno %d after %d ms", seed, w.s.Time(), e, d/1000)
					}
				}
				if counted {
					met++
				}
				// A node may count one from a report just before the end: it has a few heartbeats to clear.
				for end := w.s.Time() + 3*Interval; w.unheard() && w.s.Time() < end; {
					goOn()
					if e, _ := write(); e != 0 {
						t.Fatalf("seed %d: at %d a write to a pool with room failed with errno %d", seed, w.s.Time(), e)
					}
				}
				if waited > c.within || w.unheard() {
					t.Errorf("seed %d: a write waited %d ms, want at most %d, and a node still counts a mount not heard from: %v", seed, waited/1000, c.within/1000, w.unheard())
				}
				longest = max(longest, waited)
			})
			t.Logf("the longest write took %d ms", longest/1000)
			if seeds.Default() && met == 0 {
				t.Error("no seed shows anything: no node counted a mount not heard from")
			}
			if seeds.Default() && longest < Interval/2 {
				t.Errorf("no write waited: the longest took %d ms", longest/1000)
			}
		})
	}
}

// hangLeader has the disk of the control plane's leader hold the write of a change to the pool, its flicker limit, which
// is 10 before and so must be another for a write to be made, and gives that disk: held for 2 s, it costs the leader its lease.
func (w *wbRun) hangLeader(t *testing.T, limit uint8) *sim.Disk {
	t.Helper()
	d := w.s.Node(uint32(w.nodesRun.leader()) + firstVoter).Disk(0)
	w.onCtl(func(_ *core.Context, c *meta.Control) {
		disks := c.AppendDisks(nil)
		for i := range disks {
			disks[i].Node = c.Disks()[disks[i].ID-1].Node
		}
		if err := c.SetPool(runPool, chunkstore.PoolSpec{FlickerLimit: &limit}, disks); err != nil {
			t.Fatal(err)
		}
		d.Hang(true)
	})
	return d
}

// seeLease notes when node 4 first hears from a leader under another lease.
func (w *wbRun) seeLease() {
	if w.issuer != w.leaseOf {
		if w.leaseOf != (meta.Issuer{}) {
			w.leaseStarts = append(w.leaseStarts, w.s.Time())
		}
		w.leaseOf = w.issuer
	}
}

// waitOf is how long a call that took d and ended at end waited, as its bound counts it: from the last of the leases the
// leaders took since the fault, if they are more than allowed, as each starts the count of the mounts over.
func waitOf(end, d core.Tick, leases []core.Tick, allowed int) core.Tick {
	if len(leases) <= allowed {
		return d
	}
	return min(d, end-min(end, leases[len(leases)-1]))
}

// A mount died with the control plane's leader, and 15 s into its session's count the new leader loses its lease, as
// its disk holds a write for 2 s. The count starts over with its next lease, so a program's write waits longer than one
// failover explains, and within a failover's bound from that lease. It does not fail.
func TestAWriteWaitsFromTheLastLeaseTheLeaderTook(t *testing.T) {
	const once = 8*Interval + meta.DeadWait + 7*Interval
	w := newWbRun(t, 0)
	w.sr.nl.WriteBack = 0
	var hung *sim.Disk
	at := core.Tick(0)
	write := w.writer(t, func() {
		switch {
		case at == 0 && len(w.leaseStarts) == 1:
			at = w.s.Time() + 15*Interval
		case at == 0 || w.s.Time() < at:
		case hung == nil:
			hung, at = w.hangLeader(t, 11), at+2*Interval
		default:
			hung.Hang(false)
		}
	})
	if e, _ := write(); e != 0 {
		t.Fatalf("a write before the fault failed with errno %d", e)
	}
	w.leaseStarts = nil
	w.crashLeaderAfterADeadMount(t)
	var longest, counted core.Tick
	for end := w.s.Time() + 2*once; w.s.Time() < end; {
		e, d := write()
		if e != 0 {
			t.Fatalf("at %d a write to a pool with room failed with errno %d", w.s.Time(), e)
		}
		longest, counted = max(longest, d), max(counted, waitOf(w.s.Time(), d, w.leaseStarts, 1))
	}
	if longest <= once || counted > once {
		t.Errorf("leases at %d: a write waited %d ms, %d from the last one's start: want more than %d in all and at most that from there", w.leaseStarts, longest/1000, counted/1000, once/1000)
	}
}

// crashLeaderAfterADeadMount has a mount that never speaks again take a session, and then crashes the control plane's leader for 30 s. It gives the session.
func (w *wbRun) crashLeaderAfterADeadMount(t *testing.T) (session uint64) {
	t.Helper()
	sessions := func() (n int) {
		w.onCtl(func(_ *core.Context, c *meta.Control) { n = len(c.SessionTable().Sessions) })
		return n
	}
	started := sessions()
	w.onCtl(func(_ *core.Context, c *meta.Control) {
		if !c.StartSession(firstStore+1, 508) {
			t.Fatal("no session started")
		}
	})
	if !w.until(setupWithin, func() bool { return sessions() > started }) {
		t.Fatal("the session did not commit")
	}
	w.onCtl(func(_ *core.Context, c *meta.Control) { session = c.SessionTable().Next - 1 })
	w.s.CrashFor(uint32(w.nodesRun.leader())+firstVoter, 30*Interval)
	return session
}

// #637: a mount that may write back is heard from by the new leader once, and then its daemon is killed. The successor
// renews the session every second and writes nothing, so it names no pool. A program's write on another mount waits no
// longer than a failover and status's 35 s allow, though the mount never says again what its first daemon held.
func TestAWriteWaitsNotForADaemonKilledSinceTheLeaderHeardIt(t *testing.T) {
	const promised = 35 * Interval
	w := newWbRun(t, 0)
	w.sr.nl.WriteBack = 0
	session, renewed := uint64(0), 0
	b := meta.SessionBeat{Incarnation: 1, Request: 1, Pools: []meta.PoolBeat{{Pool: runPool, Ask: 1, Held: 1}}}
	var next core.Tick
	write := w.writer(t, func() {
		if session == 0 || w.s.Time() < next {
			return
		}
		next = w.s.Time() + Interval
		w.onCtl(func(ctx *core.Context, c *meta.Control) {
			var a meta.SessionAnswer
			b.Session, b.Sent = session, ctx.Raw
			at := lease.Time{Boot: ctx.Now, Raw: ctx.Raw}
			if !c.Serves(at, true) || !c.Renew(at, true, &b, &a) || a.Status != meta.SessionRenewed {
				return
			}
			renewed++
			b = meta.SessionBeat{Incarnation: 2, Request: a.Request + 1, Answered: a.Request, Arrived: ctx.Raw, Issuer: a.Issuer}
		})
	})
	if e, _ := write(); e != 0 {
		t.Fatalf("a write before the fault failed with errno %d", e)
	}
	session = w.crashLeaderAfterADeadMount(t)
	var longest core.Tick
	for end := w.s.Time() + promised; w.s.Time() < end; {
		e, d := write()
		if e != 0 {
			t.Fatalf("at %d a write to a pool with room failed with errno %d", w.s.Time(), e)
		}
		longest = max(longest, d)
	}
	if longest > promised || longest < Interval/2 || renewed < 20 || w.unheard() {
		t.Errorf("a write waited %d ms, of at most %d; the mount renewed %d times, and a node still counts it as not heard from: %v", longest/1000, promised/1000, renewed, w.unheard())
	}
}

// While a write to a pool with room waits for a mount that died with the control plane's leader, status says so, from the
// new leader's facts: how many mounts it waits for and, in the facts, how much they hold back, not that the pool is full.
// It stops saying so once the dead mount's session is fenced and the write went through.
func TestStatusSaysWhatWritesWaitForAfterAFailover(t *testing.T) {
	w := newWbRun(t, 0)
	w.sr.nl.WriteBack = 0
	var rules []string
	var pool ops.PoolState
	read := func() {
		in := ops.Input{Cluster: "sim"}
		for id := uint32(firstVoter); id < firstStore+uint32(len(devicesOn)); id++ {
			in.Reads = append(in.Reads, w.read(id))
		}
		st := ops.Assess(&in)
		rules = nil
		for _, it := range st.Now {
			if it.Rule == "writes_wait" || it.Rule == "pool_full" {
				rules = append(rules, it.Rule+": "+it.Text)
			}
		}
		pool = ops.PoolState{}
		if len(st.Pools) == 1 {
			pool = st.Pools[0]
		}
	}
	var next core.Tick
	said, watching := 0, false
	const waits = "writes_wait: pool 1 has room; its writes wait for 1 mount the control plane has not heard from yet: "
	write := w.writer(t, func() {
		if !watching || w.s.Time() < next {
			return
		}
		next = w.s.Time() + Interval/2
		if read(); slices.ContainsFunc(rules, func(r string) bool { return strings.HasPrefix(r, waits) }) && pool.WritesWait && pool.UnheardMounts == 1 && pool.Unheard == meta.WritebackBuffer && !pool.Full &&
			len(pool.UnheardFrom) == 1 && pool.UnheardFrom[0].Session != 0 && pool.UnheardFrom[0].RenewedAgeUs == 0 {
			said++
		}
	})
	ok := func() core.Tick {
		e, d := write()
		if e != 0 {
			t.Fatalf("at %d a write to a pool with room failed with errno %d", w.s.Time(), e)
		}
		return d
	}
	for end := w.s.Time() + 5*Interval; w.s.Time() < end; {
		ok()
	}
	if read(); pool.Pool != 1 || pool.WritesWait || pool.UnheardMounts != 0 || pool.Unheard != 0 {
		t.Fatalf("before the failover status gives %+v and %q", pool, rules)
	}
	w.crashLeaderAfterADeadMount(t)
	watching = true
	var longest core.Tick
	for end := w.s.Time() + meta.DeadWait + 20*Interval; w.s.Time() < end; {
		longest = max(longest, ok())
	}
	if longest < meta.DeadWait/2 || said < int(meta.DeadWait/2/(Interval/2)) {
		t.Errorf("a write waited %d ms, and %d reads of status in it, %d ms apart, said why", longest/1000, said, Interval/2/1000)
	}
	if read(); pool.Pool != 1 || pool.WritesWait || pool.UnheardMounts != 0 || pool.Unheard != 0 || len(rules) > 0 {
		t.Errorf("once the writes go on status gives %+v and %q", pool, rules)
	}
}

// #547: a program's write waits after a failover for a mount that died with the leader. Others on its mount overwrite
// a file meanwhile, past the 4,096 request IDs that a write that waits held back. A program that then overwrites a block of its own, in a chunk of the
// placement group of the write that waits, and calls fsync, has that done about as fast as before the failover.
func TestAnFsyncBesideAWriteThatWaitsEndsInItsUsualTime(t *testing.T) {
	w := newWbRun(t, 0)
	w.openFiles(t, 3)
	run := func(within core.Tick, i int, f func(p *sim.Process)) (int32, core.Tick) {
		t.Helper()
		p, from := w.procs[i].p, w.s.Time()
		f(p)
		w.drain()
		if !w.until(within, func() bool { return !p.Busy() }) {
			t.Fatalf("at %d a call of process %d hangs for %d ms", w.s.Time(), i, within/1000)
		}
		return p.Errno, w.s.Time() - from
	}
	pgs := uint32(0)
	w.onCtl(func(_ *core.Context, c *meta.Control) { pgs = uint32(len(c.Table().Pools[0].PGs)) })
	pg := func(file int, off int64) uint32 {
		return core.PGIndexOf(core.ChunkID{Volume: 1, Inode: core.InodeID(fileIno(file)), Index: uint32(off / core.ChunkSize)}.Hash(), pgs)
	}
	// A write across two chunks is never buffered.
	const across, waits, others, synced = core.ChunkSize - core.BlockSize, 0, 1, 2
	busy, beside, quiet := []uint32{pg(waits, 0), pg(waits, core.ChunkSize)}, int64(0), int64(0)
	for pg(synced, beside) != busy[0] {
		beside += core.ChunkSize
	}
	for slices.Contains(busy, pg(others, quiet)) || slices.Contains(busy, pg(others, quiet+core.ChunkSize)) {
		quiet += core.ChunkSize
	}
	overwrite := func() {
		if e, d := run(5*Interval, others, func(p *sim.Process) { p.Write(quiet+across, wbWords(1, quiet+across, 2*core.BlockSize)) }); e != 0 {
			t.Fatalf("an overwrite failed with errno %d after %d ms", e, d/1000)
		}
	}
	sync := func() (took core.Tick) {
		for range 20 {
			we, wd := run(5*Interval, synced, func(p *sim.Process) { p.Write(beside, wbWords(2, beside, core.BlockSize)) })
			fe, fd := run(5*Interval, synced, func(p *sim.Process) { p.Fsync() })
			if we != 0 || fe != 0 {
				t.Fatalf("a write and its fsync gave errno %d and %d", we, fe)
			}
			took = max(took, wd+fd)
		}
		return took
	}
	overwrite()
	usual := sync()
	w.crashLeaderAfterADeadMount(t)
	all := func() bool {
		return !slices.ContainsFunc(w.ns, func(sr *storeRep) bool {
			return sr.nl.N == nil || !slices.ContainsFunc(sr.nl.N.disks.Grants, func(g meta.PoolGrant) bool { return g.Unheard != 0 })
		})
	}
	if !w.until(20*Interval, all) {
		t.Fatal("a node counts no mount not heard from")
	}
	p := w.procs[waits].p
	p.Write(across, wbWords(3, across, 2*core.BlockSize))
	w.drain()
	w.until(Interval/10, func() bool { return false })
	from := w.s.Time()
	for range chunkstore.RequestWindow/2 + 50 {
		overwrite()
	}
	overwrote := w.s.Time() - from
	took := sync()
	t.Logf("a write and its fsync took %d ms at most before the failover and %d beside the write that waits, after %d ms of overwrites", usual/1000, took/1000, overwrote/1000)
	if !p.Busy() {
		t.Fatal("the first write ended: the run shows nothing")
	}
	if took > usual+Interval/10 {
		t.Errorf("a write and its fsync took %d ms beside a write that waits, %d at most before", took/1000, usual/1000)
	}
	if !w.until(2*meta.DeadWait, func() bool { return !p.Busy() }) || p.Errno != 0 {
		t.Fatalf("the write that waited: busy %v, errno %d", p.Busy(), p.Errno)
	}
}

// writer has a process open a new file through node 4's mount, and returns a write of one new block of it 20 ms after
// the last, which gives the call's errno and how long it took, and calls look after each step.
func (w *wbRun) writer(t *testing.T, look func()) func() (int32, core.Tick) {
	t.Helper()
	w.openFiles(t, 1)
	p := w.procs[0].p
	call := func(f func()) (int32, core.Tick) {
		from := w.s.Time()
		f()
		w.drain()
		if !w.until(4*meta.DeadWait, func() bool { w.seeLease(); look(); return !p.Busy() }) {
			t.Fatalf("at %d a call hangs", w.s.Time())
		}
		return p.Errno, w.s.Time() - from
	}
	off := int64(0)
	return func() (int32, core.Tick) {
		w.until(20_000, func() bool { return false })
		off += core.BlockSize
		return call(func() { p.Write(off, wbWords(1, off, core.BlockSize)) })
	}
}

// openFiles makes n files through node 4's mount and has process i hold file i open.
func (w *wbRun) openFiles(t *testing.T, n int) {
	t.Helper()
	if err := w.volumes(); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		if err := w.commit("a file's create", 1, func(a *meta.RoundShard) bool { _, ok := attrOf(a, 1, fileIno(i)); return ok }, func(fs *meta.FS, _ *meta.RoundShard) error {
			return fs.Create(meta.RootInode, meta.RootInode, fileName(i), fileIno(i), &meta.Attr{Mode: meta.ModeFile | 0o644, Nlink: 1}, nil, 1)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if !w.until(setupWithin, func() bool { return w.mounted && w.hadThreeVoters() }) {
		t.Fatal("the mount is not ready")
	}
	for i := range n {
		p := w.procs[i].p
		p.Open(string(fileName(i)), 2)
		w.drain()
		if !w.until(setupWithin, func() bool { return !p.Busy() }) || p.Errno != 0 {
			t.Fatalf("open of file %d: busy %v, errno %d", i, p.Busy(), p.Errno)
		}
	}
}
