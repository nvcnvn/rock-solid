package meta

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// AgeStep is how finely a down disk's committed age is kept: the age is written again each time
// it grows by a step, so a failover restarts a disk's refill_after count by at most a step plus
// the failover.
const AgeStep = core.Tick(60_000_000)

// ErrFormatLevel reports a format level that is not above the committed one, that a node heard
// from runs a release below, or raised before every node with a disk up has been heard from.
var ErrFormatLevel = errors.New("meta: format level refused")

// ErrOldRelease reports a process whose release is below the cluster's format level: it stops
// rather than misread what that level allows.
var ErrOldRelease = errors.New("meta: the cluster's format level is above this release")

// ErrUnknownDisk reports an operator's drain of a disk the record does not know or whose log is
// gone, or a declaration or removal of one it has not committed.
var ErrUnknownDisk = errors.New("meta: unknown disk")

// ErrNotDrained reports an operator's removal of a disk that a pool may place on and whose drain has not
// committed, or that a PG still names.
var ErrNotDrained = errors.New("meta: disk not drained")

// OpenedDisk is a disk a node opened: the drive's stable identity, the log ID its superblock
// holds, its size and its log's reserve in blocks, the reserve being every block its log cannot
// hold live (chunkstore's Store.Room), its class, which the record takes only when
// the disk joins, and the loop of the node that owns it, where its replica runs.
type OpenedDisk struct {
	Device, Log     uint64
	Blocks, Reserve uint64
	Class           string
	Loop            uint32
}

// HaltReport is a replica halted at a committed entry it could not decode or a verdict that halted it: its group, its replica
// ID, the entry's index, and how long it has been halted, as the node measured it.
type HaltReport struct {
	Group, ID, Index uint64
	Cause            HaltCause
	Age              core.Tick
}

// HaltCause is why a replica halted: at a committed entry its release cannot decode, at a
// verdict of the replica comparison, or on a heartbeat showing it lost the log it ran under.
type HaltCause uint8

// The halt causes.
const (
	HaltDecode HaltCause = iota + 1
	HaltCompare
	HaltLostLog
)

// String is the cause as the facts name it: "" for none, and "unknown" for one a later release
// added, a halt all the same.
func (c HaltCause) String() string {
	switch c {
	case 0:
		return ""
	case HaltDecode:
		return "decode"
	case HaltCompare:
		return "comparison"
	case HaltLostLog:
		return "lost log"
	}
	return "unknown"
}

// ReplicaReport is a metadata replica a node holds: its group, its replica ID, the index its
// applied configuration holds at (raftshard.Shard.ConfIndex), whether that configuration is
// joint, whether the replica learned its removal, and the configuration's voters, the incoming
// half's when joint.
type ReplicaReport struct {
	Group, ID, ConfIndex uint64
	Joint, Removed       bool
	Voters               []uint64
}

// ReplicaRef names a replica of a group.
type ReplicaRef struct {
	Group, ID uint64
}

// NodeReport is what a node's heartbeat tells the control-plane leader beside its disks' own
// heartbeats: the format level its release writes, whether it holds metadata and, with role
// meta, nothing else, the table epoch and session-table version it holds, the disks it opened, the
// devices it left to the operator (chunkstore.StartFailed), its halted replicas and its metadata
// replicas; the volumes listed as being deleted whose round a store of it does not acknowledge
// yet, while it waits for its writes of them; the deleting volume records of the shards it
// leads, both by pool and volume; and the deleting volumes its disks swept.
type NodeReport struct {
	Node     uint32
	Release  uint32
	Meta     bool
	MetaOnly bool
	Epoch    uint64
	Sessions uint64
	Opened   []OpenedDisk
	Failed   []uint64
	Halts    []HaltReport
	Replicas []ReplicaReport
	Unacked  []chunkstore.DeletingVolume
	Deleting []chunkstore.DeletingVolume
	Swept    []SweptVolume
	// Fenced is, in a control-plane voter's report, the voters it recorded that then asked it with no log.
	Fenced []uint32
	// Deleted is, in a control-plane voter's report, the voters that told it their deletion is durable.
	Deleted []uint32
}

// SweptVolume is a deleting volume a disk of the node swept: the disk, by its ID in the placement
// table, the volume's pool and ID, and the round of the volume's sweeps its pass started in.
type SweptVolume struct {
	Disk   uint32
	Pool   core.PoolID
	Volume core.VolumeID
	Round  uint64
}

// FailedDevice is a device a node reports failed, by its stable identity, for the operator.
type FailedDevice struct {
	Node   uint32
	Device uint64
}

// nodeState is what the leader last heard from a node and when, and the resend round it last sent
// the node the whole table in.
type nodeState struct {
	id       uint32
	heard    core.Tick
	release  uint32
	meta     bool
	only     bool
	sent     uint64
	sessV    uint64
	unacked  []chunkstore.DeletingVolume
	swept    []SweptVolume
	deleting []chunkstore.DeletingVolume
	halts    []Halt
	failed   []uint64
	reps     []ReplicaReport
}

// DiskEntry is a disk as the record commits it: Up and Gone as the record has them, DownSince unset, its age while down and not gone in whole AgeSteps, its drain,
// and whether an operator marked it in maintenance or held its refills, each with the time left in whole AgeSteps.
type DiskEntry struct {
	chunkstore.RecordedDisk
	Age                 core.Tick
	Drain               bool
	Maint, Hold         bool
	MaintLeft, HoldLeft core.Tick
}

// Heartbeat takes a node's report at now: a node whose release is below the format level counts
// as silent, and a disk it opened joins the record. A behind node whose table the leader has not
// resent since a failover or an error answer is added to out.Tables. A log the record refuses,
// such as a cloned drive's or a replaced one's, or one of two disks reported on one device, is
// the error, and its device is listed failed with those the node reports.
func (c *Control) Heartbeat(now core.Tick, nr *NodeReport, out *ControlOutput) error {
	c.begin(now)
	c.refused = slices.DeleteFunc(c.refused, func(n nodeState) bool { return n.id == nr.Node })
	i, ok := slices.BinarySearchFunc(c.nodes, nr.Node, func(n nodeState, id uint32) int { return cmp.Compare(n.id, id) })
	if !ok {
		c.nodes = slices.Insert(c.nodes, i, nodeState{id: nr.Node})
	}
	n := &c.nodes[i]
	n.heard, n.release, n.meta, n.only, n.halts = now, nr.Release, nr.Meta, nr.MetaOnly, n.halts[:0]
	for _, h := range nr.Halts {
		n.halts = append(n.halts, Halt{Group: h.Group, ID: h.ID, Index: h.Index, Cause: h.Cause, Since: now - min(h.Age, now)})
	}
	n.sessV, n.unacked, n.swept, n.failed, n.reps = nr.Sessions, append(n.unacked[:0], nr.Unacked...), append(n.swept[:0], nr.Swept...), append(n.failed[:0], nr.Failed...), n.reps[:0]
	n.deleting = append(n.deleting[:0], nr.Deleting...)
	for _, d := range nr.Deleting {
		c.list(d.Pool, d.Volume)
	}
	for _, r := range nr.Replicas {
		r.Voters = slices.Clone(r.Voters)
		n.reps = append(n.reps, r)
	}
	if nr.Sessions < c.sess.Version {
		out.SessionTables = append(out.SessionTables, nr.Node)
	}
	if nr.Release < c.format {
		return nil
	}
	if nr.Epoch < c.table.Epoch && n.sent < c.round {
		n.sent = c.round
		out.Tables = append(out.Tables, nr.Node)
	}
	var errs []error
	refuse := func(device uint64, err error) {
		errs = append(errs, err)
		if !slices.Contains(n.failed, device) {
			n.failed = append(n.failed, device)
		}
	}
	for k, o := range nr.Opened {
		onDevice := func(x OpenedDisk) bool { return x.Device == o.Device }
		if slices.IndexFunc(nr.Opened, onDevice) != k || slices.ContainsFunc(nr.Opened[k+1:], onDevice) {
			refuse(o.Device, fmt.Errorf("meta: log %#x on node %d shares device %#x: %w", o.Log, nr.Node, o.Device, chunkstore.ErrLogRefused))
			continue
		}
		ds := c.rec.Disks()
		if j := slices.IndexFunc(ds, func(d chunkstore.RecordedDisk) bool { return d.Log == o.Log }); j >= 0 && ds[j].Node == nr.Node && ds[j].Device == o.Device && !ds[j].Gone {
			continue
		}
		if _, err := c.rec.Report(nr.Node, o.Device, o.Log, o.Class); err != nil {
			refuse(o.Device, fmt.Errorf("meta: log %#x on node %d: %w", o.Log, nr.Node, err))
		}
	}
	for _, o := range nr.Opened {
		if id := c.diskOfLog(o.Log); id != 0 && o.Blocks != 0 {
			f := c.diskFill(id)
			f.blocks, f.reserve = o.Blocks, o.Reserve
		}
	}
	return errors.Join(errs...)
}

// OnEvent hands the failure detector a disk's heartbeat, a primary's member_timeout report, a
// probe's answer or its timer, and returns the probes and timers it asks for. The heartbeat of a
// disk on a node not heard from within node_down_after, or whose release is below the format
// level, is dropped, so the disk is never marked up.
func (c *Control) OnEvent(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action {
	c.begin(ctx.Now)
	t := lease.Time{Boot: ctx.Now, Raw: ctx.Raw}
	if ev.Kind == core.EvResumed {
		c.resume(t)
	}
	c.stall(t)
	if ev.Kind == core.EvNetRecv {
		frame, data := chunkstore.Frame(ctx.Pool, &ev.Msg)
		if k, err := chunkstore.Peek(frame); err == nil && k == chunkstore.KindReport {
			if !c.reporting(ev.Peer.Node) {
				if ev.Msg.Buf != core.NoBuf {
					ctx.Pool.Free(ev.Msg.Buf)
				}
				return out
			}
			if chunkstore.DecodeReport(frame, data, &c.rep) == nil {
				c.fill(t, &c.rep)
				c.watch.Hear(&c.table, c.rep.Leads)
				c.Report(&c.rep)
			}
		}
	}
	return c.det.OnEvent(ctx, ev, out)
}

// reporting is whether node was heard from within node_down_after at a release at the format level.
func (c *Control) reporting(node uint32) bool {
	return slices.ContainsFunc(c.nodes, func(n nodeState) bool { return n.id == node && n.release >= c.format })
}

// Asked takes a replica's asks for new intervals from node, dropped unless node was heard from at the format level.
func (c *Control) Asked(node uint32, fs []chunkstore.PGFields) {
	if c.reporting(node) {
		for _, f := range fs {
			c.Ask(f)
		}
	}
}

// VoterReport takes, at now, the report of the control-plane group's voter on node: its release,
// which a format level waits for, and its replicas, which count as a node's do toward a plan's
// completion and its deletes, and nothing else, since the voter is not a storage node.
func (c *Control) VoterReport(now core.Tick, node, release uint32, reps []ReplicaReport) {
	c.begin(now)
	i, ok := slices.BinarySearchFunc(c.voters, node, func(n nodeState, id uint32) int { return cmp.Compare(n.id, id) })
	if !ok {
		c.voters = slices.Insert(c.voters, i, nodeState{id: node})
	}
	c.removed = slices.DeleteFunc(c.removed, func(n nodeState) bool { return n.id == node })
	v := &c.voters[i]
	v.heard, v.release, v.reps = now, release, v.reps[:0]
	for _, r := range reps {
		r.Voters = slices.Clone(r.Voters)
		v.reps = append(v.reps, r)
		if r.Removed && len(c.smap.Groups) > 0 && r.Group == c.smap.Groups[0].ID {
			c.voterRemoved(Replica{ID: r.ID, Node: node})
		}
	}
}

// Deletes appends to dst each replica that node, or the control-plane voter on node, last
// reported having learned its removal and whose group's plan, its shard-map entry, no longer names
// it, once that plan is complete; and each replica of storage node node whose group a committed map
// dropped, which never learns its removal: a leased leader's map holds every committed one, and no
// map names a dropped group's ID again. A group above every ID a committed map held was never
// dropped here (a control plane that lost its state, or another cluster's), and its replicas are
// kept. One its group's plan alone dropped is kept, as a report names no learners, so it may still
// be a learner of the group's committed configuration. It appends nothing unless leased: the
// leader holds its lease.
func (c *Control) Deletes(node uint32, leased bool, dst []ReplicaRef) []ReplicaRef {
	if !leased {
		return dst
	}
	for k, ns := range [...][]nodeState{c.nodes, c.voters} {
		if i, ok := slices.BinarySearchFunc(ns, node, func(n nodeState, id uint32) int { return cmp.Compare(n.id, id) }); ok {
			dst = c.deletes(ns[i].reps, k == 0, dst)
		}
	}
	return dst
}

func (c *Control) deletes(reps []ReplicaReport, storage bool, dst []ReplicaRef) []ReplicaRef {
	top := c.highestGroup()
	for _, r := range reps {
		g, ok := c.group(r.Group)
		if !ok && storage && r.Group <= top || ok && r.Removed && !slices.ContainsFunc(g.Voters, func(v Replica) bool { return v.ID == r.ID }) && c.complete(g) {
			dst = append(dst, ReplicaRef{Group: r.Group, ID: r.ID})
		}
	}
	return dst
}

// complete reports whether every voter of g's plan reported having applied its leave: an index at
// or past the lowest at which any replica reported a configuration of the plan's voters alone. A
// report of the joint configuration, whose incoming half is the plan's, does not count, since a
// voter that applied only that can still lead it and need the voters the plan drops. A plan whose
// voter is down for good never completes, but the next plan, which replaces that voter, does, and
// so a plan never waits for the one before it.
func (c *Control) complete(g *Group) bool {
	leave := c.leave(g)
	if leave == math.MaxUint64 {
		return false
	}
	for _, v := range g.Voters {
		if !c.applied(g.ID, v.ID, leave) {
			return false
		}
	}
	return true
}

// leave is the lowest index at which any replica reported a configuration of g's plan's voters
// alone, MaxUint64 for none.
func (c *Control) leave(g *Group) uint64 {
	leave := uint64(math.MaxUint64)
	c.eachReport(func(r *ReplicaReport) {
		if r.Group == g.ID && (!r.Joint || c.jointCounts) && len(r.Voters) == len(g.Voters) && !slices.ContainsFunc(r.Voters, func(id uint64) bool {
			return !slices.ContainsFunc(g.Voters, func(v Replica) bool { return v.ID == id })
		}) {
			leave = min(leave, r.ConfIndex)
		}
	})
	return leave
}

// applied reports whether replica id of group last reported applying a configuration at or past at that
// holds it as a voter, of the incoming half when joint.
func (c *Control) applied(group, id, at uint64) bool {
	held := false
	c.eachReport(func(r *ReplicaReport) {
		held = held || r.Group == group && r.ID == id && r.ConfIndex >= at && slices.Contains(r.Voters, id)
	})
	return held
}

// countStuck keeps in c.stuck, for each voter of a committed plan whose disk is up in live and that
// has not reported holding the plan while a majority of the plan's voters have, since when this
// leader has seen it so: a voter holds the plan once it reports a configuration holding it as a
// voter, at or past the plan's leave once any replica reported that. A planned learner that never
// catches up, a replica cut off from its group's leader or one its node never starts is so replaced
// after refill_after, as a halted one is. The majority keeps a gap in the reports from replacing
// a whole group, and a group without one could not commit the plan that replaces the voter.
func (c *Control) countStuck(now core.Tick, live []chunkstore.RecordedDisk) {
	was := c.stuck
	c.stuck = nil
	for gi := range c.smap.Groups {
		g := &c.smap.Groups[gi]
		at := c.leave(g)
		if at == math.MaxUint64 {
			at = 0
		}
		held := 0
		for _, v := range g.Voters {
			if c.applied(g.ID, v.ID, at) {
				held++
			}
		}
		if 2*held <= len(g.Voters) {
			continue
		}
		for _, v := range g.Voters {
			if k := find(live, v.Disk); k < 0 || !live[k].Up || c.applied(g.ID, v.ID, at) {
				continue
			}
			h := Halt{Group: g.ID, ID: v.ID, Since: now}
			if i := slices.IndexFunc(was, func(w Halt) bool { return w.Group == g.ID && w.ID == v.ID }); i >= 0 {
				h.Since = was[i].Since
			}
			c.stuck = append(c.stuck, h)
		}
	}
}

// eachReport calls f with each replica report the nodes and the control-plane voters last sent.
func (c *Control) eachReport(f func(r *ReplicaReport)) {
	for _, ns := range [...][]nodeState{c.nodes, c.voters} {
		for i := range ns {
			for j := range ns[i].reps {
				f(&ns[i].reps[j])
			}
		}
	}
}

// begin forgets the nodes and control-plane voters not heard from within node_down_after of now,
// keeping a voter whose last report said a plan removed it in removed until the committed state
// holds it deleted or fenced, a voter it holds removed and this leader never heard at heard 0,
// unknown, and, once after a failover or a reload, starts the failure detector over the
// committed record at now, the start of this leader's lease: each down disk down since its
// committed age before now.
func (c *Control) begin(now core.Tick) {
	c.now = now
	silent := func(n nodeState) bool { return now-min(n.heard, now) >= chunkstore.NodeDownAfter }
	for _, n := range c.nodes {
		if silent(n) && n.release < c.format {
			c.refused = append(c.refused, nodeState{id: n.id, heard: n.heard, release: n.release})
		}
	}
	for _, v := range c.voters {
		if silent(v) && slices.ContainsFunc(v.reps, func(r ReplicaReport) bool { return r.Removed }) {
			c.removed = append(c.removed, v)
		}
	}
	for _, x := range c.voterSets.removed {
		heard := func(n nodeState) bool { return n.id == x.Node }
		if !slices.ContainsFunc(c.voters, heard) && !slices.ContainsFunc(c.removed, heard) {
			c.removed = append(c.removed, nodeState{id: x.Node, reps: []ReplicaReport{{Group: c.smap.Groups[0].ID, ID: x.ID, Removed: true}}})
		}
	}
	c.refused = slices.DeleteFunc(c.refused, func(n nodeState) bool { return !c.holdsNode(n.id) })
	c.removed = slices.DeleteFunc(c.removed, func(n nodeState) bool {
		return slices.Contains(c.voterSets.deleted, n.id) || slices.Contains(c.voterSets.fenced, n.id)
	})
	c.nodes, c.voters = slices.DeleteFunc(c.nodes, silent), slices.DeleteFunc(c.voters, silent)
	if c.det == nil {
		c.detect(now)
	}
	c.expire(now)
}

// MoveAfter is how long a node waits for a membership from its voter before moving to the next:
// a control-plane failover's budget, ops.Failover. A leader sends one only under its lease, by
// when another voter leads.
const MoveAfter = core.Tick(7_500_000)

// detect starts the failure detector over the committed record at now. Every detector of a lease
// marks a disk it has not yet heard from silent only once both clocks show MoveAfter, a heartbeat
// and node_down_after since the first one started: a node talking to the old leader, or sent to it
// by a follower that has not heard of the failover, waits MoveAfter there if it fell silent.
func (c *Control) detect(now core.Tick) {
	ds := make([]chunkstore.RecordedDisk, len(c.disks))
	for i, e := range c.disks {
		ds[i] = e.RecordedDisk
		if !e.Up {
			ds[i].DownSince = now - min(e.Age, now)
			if e.Age >= chunkstore.RefillAfter && !e.Gone && !slices.Contains(c.refills, e.ID) {
				// A clock that reads less than the age could not count it; the disk refills at once.
				c.refills = append(c.refills, e.ID)
			}
		} else if markedDown(&c.table, e.ID) && names(&c.table, e.ID, false) {
			// A step over several tables holds the record up until the last PG's mark.
			ds[i].Up, ds[i].DownSince = false, now
		}
	}
	c.rec = chunkstore.NewDiskRecord(ds)
	c.det = chunkstore.NewDetector(&c.rec, now, &c.probes)
	if c.round == 1 {
		c.grace = chunkstore.Grace{Boot: now + MoveAfter + chunkstore.RetryAfter + chunkstore.NodeDownAfter}
	}
	c.det.Await(&c.grace)
	c.det.View(&c.table, c.pin)
}

// Drain sets or ends an operator's drain of disk id, which the next Step commits.
func (c *Control) Drain(id uint32, on bool) error {
	if id == 0 || int(id) > len(c.disks) || c.disks[id-1].Gone {
		return ErrUnknownDisk
	}
	c.drains = slices.DeleteFunc(c.drains, func(x uint32) bool { return x == id })
	if on {
		c.drains = append(c.drains, id)
	}
	return nil
}

// Lost takes an operator's declaration at now that disk id, down, will not return, which the next
// Step commits: its log is gone, so its members refill at once, its leaving members go with no
// report, and a later report of its log is refused. ErrUnknownDisk for a disk the record has not
// committed; chunkstore.ErrLostRefused for one the record has up, or that a PG's current members
// hold not marked down. It has committed once Disks shows the disk gone.
func (c *Control) Lost(now core.Tick, id uint32) error { return c.stageExit(now, diskExit{id, false}) }

// Remove takes an operator's removal at now of disk id, drained or of a class no pool takes, which
// the next Step commits as Lost does a declaration. ErrUnknownDisk for a disk the record has not
// committed; ErrNotDrained unless its drain has committed or no pool, staged ones included, takes its
// class, and no PG of the committed table names it, in its members, leaving ones included, or in an
// interval since its last activated one.
func (c *Control) Remove(now core.Tick, id uint32) error { return c.stageExit(now, diskExit{id, true}) }

var (
	// ErrUnknownPG reports an operator's command naming a PG the committed table lacks.
	ErrUnknownPG = errors.New("meta: no such PG")
	// ErrIntervalMoved reports a give-up of an interval that is neither the PG's current one nor one a give-up records.
	ErrIntervalMoved = errors.New("meta: the PG's interval moved")
	// ErrPGMoving reports an edit of a PG with a leaving member.
	ErrPGMoving = errors.New("meta: the PG has a leaving member")
	// ErrEditMembers reports an edit naming disks other than the PG's members, in some order.
	ErrEditMembers = errors.New("meta: an edit must name the PG's members, in some order")
)

// Edit takes an operator's edit of a PG's member order and pin, which the next table commits unless the PG has moved by
// then: one naming no disk pins or unpins the PG's members at that step. ErrUnknownPG for a PG the committed table lacks,
// ErrUnknownDisk for a disk the record lacks or has gone, ErrPGMoving for a PG with a leaving member, ErrEditMembers for
// disks other than the members. The placement rules may still ignore it, as Next ignores an edit past the pool's failure
// domains.
func (c *Control) Edit(ed chunkstore.Edit) error {
	for _, d := range ed.Disks {
		if d == 0 || int(d) > len(c.disks) || c.disks[d-1].Gone {
			return ErrUnknownDisk
		}
	}
	if _, err := c.editOf(ed); err != nil {
		return err
	}
	c.edits = append(c.edits, ed)
	return nil
}

// editOf returns ed as Next takes it on the committed table, naming the PG's members if it names no disk.
func (c *Control) editOf(ed chunkstore.Edit) (chunkstore.Edit, error) {
	ms, err := editMembers(c.table.Entry(ed.PG))
	if err != nil {
		return ed, err
	}
	if len(ed.Disks) == 0 {
		ed.Disks = ms
	} else if !slices.Equal(slices.Sorted(slices.Values(ed.Disks)), slices.Sorted(slices.Values(ms))) {
		return ed, ErrEditMembers
	}
	return ed, nil
}

// editMembers returns e's member disks in order: ErrUnknownPG for no entry, ErrPGMoving while a member is leaving.
func editMembers(e *chunkstore.PGEntry) ([]uint32, error) {
	if e == nil {
		return nil, ErrUnknownPG
	}
	var ms []uint32
	for _, m := range e.Members {
		if m.Leaving {
			return nil, ErrPGMoving
		}
		ms = append(ms, m.Disk)
	}
	return ms, nil
}

// GiveUp takes an operator's give-up at now of PG pg's current interval, interval, and of what it left unfound or, if
// stopped, every chunk of the PG, which the next Step commits as chunkstore.CheckGiveUp makes it from the committed table,
// the disk record and the primary's latest report. ErrUnknownPG for a PG the committed table lacks, ErrIntervalMoved for
// an interval it does not have as current; chunkstore.ErrGiveUpCandidate or ErrNothingLost for one it refuses. A
// give-up of an interval the table's newest give-up covers passes, giving up nothing more, so an operator may repeat
// a command whose answer was lost; it has committed once GivenUp reports it.
func (c *Control) GiveUp(now core.Tick, pg core.PGID, interval uint32) error {
	c.begin(now)
	x := chunkstore.PGInterval{PG: pg, Interval: interval}
	if _, err := c.giveUp(x); err != nil {
		return err
	}
	if _, done := c.GivenUp(x); done {
		return nil
	}
	if !slices.Contains(c.giveUps, x) {
		c.giveUps = append(c.giveUps, x)
	}
	return nil
}

// GivenUp is the first give-up the committed table records of x's PG at or past x's interval, which covers it.
func (c *Control) GivenUp(x chunkstore.PGInterval) (chunkstore.GiveUp, bool) {
	if e := c.table.Entry(x.PG); e != nil {
		if i := slices.IndexFunc(e.GiveUps, func(g chunkstore.GiveUp) bool { return g.Interval >= x.Interval }); i >= 0 {
			return e.GiveUps[i], true
		}
	}
	return chunkstore.GiveUp{}, false
}

// giveUp checks give-up x against the committed state.
func (c *Control) giveUp(x chunkstore.PGInterval) (chunkstore.PGGiveUp, error) {
	e := c.table.Entry(x.PG)
	if e == nil {
		return chunkstore.PGGiveUp{}, ErrUnknownPG
	}
	if _, done := c.GivenUp(x); done {
		return chunkstore.PGGiveUp{}, nil
	}
	if e.Interval != x.Interval {
		return chunkstore.PGGiveUp{}, ErrIntervalMoved
	}
	return chunkstore.CheckGiveUp(x.PG, e, func(d uint32) bool { return d != 0 && int(d) <= len(c.disks) && c.disks[d-1].Gone }, c.watch.Lead(&c.table, x.PG))
}

// diskExit is a declaration or a removal staged until it commits.
type diskExit struct {
	id     uint32
	remove bool
}

func (c *Control) stageExit(now core.Tick, x diskExit) error {
	c.begin(now)
	if err := c.exit(x); err != nil {
		return err
	}
	if !c.disks[x.id-1].Gone && !slices.Contains(c.exits, x) {
		c.exits = append(c.exits, x)
	}
	return nil
}

// exit checks x against the committed state and applies it to the record; a disk already gone
// passes, so an operator may repeat a command whose answer was lost.
func (c *Control) exit(x diskExit) error {
	if x.id == 0 || int(x.id) > len(c.disks) {
		return ErrUnknownDisk
	}
	if c.disks[x.id-1].Gone {
		return nil
	}
	if x.remove {
		d := c.disks[x.id-1]
		if !d.Drain && slices.ContainsFunc(c.nextPools(), func(p PoolRecord) bool { return p.Pool.DiskClass == "" || p.Pool.DiskClass == d.Class }) {
			return ErrNotDrained
		}
		if n := naming(&c.table, x.id, true); n > 0 {
			return fmt.Errorf("%w: %d PGs still name it", ErrNotDrained, n)
		}
		return c.rec.Remove(x.id)
	}
	if names(&c.table, x.id, false) {
		return chunkstore.ErrLostRefused
	}
	return c.rec.Lost(x.id)
}

// names reports whether a PG of t names disk id: with past, as a member or in
// an interval since its last activated one; without, as a member of its current interval not marked
// down, which the epoch model's Lost needs.
func names(t *chunkstore.Table, id uint32, past bool) bool { return naming(t, id, past) > 0 }

// naming counts the PGs of t that name disk id, as names does.
func naming(t *chunkstore.Table, id uint32, past bool) int {
	n := 0
	for _, pt := range t.Pools {
		for _, e := range pt.PGs {
			if slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return m.Disk == id && (past || m.Mark != chunkstore.MarkDown) }) ||
				past && slices.ContainsFunc(e.Past, func(p chunkstore.PastInterval) bool {
					return slices.ContainsFunc(p.Members, func(m chunkstore.Member) bool { return m.Disk == id })
				}) {
				n++
			}
		}
	}
	return n
}

// reapply applies again each staged declaration and removal, which a reload of the record drops,
// and drops those the committed state now refuses, undoing them in the record, so a refused one
// never commits, and returning their errors; it does the same with
// the staged give-ups, dropping those committed, and returns the others' records.
func (c *Control) reapply() ([]chunkstore.PGGiveUp, error) {
	var errs []error
	var gs []chunkstore.PGGiveUp
	c.giveUps = slices.DeleteFunc(c.giveUps, func(x chunkstore.PGInterval) bool {
		g, err := c.giveUp(x)
		_, done := c.GivenUp(x)
		if err != nil {
			errs = append(errs, fmt.Errorf("meta: PG %d.%d interval %d: %w", x.PG.Pool, x.PG.Index, x.Interval, err))
		} else if !done {
			gs = append(gs, g)
		}
		return err != nil || done
	})
	var dropped []uint32
	c.exits = slices.DeleteFunc(c.exits, func(x diskExit) bool {
		err := c.exit(x)
		if err != nil {
			errs = append(errs, fmt.Errorf("meta: disk %d: %w", x.id, err))
			dropped = append(dropped, x.id)
		}
		return err != nil
	})
	for _, id := range dropped {
		if !slices.ContainsFunc(c.exits, func(x diskExit) bool { return x.id == id }) {
			c.rec.Restore(id)
			if m, _ := c.det.Mark(id); m == chunkstore.MarkUp {
				c.rec.Up(id)
			}
		}
	}
	return gs, errors.Join(errs...)
}

// SetFormat stages level as the cluster's format level for the next Step; it must be above the
// committed one, and this leader must have heard, within node_down_after, from every node with a
// disk committed up and every control-plane voter, and from none on a release below it.
func (c *Control) SetFormat(level uint32) error {
	if err := c.checkFormat(level); err != nil {
		return err
	}
	c.stagedFormat = level
	return nil
}

// Finalize stages level, the release of the binary asking, as the format level, as SetFormat
// does; a level above own, the leader's release, is refused, as the leader cannot read the kinds
// it allows.
func (c *Control) Finalize(level, own uint32) error {
	if level > own {
		return fmt.Errorf("%w: level %d is above this leader's release %d", ErrFormatLevel, level, own)
	}
	return c.SetFormat(level)
}

func (c *Control) checkFormat(level uint32) error {
	if level <= c.format || slices.ContainsFunc(c.nodes, func(n nodeState) bool { return n.release < level }) || c.votersBelow(level) {
		return ErrFormatLevel
	}
	for _, e := range c.disks {
		if e.Up && !slices.ContainsFunc(c.nodes, func(n nodeState) bool { return n.id == e.Node }) {
			return ErrFormatLevel
		}
	}
	return nil
}

// Format is the committed format level.
func (c *Control) Format() uint32 { return c.format }

// OldReleases lists the nodes heard from whose release is below the format level, which a
// condition names; their disks are not marked up.
func (c *Control) OldReleases() []uint32 {
	var ns []uint32
	for _, n := range c.nodes {
		if n.release < c.format {
			ns = append(ns, n.id)
		}
	}
	return ns
}

// Disks is the disk record as last committed.
func (c *Control) Disks() []DiskEntry { return slices.Clone(c.disks) }

// EachDisk calls f with each disk of the committed record, as Disks lists them.
func (c *Control) EachDisk(f func(d DiskEntry)) {
	for _, d := range c.disks {
		f(d)
	}
}

// liveRecord is the record with each disk's mark from the detector.
func (c *Control) liveRecord() []chunkstore.RecordedDisk {
	ds := slices.Clone(c.rec.Disks())
	for i := range ds {
		if !ds[i].Gone {
			m, since := c.det.Mark(ds[i].ID)
			ds[i].Up, ds[i].DownSince = m == chunkstore.MarkUp, since
		}
	}
	return ds
}

// diskView is the live record as it commits at now: each disk's age while down in whole AgeSteps.
func (c *Control) diskView(live []chunkstore.RecordedDisk, now core.Tick) []DiskEntry {
	v := make([]DiskEntry, len(live))
	for i, d := range live {
		v[i] = DiskEntry{RecordedDisk: d, Drain: !d.Gone && slices.Contains(c.drains, d.ID)}
		if !d.Up && !d.Gone {
			v[i].Age = (now - min(d.DownSince, now)) / AgeStep * AgeStep
			if slices.Contains(c.refills, d.ID) {
				v[i].Age = max(v[i].Age, chunkstore.RefillAfter)
			}
		}
		if m, ok := c.marked(d.ID, false); ok && !d.Gone {
			v[i].Maint, v[i].MaintLeft = true, (m-min(m, now))/AgeStep*AgeStep
		}
		if m, ok := c.marked(d.ID, true); ok && !d.Gone {
			v[i].Hold, v[i].HoldLeft = true, (m-min(m, now))/AgeStep*AgeStep
		}
		v[i].DownSince = 0
	}
	return v
}

// poolDisks is each disk of in, with its capacity figures, that the record knows and whose log is
// not gone, at the node, class, mark and drain the record gives it, draining too on a node of role
// meta, since leaving the pool would drop its members at once.
func (c *Control) poolDisks(in []chunkstore.Disk) []chunkstore.Disk {
	ds := c.rec.Disks()
	var out []chunkstore.Disk
	for _, d := range in {
		if d.ID == 0 || int(d.ID) > len(ds) || ds[d.ID-1].Gone {
			continue
		}
		only := slices.ContainsFunc(c.nodes, func(n nodeState) bool { return n.id == ds[d.ID-1].Node && n.only })
		d.Node, d.Class, d.Drain = ds[d.ID-1].Node, ds[d.ID-1].Class, only || slices.Contains(c.drains, d.ID)
		d.Mark, d.DownSince = c.det.Mark(d.ID)
		if _, ok := c.marked(d.ID, false); ok {
			d.Mark, d.DownSince = chunkstore.MarkMaint, 0
		} else if _, ok := c.marked(d.ID, true); ok && d.Mark == chunkstore.MarkDown {
			// A held disk counts as down for less than refill_after, so degraded_refill_after still refills its PGs below min_live.
			// A refill flag beside a hold is a new leader's, from the record's age, since an operator's refill ends the hold.
			d.DownSince = max(d.DownSince, c.now-min(c.now, chunkstore.RefillAfter-1))
		} else if slices.Contains(c.refills, d.ID) {
			d.Refill = d.Mark == chunkstore.MarkDown
		}
		out = append(out, d)
	}
	return out
}

// metaNodes and halts are what the nodes' heartbeats report for PlaceVoters.
func (c *Control) metaNodes() []uint32 {
	var ns []uint32
	for _, n := range c.nodes {
		if n.meta && n.release >= c.format {
			ns = append(ns, n.id)
		}
	}
	return ns
}

// Reported is the metadata replicas node last reported.
func (c *Control) Reported(node uint32) []ReplicaReport {
	if i, ok := slices.BinarySearchFunc(c.nodes, node, func(n nodeState, id uint32) int { return cmp.Compare(n.id, id) }); ok {
		return slices.Clone(c.nodes[i].reps)
	}
	return nil
}

// holdsNode reports whether the disk record holds a disk of node that is not gone, or the session table a session of it.
func (c *Control) holdsNode(node uint32) bool {
	return slices.ContainsFunc(c.disks, func(d DiskEntry) bool { return d.Node == node && !d.Gone }) ||
		slices.ContainsFunc(c.sess.Sessions, func(e SessionEntry) bool { return e.Node == node })
}

// EachHeard calls f with each node heard from, the release of its last report and when the leader
// took it, a node whose release was below the format level even past node_down_after while the
// disk record or the session table still names it.
func (c *Control) EachHeard(f func(node, release uint32, heard core.Tick)) {
	for _, ns := range [...][]nodeState{c.nodes, c.refused} {
		for _, n := range ns {
			f(n.id, n.release, n.heard)
		}
	}
}

// FailedDevices is every device the nodes heard from report failed, or report opened under a log
// the record refuses, by node.
func (c *Control) FailedDevices() []FailedDevice {
	var fs []FailedDevice
	for _, n := range c.nodes {
		for _, d := range n.failed {
			fs = append(fs, FailedDevice{Node: n.id, Device: d})
		}
	}
	return fs
}

func (c *Control) halts() []Halt {
	var hs []Halt
	for _, n := range c.nodes {
		hs = append(hs, n.halts...)
	}
	return hs
}

// memberOps appends the writes of the disks whose entry v changes, the record's version and the format level.
func (c *Control) memberOps(ops []Op, n *ctlState) []Op {
	changed := false
	for i := range n.disks {
		e := appendDisk(nil, &n.disks[i])
		if i >= len(c.disks) || !bytes.Equal(e, appendDisk(nil, &c.disks[i])) {
			ops, changed = append(ops, Put(diskKey(n.disks[i].ID), e)), true
		}
	}
	if changed {
		n.diskV++
		ops = append(ops, Put(ctlKey(CtlMembership, nil), bigEndian.AppendUint64(nil, n.diskV)))
	}
	if n.format != c.format {
		ops = append(ops, Put(ctlKey(CtlFormat, nil), binary.AppendUvarint(nil, uint64(n.format))))
	}
	return ops
}

// holdDown keeps up in v each disk committed up that a PG of v's table still names live, as a table
// cut short of its last PG's mark leaves it, and reports whether it kept any: the session table's
// acknowledgment counts a disk down in the record as holding every version.
func (c *Control) holdDown(n *ctlState) bool {
	held := false
	for i := range min(len(n.disks), len(c.disks)) {
		if d := &n.disks[i]; c.disks[i].Up && !d.Up && !d.Gone && names(&n.table, d.ID, false) {
			d.Up, d.Age, held = true, 0, true
		}
	}
	return held
}

func diskKey(id uint32) []byte { return ctlKey(CtlMembership, bigEndian.AppendUint32(nil, id)) }

const (
	diskUp = 1 << iota
	diskGone
	diskDrain
	diskMaint
	diskHold
)

// A disk's entry: its log ID and device, 8 bytes each, its node as a uvarint, a flags byte of up,
// gone, drain, maintenance and hold, its age while down in ticks as a uvarint, its class as length
// and bytes, then the maintenance and the hold's time left in ticks as uvarints, each if set.
func appendDisk(dst []byte, e *DiskEntry) []byte {
	dst = bigEndian.AppendUint64(bigEndian.AppendUint64(dst, e.Log), e.Device)
	dst = binary.AppendUvarint(dst, uint64(e.Node))
	f := byte(0)
	for i, b := range [...]bool{e.Up, e.Gone, e.Drain, e.Maint, e.Hold} {
		if b {
			f |= 1 << i
		}
	}
	dst = appendBytes(binary.AppendUvarint(append(dst, f), uint64(e.Age)), []byte(e.Class))
	if e.Maint {
		dst = binary.AppendUvarint(dst, uint64(e.MaintLeft))
	}
	if e.Hold {
		dst = binary.AppendUvarint(dst, uint64(e.HoldLeft))
	}
	return dst
}

// decodeDisk decodes disk id's entry; ErrMalformed for a disk up and gone, drained, in maintenance or held once gone, an
// age while up, or anything appendDisk would not write.
func decodeDisk(id uint32, b []byte) (DiskEntry, error) {
	if len(b) < 16 {
		return DiskEntry{}, ErrMalformed
	}
	d := decoder{b: b[16:]}
	node := d.uvarint()
	f := d.byte()
	e := DiskEntry{RecordedDisk: chunkstore.RecordedDisk{ID: id, Log: bigEndian.Uint64(b), Device: bigEndian.Uint64(b[8:]), Node: uint32(node), Up: f&diskUp != 0, Gone: f&diskGone != 0},
		Drain: f&diskDrain != 0, Maint: f&diskMaint != 0, Hold: f&diskHold != 0}
	e.Age, e.Class = core.Tick(d.uvarint()), string(d.bytes())
	if e.Maint {
		e.MaintLeft = core.Tick(d.uvarint())
	}
	if e.Hold {
		e.HoldLeft = core.Tick(d.uvarint())
	}
	if d.bad || len(d.b) != 0 || node > 1<<32-1 || f >= 1<<5 || e.Up && (e.Gone || e.Age != 0) || e.Gone && (e.Drain || e.Maint || e.Hold) || !bytes.Equal(appendDisk(nil, &e), b) {
		return DiskEntry{}, ErrMalformed
	}
	return e, nil
}

func markedDown(t *chunkstore.Table, id uint32) bool {
	for _, pt := range t.Pools {
		for _, e := range pt.PGs {
			if slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return m.Disk == id && m.Mark == chunkstore.MarkDown }) {
				return true
			}
		}
	}
	return false
}
