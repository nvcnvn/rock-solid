package chunkstore

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// conformBegin starts a conformance trace: the table now is the spec's Init, so interval 1's bootstrap peering before this record is no part of it.
func (c *rcluster) conformBegin() {
	c.conforming = true
	c.noteTable(&c.table)
	// A client write the network delivers twice is a resend the spec's Send takes.
	c.s.OnDup(func(from core.NodeID, m *core.Msg) {
		if from == c.client {
			c.noteSends([]core.Action{{Kind: core.ActNetSend, Msg: *m}})
		}
	})
	c.cl.heard = func(id core.RequestID, version uint64) {
		c.s.Node(c.client.Node).Output(c.client, trace.Record{Name: trace.OutHeard, Fields: [trace.MaxFields]uint64{uint64(id), version}})
	}
}

func (c *rcluster) noteTable(next *Table) {
	c.noteTableSteps(next)
	if !c.conforming {
		return
	}
	var prev Table
	if c.noted {
		prev = c.table
	}
	c.noted = true
	for _, r := range TableRecords(nil, &prev, next) {
		c.s.Node(c.client.Node).Output(c.client, r)
	}
}

// noteRot records blocks of node n's disk made bad, which the spec takes as RotBlock.
func (c *rcluster) noteRot(n int, ch core.ChunkID, block, version uint64) {
	if c.conforming {
		c.s.Node(c.client.Node).Output(c.client, trace.Record{Name: trace.OutRot, Fields: [trace.MaxFields]uint64{uint64(c.ids[n]), ch.Hash(), block, version}})
	}
}

// noteSends records the client writes in acts.
func (c *rcluster) noteSends(acts []core.Action) {
	if !c.conforming {
		return
	}
	for i := range acts {
		a := &acts[i]
		if a.Kind != core.ActNetSend || a.Msg.Len < headSize || Kind(a.Msg.Body[1]) != KindWrite {
			continue
		}
		data := 0
		if a.Msg.Buf != core.NoBuf {
			data = len(c.s.Node(c.client.Node).Pool().Bytes(a.Msg.Buf))
		}
		var u Update
		if DecodeUpdate(a.Msg.Inline(), data, &u) != nil {
			continue
		}
		c.s.Node(c.client.Node).Output(c.client, trace.Record{Name: trace.OutSend, Fields: [trace.MaxFields]uint64{
			uint64(u.ID), u.Chunk.Hash(), pgField(u.PG.PG), uint64(u.Off)<<32 | uint64(u.Len), u.Session<<32 | u.Incarnation}})
	}
}

// noteResends records each up disk's resend table, which the trace compares with the spec's.
func (c *rcluster) noteResends() {
	if !c.conforming {
		return
	}
	note := func(name trace.Name, f ...uint64) {
		r := trace.Record{Name: name}
		copy(r.Fields[:], f)
		c.s.Node(c.client.Node).Output(c.client, r)
	}
	lo := binary.BigEndian.AppendUint32(nil, uint32(ResendPool))
	for n, rep := range c.reps {
		x := rep.Store().Index()
		if x == nil || !c.s.Node(uint32(n)).Up() {
			continue
		}
		disk := uint64(rep.cfg.Disk)
		note(trace.OutResends, disk)
		var keys, vals [][]byte
		x.tree.Iter(&x.it)
		for ok := x.it.SeekGE(lo); ok && bytes.HasPrefix(x.it.Key(), lo); ok = x.it.Next() {
			if k, v := x.it.Key(), x.it.Value(); len(k) == resendKeySize && len(v) == resendValueSize {
				keys, vals = append(keys, bytes.Clone(k)), append(vals, bytes.Clone(v))
			}
		}
		// An entry at or below its session's watermark is one Resent never reads: a recovery may bring
		// the source's watermark past the target's entries of other chunks and leave them.
		for i, k := range keys {
			v := vals[i]
			ch := core.ChunkIDFromBytes([core.ChunkIDSize]byte(v))
			pool := core.PoolID(binary.BigEndian.Uint32(k[4:]))
			pgs := uint32(1) << k[8]
			if pt := rep.table.pool(pool); pt != nil {
				pgs = uint32(len(pt.PGs))
			}
			session, inc, req := binary.BigEndian.Uint64(k[13:]), binary.BigEndian.Uint64(k[21:]), binary.BigEndian.Uint64(k[resendWatermarkSize:])
			if req <= x.watermark(pool, ch, pgs, session, inc) {
				continue
			}
			note(trace.OutResendEntry, disk, ch.Hash(), binary.LittleEndian.Uint64(v[core.ChunkIDSize:]), session<<32|inc, req)
		}
	}
}

// conformActor records what a client actor sends.
type conformActor struct {
	sim.Actor
	c *rcluster
}

func (a conformActor) Next(ctx *core.Context, acts []core.Action) []core.Action {
	n := len(acts)
	acts = a.Actor.Next(ctx, acts)
	a.c.noteSends(acts[n:])
	return acts
}

// conformWrite keeps a run's trace for scripts/conform.sh.
func conformWrite(t *testing.T, name string, c *rcluster) {
	t.Helper()
	dir := os.Getenv("CONFORM_DIR")
	if dir == "" {
		return
	}
	tr := c.s.Trace()
	if c.traced > 0 {
		tr = tr[:c.traced]
	}
	if err := os.WriteFile(filepath.Join(dir, name+".trace"), tr, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A clean run, one PG on three disks: writes, then a primary change, then writes under the new primary.
func TestConformScriptedPrimaryChange(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(1, 2))
	c.conformBegin()
	ch := chunkIn(pg0, 1, 0)
	block := make([]byte, core.BlockSize)
	for i := range 2 {
		block[0] = byte(i + 1)
		c.until(c.write(pg0, ch, 0, block))
	}
	conformWrite(t, "scripted-clean", c)
	next := c.table
	next.Epoch++
	next.Pools = []PoolTable{next.Pools[0]}
	next.Pools[0].PGs = []PGEntry{next.Pools[0].PGs[0]}
	e := &next.Pools[0].PGs[0]
	e.Past = append(e.Past, PastInterval{Interval: e.Interval, MinLive: 2, Members: e.Members})
	e.Interval++
	e.Members = []Member{e.Members[1], e.Members[0], e.Members[2]}
	c.publish(next, true)
	for i := range 2 {
		block[0] = byte(i + 3)
		c.until(c.write(pg0, ch, 0, block))
	}
	c.settle()
	conformWrite(t, "scripted-primary-change", c)
}

// A client write the network delivers twice is two sends in the trace, as the spec takes a copy the transport never
// dedupes for a resend: a primary that refuses the first and holds the copy orders the write again.
func TestConformScriptedDuplicateIsASend(t *testing.T) {
	t.Parallel()
	set := sim.DefaultSettings()
	set.DupNum, set.DupDen = 1, 1
	c := newRClusterOn(t, rtable(1, 2), sim.New(1, set))
	c.cl.dups = true
	c.conformBegin()
	id := c.write(pg0, chunkIn(pg0, 1, 0), 0, make([]byte, core.BlockSize))
	c.until(id)
	c.settle()
	if n := bytes.Count(c.s.Trace(), fmt.Appendf(nil, " Send id=%d ", id)); n != 2 {
		t.Fatalf("the trace records %d sends of a write the network delivered twice", n)
	}
	conformWrite(t, "scripted-duplicate", c)
}

// loneCopyTrace is the trace of a primary that keeps leading with W on its log alone: disk 2 down, W on its way to disk 3 when disk 3 goes too and disk 2 comes back. It reports W's answer.
func loneCopyTrace(t *testing.T, plant bool) (*rcluster, Response) {
	c := newRCluster(t, rtable(1, 2))
	c.replicaPlants.ackOnLoneCopy = plant
	for _, r := range c.reps {
		r.plant = c.replicaPlants
	}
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

// A kept version with too few copies is refused at activation, its client resends, and the spec takes the whole run.
func TestConformScriptedLoneCopy(t *testing.T) {
	t.Parallel()
	c, rp := loneCopyTrace(t, false)
	if rp.Status != StatusRefused {
		t.Fatalf("W answered %+v", rp)
	}
	block := make([]byte, core.BlockSize)
	block[0] = 1
	c.until(c.write(pg0, chunkIn(pg0, 1, 0), 0, block))
	c.settle()
	conformWrite(t, "scripted-lone-copy", c)
}

// A member merely down is refilled and leaves, the next waits, and both return: the spec takes the whole run.
func TestConformScriptedRefill(t *testing.T) {
	t.Parallel()
	if err := lastSourceRun(t, nil, true, "scripted-refill"); err != nil {
		t.Fatal(err)
	}
}

// A move and a restart: the restarted primary's replay gates Y until its next decision.
func TestConformScriptedMoveRestarted(t *testing.T) {
	t.Parallel()
	r := seededSoleRun(t, 1, 2, 3)
	r.c.conformBegin()
	yPastTheLeaving(t, r, core.BlockSize, noPlant)
	restartPastTheMove(t, r)
	conformWrite(t, "scripted-move-restarted", r.c)
}

// A move and a new primary that holds Y: peering keeps Y, which every up member holds, over the removed disk that lacks it.
func TestConformScriptedMovePrimary(t *testing.T) {
	t.Parallel()
	r := seededSoleRun(t, 1, 2, 3)
	r.c.conformBegin()
	movedPrimary(t, r, core.BlockSize, noPlant)
	conformWrite(t, "scripted-move-primary", r.c)
}

// A primary crashed holding X2 whole and Y in part, alone of X2's interval at the next peering: the decision keeps X2
// and leaves the primary, now a member, off the list, X2's source.
func TestConformScriptedTornHolder(t *testing.T) {
	t.Parallel()
	r := seededSoleRun(t, 1, 3, 3)
	r.c.conformBegin()
	tornSoleHolder(t, r, noPlant)
	conformWrite(t, "scripted-torn-holder", r.c)
}

// A leaving member up takes the place of a member merely down, which leaves in its turn: the spec takes the whole run.
func TestConformScriptedStay(t *testing.T) {
	t.Parallel()
	if err := staySourceRun(t, nil, "scripted-stay"); err != nil {
		t.Fatal(err)
	}
}

// The leaving disk returns first, on three disks so that no refill took the other member's place: one table marks it up and has it take that place, which is one interval where the spec's mark and Stay make two.
func TestConformScriptedLeavingFirst(t *testing.T) {
	t.Parallel()
	r, ch, v := refillRun(t, 2, 2, 3, nil, "scripted-leaving-first")
	ms := r.members()
	d1, d2 := ms[0].Disk, ms[1].Disk
	r.recovery(false)
	r.lose(d2)
	r.tick(DegradedRefillAfter + 2_000_000)
	r.lose(d1)
	r.tick(RefillAfter + 2_000_000)
	r.back(d2)
	r.publish()
	if ms = r.members(); ms[len(ms)-1].Disk != d1 || !ms[len(ms)-1].Leaving || slices.ContainsFunc(ms, func(m Member) bool { return m.Disk == d2 && m.Leaving }) {
		t.Fatalf("after disk %d returned: members %v", d2, ms)
	}
	r.recovery(true)
	r.tick(10_000_000)
	r.repaired(t, 2, ch, v)
	conformWrite(t, "scripted-leaving-first", r.c)
}

// A leaving disk declared lost leaves the pool in the table that refills the member gone down after it: the leaving member goes on no report, the other takes the leaving mark and a new disk joins, in one interval.
func TestConformScriptedDrop(t *testing.T) {
	t.Parallel()
	r, ch, v := refillRun(t, 2, 2, 5, nil, "scripted-drop")
	ms := r.members()
	d1, d2 := ms[0].Disk, ms[1].Disk
	r.recovery(false)
	r.lose(d2)
	r.tick(DegradedRefillAfter + 2_000_000)
	r.lose(d1)
	r.c.runFor(DegradedRefillAfter + 2_000_000)
	r.declare(t, d2)
	r.publish()
	if ms = r.members(); slices.ContainsFunc(ms, func(m Member) bool { return m.Disk == d2 }) || !slices.ContainsFunc(ms, func(m Member) bool { return m.Disk == d1 && m.Leaving }) {
		t.Fatalf("after disk %d was declared lost: members %v", d2, ms)
	}
	r.back(d1)
	r.recovery(true)
	r.tick(10_000_000)
	r.repaired(t, 2, ch, v)
	conformWrite(t, "scripted-drop", r.c)
}

// Two members refilled and leaving, one declared lost: Drop takes it alone, and the other heals the PG on its return.
func TestConformScriptedLost(t *testing.T) {
	t.Parallel()
	if err := lostRun(t, nil, "scripted-lost"); err != nil {
		t.Fatal(err)
	}
}

// Several leaving members on a PG of three copies: repair ends on the recovered report with neither dead disk back.
func TestConformScriptedSecondFailure(t *testing.T) {
	t.Parallel()
	for how, name := range map[string]string{"during the copy": "scripted-second-failure", "together": "scripted-together"} {
		r, ch, v := refillRun(t, 3, 2, 6, nil, name)
		secondFailures[how](r)
		r.tick(RefillAfter + 30_000_000)
		r.repaired(t, 3, ch, v)
		conformWrite(t, name, r.c)
	}
}

// Sweep seeds the check once stopped at: 387423's primary records its own copy of a recovery write after it decided the
// next interval, whose decision lists the chunk again (discrepancy 36), at 333 a member holds 8 versions in flight at
// two tables, each of which once landed in any subset, and at 1 the primary answers two peerings with its own recovery
// copy gated above what its map holds (discrepancy 39).
func TestConformSweepSeeds(t *testing.T) {
	t.Parallel()
	for _, seed := range []uint64{1, 333, 387423} {
		if _, err := runPrimaryRunOn(t, seed, nil, false, 2, false, false, false, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	}
}

// The primary-change run with each client its own session, sending a write again under its request ID until it has a
// final answer: the resend table's reanswer, lost-answer, trim and stale lines, and each disk's table at the end. With
// CONFORM_STEADY set, as scripts/conform.sh sets it for the resend plants' baselines, its clocks are steady: the
// plants' catch needs a resend that arrives while its version is pending, which slewed clocks leave to chance.
func TestConformResendSeeds(t *testing.T) {
	t.Parallel()
	slew := os.Getenv("CONFORM_STEADY") == ""
	seeds.Run(t, 0, 10, func(seed uint64) {
		if _, err := runPrimaryRunOn(t, seed, nil, false, 2, false, true, slew, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// conformPlants are the plants of the rule map and of the oracle test that scripts/conform.sh runs in the primary-change run.
// refillSoleHolder is not among them: the run is too short for a member merely down to go missing, so
// TestPlantedPeeringBugsBreakTheOracle breaks that rule through the simulator's invariant.
var conformPlants = []struct {
	name string
	set  func(r *primaryRun)
}{
	{"ackOnLoneCopy", func(r *primaryRun) { r.c.replicaPlants.ackOnLoneCopy = true }},
	{"noDegradedHold", func(r *primaryRun) { r.c.replicaPlants.noDegradedHold = true }},
	{"listerOrders", func(r *primaryRun) { r.c.replicaPlants.listerOrders = true }},
	{"oldReport", func(r *primaryRun) { r.a.plant.oldReport = true }},
	{"activateEarly", func(r *primaryRun) { r.c.replicaPlants.activateEarly = true }},
	{"sameMembers", func(r *primaryRun) { r.c.replicaPlants.sameMembers = true }},
	{"sendEpoch", func(r *primaryRun) { r.c.replicaPlants.sendEpoch = true }},
	{"ownInterval", func(r *primaryRun) { r.c.replicaPlants.ownInterval = true }},
	{"fenceOnArrival", func(r *primaryRun) { r.c.replicaPlants.fenceOnArrival = true }},
	{"freshGrantNoCheck", func(r *primaryRun) { r.c.replicaPlants.freshGrantNoCheck = true }},
	{"keepID", func(r *primaryRun) { r.a.keepID = true }},
	{"resendNewestFirst", func(r *primaryRun) { r.c.replicaPlants.resendNewestFirst = true }},
	{"mergeWhileLacking", func(r *primaryRun) { r.c.replicaPlants.mergeWhileLacking, r.c.replicaPlants.listerOrders = true, true }},
	{"mergeOnDropped", func(r *primaryRun) { r.c.replicaPlants.mergeOnDropped = true }},
	{"editKeepsInterval", func(r *primaryRun) { r.a.plant.editKeepsInterval = true }},
	{"relistNever", func(r *primaryRun) { r.c.replicaPlants.relistNever, r.c.storePlants.clearListed = true, true }},
	{"lastActivatedOnly", func(r *primaryRun) { r.c.replicaPlants.lastActivatedOnly = true }},
	{"readBelowMinLive", func(r *primaryRun) { r.c.replicaPlants.readBelowMinLive = true }},
	{"coverAtRead", func(r *primaryRun) { r.c.replicaPlants.coverAtRead, r.c.replicaPlants.writeOnLister = true, true }},
	{"writeOnLister", func(r *primaryRun) { r.c.replicaPlants.writeOnLister = true }},
	{"removeOnActivation", func(r *primaryRun) { r.a.plant.removeOnActivation = true }},
	{"reorderAfterOther", func(r *primaryRun) { r.c.replicaPlants.reorderAfterOther = true }},
	{"reportDecided", func(r *primaryRun) { r.c.replicaPlants.reportDecided = true }},
	{"neverAsk", func(r *primaryRun) { r.c.replicaPlants.neverAsk = true }},
	{"memberNoAsk", func(r *primaryRun) { r.c.replicaPlants.memberNoAsk = true }},
	{"peerInOldInterval", func(r *primaryRun) { r.c.replicaPlants.peerInOldInterval = true }},
	{"stopPreviousOnly", func(r *primaryRun) { r.c.replicaPlants.stopPreviousOnly = true }},
	{"settleByNumber", func(r *primaryRun) { r.c.storePlants.settleByNumber = true }},
	{"settleSubset", func(r *primaryRun) { r.c.storePlants.settleSubset = true }},
	{"recoverSelfOnly", func(r *primaryRun) { r.c.replicaPlants.recoverSelfOnly = true }},
	{"recoverFromListed", func(r *primaryRun) { r.c.replicaPlants.recoverFromListed = true }},
	{"clearNoSource", func(r *primaryRun) { r.c.replicaPlants.clearNoSource = true }},
	{"goneWhileUp", func(r *primaryRun) { r.c.replicaPlants.goneWhileUp = true }},
	{"readOldDisk", func(r *primaryRun) { r.c.replicaPlants.readOldDisk = true }},
	{"listerVetoes", func(r *primaryRun) { r.c.replicaPlants.listerVetoes = true }},
	{"keepPastMember", func(r *primaryRun) { r.c.replicaPlants.keepPastMember = true }},
	{"writeOnUnfound", func(r *primaryRun) { r.c.replicaPlants.writeOnUnfound = true }},
	{"forgetImage", func(r *primaryRun) { r.c.replicaPlants.forgetImage = true }},
	{"mapOnReplay", func(r *primaryRun) { r.c.storePlants.mapOnReplay = true }},
	{"mapOnDemote", func(r *primaryRun) { r.c.replicaPlants.mapOnDemote = true }},
	{"listImageHolder", func(r *primaryRun) { r.c.replicaPlants.listImageHolder = true }},
	{"listPastRestart", func(r *primaryRun) { r.c.replicaPlants.listPastRestart = true }},
	{"ignoreImageFlag", func(r *primaryRun) { r.c.storePlants.ignoreImageFlag = true }},
	{"replayForgetsDrops", func(r *primaryRun) { r.c.storePlants.replayForgetsDrops = true }},
}

// conformPlant keeps a planted run's trace, however the run stops, and beside it a .stop file saying how; with CONFORM_RUNON set the run goes on past its first broken invariant, for a plant whose break comes before the record of what broke it.
func conformPlant(t *testing.T, name string, set func(r *primaryRun), seed uint64, resend bool) {
	var run *primaryRun
	stop := "end"
	defer func() {
		if e := recover(); e != nil {
			stop = fmt.Sprint("panic: ", e)
		}
		conformWrite(t, fmt.Sprintf("%s-%d", name, seed), run.c)
		if err := os.WriteFile(filepath.Join(os.Getenv("CONFORM_DIR"), fmt.Sprintf("%s-%d.stop", name, seed)), []byte(stop), 0o644); err != nil {
			t.Fatal(err)
		}
	}()
	if _, err := runPrimaryRunOn(t, seed, &peerPlant{set: func(r *primaryRun) {
		run, r.runOn = r, os.Getenv("CONFORM_RUNON") != ""
		set(r)
	}}, false, 2, false, resend, !resend, nil); err != nil {
		stop = err.Error()
	}
}

// Keeps, for scripts/conform.sh plants, each seed's unplanted trace and its trace under each plant CONFORM_PLANTS names, or every plant.
func TestPlantsKeepTraces(t *testing.T) {
	if os.Getenv("CONFORM_DIR") == "" {
		t.Skip("CONFORM_DIR not set")
	}
	want := strings.Fields(os.Getenv("CONFORM_PLANTS"))
	seeds.Run(t, 0, 10, func(seed uint64) {
		if err := runPrimaries(t, seed, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		for _, p := range conformPlants {
			if len(want) == 0 || slices.Contains(want, p.name) {
				conformPlant(t, p.name, p.set, seed, false)
			}
		}
	})
}

// resendPlants are the resend table's plants that scripts/conform.sh runs in the resending primary-change run.
var resendPlants = []struct {
	name string
	set  func(r *primaryRun)
}{
	{"noResendTable", func(r *primaryRun) { r.c.replicaPlants.noResendTable = true }},
	{"resendAtOnce", func(r *primaryRun) { r.c.replicaPlants.resendAtOnce = true }},
	{"resendBeforeHolds", func(r *primaryRun) { r.c.replicaPlants.resendBeforeHolds = true }},
	{"writerAtLog", func(r *primaryRun) { r.c.storePlants.writerAtLog = true }},
	{"noWatermark", func(r *primaryRun) { r.c.storePlants.noWatermark = true }},
	{"trimOnAnswer", func(r *primaryRun) { r.c.storePlants.trimOnAnswer = true }},
	{"recoveryForgetsIds", func(r *primaryRun) { r.c.storePlants.recoveryForgetsIds = true }},
	{"recoveryLiveOnly", func(r *primaryRun) { r.c.storePlants.recoveryLiveOnly = true }},
}

// Keeps, for scripts/conform.sh plants, each seed's resending trace under each resend plant CONFORM_PLANTS names, or every one.
func TestResendPlantsKeepTraces(t *testing.T) {
	if os.Getenv("CONFORM_DIR") == "" {
		t.Skip("CONFORM_DIR not set")
	}
	want := strings.Fields(os.Getenv("CONFORM_PLANTS"))
	seeds.Run(t, 0, 10, func(seed uint64) {
		for _, p := range resendPlants {
			if len(want) == 0 || slices.Contains(want, p.name) {
				conformPlant(t, p.name, p.set, seed, true)
			}
		}
	})
}

// A write whose first version peering dropped is ordered again when sent again, and the run's check keeps the
// later version: seeds 35 and 46 of the resending run, whose check kept only the first.
func TestAResentWriteIsKeptAtItsLaterVersion(t *testing.T) {
	t.Parallel()
	for _, seed := range []uint64{35, 46} {
		if _, err := runPrimaryRunOn(t, seed, nil, false, 2, false, true, false, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	}
}
