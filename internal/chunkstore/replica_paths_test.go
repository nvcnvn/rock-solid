package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

func cloneTable(t Table) Table {
	t.Pools = slices.Clone(t.Pools)
	for i := range t.Pools {
		p := &t.Pools[i]
		p.PGs = slices.Clone(p.PGs)
		for j := range p.PGs {
			p.PGs[j].Members = slices.Clone(p.PGs[j].Members)
			p.PGs[j].Past = slices.Clone(p.PGs[j].Past)
		}
	}
	return t
}

// next is the cluster's table one epoch on, recording the activations and recovered intervals its primaries reported as the control plane does, edited by edit.
func (c *rcluster) next(edit func(t *Table)) Table {
	t := cloneTable(c.table)
	t.Epoch++
	for _, a := range c.activations {
		if _, e := t.entry(a.PG); e != nil && a.Interval > e.Activated && a.Interval <= e.Interval {
			e.Activated = a.Interval
			e.Past = slices.DeleteFunc(e.Past, func(p PastInterval) bool { return p.Interval < a.Interval })
		}
	}
	for _, r := range c.recovered {
		if _, e := t.entry(r.PG); e != nil && r.Interval == e.Interval &&
			!slices.ContainsFunc(c.asks, func(a PGFields) bool { return a.PG == r.PG && a.Interval == r.Interval }) {
			e.Recovered, e.Left = true, nil
		}
	}
	edit(&t)
	for i := range t.Pools {
		for j := range t.Pools[i].PGs {
			e := &t.Pools[i].PGs[j]
			if _, was := c.table.entry(core.PGID{Pool: t.Pools[i].ID, Index: uint32(j)}); was != nil && was.Interval != e.Interval {
				e.Left = leftBehind(e.Left, was, e.Members, placementPlants{})
			}
		}
	}
	return t
}

// mark sets disk's mark in pg and starts the PG's next interval.
func mark(t *Table, pg core.PGID, disk uint32, m Mark) {
	_, e := t.entry(pg)
	setInterval(t, pg, e.Interval+1)
	for i := range e.Members {
		if e.Members[i].Disk == disk {
			e.Members[i].Mark = m
		}
	}
}

// setInterval starts interval k of pg, listing the interval it ends among the past ones.
func setInterval(t *Table, pg core.PGID, k uint32) {
	_, e := t.entry(pg)
	e.Past = append(e.Past, PastInterval{Interval: e.Interval, MinLive: t.pool(pg.Pool).MinLive, Members: slices.Clone(e.Members)})
	e.Interval, e.Recovered = k, false
}

func TestThePrimaryFansOutWhileItLogs(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	mark := len(c.passes[0])
	c.write(pg0, chunkIn(pg0, 4, 0), 0, []byte{1})
	c.settle()
	for _, acts := range c.passes[0][mark:] {
		update := func(a core.Action) bool {
			return a.Kind == core.ActNetSend && !a.Reply && Kind(a.Msg.Body[1]) == KindReplicaWrite
		}
		sends := slices.IndexFunc(acts, update)
		if sends < 0 {
			continue
		}
		peers := 0
		for _, a := range acts {
			if update(a) {
				peers |= 1 << a.Peer.Node
			}
		}
		if peers != 0b110 || !slices.ContainsFunc(acts, func(a core.Action) bool { return a.Kind == core.ActDiskWrite }) {
			t.Fatalf("the pass that ordered the write sends to nodes %b and writes the disk: %v", peers, acts)
		}
		return
	}
	t.Fatal("the primary sent nothing")
}

func TestAWriteWaitsForEveryLiveMember(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.write(pg0, ch, 0, []byte{1})
	c.settle()
	c.s.Partition(0, 2, false)
	w := c.write(pg0, ch, 0, []byte{2})
	c.runFor(100_000)
	if _, ok := c.cl.replies[w]; ok {
		t.Fatal("acknowledged without the cut-off member")
	}
	if c.newest(1, ch) != MakeVersion(1, 2) || c.newest(0, ch) != MakeVersion(1, 2) {
		t.Fatalf("the reachable members hold %#x and %#x", c.newest(0, ch), c.newest(1, ch))
	}
	if got := c.readNow(pg0, ch, 0, 1); got[0] != 1 {
		t.Fatalf("a read while 1.2 is pending returns %d, want 1.1's", got[0])
	}
}

func TestMinLiveAndMaintenance(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		replicas int
		minLive  uint8
		marks    []Mark
		ok       bool
		holders  int
	}{
		{"rep3, min_live 2, one down", 3, 2, []Mark{MarkUp, MarkUp, MarkDown}, true, 2},
		{"rep3, two down", 3, 2, []Mark{MarkUp, MarkDown, MarkDown}, false, 0},
		{"rep2, min_live 2, one down", 2, 2, []Mark{MarkUp, MarkDown}, false, 0},
		{"rep2, that node in maintenance", 2, 2, []Mark{MarkUp, MarkMaint}, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tbl := rtable(4, tc.minLive)
			p := &tbl.Pools[0]
			p.Replicas = uint8(tc.replicas)
			_, e := tbl.entry(pg0)
			e.Members = e.Members[:tc.replicas]
			for i, m := range tc.marks {
				e.Members[i].Mark = m
			}
			c := newRCluster(t, tbl)
			ch := chunkIn(pg0, 4, 0)
			w := c.write(pg0, ch, 0, []byte{7})
			c.settle()
			rp := c.reply(w)
			if (rp.Status == StatusOK) != tc.ok {
				t.Fatalf("answered %+v", rp)
			}
			if !tc.ok && (rp.Status != StatusRefused || rp.Interval != 1) {
				t.Fatalf("refused as %+v", rp)
			}
			holders := 0
			for d := range 3 {
				if c.newest(d, ch) != 0 {
					holders++
				}
			}
			if holders != tc.holders {
				t.Fatalf("%d disks hold the write, want %d", holders, tc.holders)
			}
		})
	}
}

// A member whose table has PG 7 in interval 42 accepts only messages tagged 42, and fetches a newer table before it judges a higher tag.
func TestAMemberAcceptsOnlyThePGsCurrentInterval(t *testing.T) {
	t.Parallel()
	pg7 := core.PGID{Pool: testPool, Index: 7}
	tbl := rtable(8, 2)
	tbl.Epoch = 10
	setInterval(&tbl, pg7, 42)
	c := newRCluster(t, tbl)
	member := 2 // PG 7 is led by disk 2 and has disks 3 and 1 as members.
	ch := chunkIn(pg7, 8, 0)
	ver := MakeVersion(42, 0)
	send := func(epoch uint64, tag uint32) core.RequestID {
		ver++
		c.nextID++
		id := c.nextID
		u := Update{Kind: KindReplicaWrite, ID: id, PG: PGFields{Epoch: epoch, PG: pg7, Interval: tag}, Chunk: ch, Len: core.BlockSize, Version: ver}
		c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
			a := core.Action{Kind: core.ActNetSend, Peer: c.at(member)}
			a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendUpdate(nil, &u)))
			a.Msg.Buf, _ = ctx.Pool.AllocZeroed(core.BlockSize)
			c.cl.sent[id] = a.Msg.Buf
			return append(acts, a)
		})
		c.settle()
		return id
	}
	for _, epoch := range []uint64{9, 11} {
		if rp := c.reply(send(epoch, 42)); rp.Status != StatusOK {
			t.Fatalf("tag 42 at sender epoch %d: %+v", epoch, rp)
		}
	}
	if rp := c.reply(send(12, 41)); rp.Status != StatusRefused || rp.Epoch != 10 || rp.Interval != 42 {
		t.Fatalf("tag 41: %+v", rp)
	}
	id := send(12, 43)
	if _, ok := c.cl.replies[id]; ok || c.fetch[member] != 12 {
		t.Fatalf("tag 43 from epoch 12: answered before a fetch (asked for %d)", c.fetch[member])
	}
	c.publish(c.next(func(t *Table) { t.Epoch = 12; setInterval(t, pg7, 43) }), true)
	c.settle()
	if rp := c.reply(id); rp.Status != StatusRefused || rp.Interval != 43 {
		t.Fatalf("tag 43 as PG 7 comes to 43, no list of it persisted: %+v", rp)
	}
	if rp := c.reply(send(12, 43)); rp.Status != StatusOK {
		t.Fatalf("tag 43 once PG 7 is active in 43: %+v", rp)
	}
	id = send(13, 44)
	c.publish(c.next(func(t *Table) { t.Epoch = 13; setInterval(t, pg7, 45) }), true)
	c.settle()
	if rp := c.reply(id); rp.Status != StatusRefused || rp.Interval != 45 {
		t.Fatalf("tag 44 once PG 7 is at 45: %+v", rp)
	}
	if rp := c.reply(send(12, 46)); rp.Status != StatusRefused || rp.Interval != 45 {
		t.Fatalf("tag 46 from an older table: %+v", rp)
	}
}

// Primary B's term began in interval 42 and PG 7 is at 44 after two replica swaps.
func TestClientWritesAreTakenWithinThePrimarysTerm(t *testing.T) {
	t.Parallel()
	pg7 := core.PGID{Pool: testPool, Index: 7}
	tbl := rtable(8, 2)
	setInterval(&tbl, pg7, 42)
	c := newRCluster(t, tbl)
	c.publish(c.next(func(t *Table) { mark(t, pg7, 3, MarkDown) }), true)
	c.publish(c.next(func(t *Table) { mark(t, pg7, 3, MarkUp) }), true)
	ch := chunkIn(pg7, 8, 0)
	tag := func(k uint32) core.RequestID {
		return c.update(PGFields{Epoch: c.table.Epoch, PG: pg7, Interval: k}, ch, 0, []byte{byte(k)}, 0, nil)
	}
	ws := []core.RequestID{tag(42), tag(43), tag(44)}
	refused := tag(41)
	c.settle()
	for i, w := range ws {
		if rp := c.reply(w); rp.Status != StatusOK || rp.Version != MakeVersion(44, uint32(i+1)) {
			t.Fatalf("tag %d: %+v", 42+i, rp)
		}
	}
	if rp := c.reply(refused); rp.Status != StatusRefused || rp.Interval != 44 {
		t.Fatalf("tag 41: %+v", rp)
	}
	c.update(PGFields{Epoch: c.table.Epoch + 1, PG: pg7, Interval: 45}, ch, 0, []byte{45}, 0, nil)
	c.settle()
	if c.fetch[1] != c.table.Epoch+1 {
		t.Fatalf("tag 45 asked for table %d", c.fetch[1])
	}
}

func TestAWriteOfAnOlderIncarnationIsRefused(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
		a := core.Action{Kind: core.ActNetSend, Peer: c.at(0)}
		a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendHello(nil, &Hello{ID: 99, Session: 1, Incarnation: 2})))
		return append(acts, a)
	})
	w := c.write(pg0, ch, 0, []byte{1})
	c.settle()
	if rp := c.reply(w); rp.Status != StatusRefused {
		t.Fatalf("incarnation 1 after 2's hello: %+v", rp)
	}
	w = c.update(c.pgFields(pg0), ch, 0, []byte{1}, 0, func(u *Update) { u.Version = 1<<32 | 5 })
	c.settle()
	if rp, ok := c.cl.replies[w]; ok || c.reps[0].st.Newest(testPool, ch) != 0 {
		t.Fatalf("incarnation 1 carrying a version, after 2's hello: answered %v %+v, newest %#x", ok, rp, c.reps[0].st.Newest(testPool, ch))
	}
	w = c.update(c.pgFields(pg0), ch, 0, []byte{1}, 0, func(u *Update) { u.Incarnation = 2 })
	c.settle()
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("incarnation 2: %+v", rp)
	}
}

func (c *rcluster) setSessions(t SessionTable, disks ...int) {
	c.sessions = t
	for _, d := range disks {
		c.call(d, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetSessions(ctx, t, c.sessionAsks[d], out) })
	}
}

func TestAWriteFromASessionNewerThanTheTableWaitsForIt(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	w := c.update(c.pgFields(pg0), ch, 0, []byte{1}, 0, func(u *Update) { u.Session = 2 })
	c.settle()
	if _, ok := c.cl.replies[w]; ok || c.sessionAsks[0] == 0 {
		t.Fatalf("a write of session 2 before the table knew it: answered %v, %d asks", ok, c.sessionAsks[0])
	}
	c.setSessions(SessionTable{Version: 1, Next: 3, Live: []uint64{1, 2}}, 0, 1, 2)
	c.settle()
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("session 2 once the table knew it: %+v", rp)
	}
}

func TestAWriteFromASessionNoFetchedTableKnowsIsRefused(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	w := c.update(c.pgFields(pg0), ch, 0, []byte{1}, 0, func(u *Update) { u.Session = 5 })
	c.settle()
	t3 := SessionTable{Version: 1, Next: 3, Live: []uint64{1, 2}}
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetSessions(ctx, t3, 0, out) })
	c.settle()
	if _, ok := c.cl.replies[w]; ok {
		t.Fatal("a write of session 5 answered on a table sent unasked")
	}
	c.setSessions(t3, 0)
	c.settle()
	if rp := c.reply(w); rp.Status != StatusRefused {
		t.Fatalf("session 5, which a table read since it waited does not know: %+v", rp)
	}
}

func TestWritesWaitingForASessionTableAreCapped(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	var ws []core.RequestID
	for range maxSessionWaits + 1 {
		ws = append(ws, c.update(c.pgFields(pg0), ch, 0, []byte{1}, 0, func(u *Update) { u.Session = 5 }))
	}
	c.settle()
	for i, w := range ws {
		if rp, ok := c.cl.replies[w]; ok != (i == maxSessionWaits) || ok && rp.Status != StatusRefused {
			t.Fatalf("write %d of session 5 before the table knew it: answered %v %+v", i, ok, rp)
		}
	}
}

func TestAMemberKeepsOneCopyOfAResentWriteWaitingForASessionTable(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	session2 := func(u *Update) { u.Session = 2 }
	first, again := c.replicaWrite(1, ch, MakeVersion(1, 1), session2), c.replicaWrite(1, ch, MakeVersion(1, 1), session2)
	c.settle()
	if n := c.reps[1].sessionWaits(); n != 1 {
		t.Fatalf("the member keeps %d copies of a write sent it twice", n)
	}
	c.setSessions(SessionTable{Version: 1, Next: 3, Live: []uint64{1, 2}}, 1)
	c.settle()
	if rp, ok := c.cl.replies[first]; ok || c.reply(again).Status != StatusOK {
		t.Fatalf("the first copy answered %v %+v, the second %+v", ok, rp, c.reply(again))
	}
}

func TestAFencedSessionsWriteIsRefused(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.setSessions(SessionTable{Version: 1, Next: 3, Live: []uint64{2}}, 0, 1, 2)
	w := c.write(pg0, ch, 0, []byte{1})
	c.settle()
	if rp := c.reply(w); rp.Status != StatusRefused {
		t.Fatalf("a fenced session's write: %+v", rp)
	}
}

func TestAFencedSessionsWriteIsRefusedBeforeItsStoreReadsABase(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.write(pg0, ch, 0, make([]byte, core.BlockSize))
	c.settle()
	c.setSessions(SessionTable{Version: 1, Next: 3, Live: []uint64{2}}, 0)
	c.s.Node(0).Disk(0).Hang(true)
	w := c.write(pg0, ch, 6, []byte{1})
	c.runFor(ResendAfter)
	if rp := c.reply(w); rp.Status != StatusRefused {
		t.Fatalf("a fenced session's partial write with the primary's disk hung: %+v", rp)
	}
}

// A write waiting in the primary's store for its base as its session is fenced is judged again when the store orders it; the
// sessions model's neg-check-on-arrival, the fenceOnArrival plant, orders it.
func TestAWriteItsStoreHoldsAsItsSessionIsFencedIsRefused(t *testing.T) {
	t.Parallel()
	for _, planted := range []bool{false, true} {
		c := newRCluster(t, rtable(4, 2))
		c.reps[0].plant.fenceOnArrival = planted
		ch := chunkIn(pg0, 4, 0)
		c.okWrite(ch, 0, block(0))
		c.s.Node(0).Disk(0).Hang(true)
		w := c.write(pg0, ch, 6, []byte{1})
		c.runFor(ResendAfter)
		c.setSessions(SessionTable{Version: 1, Next: 3, Live: []uint64{2}}, 0)
		c.s.Node(0).Disk(0).Hang(false)
		c.settle()
		want := StatusRefused
		if planted {
			want = StatusOK
		}
		if rp := c.reply(w); rp.Status != want {
			t.Errorf("fenceOnArrival %v: the write answered %+v, not status %v", planted, rp, want)
		}
	}
}

// The member's own check on arrival is not observable here: a replicated write carries whole
// blocks, so its store reads no base and judges the session before any disk I/O. Only a store whose
// admission holds the write, with its log nearly full and the cleaner running, judges it later.
func TestAMemberRefusesAFencedSessionsReplicatedWrite(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.setSessions(SessionTable{Version: 1, Next: 2}, 1)
	c.write(pg0, ch, 0, []byte{1})
	c.settle()
	if c.reps[0].st.Newest(testPool, ch) == 0 || c.reps[2].st.Newest(testPool, ch) == 0 || c.reps[1].st.Newest(testPool, ch) != 0 {
		t.Fatalf("newest versions %#x %#x %#x, the member that fenced the session holding one", c.reps[0].st.Newest(testPool, ch), c.reps[1].st.Newest(testPool, ch), c.reps[2].st.Newest(testPool, ch))
	}
}

// A member holding a table that names a newer incarnation of the writer's session refuses the
// older one's replicated write, as for a fenced session.
func TestAMemberRefusesAnOlderIncarnationsReplicatedWrite(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.setSessions(SessionTable{Version: 1, Next: 2, Live: []uint64{1}, Incs: []uint64{2}}, 1)
	c.write(pg0, ch, 0, []byte{1})
	c.settle()
	if c.reps[0].st.Newest(testPool, ch) == 0 || c.reps[2].st.Newest(testPool, ch) == 0 || c.reps[1].st.Newest(testPool, ch) != 0 {
		t.Fatalf("newest versions %#x %#x %#x, the member whose table names incarnation 2 holding one", c.reps[0].st.Newest(testPool, ch), c.reps[1].st.Newest(testPool, ch), c.reps[2].st.Newest(testPool, ch))
	}
}

func TestReadsSeeOnlyCommittedVersions(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.write(pg0, ch, 0, []byte{1})
	c.settle()
	c.s.Partition(0, 2, false)
	c.write(pg0, ch, 0, []byte{2})
	c.runFor(100_000)
	if got := c.readNow(pg0, ch, 0, 1); got[0] != 1 {
		t.Fatalf("read %d while 1.2 is pending", got[0])
	}
	c.nextID++
	id := c.nextID
	rd := Read{ID: id, PG: c.pgFields(pg0), Chunk: ch, Len: 1, HasAt: true, At: MakeVersion(1, 2)}
	c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
		a := core.Action{Kind: core.ActNetSend, Peer: core.NodeID{Node: 1}}
		a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendRead(nil, &rd)))
		return append(acts, a)
	})
	c.runFor(100_000)
	if rp := c.reply(id); rp.Status == StatusOK {
		t.Fatalf("a member served at_ver of a version it holds pending: %+v", rp)
	}
}

func TestVersionsFollowThePGsInterval(t *testing.T) {
	t.Parallel()
	tbl := rtable(4, 2)
	setInterval(&tbl, pg0, 7)
	c := newRCluster(t, tbl)
	ch := chunkIn(pg0, 4, 0)
	w := c.write(pg0, ch, 0, []byte{1})
	c.settle()
	if rp := c.reply(w); rp.Version != MakeVersion(7, 1) {
		t.Fatalf("first write in interval 7: %+v", rp)
	}
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
	w = c.write(pg0, ch, 0, []byte{2})
	c.settle()
	if rp := c.reply(w); rp.Version != MakeVersion(8, 1) {
		t.Fatalf("first write in interval 8, after 7.1: %+v", rp)
	}
}

// A member that moved to a newer interval refuses 1.2; it fails with 1.3, ordered after it, and neither is mapped. A cut to the member, healed once both are ordered, has it refuse them only then.
func TestAFailedVersionFailsTheLaterOnesOfItsChunk(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.write(pg0, ch, 0, []byte{1})
	c.settle()
	newer := c.next(func(t *Table) { setInterval(t, pg0, 2) })
	c.call(2, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, newer, out) })
	c.s.Partition(0, 2, false)
	w2 := c.write(pg0, ch, 0, []byte{2})
	w3 := c.write(pg0, ch, core.BlockSize, []byte{3})
	c.runFor(20_000)
	c.s.Heal(0, 2)
	c.settle()
	for _, w := range []core.RequestID{w2, w3} {
		if rp := c.reply(w); rp.Status != StatusRefused || rp.Epoch != 2 || rp.Interval != 2 {
			t.Fatalf("answered %+v, want refused with the member's table", rp)
		}
	}
	if c.fetch[0] != 2 {
		t.Fatalf("the primary asked for table %d", c.fetch[0])
	}
	if got := c.readNow(pg0, ch, 0, 1); got[0] != 1 {
		t.Fatalf("read %d after both failed", got[0])
	}
	if c.newest(1, ch) != MakeVersion(1, 3) || c.newest(0, ch) != MakeVersion(1, 3) {
		t.Fatalf("newest %#x and %#x, want 1.3 logged", c.newest(0, ch), c.newest(1, ch))
	}
}

func TestAMemberLogsAVersionSentAgainOnce(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	send := func() core.RequestID {
		c.nextID++
		id := c.nextID
		u := Update{Kind: KindReplicaWrite, ID: id, PG: c.pgFields(pg0), Chunk: ch, Len: core.BlockSize, Version: MakeVersion(1, 1)}
		c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
			a := core.Action{Kind: core.ActNetSend, Peer: core.NodeID{Node: 1}}
			a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendUpdate(nil, &u)))
			a.Msg.Buf, _ = ctx.Pool.AllocZeroed(core.BlockSize)
			c.cl.sent[id] = a.Msg.Buf
			return append(acts, a)
		})
		return id
	}
	mark := len(c.passes[1])
	first, again := send(), send()
	c.settle()
	for _, id := range []core.RequestID{first, again} {
		if rp := c.reply(id); rp.Status != StatusOK || rp.Version != MakeVersion(1, 1) {
			t.Fatalf("answered %+v", rp)
		}
	}
	writes := 0
	for _, acts := range c.passes[1][mark:] {
		for _, a := range acts {
			if a.Kind == core.ActDiskWrite && a.Len >= 2*core.BlockSize {
				writes++
			}
		}
	}
	if writes != 1 {
		t.Fatalf("the member wrote %d records of data", writes)
	}
}

// expect_ver is compared with the chunk's newest ordered version, pending ones included.
func TestExpectVerIsComparedWithTheNewestOrderedVersion(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.write(pg0, ch, 0, []byte{1})
	c.settle()
	c.s.Partition(0, 2, false)
	c.write(pg0, ch, 0, []byte{2})
	c.runFor(100_000)
	c.s.Heal(0, 2)
	expect := func(v uint64) core.RequestID {
		return c.update(c.pgFields(pg0), ch, 0, []byte{3}, 0, func(u *Update) { u.HasExpect, u.Expect = true, v })
	}
	stale := expect(MakeVersion(1, 1))
	c.runFor(100_000)
	if rp := c.reply(stale); rp.Status != StatusMismatch {
		t.Fatalf("expect_ver 1.1 with 1.2 pending: %+v", rp)
	}
	expect(MakeVersion(1, 2))
	c.runFor(100_000)
	if v := c.newest(0, ch); v != MakeVersion(1, 3) {
		t.Fatalf("expect_ver 1.2 with 1.2 pending was not ordered: newest %#x", v)
	}
}

// P3: member C (disk 3) is removed from PG 0 in interval 2 and added back in interval 3 before
// any recovery: a replicated write tagged 1 that reaches C only then, as from its primary, is
// refused, and C logs nothing of it.
func TestAMemberRemovedAndAddedBackRefusesItsOldInterval(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	old := c.pgFields(pg0)
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = e.Members[:2]
	}), true)
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 3)
		_, e := t.entry(pg0)
		e.Members = append(e.Members, Member{Disk: 3})
	}), true)
	c.nextID++
	id := c.nextID
	u := Update{Kind: KindReplicaWrite, ID: id, PG: old, Chunk: ch, Len: core.BlockSize, Version: MakeVersion(1, 1)}
	c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
		a := core.Action{Kind: core.ActNetSend, Peer: core.NodeID{Node: 2}}
		a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendUpdate(nil, &u)))
		a.Msg.Buf, _ = ctx.Pool.AllocZeroed(core.BlockSize)
		c.cl.sent[id] = a.Msg.Buf
		return append(acts, a)
	})
	c.settle()
	if rp := c.reply(id); rp.Status != StatusRefused || rp.Interval != 3 {
		t.Fatalf("a write tagged 1 at C, back in interval 3: %+v", rp)
	}
	if v := c.newest(2, ch); v != 0 {
		t.Fatalf("C holds %#x", v)
	}
}
