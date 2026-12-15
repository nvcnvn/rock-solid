package chunkstore

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const (
	invOneReader   = "no PG serves reads from two primaries at once"
	invIncarnation = "no write of an incarnation is acknowledged after a later incarnation's write to its chunk"
	invReadVersion = "no read returns a version before it commits, or one later lost"
	invReadMissing = "a read of a chunk some live member holds is never answered missing while min_live holds"
	invFencedWrite = "no fenced session's write is applied"
	invLockOrder   = "every write of a fenced lock holder that completes is ordered before every write of the next holder"
	invLockRead    = "no write of a fenced lock holder is first acknowledged, or read by the next holder, after a read of the next holder returned a lower version"
	// The epoch change model's AppliedOnce and StaleOnlyHeard as a client sees them.
	invAppliedOnce    = "a write sent again under its request ID is answered OK under one version"
	invStaleOnlyHeard = "a write is answered stale only once its client heard a final answer to it"
)

// readRun is a detector cluster on noisy clocks whose disk nodes are, one at a time, cut off from every other node, the authority's included, so that they miss tables, and in half the cuts from the client too (with fence, half the cuts take a second node, which still reaches the first), paused, rebooted or slowed on a path, while a client reads every PG at every node, tagged with one of the last few tables, and two incarnations of one client session write: the first dies partway, and its successor says hello to every node, reissues the writes left unanswered and writes on.
type readRun struct {
	d       *dcluster
	rng     *core.Rand
	reads   map[core.RequestID]readVersion
	writes  map[core.RequestID]incWrite
	tables  []Table
	faulted int
	kind    uint64
	other   uint32
	until   core.Tick
	next    core.Tick
	err     error
	// epochs holds the decisions of the PGs' activated intervals, acked each version a primary answered a write OK with, verErr the first read answered OK with a version neither acknowledged nor kept, or once ended one later lost.
	epochs *epochChecks
	acked  map[chunkVersion]bool
	verErr error
	ended  bool
	// missErr is the first read answered missing while min_live members are up and one of them holds the chunk unlisted.
	missErr error
	// returns has a node cut off lead its PGs once marked up again; cut is the nodes the fault cuts
	// off, and back those whose cut healed that get no tables until then, or until backBy.
	returns bool
	cut     []int
	back    []int
	backBy  core.Tick
	// fence has the writers be sessions 1 and 2: the first, cut off from the control plane, writes
	// on for up to 2 s after its fence, which reaches node n at due[n], and the second starts only
	// once every node with a disk marked up holds the fence; applied is, for each store as it took
	// that table, the session 1 writes it had ordered, and fenceErr the first it ordered after.
	fence    bool
	applied  map[*Store]map[uint64]bool
	fenceErr error
	due      []core.Tick
	// reqSession is the session of each write a primary took, and verSession of each it ordered.
	reqSession map[opKey]uint64
	verSession map[chunkVersion]uint64
	// nextReads is each read of the lock's next holder by its request ID, lowRead the lowest
	// version such a read of each chunk was answered OK with, and readErr the first session 1
	// write first acknowledged, or read by the next holder, above it after it was answered.
	nextReads map[core.RequestID]core.ChunkID
	lowRead   map[core.ChunkID]uint64
	readErr   error
	// clientPlant is planted in the chunk clients of a run whose writers are clients.
	clientPlant clientPlants
	// fill, set in a seed that drew a small disk, fills it under the writers' session.
	fill *filler
	// sweep, when set, deletes the volume of a run whose writers are clients once they stopped.
	sweep *volSweep
	// oldTable, in a fence run whose writers are clients, puts the second on a client node of its
	// own, holding the first's last table until a refusal asks for a newer one, holds the first's
	// sends of its last 300 ms in its node's queues for 3 to 6 s, and makes every fault a cut of
	// every running disk node for 6 to 9 s, as of a rack that still reaches the clients; fz is the protocol fuzzer, when set.
	oldTable bool
	fz       *fuzzer
}

// readVersion is a read's PG and chunk and, once answered OK, the version it returned.
type readVersion struct {
	pg    core.PGID
	chunk core.ChunkID
	ver   uint64
}

// chunkVersion is a version of a chunk.
type chunkVersion struct {
	chunk core.ChunkID
	ver   uint64
}

// incWrite is a write of the first writer (inc 1) or of its successor (inc 2).
type incWrite struct {
	inc   uint64
	chunk core.ChunkID
}

// readPlant is a bug planted in the read run and the invariant it must break.
type readPlant struct {
	inv string
	set func(r *readRun)
}

// serving is a node other than skip that may serve pg's reads now: running, not standing still, and leading pg with a lease on every other up member of its table's entry; -1 when none.
func (c *rcluster) serving(pg core.PGID, skip int) int {
	for n, rep := range c.reps {
		nd := c.s.Node(uint32(n))
		if n == skip || !nd.Up() || nd.Paused() {
			continue
		}
		i := rep.lead(pg)
		if i < 0 || !rep.leads[i].serving {
			continue
		}
		p, e := rep.table.entry(pg)
		ctx := nd.Context()
		if e != nil && rep.readable(&ctx, p, e) {
			return n
		}
	}
	return -1
}

func (r *readRun) oneReader() error {
	if r.err != nil {
		return r.err
	}
	return r.d.oneReader(4)
}

// oneReader checks that no two nodes may serve the reads of any of the first pgs PGs.
func (c *rcluster) oneReader(pgs uint32) error {
	for i := range pgs {
		pg := core.PGID{Pool: testPool, Index: i}
		if a := c.serving(pg, -1); a >= 0 {
			if b := c.serving(pg, a); b >= 0 {
				return fmt.Errorf("nodes %d and %d may both serve reads of %v", a, b, pg)
			}
		}
	}
	return nil
}

// read notes the first read a node serves while another may serve its PG's reads.
func (r *readRun) read(d int, ev *core.Event) {
	if err := r.d.readArrives(d, ev); err != nil && r.err == nil {
		r.err = err
	}
}

// readArrives checks a client read node d is about to take: if it would serve it as the PG's primary, no other node may serve the PG's reads.
func (c *rcluster) readArrives(d int, ev *core.Event) error {
	nd := c.s.Node(uint32(d))
	if ev.Kind != core.EvNetRecv || ev.Peer != c.client || ev.Msg.Len < headSize || Kind(ev.Msg.Body[1]) != KindRead {
		return nil
	}
	frame, data := Frame(nd.Pool(), &ev.Msg)
	var rd Read
	if DecodeRead(frame, data, &rd) != nil {
		return nil
	}
	rep := c.reps[d]
	i := rep.lead(rd.PG.PG)
	p, e := rep.table.entry(rd.PG.PG)
	ctx := nd.Context()
	if i < 0 || !rep.leads[i].serving || rd.PG.Interval < rep.leads[i].since || rd.PG.Interval > rep.leads[i].interval || !rep.readable(&ctx, p, e) {
		return nil
	}
	if b := c.serving(rd.PG.PG, d); b >= 0 {
		return fmt.Errorf("node %d serves read %d of %v while node %d may serve its reads", d, rd.ID, rd.PG.PG, b)
	}
	return nil
}

// pass notes the versions node d answers the client with: a write's acknowledgment, and a read's, which must return a version acknowledged or kept by a later activated interval.
func (r *readRun) pass(d int, acts []core.Action) {
	c := r.d.rcluster
	if r.fence && r.fenceErr == nil {
		r.fenceErr = r.fencedApplied(d)
	}
	for i := range acts {
		a := &acts[i]
		if a.Kind != core.ActNetSend || !c.isClient(a.Peer) || a.Msg.Len < headSize {
			continue
		}
		data := 0
		if a.Msg.Buf != core.NoBuf {
			data = len(c.s.Node(uint32(d)).Pool().Bytes(a.Msg.Buf))
		}
		var rp Response
		if DecodeResponse(a.Msg.Inline(), data, &rp) != nil {
			continue
		}
		if rd, ok := r.reads[rp.ID]; ok && rp.Kind == KindReadReply && rp.Status == StatusMissing && r.missErr == nil && r.liveHolder(rd) >= 0 {
			role := "a member"
			if i := c.reps[d].lead(rd.pg); i >= 0 && c.reps[d].leads[i].serving {
				role = "its serving primary"
			}
			r.missErr = fmt.Errorf("node %d, %s, answers read %d of %v missing while node %d holds it", d, role, rp.ID, rd.chunk, r.liveHolder(rd))
		}
		if rp.Status != StatusOK {
			continue
		}
		if w, ok := r.writes[rp.ID]; ok && rp.Kind == KindReply {
			k := chunkVersion{w.chunk, rp.Version}
			if low, read := r.lowRead[w.chunk]; read && !r.acked[k] && (rp.ID&^readIDs)/clientIDSpan == 1 && low < rp.Version && r.readErr == nil {
				r.readErr = fmt.Errorf("%s: node %d first acknowledges session 1's write %d of %v as %#x after the next holder read %#x", invLockRead, d, rp.ID, w.chunk, rp.Version, low)
			}
			r.acked[k] = true
		}
		if ch, ok := r.nextReads[rp.ID]; ok && rp.Kind == KindReadReply {
			if low, read := r.lowRead[ch]; read && low < rp.Version && r.verSession[chunkVersion{ch, rp.Version}] == 1 && r.readErr == nil {
				r.readErr = fmt.Errorf("%s: node %d answers the next holder's read %d of %v with session 1's %#x after it read %#x", invLockRead, d, rp.ID, ch, rp.Version, low)
			}
			if low, ok := r.lowRead[ch]; !ok || rp.Version < low {
				r.lowRead[ch] = rp.Version
			}
		}
		if ch, ok := r.sweep.punch(rp.ID); ok && rp.Kind == KindReply {
			r.acked[chunkVersion{ch, rp.Version}] = true
		}
		rd, ok := r.reads[rp.ID]
		if !ok || rp.Kind != KindReadReply || rp.Version == 0 {
			continue
		}
		rd.ver = rp.Version
		r.reads[rp.ID] = rd
		if !r.acked[chunkVersion{rd.chunk, rd.ver}] && !r.keptLater(rd, func(kept uint64) bool { return kept >= rd.ver }) && r.verErr == nil {
			r.verErr = fmt.Errorf("%s: node %d answers read %d of %v with %#x, neither acknowledged nor kept", invReadVersion, d, rp.ID, rd.chunk, rd.ver)
		}
	}
}

// liveHolder is a running node whose disk is an up member of rd's PG and holds its chunk unlisted, while the PG has min_live up members; -1 when none.
func (r *readRun) liveHolder(rd readVersion) int {
	c := r.d.rcluster
	p, e := c.table.entry(rd.pg)
	if e == nil {
		return -1
	}
	up := func(n int) bool {
		return slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == c.ids[n] && m.Mark == MarkUp })
	}
	live := 0
	for n := range c.reps {
		if up(n) {
			live++
		}
	}
	if live < int(p.MinLive) {
		return -1
	}
	for n := range c.reps {
		if nd := c.s.Node(uint32(n)); !nd.Up() || nd.Paused() || !up(n) {
			continue
		}
		if ch, ok := c.reps[n].Store().ix.Chunk(testPool, rd.chunk); ok && ch.Version != 0 && ch.ListedIn == 0 {
			return n
		}
	}
	return -1
}

// keptLater reports whether the kept version of rd's chunk passes ok in some activated interval of rd's PG after its version's.
func (r *readRun) keptLater(rd readVersion, ok func(kept uint64) bool) bool {
	for k, kept := range r.epochs.decisions[rd.pg] {
		if k <= intervalOf(rd.ver) {
			continue
		}
		v := uint64(0)
		if j := slices.IndexFunc(kept, func(kc keptChunk) bool { return kc.chunk == rd.chunk }); j >= 0 {
			v = kept[j].kept
		}
		if ok(v) {
			return true
		}
	}
	return false
}

// lost checks that no read returned a version an activated interval after it dropped.
func (r *readRun) lost() error {
	for _, id := range slices.Sorted(maps.Keys(r.reads)) {
		rd := r.reads[id]
		if rd.ver != 0 && r.keptLater(rd, func(kept uint64) bool { return kept < rd.ver }) {
			return fmt.Errorf("%s: read %d returned %#x of %v, which a later interval dropped", invReadVersion, id, rd.ver, rd.chunk)
		}
	}
	return nil
}

// fencedApplied notes the session of each write node d takes as a primary, by its store request
// and, once ordered, by its version, and reports a write of session 1 that its store ordered once it
// held the table that fences it.
func (r *readRun) fencedApplied(d int) error {
	st := r.d.reps[d].Store()
	for _, v := range r.d.reps[d].vers {
		r.reqSession[opKey{st, v.req}] = v.u.Session
		if v.ordered {
			r.verSession[chunkVersion{v.u.Chunk, v.u.Version}] = v.u.Session
		}
	}
	if st.Sessions().Version == 0 {
		return nil
	}
	for i := range st.ops {
		if o := &st.ops[i]; r.ordered1(st, o) && o.err == nil && !r.applied[st][o.req.ID] {
			return fmt.Errorf("node %d ordered a write of fenced session 1 or %d of %v as %#x after it held the fence", d, fuzzFenced, o.req.Chunk, o.version)
		}
	}
	return nil
}

// ordered1 reports whether o is a write or punch of session 1 (or the fuzzer's fenced one) that st ordered, by the session of
// its primary's write, since a plant may clear the store's. A version replay gated, an op of no
// request, was ordered before the crash, where this check saw it.
func (r *readRun) ordered1(st *Store, o *op) bool {
	if o.kind == 0 || o.kind == opRead || o.req.Recover || o.version == 0 || o.req.Gated && o.req.ID == 0 {
		return false
	}
	s, ok := r.reqSession[opKey{st, o.req.ID}]
	if !ok {
		s = r.verSession[chunkVersion{o.req.Chunk, o.version}]
	}
	return s == 1 || s == fuzzFenced
}

// opKey is a store's request.
type opKey struct {
	st *Store
	id uint64
}

// fenceNode hands node n's replica the newest session table, noting the session 1 writes its store
// has ordered.
func (r *readRun) fenceNode(n int) {
	c := r.d.rcluster
	t := c.sessions
	c.call(n, func(ctx *core.Context, rep *Replica, out *ReplicaOutput) {
		st, seen := rep.Store(), map[uint64]bool{}
		for i := range st.ops {
			if o := &st.ops[i]; r.ordered1(st, o) {
				seen[o.req.ID] = true
			}
		}
		if st.Sessions().Version < t.Version {
			r.applied[st] = seen
		}
		rep.SetSessions(ctx, t, c.sessionAsks[n], out)
	})
}

// fenced reports whether every node with a disk the detector marks up holds the newest session
// table, and with listed acknowledges its listing of volume 1.
func (r *readRun) fenced(listed bool) bool {
	c := r.d.rcluster
	for _, x := range r.d.a.rec.Disks() {
		st := c.reps[x.Node].Store()
		if m, _ := r.d.mark(x.ID); m == MarkUp && (st.Sessions().Version < c.sessions.Version || listed && !st.Acknowledges(testPool, 1)) {
			return false
		}
	}
	return true
}

// incarnations checks that no acknowledged write of the session's first incarnation has a later version of its chunk than an acknowledged write of the second.
func (c *rcluster) incarnations(writes map[core.RequestID]incWrite, inv string) error {
	first, second := map[core.ChunkID]core.RequestID{}, map[core.ChunkID]core.RequestID{}
	for _, id := range slices.Sorted(maps.Keys(writes)) {
		w := writes[id]
		rp, ok := c.cl.replies[id]
		if !ok || rp.Status != StatusOK {
			continue
		}
		if w.inc == 1 {
			if k, ok := first[w.chunk]; !ok || rp.Version > c.cl.replies[k].Version {
				first[w.chunk] = id
			}
		} else if k, ok := second[w.chunk]; !ok || rp.Version < c.cl.replies[k].Version {
			second[w.chunk] = id
		}
	}
	for _, ch := range slices.SortedFunc(maps.Keys(first), compareChunk) {
		a := first[ch]
		if b, ok := second[ch]; ok && c.cl.replies[a].Version > c.cl.replies[b].Version {
			return fmt.Errorf("%s: write %d of writer 1 acknowledged as %#x of %v, write %d of writer 2 as %#x", inv, a, c.cl.replies[a].Version, ch, b, c.cl.replies[b].Version)
		}
	}
	return nil
}

// inject draws a fault on a running disk node that stands still; with fence, half its cuts take a
// second such node with it, the two still reaching each other, as a rack cut off would.
func (r *readRun) inject() {
	c, now := r.d.rcluster, r.d.s.Time()
	n := int(r.rng.Below(uint64(len(c.reps))))
	if nd := c.s.Node(uint32(n)); !nd.Up() || nd.Paused() {
		return
	}
	r.faulted, r.kind = n, r.rng.Below(4)
	r.until = now + 500_000 + core.Tick(r.rng.Below(5_500_000))
	if r.oldTable {
		r.kind, r.until = 0, now+6_000_000+core.Tick(r.rng.Below(3_000_000))
	}
	switch r.kind {
	case 0:
		r.cut = append(r.cut[:0], n)
		if r.oldTable {
			for m := range c.reps {
				if m != n && c.s.Node(uint32(m)).Up() && !c.s.Node(uint32(m)).Paused() {
					r.cut = append(r.cut, m)
				}
			}
		} else if r.fence && r.rng.Chance(1, 2) {
			if m := (n + 1 + int(r.rng.Below(uint64(len(c.reps)-1)))) % len(c.reps); c.s.Node(uint32(m)).Up() && !c.s.Node(uint32(m)).Paused() {
				r.cut = append(r.cut, m)
			}
		}
		for _, x := range r.cut {
			for k := range uint32(len(c.reps) + 2) {
				if !slices.Contains(r.cut, int(k)) && (k != c.client.Node || r.rng.Chance(1, 2)) {
					c.s.Partition(uint32(x), k, false)
				}
			}
			r.d.cut[x] = true
		}
	case 1:
		stops := []clock.Stop{clock.Suspend, clock.PauseCounted, clock.Restore, clock.HeldMigration}
		c.s.Pause(uint32(n), stops[r.rng.Below(uint64(len(stops)))], r.until-now, r.rng.Chance(1, 2))
	case 2:
		c.s.Reboot(uint32(n))
		r.until = now + 1_000_000
	case 3:
		r.other = (uint32(n) + 1 + uint32(r.rng.Below(uint64(len(c.reps)-1)))) % uint32(len(c.reps))
		c.s.Queue(uint32(n), r.other, 200_000+core.Tick(r.rng.Below(1_800_000)))
	}
}

// heal ends the fault; a node cut off gets no table until it returns.
func (r *readRun) heal() {
	c, n := r.d.rcluster, r.faulted
	switch r.kind {
	case 0:
		for _, x := range r.cut {
			for k := range uint32(len(c.reps) + 2) {
				c.s.Heal(uint32(x), k)
			}
		}
		r.back, r.backBy = slices.Clone(r.cut), c.s.Time()+3_000_000
	case 3:
		c.s.Queue(uint32(n), r.other, 0)
	}
	r.faulted = -1
	r.next = c.s.Time() + 500_000 + core.Tick(r.rng.Below(2_500_000))
}

// rejoined hands node n, cut off, the newest table, as its next fetch would, once the detector marks its disk up again or 3 s after the cut healed, and reports whether it did; with returns, the table that marks it up has it lead every PG it is a member of.
func (r *readRun) rejoined(n int) bool {
	c := r.d.rcluster
	up, _ := r.d.mark(c.ids[n])
	if up != MarkUp && c.s.Time() < r.backBy {
		return false
	}
	if r.returns && up == MarkUp {
		for pi := range c.table.Pools {
			p := &c.table.Pools[pi]
			for i := range p.PGs {
				ms := p.PGs[i].Members
				if !slices.ContainsFunc(ms, func(m Member) bool { return m.Disk == c.ids[n] }) || ms[0].Disk == c.ids[n] {
					continue
				}
				ds := []uint32{c.ids[n]}
				for _, m := range ms {
					if m.Disk != c.ids[n] {
						ds = append(ds, m.Disk)
					}
				}
				r.d.a.edits = append(r.d.a.edits, Edit{PG: core.PGID{Pool: p.ID, Index: uint32(i)}, Disks: ds})
			}
		}
	}
	delete(r.d.cut, n)
	r.d.tend()
	if c.s.Node(uint32(n)).Up() {
		t := c.table
		c.call(n, func(ctx *core.Context, rep *Replica, out *ReplicaOutput) { rep.SetTable(ctx, t, out) })
	}
	return true
}

// tendSessions fences session 1 at die and hands the table to each running node not cut off once
// its own delay of up to a heartbeat has passed, starting the second writer once every node with a
// disk up holds it.
func (r *readRun) tendSessions(die core.Tick, second *core.Tick) {
	c, now := r.d.rcluster, r.d.s.Time()
	if now < die {
		return
	}
	if c.sessions.Version == 0 {
		c.sessions = SessionTable{Version: 1, Next: c.sessions.Next, Live: slices.DeleteFunc(slices.Clone(c.sessions.Live), func(s uint64) bool { return s == 1 || s == fuzzFenced })}
		for range c.reps {
			r.due = append(r.due, now+core.Tick(r.rng.Below(uint64(RetryAfter))))
		}
	}
	for n := range c.reps {
		if c.s.Node(uint32(n)).Up() && !r.d.cut[n] && now >= r.due[n] && c.reps[n].Store().Sessions().Version < c.sessions.Version {
			r.fenceNode(n)
		}
	}
	if *second == math.MaxInt64 && r.fenced(false) {
		*second = now
	}
}

// incWriter is one incarnation of a client session, writing blocks and parts of blocks of two
// chunks of every PG with up to 6 writes without a final answer: the first stops at stop, the
// second starts at start with a hello to every node and the first's unanswered writes. A write
// refused, or unanswered for abandonAfter, is sent again under its request ID, and every write
// names the lowest request ID the writer holds no final answer to.
type incWriter struct {
	r       *readRun
	rng     *core.Rand
	session uint64
	inc     uint64
	start   core.Tick
	stop    core.Tick
	at      map[core.RequestID]core.Tick
	ops     map[core.RequestID]faultOp
	reissue []faultOp
	hello   bool
	// idle is when a writer that found its write's PG with no primary tries again.
	idle core.Tick
}

// resendRefusedAfter is how long the writer waits to send a refused write again.
const resendRefusedAfter = 100_000

// due is the lowest request ID to send again now, and outstanding the writes with no final answer.
func (w *incWriter) due(now core.Tick) (id core.RequestID, outstanding int) {
	c := w.r.d.rcluster
	for k, at := range w.at {
		rp, done := c.cl.replies[k]
		if done && final(rp.Status) {
			delete(w.at, k)
			continue
		}
		outstanding++
		if (now-at >= abandonAfter || done && now-at >= resendRefusedAfter) && (id == 0 || k < id) {
			id = k
		}
	}
	return id, outstanding
}

func (w *incWriter) Ready() bool {
	now := w.r.d.rcluster.s.Time()
	if now < w.start || now >= w.stop || now < w.idle {
		return false
	}
	id, out := w.due(now)
	return id != 0 || out < 6
}

func (w *incWriter) Next(ctx *core.Context, acts []core.Action) []core.Action {
	c := w.r.d.rcluster
	if !w.hello {
		w.hello = true
		for n := range c.reps {
			c.nextID++
			a := core.Action{Kind: core.ActNetSend, Peer: c.at(n)}
			a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendHello(nil, &Hello{ID: c.nextID, Session: w.session, Incarnation: w.inc})))
			acts = append(acts, a)
		}
	}
	id, _ := w.due(c.s.Time())
	if id == 0 && len(w.at) > 0 && c.nextID+1-slices.Min(slices.Collect(maps.Keys(w.at))) > RequestWindow {
		w.idle = c.s.Time() + 1_000
		return acts
	}
	var op faultOp
	switch {
	case id != 0:
		op = w.ops[id]
	case len(w.reissue) > 0:
		op, w.reissue = w.reissue[0], w.reissue[1:]
	default:
		pg := core.PGID{Pool: testPool, Index: uint32(w.rng.Below(4))}
		op = faultOp{c: chunkIn(pg, 4, uint32(w.rng.Below(2))), off: uint32(w.rng.Below(4)) * core.BlockSize, n: core.BlockSize}
		if w.rng.Chance(1, 4) {
			op.off, op.n = uint32(w.rng.Below(4*core.BlockSize-300)), 1+uint32(w.rng.Below(300))
		}
		op.data = make([]byte, op.n)
		for i := range op.data {
			op.data[i] = byte(w.rng.Below(255) + 1)
		}
	}
	pg := core.PGID{Pool: testPool, Index: core.PGIndexOf(op.c.Hash(), 4)}
	_, e := c.table.entry(pg)
	lead, ok := e.primary()
	if !ok {
		w.idle = c.s.Time() + 1_000
		return acts
	}
	if id == 0 {
		c.nextID++
		id = c.nextID
		w.ops[id] = op
		w.r.writes[id] = incWrite{inc: w.inc, chunk: op.c}
	} else if b, ok := c.cl.sent[id]; ok {
		c.cl.detach(b)
		ctx.Pool.Free(b)
	}
	delete(c.cl.replies, id)
	w.at[id] = c.s.Time()
	oldest := slices.Min(slices.Collect(maps.Keys(w.at)))
	if f := w.r.fill; f != nil && len(f.at) > 0 {
		oldest = min(oldest, f.oldest())
	}
	u := Update{Kind: KindWrite, ID: id, Oldest: uint64(oldest), PG: c.pgFields(pg), Session: w.session, Incarnation: w.inc, Chunk: op.c, Off: op.off, Len: op.n}
	a := core.Action{Kind: core.ActNetSend, Peer: c.at(c.node(lead))}
	a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendUpdate(nil, &u)))
	buf, err := ctx.Pool.AllocZeroed(dataBytes(op.off, op.n))
	if err != nil {
		panic(err)
	}
	copy(ctx.Pool.Bytes(buf)[op.off%core.BlockSize:], op.data)
	a.Msg.Buf = buf
	c.cl.sent[id] = buf
	return append(acts, a)
}

// pgReader reads the first 4 blocks of a chunk of a random PG at a random disk node every 5 to 25 ms, tagged with one of the last four tables or, half the time, with the node's own, as a client that missed tables with it would.
type pgReader struct {
	r    *readRun
	rng  *core.Rand
	next core.Tick
}

func (rd *pgReader) Ready() bool { return rd.r.d.s.Time() >= rd.next }

func (rd *pgReader) Next(ctx *core.Context, acts []core.Action) []core.Action {
	r, c := rd.r, rd.r.d.rcluster
	rd.next = c.s.Time() + 5_000 + core.Tick(rd.rng.Below(20_000))
	tbl := r.tables[len(r.tables)-1-int(rd.rng.Below(uint64(min(4, len(r.tables)))))]
	pg := core.PGID{Pool: testPool, Index: uint32(rd.rng.Below(4))}
	_, e := tbl.entry(pg)
	c.nextID++
	id := c.nextID
	read := Read{ID: id, PG: PGFields{Epoch: tbl.Epoch, PG: pg, Interval: e.Interval}, Chunk: chunkIn(pg, 4, uint32(rd.rng.Below(2))), Len: 4 * core.BlockSize}
	r.reads[id] = readVersion{pg: pg, chunk: read.Chunk}
	a := core.Action{Kind: core.ActNetSend, Peer: c.at(int(rd.rng.Below(uint64(len(c.reps)))))}
	if own := c.reps[a.Peer.Node].table; rd.rng.Chance(1, 2) {
		if _, e := own.entry(pg); e != nil {
			read.PG = PGFields{Epoch: own.Epoch, PG: pg, Interval: e.Interval}
		}
	}
	a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendRead(nil, &read)))
	return append(acts, a)
}

// runReads runs the read workload for 30 s of faults and 10 s after, failing t on a broken invariant registered with the simulator; with a plant, it checks only the plant's invariant and returns its first violation.
func runReads(t *testing.T, seed uint64, plant *readPlant) error {
	return runReadsWith(t, seed, false, plant)
}

// runReadsWith is runReads, with fence the second writer a new session, which writes once every
// node with a disk up holds the session table that fences the first.
func runReadsWith(t *testing.T, seed uint64, fence bool, plant *readPlant) error {
	return runReadRun(t, seed, fence, false, plant)
}

// runFuzzedReadRun is runReadsWith, with clients the writers chunk clients, and the protocol fuzzer fuzz makes, if any, beside them.
func runFuzzedReadRun(t *testing.T, seed uint64, fence, clients bool, fuzz func(*testing.T, *readRun) *fuzzer, plant *readPlant) error {
	set := noisy()
	r := &readRun{rng: core.NewRand(seed ^ 0x4ead), reads: map[core.RequestID]readVersion{}, writes: map[core.RequestID]incWrite{}, acked: map[chunkVersion]bool{}, faulted: -1,
		fence: fence, applied: map[*Store]map[uint64]bool{}, reqSession: map[opKey]uint64{}, verSession: map[chunkVersion]uint64{},
		nextReads: map[core.RequestID]core.ChunkID{}, lowRead: map[core.ChunkID]uint64{}}
	r.returns = r.rng.Chance(1, 2)
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	var geos []disklog.Geometry
	var edit func(*Config)
	if plant == nil && !clients {
		geos, edit = drawDisks(seed, 3, geo)
	}
	dups := set.DrawDups(seed ^ readsDups)
	d := newDClusterOnDisks(t, seed, set, !fence, edit, geos...)
	r.d, d.cut = d, map[int]bool{}
	c := d.rcluster
	c.cl.dups = dups
	c.tapeOn()
	for _, x := range d.a.rec.Disks() {
		d.faulty[x.ID] = true
	}
	if plant != nil && plant.set != nil {
		plant.set(r)
	}
	for n := range c.reps {
		c.reps[n].plant, c.reps[n].Store().plant = c.replicaPlants, c.storePlants
	}
	c.inv.Register(invOneReader, r.oneReader)
	c.cl.detach = func(b core.IOBuf) { c.s.Detach(c.client.Node, b) }
	c.inv.Register(invAppliedOnce, func() error { return c.cl.once })
	c.inv.Register(invStaleOnlyHeard, func() error { return c.cl.stale })
	r.epochs = watchEpochs(c, &d.a.rec)
	c.inv.Register(invReadVersion, func() error { return r.verErr })
	c.inv.Register(invReadMissing, func() error { return r.missErr })
	order := invIncarnation
	if fence {
		order = invLockOrder
		c.sessions = SessionTable{Next: 3, Live: []uint64{1, 2}}
		for n := range c.reps {
			c.reps[n].Store().SetSessions(c.sessions)
		}
		c.inv.Register(invFencedWrite, func() error { return r.fenceErr })
		c.inv.Register(invLockRead, func() error { return r.readErr })
	}
	c.inv.Register(order, func() error {
		if !r.ended {
			return nil
		}
		return c.incarnations(r.writes, order)
	})
	x := c.record()
	c.inv.Register(invLinearizable, func() error {
		if !r.ended {
			return nil
		}
		return x.check()
	})
	c.onPass = r.pass
	if fuzz != nil {
		r.fz = fuzz(t, r)
	}
	epochs := c.onEvent
	c.onEvent = func(d int, ev *core.Event, done bool) {
		if !done {
			r.read(d, ev)
		}
		epochs(d, ev, done)
	}
	if plant != nil {
		c.planted = true
		if plant.inv != "" {
			c.inv.Only(plant.inv)
		}
	}
	r.tables = append(r.tables, c.table)
	now := c.s.Time()
	die := now + 4_000_000 + core.Tick(r.rng.Below(8_000_000))
	first := &incWriter{r: r, rng: r.rng.Fork(), session: 1, inc: 1, start: now, stop: die, at: map[core.RequestID]core.Tick{}, ops: map[core.RequestID]faultOp{}, hello: true}
	second := &incWriter{r: r, rng: r.rng.Fork(), session: 1, inc: 2, start: die + core.Tick(r.rng.Below(1_000_000)), stop: now + 25_000_000, at: map[core.RequestID]core.Tick{}, ops: map[core.RequestID]faultOp{}}
	if fence {
		first.stop += core.Tick(r.rng.Below(2_000_000))
		second.session, second.start = 2, math.MaxInt64
	}
	var cn *clientNode
	if clients {
		cn = newClientNode(r, first, second)
		if r.sweep != nil {
			r.sweep.stop = cn.ws[1].stop - core.Tick(r.rng.Below(8_000_000))
			cn.ws[1].stop = math.MaxInt64
			c.inv.Register(invVolumeSwept, func() error {
				if !r.ended {
					return nil
				}
				return r.sweep.check(c)
			})
		}
	} else {
		c.addClient(first)
		c.addClient(second)
	}
	c.addClient(&pgReader{r: r, rng: r.rng.Fork()})
	if geos != nil {
		as := func() (uint64, uint64) {
			if c.s.Time() >= second.start {
				return second.session, second.inc
			}
			return first.session, first.inc
		}
		r.fill = &filler{c: c, as: as, shared: []map[core.RequestID]core.Tick{first.at, second.at}, at: map[core.RequestID]core.Tick{}}
		c.addClient(r.fill)
	}
	r.next = now + 1_000_000
	end := now + 30_000_000
	// A disk held down reports its sweep only once it rejoins and the punches reach it: one marked stalled a
	// SlowDiskWindow after it turns normal, one held by flap damping a FlapWindow after.
	for c.s.Time() < max(end, r.until)+10_000_000 || r.sweep != nil && !r.sweep.done() && c.s.Time() < end+40_000_000+FlapWindow {
		d.tend()
		if t := c.table; t.Epoch != r.tables[len(r.tables)-1].Epoch {
			r.tables = append(r.tables, t)
		}
		start := &second.start
		if clients {
			start = &cn.ws[1].start
		}
		if fence {
			r.tendSessions(die, start)
		}
		if clients {
			cn.tend()
			if r.sweep != nil {
				r.sweep.tend(r, cn)
			}
		} else if second.reissue == nil && c.s.Time() >= second.start {
			second.reissue = []faultOp{}
			for _, id := range slices.Sorted(maps.Keys(first.at)) {
				if _, done := c.cl.replies[id]; !done {
					second.reissue = append(second.reissue, first.ops[id])
				}
			}
		}
		r.back = slices.DeleteFunc(r.back, r.rejoined)
		switch now := c.s.Time(); {
		case r.faulted >= 0 && now >= r.until:
			r.heal()
		case r.faulted < 0 && len(r.back) == 0 && now >= r.next && now < end:
			r.inject()
		}
		if !c.step() {
			break
		}
		if c.found != nil {
			return c.found
		}
	}
	if r.verErr == nil {
		r.verErr = r.lost()
	}
	r.ended = true
	if err := c.inv.Check(); err != nil {
		if plant == nil {
			t.Fatal(err)
		}
		return err
	}
	return nil
}

// Property 1 of the epoch change model on replicas, and property 11: the read run's disk nodes are cut off, missing tables, paused, rebooted and slowed one at a time on noisy clocks; no two nodes may serve a PG's reads at once, no read returns a version neither acknowledged nor kept, or one a later interval dropped, and no acknowledged write of a dead client incarnation follows, in its chunk, an acknowledged write of its successor.
func TestNoPGServesReadsFromTwoPrimaries(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		if err := runReads(t, seed, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// Seed 313 of TestNoPGServesReadsFromTwoPrimaries: interval 5's recovery brought down member 2 its
// chunk's acknowledged 4.9, and the decision of interval 8 lists the two disks that held 4.9 as it
// was acknowledged, each for a dropped version above it, so the chunk is unfound while disk 2 is
// down. Disk 2 is its source, though it held 4.9 only from the recovery.
func TestReadRunSeed313RecoveredCopyIsASource(t *testing.T) {
	t.Parallel()
	if err := runReads(t, 313, nil); err != nil {
		t.Fatal(err)
	}
}

// Seed 0 of TestNoPGServesReadsFromTwoPrimaries: node 1, rebooted at 24.6 s, leads PG 0 again
// and answers a read of a chunk its missing list holds, at 32.9 s, missing, while node 2 holds the
// chunk and min_live holds; earlier, node 2 answers a read sent under an old table missing as a
// member listing the chunk. A client takes missing as final, so a mount fails the read with EIO.
func TestReadRunSeed0RefusesAReadOfAListedChunk(t *testing.T) {
	t.Parallel()
	if err := runReads(t, 0, nil); err != nil {
		t.Fatal(err)
	}
}

// The read run's writers as two sessions: the first is fenced when it dies, and the second, its
// locks' next holder, writes once every node with a disk up holds the fence. No store orders a
// write of the fenced session once it holds the fence, and every write of the first that completes
// is ordered, in its chunk, before every write of the second.
func TestNoFencedSessionsWriteIsApplied(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		if err := runReadsWith(t, seed, true, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// Seed 66 of TestNoFencedSessionsWriteIsApplied, disk 1 drawn small (49 segments of 256 KiB) and
// filled: PG 2's primary, disk 2, keeps 0x300000005 of chunk {1 7 58}, the newest acknowledged,
// which disks 2 and 3 list, with disk 1, down and full, its source; at 20.56 s disk 1 restarts. Not
// serving, it is still a source, as an up member not running is, until the interval it asks for.
func TestFencedReadRunSeed66KeepsASourceOfAChunkWhoseCleanCopyIsOnADownDisk(t *testing.T) {
	t.Parallel()
	if err := runReadsWith(t, 66, true, nil); err != nil {
		t.Fatal(err)
	}
}

// Seed 24 of TestNoPGServesReadsFromTwoPrimaries, disk 2 drawn small (46 segments) and full: at
// 33.59 s PG 1's primary, disk 3, activates keeping 0x400000002 of chunk {1 7 0}, the newest
// acknowledged, which disks 1 and 3 list; disk 2, down for a full log since before a restart, holds
// it only gated, its index mapping 0x20000002c. Its peering report counts the gated version, so the
// decision finds the chunk, and the chunk turns unfound once disk 2 answers a recovery read with
// 0x20000002c.
func TestReadRunSeed24KeepsASourceOfAChunkAFullDiskOnceHeld(t *testing.T) {
	t.Parallel()
	if err := runReads(t, 24, nil); err != nil {
		t.Fatal(err)
	}
}

// Seed 246 of TestNoPGServesReadsFromTwoPrimaries, disk 1 drawn small and full: PG 0's peering of
// interval 14 takes disk 1's reply, down and full, holding 0x100000014 of chunk {1 7 75} clean, which
// disks 2 and 3 list; disk 1 restarts at 22.92 s, before the decision, and comes back saying full no
// more. The primary activates at 22.96 s, before the interval disk 1 asks for, with disk 1 its source;
// disk 1, full no more, answers its recovery read missing, so it is no source in that interval, and
// the run's reads stay right.
func TestReadRunSeed246KeepsAFullSourceThatRestartedNotFull(t *testing.T) {
	t.Parallel()
	if err := runReads(t, 246, nil); err != nil {
		t.Fatal(err)
	}
}

// Seed 243 of TestNoFencedSessionsWriteIsApplied: a cut takes nodes 0 and 2 while disk 2 is down,
// so the detector marks every disk of the PG down and it has no primary when the second writer
// starts. The writer, ready with nothing to send, held the simulated clock still for good.
func TestFencedReadRunSeed243WaitsForAPrimary(t *testing.T) {
	t.Parallel()
	if err := runReadsWith(t, 243, true, nil); err != nil {
		t.Fatal(err)
	}
}

// Seed 126 of TestNoPGServesReadsFromTwoPrimaries, a disk drawn small and full: a recovery write's
// answer releases a held write, which the store orders and fails for room in the same call, while
// the replica is taking the store's answers. It took the refusal before the order, which then found
// no version (#109).
func TestReadRunSeed126TakesAnOrderBeforeItsRefusal(t *testing.T) {
	t.Parallel()
	if err := runReads(t, 126, nil); err != nil {
		t.Fatal(err)
	}
}

// Seed 470 of TestNoPGServesReadsFromTwoPrimaries, disk 1 drawn small and full: activation takes
// two held writes of chunk {1 7 63}. The store orders the first as 0x200000001, fails it for room
// and forgets the chunk, then orders the second as 0x200000001 too, before the replica heard of the
// failure, and the primary sent both to its members (#109).
func TestReadRunSeed470OrdersNothingPastItsOwnFailure(t *testing.T) {
	t.Parallel()
	if err := runReads(t, 470, nil); err != nil {
		t.Fatal(err)
	}
}

// Seed 419 of TestNoFencedSessionsWriteIsApplied: the failure of seed 470 of the read run, on chunk
// {1 7 77}.
func TestFencedReadRunSeed419OrdersNothingPastItsOwnFailure(t *testing.T) {
	t.Parallel()
	if err := runReadsWith(t, 419, true, nil); err != nil {
		t.Fatal(err)
	}
}

// Each planted bug breaks its invariant, checked alone, at a seed of the first 200 on the real control plane: the epoch change model's neg-fence-on-arrival (5 of 200), a primary that checks a write's incarnation as it arrives rather than as its store orders it, so that a dead incarnation's write held on a chunk the primary lacks is ordered after its successor's, here with listerOrders, as the successor's whole-block write would otherwise wait behind it while the primary lists the chunk; a primary that commits a version once its own log holds it (134 of 200), so that a read returns a version the next interval drops; the model's neg-serve-refused (103 of 200), a primary that maps the versions it refuses, so that a read returns one neither acknowledged nor kept; its neg-serve-after-other-primary (19 of 200), a primary that keeps serving into a new interval though another primary led the PG since, so that a read returns bytes no order of its chunk's history fits; and a member above the kept version left off the missing list (20 of 200).
// With the writers as two sessions, on the stand-in, the sessions model's neg-check-on-arrival (2 of 500), the same
// primary, orders a fenced session's write that waited in its store as the fence came; and its
// neg-replica-no-check (124 of 500), a member that takes a replicated write without checking its
// session, logs one its primary ordered before the fence reached it.
func TestPlantedReadBugsBreakTheReadRun(t *testing.T) {
	t.Parallel()
	budget := seeds.Budget{Seeds: plantBudget}
	for _, p := range []struct {
		name  string
		seed  uint64
		n     int
		fence bool
		readPlant
	}{
		{"incarnation checked on arrival", 65, seeds.For(1, 100), false, readPlant{inv: invIncarnation, set: func(r *readRun) { r.d.replicaPlants.fenceOnArrival, r.d.replicaPlants.listerOrders = true, true }}},
		{"commit on the primary's own log", 0, seeds.For(61, 99), false, readPlant{inv: invReadVersion, set: func(r *readRun) { r.d.replicaPlants.commitOnOwnLog = true }}},
		{"a refused version served", 0, seeds.For(54, 99), false, readPlant{inv: invReadVersion, set: func(r *readRun) { r.d.replicaPlants.serveRefused = true }}},
		{"served on after another primary led", 12, seeds.For(12, 99), false, readPlant{inv: invLinearizable, set: func(r *readRun) { r.d.replicaPlants.serveAfterOther = true }}},
		{"a member above the kept version left off the list", 27, seeds.For(11, 99), false, readPlant{inv: invLinearizable, set: func(r *readRun) { r.d.replicaPlants.noListAbove = true }}},
		{"session checked on arrival", 184, seeds.For(2, 500), true, readPlant{inv: invFencedWrite, set: func(r *readRun) { r.d.replicaPlants.fenceOnArrival = true }}},
		{"member takes a fenced session's write", 5, seeds.For(37, 99), true, readPlant{inv: invFencedWrite, set: func(r *readRun) { r.d.replicaPlants.memberNoFence = true }}},
	} {
		if !seeds.Catch(t, &budget, p.seed, p.n, func(seed uint64) (bool, error) { return breaks(runReadsWith(t, seed, p.fence, &p.readPlant), p.inv) }) {
			t.Errorf("%s: no seed of %d from %d broke %q", p.name, p.n, p.seed, p.inv)
		}
	}
}
