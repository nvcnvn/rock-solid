package chunkstore

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
)

// pg2Table is the epoch change model's PG 2: one rep2 pool with min_live 2 whose one PG has disks 2 and 3, led by disk 2, beside a disk 1 in no PG.
func pg2Table() Table {
	return Table{Epoch: 1, Pools: []PoolTable{{ID: testPool, Replicas: 2, MinLive: 2, PGs: []PGEntry{{Members: []Member{{Disk: 2}, {Disk: 3}}, Interval: 1}}}}}
}

// members starts pg0's next interval with members ms.
func members(ms ...Member) func(t *Table) {
	return func(t *Table) {
		_, e := t.entry(pg0)
		setInterval(t, pg0, e.Interval+1)
		e.Members = ms
	}
}

// hand makes t the cluster's table and hands it to the replicas on nodes alone, the others cut off from the control plane.
func (c *rcluster) hand(t Table, nodes ...int) {
	c.table = t
	for _, n := range nodes {
		c.call(n, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, t, out) })
	}
}

// hello sends node n a hello of session 1's incarnation inc.
func (c *rcluster) hello(n int, inc uint64) {
	c.nextID++
	h := Hello{ID: c.nextID, Session: 1, Incarnation: inc}
	c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
		a := core.Action{Kind: core.ActNetSend, Peer: c.at(n)}
		a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendHello(nil, &h)))
		return append(acts, a)
	})
}

// incWrite sends pg0's primary a whole-block write of block 0 of ch filled with fill from session 1's incarnation inc, noting it in writes.
func (c *rcluster) incWrite(writes map[core.RequestID]incWrite, ch core.ChunkID, inc uint64, fill byte) core.RequestID {
	data := make([]byte, core.BlockSize)
	for i := range data {
		data[i] = fill
	}
	id := c.update(c.pgFields(pg0), ch, 0, data, 0, func(u *Update) { u.Incarnation = inc })
	writes[id] = incWrite{inc: inc, chunk: ch}
	return id
}

// reorderTrace is neg-reorder-after-other-primary's trace: primary P (disk 2) holds a dead incarnation's write W while it peers cut off from member Q (disk 3); interval 3 makes Q primary with P in maintenance, and the successor, which P never hears from, has its reissue W′ and its next write W2 acknowledged there; interval 4 makes P primary again.
func reorderTrace(t *testing.T, plant bool) error {
	c := newRCluster(t, pg2Table())
	c.replicaPlants.reorderAfterOther = plant
	for _, r := range c.reps {
		r.plant = c.replicaPlants
	}
	writes := map[core.RequestID]incWrite{}
	c.planted = true
	c.inv.Register(invIncarnation, func() error { return c.incarnations(writes, invIncarnation) })
	ch := chunkIn(pg0, 1, 0)
	p, q, client := 1, 2, c.client.Node
	c.s.Partition(uint32(p), uint32(q), false)
	c.hand(c.next(members(Member{Disk: 2}, Member{Disk: 3})), p)
	c.runFor(100_000)
	w := c.incWrite(writes, ch, 1, 1)
	c.runFor(100_000)
	if i := c.reps[p].lead(pg0); i < 0 || len(c.reps[p].leads[i].held) != 1 {
		t.Fatal("P holds no write")
	}
	c.s.Partition(uint32(p), client, false)
	c.hand(c.next(members(Member{Disk: 3}, Member{Disk: 2, Mark: MarkMaint})), 0, q)
	c.untilActive()
	c.hello(q, 2)
	for fill := byte(2); fill <= 3; fill++ {
		id := c.incWrite(writes, ch, 2, fill)
		c.until(id)
		if rp := c.reply(id); rp.Status != StatusOK {
			t.Fatalf("incarnation 2's write answered %+v", rp)
		}
	}
	c.s.Heal(uint32(p), uint32(q))
	c.s.Heal(uint32(p), client)
	c.hand(c.next(members(Member{Disk: 2}, Member{Disk: 3})), 0, p, q)
	c.settle()
	if _, ok := c.cl.replies[w]; !ok {
		t.Fatal("W was never answered")
	}
	return c.found
}

// keepsAcked checks that no interval of pg0 activated after the interval of each version of ch acknowledged to ids keeps a version below it. Every such interval is remembered once it activates, since the first one after the version's is the one whose number compare is exact: a later interval's newer version may rest on a base that dropped it.
func (c *rcluster) keepsAcked(ch core.ChunkID, ids ...core.RequestID) func() error {
	decided := map[uint32]uint64{}
	return func() error {
		for _, r := range c.reps {
			if i := r.lead(pg0); i >= 0 && r.leads[i].active {
				if _, ok := decided[r.leads[i].interval]; !ok {
					k, _ := r.leads[i].decision(ch)
					decided[r.leads[i].interval] = k.kept
				}
			}
		}
		for _, id := range ids {
			rp, ok := c.cl.replies[id]
			if !ok || rp.Status != StatusOK {
				continue
			}
			for _, k := range slices.Sorted(maps.Keys(decided)) {
				if k > intervalOf(rp.Version) && decided[k] < rp.Version {
					return fmt.Errorf("write %d acknowledged as %#x, interval %d keeps %#x", id, rp.Version, k, decided[k])
				}
			}
		}
		return nil
	}
}

// plantedPG2 starts a cluster on pg2Table with set planted in its replicas, noting the first broken invariant.
func plantedPG2(t *testing.T, set func(p *replicaPlants)) *rcluster {
	return plantedOn(t, pg2Table(), set)
}

// plantedOn is plantedPG2 on table tbl.
func plantedOn(t *testing.T, tbl Table, set func(p *replicaPlants)) *rcluster {
	c := newRCluster(t, tbl)
	set(&c.replicaPlants)
	for _, r := range c.reps {
		r.plant = c.replicaPlants
	}
	c.planted = true
	return c
}

// stopPreviousTrace is neg-stop-previous-only's trace: W is acknowledged on disks 2 and 3 in interval 1; cut off from the control plane, neither learns of interval 2, which replaces primary 2 with disk 1, or of interval 3, which puts disk 3 in maintenance; peering of 3 reaches only disk 1.
func stopPreviousTrace(t *testing.T, plant bool) error {
	c := plantedPG2(t, func(p *replicaPlants) { p.stopPreviousOnly = plant })
	ch := chunkIn(pg0, 1, 0)
	w := c.incWrite(map[core.RequestID]incWrite{}, ch, 1, 1)
	c.until(w)
	c.inv.Register(invAckedKept, c.keepsAcked(ch, w))
	c.hand(c.next(members(Member{Disk: 1}, Member{Disk: 3})), 0)
	c.hand(c.next(members(Member{Disk: 1}, Member{Disk: 3, Mark: MarkMaint})), 0)
	c.runFor(2_000_000)
	return c.found
}

// reportDecidedTrace is neg-report-before-activate's trace: primary 2's write W is on its way to disk 3 when interval 2 replaces disk 3 with disk 1; primary 2 decides to keep W, but its missing list never reaches disk 1, and W completes; interval 3 puts disk 2 in maintenance, cut off from the control plane like disk 3, and makes disk 1 primary.
func reportDecidedTrace(t *testing.T, plant bool) error {
	c := plantedPG2(t, func(p *replicaPlants) { p.reportDecided, p.gapVouches = plant, plant })
	ch := chunkIn(pg0, 1, 0)
	c.s.Queue(1, 2, 500_000)
	w := c.incWrite(map[core.RequestID]incWrite{}, ch, 1, 1)
	c.inv.Register(invAckedKept, c.keepsAcked(ch, w))
	c.runFor(100_000)
	c.drop = func(d int, a *core.Action) bool {
		return d == 1 && a.Kind == core.ActNetSend && a.Peer.Node == 0 && Kind(a.Msg.Body[1]) == KindPersist
	}
	c.hand(c.next(members(Member{Disk: 2}, Member{Disk: 1})), 0, 1)
	c.until(w)
	c.hand(c.next(members(Member{Disk: 1}, Member{Disk: 2, Mark: MarkMaint})), 0)
	c.runFor(2 * lease.DefaultConfig.Lease)
	return c.found
}

// settleChainTrace is the trace of a returning primary settling its pending versions by number: primary 2, cut off from disk 3, orders W as 1.1; interval 2, handed to disks 1 and 3 alone, makes disk 3 primary without disk 2 and drops W, and W2 is acknowledged there as 2.1; interval 3 makes disk 2 primary again beside both, and its peering keeps 2.1, on two copies, above W's 1.1 by number but not resting on it.
func settleChainTrace(t *testing.T, plant bool) error {
	c := newRCluster(t, pg2Table())
	c.storePlants.settleByNumber = plant
	for _, r := range c.reps {
		r.Store().plant = c.storePlants
	}
	c.planted = true
	ch := chunkIn(pg0, 1, 0)
	c.s.Partition(1, 2, false)
	w := c.incWrite(map[core.RequestID]incWrite{}, ch, 1, 1)
	c.inv.Register(invAckedKept, c.keepsAcked(ch, w))
	c.runFor(100_000)
	c.hand(c.next(members(Member{Disk: 3}, Member{Disk: 1})), 0, 2)
	c.untilActive()
	w2 := c.incWrite(map[core.RequestID]incWrite{}, ch, 1, 2)
	c.until(w2)
	if rp := c.reply(w2); rp.Status != StatusOK || rp.Version != MakeVersion(2, 1) {
		t.Fatalf("W2 answered %+v", rp)
	}
	c.s.Heal(1, 2)
	c.hand(c.next(members(Member{Disk: 2}, Member{Disk: 3}, Member{Disk: 1})), 0, 1, 2)
	c.settle()
	if _, ok := c.cl.replies[w]; !ok { // the peering may wait for the primary's next retry, which settle does not count
		c.runFor(2 * RetryAfter)
	}
	if rp, ok := c.cl.replies[w]; !ok || rp.Status == StatusOK && c.found == nil {
		t.Fatalf("W answered %+v, %v", rp, ok)
	}
	return c.found
}

// A primary that returns after an interval it missed dropped its pending version refuses that version's client, though the version its peering keeps is above it by number.
func TestAReturningPrimaryRefusesAPendingVersionOffTheKeptChain(t *testing.T) {
	t.Parallel()
	if err := settleChainTrace(t, false); err != nil {
		t.Fatal(err)
	}
}

// instantTrace is neg-instant-reboot's trace: grantor 3 reboots the instant after it renewed primary 2's lease, cut off from it, and its new boot runs 4% fast, while primary 2 sleeps 0.99 s, a suspend that delivers no Resumed and so spends the margin left for one; grantor 3 comes back primary with disk 2 in maintenance, which disk 2, cut off from the control plane, never learns.
func instantTrace(t *testing.T, plant bool) error {
	set := sim.DefaultSettings()
	set.RebootInstantly = plant
	c := newRClusterOn(t, pg2Table(), sim.New(1, set))
	c.planted = true
	c.inv.Register(invOneReader, func() error { return c.oneReader(1) })
	granted := false
	c.onEvent = func(d int, ev *core.Event, done bool) {
		if d == 1 && done && ev.Kind == core.EvNetRecv && ev.Peer.Node == 2 && ev.Msg.Len >= headSize && Kind(ev.Msg.Body[1]) == KindGrant {
			granted = true
		}
	}
	for !granted && c.step() {
	}
	c.onEvent = nil
	c.s.Reboot(2)
	c.s.Partition(1, 2, false)
	c.s.Pause(1, clock.Suspend, 990_000, false)
	c.hand(c.next(members(Member{Disk: 3}, Member{Disk: 2, Mark: MarkMaint})))
	for !c.s.Node(2).Up() && c.step() {
	}
	c.s.Node(2).Clock().SetRate(c.s.Time(), clock.Unit*104/100)
	for len(c.asks) == 0 && c.step() {
	}
	c.hand(c.next(members(Member{Disk: 3}, Member{Disk: 2, Mark: MarkMaint})), 0, 2)
	c.runFor(2 * lease.DefaultConfig.Lease)
	c.disk3Serves(-1)
	return c.found
}

// disk3Serves runs the cluster on, for up to four leases, until disk 3 serves PG 0's reads, as serving's except says.
func (c *rcluster) disk3Serves(except int) {
	c.t.Helper()
	for end := c.s.Time() + 4*lease.DefaultConfig.Lease; c.serving(pg0, except) != 2; c.runFor(lease.DefaultConfig.Lease / 4) {
		if c.s.Time() > end {
			c.t.Fatal("disk 3 never serves reads")
		}
	}
}

// minLiveTrace is neg-read-below-min-live's trace: interval 2 marks disk 3 down, so primary 2 reads needing no lease; disk 3 restarts, and interval 3 makes it primary with disk 2 in maintenance, handed to disks 1 and 3 alone, so disk 2 reads on in interval 2 while peering of 3 skips that interval, which had fewer than min_live live members.
func minLiveTrace(t *testing.T, plant bool) error {
	c := plantedPG2(t, func(p *replicaPlants) { p.readBelowMinLive = plant })
	c.inv.Register(invOneReader, func() error { return c.oneReader(1) })
	c.hand(c.next(members(Member{Disk: 2}, Member{Disk: 3, Mark: MarkDown})), 0, 1, 2)
	c.s.CrashRandom(2)
	c.s.Restart(2)
	for !c.s.Node(2).Up() && c.step() {
	}
	c.hand(c.next(members(Member{Disk: 3}, Member{Disk: 2, Mark: MarkMaint})), 0, 2)
	c.runFor(2 * lease.DefaultConfig.Lease)
	c.disk3Serves(1)
	return c.found
}

// freshGrantTrace is neg-fresh-grant-no-table-check's trace: interval 2 puts primary 2 in maintenance and makes disk 3 primary, handed to disks 1 and 3 alone; disk 3 refuses disk 2's renewals, peers once its grant ends and serves, while disk 2, still on interval 1's table, asks for a lease afresh.
func freshGrantTrace(t *testing.T, plant bool) error {
	c := plantedPG2(t, func(p *replicaPlants) { p.freshGrantNoCheck = plant })
	c.inv.Register(invOneReader, func() error { return c.oneReader(1) })
	c.hand(c.next(members(Member{Disk: 3}, Member{Disk: 2, Mark: MarkMaint})), 0, 2)
	c.runFor(3 * lease.DefaultConfig.Lease)
	c.disk3Serves(1)
	return c.found
}

// lastActivatedTrace is the trace of peering that reaches only the last activated interval and the current one: interval 2 replaces disk 3 with disk 1 under primary 2, and interval 3 puts disk 1 in maintenance; the leader records neither, so neither activates, and kept primary 2 answers reads through both; cut off from disks 1 and 3, disk 2 reads on in 3 with no lease while interval 4 makes disk 3, live in interval 1 only, primary with disk 2 in maintenance, handed to disks 1 and 3; once the cut heals, disk 2 gets it too.
func lastActivatedTrace(t *testing.T, plant bool) error {
	c := plantedPG2(t, func(p *replicaPlants) { p.lastActivatedOnly = plant })
	c.inv.Register(invOneReader, func() error { return c.oneReader(1) })
	c.unrecorded = true
	c.publish(c.next(members(Member{Disk: 2}, Member{Disk: 1})), false)
	c.publish(c.next(members(Member{Disk: 2}, Member{Disk: 1, Mark: MarkMaint})), false)
	c.s.Partition(1, 0, false)
	c.s.Partition(1, 2, false)
	if c.serving(pg0, -1) != 1 {
		t.Fatal("disk 2 does not read in interval 3")
	}
	c.unrecorded, c.activations, c.recorded = false, nil, 0
	c.hand(c.next(members(Member{Disk: 3}, Member{Disk: 2, Mark: MarkMaint})), 0, 2)
	c.runFor(2 * lease.DefaultConfig.Lease)
	c.s.Heal(1, 0)
	c.s.Heal(1, 2)
	c.hand(c.table, 1)
	c.runFor(2 * lease.DefaultConfig.Lease)
	c.disk3Serves(1)
	return c.found
}

// readsFirstTrace is the trace of peer messages handled after reads in a pass: primary 2 stops in place with its clocks frozen for 8 s, within core.PeerTimeout on a fast clock, so its connections stay up; interval 2 makes disk 3 primary with disk 2 in maintenance, handed to disks 1 and 3, and disk 3 serves once its grant to disk 2 ends; a read tagged with interval 1 reaches disk 2 at 7 s, behind disk 3's heartbeats.
func readsFirstTrace(t *testing.T, plant bool) error {
	set := sim.DefaultSettings()
	if plant {
		set.ReadsFirst = func(m *core.Msg) bool { return m.Len >= headSize && Kind(m.Body[1]) == KindRead }
	}
	c := newRClusterOn(t, pg2Table(), sim.New(1, set))
	c.planted = true
	var served error
	c.onEvent = func(d int, ev *core.Event, done bool) {
		if err := c.readArrives(d, ev); !done && err != nil && served == nil {
			served = err
		}
	}
	c.inv.Register(invOneReader, func() error { return cmp.Or(served, c.oneReader(1)) })
	c.runFor(1_000_000)
	if c.serving(pg0, -1) != 1 {
		t.Fatal("disk 2 does not serve reads")
	}
	old := c.table
	c.s.Pause(1, clock.PauseFrozen, 8_000_000, false)
	c.hand(c.next(members(Member{Disk: 3}, Member{Disk: 2, Mark: MarkMaint})), 0, 2)
	c.runFor(7_000_000)
	c.disk3Serves(1)
	cur := c.table
	c.table = old
	id := c.read(pg0, chunkIn(pg0, 1, 0), 0, 1, 1)
	c.table = cur
	c.until(id)
	return c.found
}

// logPastFailedTrace is neg-log-past-failed's trace: disk 3 refuses 1.1, block 0, and the refusal is lost; then, in the same
// interval, it takes 1.2, block 1. Interval 2's peering keeps 1.2 and counts disk 3, which holds 1.2 whole but lacks 1.1's
// block, as holding it. A table marking disk 3 in maintenance for a moment and a dropped ack stand in for a refusal the
// member then gets past, such as its own log failing 1.1 with NoSpace or its session waits overflowing, and for its loss:
// no table can do that, since any change of members starts a new interval, nor can the network, which loses a connection
// as a unit and so has the primary resend 1.1, which the member refuses again.
func logPastFailedTrace(t *testing.T, plant bool) error {
	c := plantedPG2(t, func(p *replicaPlants) { p.logPastFailed = plant })
	ch := chunkIn(pg0, 1, 0)
	refusing := cloneTable(c.table)
	_, e := refusing.entry(pg0)
	e.Members[1].Mark = MarkMaint
	c.call(2, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.table = refusing })
	lost := false
	c.drop = func(d int, a *core.Action) bool {
		if d == 2 && !lost && a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindAck {
			lost = true
			return true
		}
		return false
	}
	c.write(pg0, ch, 0, []byte{1})
	for !lost && c.step() {
	}
	c.call(2, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.table = c.table })
	c.write(pg0, ch, core.BlockSize, []byte{2})
	c.runFor(100_000)
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, 2) }), true)
	c.settle()
	for b := range uint16(2) {
		if p, m := c.diskBlock(1, ch, b), c.diskBlock(2, ch, b); !bytes.Equal(p, m) {
			return cmp.Or(c.found, error(&sim.Violation{Name: invKeptWritten, Err: fmt.Errorf("disk 3 maps block %d as %d, disk 2 as %d", b, m[0], p[0])}))
		}
	}
	return c.found
}

// orderPastFailedTrace is neg-order-past-failed's trace: disk 1's log, all but a few segments held back as reserve, fills
// with the members' writes of PGs 1 and 2, so 1.2 fails on disk 1's own log with NoSpace after it went out to disks 2 and 3.
// Its chunk then has nothing pending, so disk 1's store forgets it and would number the next write 1.2 again: only the
// interval's end keeps that number from going out twice. The read runs' small-disk draw fills one too (read run seed 470, fenced read run seed 419).
func orderPastFailedTrace(t *testing.T, plant bool) error {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	first := true
	c := newRClusterOnDisks(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), func(cfg *Config) {
		if first {
			cfg.Log.NoReserve, cfg.Log.Reserve = false, geo.SegmentCount-12
		}
		first = false
	}, geo)
	c.replicaPlants.orderPastFailed = plant
	for _, r := range c.reps {
		r.plant = c.replicaPlants
	}
	c.planted = true
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 1, 0xaa)
	for _, f := range []struct {
		pg   uint32
		size int
	}{{1, 16 * core.BlockSize}, {2, 1}} {
		pg := core.PGID{Pool: testPool, Index: f.pg}
		for i := range uint32(2000) {
			if c.status(c.write(pg, chunkIn(pg, 4, i), 0, make([]byte, f.size))) != StatusOK {
				break
			}
		}
	}
	if st := c.status(c.write(pg0, ch, 10, []byte{1})); st != StatusRefused {
		t.Fatalf("1.2 answered %v", st)
	}
	c.write(pg0, ch, 20, []byte{2})
	c.settle()
	return c.found
}

// currentMinLiveTrace is neg-current-min-live's trace: interval 2 lowers min_live to 1 and marks disk 3 down, and W is acknowledged on disk 2 alone; interval 3 sets min_live back to 2, makes disk 3 primary and puts disk 2 in maintenance, while disk 2 is cut off from disk 3: peering of 3 must wait to reach disk 2, live in interval 2, which ran under min_live 1, and keeps W once the cut heals. No seeded run changes min_live.
func currentMinLiveTrace(t *testing.T, plant bool) error {
	c := plantedPG2(t, func(p *replicaPlants) { p.currentMinLive = plant })
	ch := chunkIn(pg0, 1, 0)
	c.publish(c.next(func(t *Table) {
		members(Member{Disk: 2}, Member{Disk: 3, Mark: MarkDown})(t)
		t.Pools[0].MinLive = 1
	}), true)
	w := c.incWrite(map[core.RequestID]incWrite{}, ch, 1, 1)
	c.until(w)
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("W answered %+v", rp)
	}
	c.inv.Register(invAckedKept, c.keepsAcked(ch, w))
	c.s.Partition(1, 2, false)
	c.publish(c.next(func(t *Table) {
		members(Member{Disk: 3}, Member{Disk: 2, Mark: MarkMaint})(t)
		t.Pools[0].MinLive = 2
	}), false)
	c.runFor(2 * lease.DefaultConfig.Lease)
	c.s.Heal(1, 2)
	c.runFor(2 * lease.DefaultConfig.Lease)
	return c.found
}

// noDemoteTrace is neg-no-demote's trace: primary 1 orders 1.1 while cut off from both members, and interval 2 makes disk 2
// primary with disk 1 in maintenance before the cut heals. Disk 1, no longer leading, must refuse 1.1's client itself: no
// member ever held 1.1, a resend of an interval that ended is not sent, and peering, which drops 1.1, commits nothing that
// would answer it. In the seeded runs a version that reached a member is answered by it, or by peering keeping it.
func noDemoteTrace(t *testing.T, plant bool) error {
	c := newRCluster(t, rtable(4, 2))
	c.replicaPlants.noDemote = plant
	for _, r := range c.reps {
		r.plant = c.replicaPlants
	}
	c.planted = true
	ch := chunkIn(pg0, 4, 0)
	c.s.Partition(0, 1, false)
	c.s.Partition(0, 2, false)
	w := c.write(pg0, ch, 0, []byte{1})
	c.runFor(2_000_000)
	c.publish(c.next(func(t *Table) {
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 2}, {Disk: 3}, {Disk: 1, Mark: MarkMaint}}
		e.Interval = 2
	}), true)
	c.s.Heal(0, 1)
	c.s.Heal(0, 2)
	c.settle()
	if _, ok := c.cl.replies[w]; !ok {
		return cmp.Or(c.found, error(&sim.Violation{Name: invOneReply, Err: fmt.Errorf("1.1 unanswered once disk 1 lost its lead")}))
	}
	return c.found
}

// serveAfterOtherTrace is neg-serve-after-other-primary's trace: byte 1 is acknowledged under primary P (disk 2); interval 2, which P never
// hears of, makes Q (disk 3) primary with P in maintenance, and byte 2 is acknowledged there; interval 3 makes P primary
// again and reaches P alone, so Q grants it a lease but answers no peering. A read at P then returns byte 1.
func serveAfterOtherTrace(t *testing.T, plant bool) error {
	c := plantedPG2(t, func(p *replicaPlants) { p.serveAfterOther = plant })
	ch := chunkIn(pg0, 1, 0)
	write := func(b byte) {
		id := c.write(pg0, ch, 0, []byte{b})
		c.until(id)
		if rp := c.reply(id); rp.Status != StatusOK {
			t.Fatalf("the write of %d answered %+v", b, rp)
		}
	}
	write(1)
	c.settle()
	c.s.Partition(1, 2, false)
	c.hand(c.next(members(Member{Disk: 3}, Member{Disk: 2, Mark: MarkMaint})), 0, 2)
	c.untilActive()
	write(2)
	c.s.Heal(1, 2)
	c.hand(c.next(members(Member{Disk: 2}, Member{Disk: 3})), 1)
	c.runFor(3 * lease.DefaultConfig.Heartbeat)
	id := c.read(pg0, ch, 0, 1, 1)
	c.runFor(500_000)
	if rp, ok := c.cl.replies[id]; ok && rp.Status == StatusOK && c.cl.data[id][0] != 2 {
		return &sim.Violation{Name: invLinearizable, Err: fmt.Errorf("a read returned %d after 2 was acknowledged", c.cl.data[id][0])}
	}
	return c.found
}

// fenceOnArrivalTrace is neg-fence-on-arrival's trace: primary P (disk 2) lists the chunk, as interval 2 wrote it on Q alone; it holds a
// partial-block write of incarnation 1 until recovery brings the base, and orders a whole-block one of incarnation 2,
// which waits too without listerOrders. The held write is ordered once the base is in, after its successor's.
func fenceOnArrivalTrace(t *testing.T, plant bool) error {
	c := plantedPG2(t, func(p *replicaPlants) { p.fenceOnArrival, p.listerOrders = plant, plant })
	recovers := func(on bool) {
		for _, r := range c.reps {
			r.plant.noRecovery = !on
		}
	}
	writes := map[core.RequestID]incWrite{}
	c.inv.Register(invIncarnation, func() error { return c.incarnations(writes, invIncarnation) })
	ch := chunkIn(pg0, 1, 0)
	recovers(false)
	c.publish(c.next(members(Member{Disk: 3}, Member{Disk: 2, Mark: MarkDown})), false)
	c.publish(c.next(func(t *Table) { t.Pools[0].MinLive = 1; setInterval(t, pg0, 3) }), true)
	c.until(c.incWrite(writes, ch, 1, 1))
	c.publish(c.next(members(Member{Disk: 2}, Member{Disk: 3})), true)
	if l := &c.reps[1].leads[0]; !l.lacks(ch) {
		t.Fatal("P does not lack the chunk")
	}
	old := c.update(c.pgFields(pg0), ch, 10, []byte{2}, 0, nil)
	writes[old] = incWrite{inc: 1, chunk: ch}
	c.runFor(10_000)
	c.hello(1, 2)
	c.incWrite(writes, ch, 2, 3)
	c.runFor(100_000)
	recovers(true)
	c.runFor(3 * RetryAfter)
	if _, ok := c.cl.replies[old]; !ok {
		t.Fatal("incarnation 1's write was never answered")
	}
	return c.found
}

// loneCopyTrace is the trace of a primary that keeps leading with W on its log alone: disk 2 down, W on its way to disk 3 when disk 3 goes too and disk 2 comes back. It reports W's answer.
func loneCopyTrace(t *testing.T, plant bool) (*rcluster, Response) {
	c := newRCluster(t, rtable(1, 2))
	c.replicaPlants.ackOnLoneCopy, c.planted = plant, plant
	for _, r := range c.reps {
		r.plant = c.replicaPlants
	}
	watchEpochs(c, nil)
	c.conformBegin()
	ch := chunkIn(pg0, 1, 0)
	block := make([]byte, core.BlockSize)
	c.until(c.write(pg0, ch, 0, block))
	c.settle()
	c.publish(c.next(members(Member{Disk: 1}, Member{Disk: 2, Mark: MarkDown}, Member{Disk: 3})), true)
	c.settle()
	c.s.Partition(0, 2, false)
	block[0] = 1
	w := c.write(pg0, ch, 0, block)
	c.runFor(5_000)
	c.publish(c.next(members(Member{Disk: 1}, Member{Disk: 2, Mark: MarkDown}, Member{Disk: 3, Mark: MarkDown})), false)
	c.publish(c.next(members(Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3, Mark: MarkDown})), false)
	c.until(w)
	rp := c.reply(w)
	c.s.Heal(0, 2)
	c.settle()
	return c, rp
}

// Each planted bug whose counterexample needs a trace no seeded run reaches, or few do, breaks its invariant on that trace, which the correct code passes.
func TestPlantedBugsBreakTheirTraces(t *testing.T) {
	t.Parallel()
	breakTraces(t, []plantedTrace{
		{"held write reordered after another primary led", invIncarnation, reorderTrace},
		{"peering stops only the previous interval", invAckedKept, stopPreviousTrace},
		{"activation reported once decided", invAckedKept, reportDecidedTrace},
		{"reboot that takes no time", invOneReader, instantTrace},
		{"kept primary reads below min_live", invOneReader, minLiveTrace},
		{"fresh grant with no table check", invOneReader, freshGrantTrace},
		{"peering reaches only the last activated interval", invOneReader, lastActivatedTrace},
		{"peer messages handled after reads in a pass", invOneReader, readsFirstTrace},
		{"pending versions settled by number", invAckedKept, settleChainTrace},
		{"past interval judged by the current min_live", invAckedKept, currentMinLiveTrace},
		{"logged past a failed version", invKeptWritten, logPastFailedTrace},
		{"ordered past a failed version", invSendOrder, orderPastFailedTrace},
		{"pending versions left unanswered on demotion", invOneReply, noDemoteTrace},
		{"served on after another primary led", invLinearizable, serveAfterOtherTrace},
		{"incarnation checked on arrival", invIncarnation, fenceOnArrivalTrace},
		{"acknowledged on a lone copy", invAckCopies, func(t *testing.T, plant bool) error {
			c, _ := loneCopyTrace(t, plant)
			return c.found
		}},
	})
}

type plantedTrace struct {
	name, inv string
	trace     func(t *testing.T, plant bool) error
}

// breakTraces checks that each trace passes without its planted bug and breaks its invariant with it.
func breakTraces(t *testing.T, traces []plantedTrace) {
	for _, tc := range traces {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.trace(t, false); err != nil {
				t.Fatalf("unplanted: %v", err)
			}
			err := tc.trace(t, true)
			if v, ok := err.(*sim.Violation); !ok || v.Name != tc.inv {
				t.Fatalf("planted: %v", err)
			}
			if !strings.Contains(err.Error(), tc.inv) {
				t.Fatalf("planted: %v", err)
			}
		})
	}
}
