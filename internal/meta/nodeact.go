package meta

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// The node actions are docs/design/operator-tools.md's Actions; the maintenance mark's end is
// models/epoch/epoch.tla's MarkDisk from maint, to up at the node's return and to down at the deadline, the out-of-service fact
// models/sessions/sessions.tla's StageStart, CommitStart, StageFact and CommitFact.

var (
	// ErrUnknownNode reports a node action on a node with no disk the record holds.
	ErrUnknownNode = errors.New("meta: the record holds no disk of the node")
	// ErrNodeNotUp reports a maintenance mark on a node with a disk down.
	ErrNodeNotUp = errors.New("meta: the node is not up")
	// ErrNodeNotDown reports a refill or a hold of a node with a disk up.
	ErrNodeNotDown = errors.New("meta: the node is not down")
	// ErrLastCleanCopy reports a maintenance mark on a node that may hold a chunk's last clean copy.
	ErrLastCleanCopy = errors.New("meta: the node may hold a chunk's last clean copy")
	// ErrGroupMajority reports a maintenance mark that would leave a metadata group without a majority of up voters.
	ErrGroupMajority = errors.New("meta: a metadata group would be left without a majority of up voters")
	// ErrNoDestination reports a drain of a disk some of whose members no other disk can take.
	ErrNoDestination = errors.New("meta: no disk can take some member of the disk")
	// ErrSizeUnknown reports a drain or refill a leader that took over cannot judge until an up disk's node reports its size: the operator repeats it.
	ErrSizeUnknown = errors.New("meta: the leader has not heard every up disk's size since it took over")
	// ErrSessionsLive reports an out-of-service fact for a node with a session not fenced with its fence acknowledged.
	ErrSessionsLive = errors.New("meta: a session of the node is not fenced with its fence acknowledged")
	// ErrNoRefillDisk reports a refill of a node some of whose members no eligible disk can take.
	ErrNoRefillDisk = errors.New("meta: no eligible disk can take some member of the node")
)

// diskMark is an operator's maintenance mark on a disk, or with hold a hold of its refills, until a time on the leader's clock
// or the disk's return: away is set once the detector had the disk down under it, for a maintenance mark as silent for node_down_after.
type diskMark struct {
	disk  uint32
	hold  bool
	away  bool
	until core.Tick
}

// voterMark is an operator's maintenance mark on a control-plane voter whose node has no disk, until a time on the
// leader's clock or the voter's return: away is set once it was silent for node_down_after.
type voterMark struct {
	node  uint32
	away  bool
	until core.Tick
}

// diskless reports whether node holds a voter of the control-plane group and no disk.
func (c *Control) diskless(node uint32) bool {
	return c.ctlVoter(node) && len(c.nodeDisks(node)) == 0
}

// ctlVoter reports whether node holds a voter of the control-plane group.
func (c *Control) ctlVoter(node uint32) bool {
	return len(c.smap.Groups) > 0 && slices.ContainsFunc(c.smap.Groups[0].Voters, func(v Replica) bool { return v.Node == node })
}

// markVoter is Maintenance for a control-plane voter on a node with no disk.
func (c *Control) markVoter(now core.Tick, node uint32, d core.Tick, end bool) error {
	if !end {
		if !c.voterHeard(node) {
			return ErrNodeNotUp
		}
		if err := c.majorityLost(node); err != nil {
			return err
		}
	}
	c.voterMarks = slices.DeleteFunc(c.voterMarks, func(m voterMark) bool { return m.node == node })
	if !end {
		c.voterMarks = append(c.voterMarks, voterMark{node: node, until: now + d})
	}
	return nil
}

// votersMark reports whether a, once taken, marks a control-plane voter on a node with no disk.
func votersMark(a *Admin) bool { return a.Op == AdminMaintenance && a.reset }

func (c *Control) voterHeard(node uint32) bool {
	return slices.ContainsFunc(c.voters, func(v nodeState) bool { return v.id == node })
}

// expireVoters ends each voter's mark due at now, whose voter was silent under it and is heard again, or whose node is a voter no more.
func (c *Control) expireVoters(now core.Tick) {
	c.voterMarks = slices.DeleteFunc(c.voterMarks, func(m voterMark) bool { return m.until <= now || m.away && c.voterHeard(m.node) || !c.ctlVoter(m.node) })
	for i := range c.voterMarks {
		m := &c.voterMarks[i]
		m.away = m.away || !c.voterHeard(m.node)
	}
}

// marked is when disk id's maintenance mark, or with hold its hold, ends, false for none.
func (c *Control) marked(id uint32, hold bool) (core.Tick, bool) {
	for _, m := range c.marks {
		if m.disk == id && m.hold == hold {
			return m.until, true
		}
	}
	return 0, false
}

// unmark ends disk id's maintenance mark, or with hold its hold, at now, and reports whether there was one.
func (c *Control) unmark(id uint32, hold bool, now core.Tick) bool {
	n := len(c.marks)
	c.marks = slices.DeleteFunc(c.marks, func(m diskMark) bool { return m.disk == id && m.hold == hold })
	if len(c.marks) < n && !hold {
		c.det.SetDownSince(id, now)
	}
	return len(c.marks) < n
}

// expire takes the marks from the committed record once, each ending its time left after now, then
// ends each mark due at now or whose disk was away and this detector has heard up again: a maintenance mark on a disk
// the detector holds down leaves it down from the mark's end, from which refill_after counts.
func (c *Control) expire(now core.Tick) {
	if !c.marksRead {
		c.marksRead = true
		for _, e := range c.disks {
			if e.Maint {
				c.marks = append(c.marks, diskMark{disk: e.ID, until: now + e.MaintLeft})
			}
			if e.Hold {
				c.marks = append(c.marks, diskMark{disk: e.ID, hold: true, until: now + e.HoldLeft})
			}
		}
	}
	for i := range c.marks {
		m := &c.marks[i]
		if mark, _ := c.det.Mark(m.disk); mark == chunkstore.MarkDown {
			m.away = m.away || m.hold || c.det.Silent(m.disk)
		} else if m.away && c.det.Known(m.disk) {
			m.until = min(m.until, now)
		}
	}
	for _, m := range slices.Clone(c.marks) {
		if m.until <= now {
			c.unmark(m.disk, m.hold, m.until)
		}
	}
	c.refills = slices.DeleteFunc(c.refills, func(id uint32) bool { m, _ := c.det.Mark(id); return m != chunkstore.MarkDown })
	c.expireVoters(now)
}

// nodeDisks is each disk of node the record holds and whose log is not gone.
func (c *Control) nodeDisks(node uint32) []uint32 {
	var ids []uint32
	for _, d := range c.rec.Disks() {
		if d.Node == node && !d.Gone {
			ids = append(ids, d.ID)
		}
	}
	return ids
}

// Maintenance takes an operator's maintenance mark at now on every disk of node for d, or with end
// ends it, which the next Step commits: the node's members are marked in maintenance whatever the
// detector says until the mark ends, at its time or once the node is back after node_down_after of
// silence, then up if the detector has them up and down from the end otherwise. A control-plane voter on a node with no
// disk takes a mark of this lead alone. ErrUnknownNode for any other node with no disk; ErrNodeNotUp while a disk of it not in
// maintenance is down; ErrGroupMajority when a metadata group with a voter on it would keep no
// majority of up voters without it; ErrLastCleanCopy, unless force, when a PG may hold a chunk's
// last clean copy on it. An end of no mark passes, so an operator may repeat it.
func (c *Control) Maintenance(now core.Tick, node uint32, d core.Tick, end, force bool) error {
	c.begin(now)
	if c.diskless(node) {
		return c.markVoter(now, node, d, end)
	}
	ids := c.nodeDisks(node)
	if len(ids) == 0 {
		return ErrUnknownNode
	}
	if end {
		for _, id := range ids {
			c.unmark(id, false, now)
		}
		return nil
	}
	for _, id := range ids {
		if m, _ := c.det.Mark(id); m != chunkstore.MarkUp {
			if _, ok := c.marked(id, false); !ok {
				return ErrNodeNotUp
			}
		}
	}
	if err := c.majorityLost(node); err != nil {
		return err
	}
	if pgs := c.lastCopies(node); len(pgs) > 0 && !force {
		return fmt.Errorf("%w: %d PGs, PG %s first", ErrLastCleanCopy, len(pgs), pgName(pgs[0]))
	}
	for _, id := range ids {
		c.unmark(id, false, now)
		c.marks = append(c.marks, diskMark{disk: id, until: now + d})
	}
	return nil
}

// lastCopies is each PG with a member up on node that the committed table does not show holding
// a clean copy elsewhere: one whose current interval is recorded recovered and that has a member
// up off node that is not leaving. Whatever the leader cannot tell counts as a last copy.
func (c *Control) lastCopies(node uint32) []core.PGID {
	ds := c.rec.Disks()
	on := func(m chunkstore.Member) bool {
		return m.Mark == chunkstore.MarkUp && m.Disk >= 1 && int(m.Disk) <= len(ds) && ds[m.Disk-1].Node == node
	}
	var pgs []core.PGID
	for _, pt := range c.table.Pools {
		for i, e := range pt.PGs {
			if !slices.ContainsFunc(e.Members, on) {
				continue
			}
			if e.Recovered && slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return m.Mark == chunkstore.MarkUp && !m.Leaving && !on(m) }) {
				continue
			}
			pgs = append(pgs, core.PGID{Pool: pt.ID, Index: uint32(i)})
		}
	}
	return pgs
}

// majorityLost is ErrGroupMajority for the first metadata group, the control-plane group included,
// with a voter on node whose other voters up are no majority. A group's voters are those of the
// newest configuration any of its replicas reports, so a replacement under way counts the voters
// the shard map does not list yet; a voter is up while the node that reports it, a control-plane
// voter's being its host, has been heard within node_down_after and is not in maintenance, and its
// replica is neither halted nor blank, holding no configuration as one no leader reached. A
// report carries a joint configuration's incoming half alone, so a group whose newest one is
// joint refuses any node hosting a replica of it until it leaves.
func (c *Control) majorityLost(node uint32) error {
	type conf struct {
		group, index uint64
		joint        bool
		voters       []uint64
	}
	type host struct {
		group, id uint64
		node      uint32
		live      bool
	}
	var confs []conf
	var hosts []host
	for _, ns := range [...][]nodeState{c.nodes, c.voters} {
		for _, n := range ns {
			for _, r := range n.reps {
				if r.Removed {
					continue
				}
				halted := slices.ContainsFunc(n.halts, func(h Halt) bool { return h.Group == r.Group && h.ID == r.ID })
				hosts = append(hosts, host{r.Group, r.ID, n.id, !halted && len(r.Voters) > 0})
				switch i := slices.IndexFunc(confs, func(x conf) bool { return x.group == r.Group }); {
				case i < 0:
					confs = append(confs, conf{r.Group, r.ConfIndex, r.Joint, r.Voters})
				case r.ConfIndex > confs[i].index:
					confs[i] = conf{r.Group, r.ConfIndex, r.Joint, r.Voters}
				}
			}
		}
	}
	for _, g := range confs {
		if g.joint && slices.ContainsFunc(hosts, func(h host) bool { return h.group == g.group && h.node == node }) {
			return fmt.Errorf("%w: group %d is changing its voters", ErrGroupMajority, g.group)
		}
		on, up := false, 0
		var marked []string
		for _, v := range g.voters {
			at := func(h host) bool { return h.group == g.group && h.id == v }
			switch {
			case slices.ContainsFunc(hosts, func(h host) bool { return at(h) && h.node == node }):
				on = true
			case slices.ContainsFunc(hosts, func(h host) bool {
				if at(h) && c.maintained(h.node) {
					marked = append(marked, "node "+strconv.Itoa(int(h.node)))
					return true
				}
				return false
			}):
			case slices.ContainsFunc(hosts, func(h host) bool { return at(h) && h.live }):
				up++
			}
		}
		if on && up <= len(g.voters)/2 {
			why := ""
			if len(marked) > 0 {
				why = ", with " + strings.Join(marked, ", ") + " in maintenance"
			}
			return fmt.Errorf("%w: group %d keeps %d of %d voters up%s", ErrGroupMajority, g.group, up, len(g.voters), why)
		}
	}
	return nil
}

// maintained reports whether a disk of node, or its control-plane voter with no disk, is in maintenance.
func (c *Control) maintained(node uint32) bool {
	return slices.ContainsFunc(c.voterMarks, func(m voterMark) bool { return m.node == node }) ||
		slices.ContainsFunc(c.nodeDisks(node), func(id uint32) bool { _, ok := c.marked(id, false); return ok })
}

// Maintained appends to dst each node with a disk the committed record holds in maintenance, and each
// of VotersMaintained, in rising order, once each.
func (c *Control) Maintained(dst []uint32) []uint32 {
	for i := range c.disks {
		if d := &c.disks[i]; d.Maint && !slices.Contains(dst, d.Node) {
			dst = append(dst, d.Node)
		}
	}
	dst = c.VotersMaintained(dst)
	slices.Sort(dst)
	return dst
}

// VotersMaintained appends to dst the node of each control-plane voter with no disk whose maintenance
// mark's audit entry, and any other of the node's, committed: a leader hands its leadership on under its mark, so it writes the entry first.
func (c *Control) VotersMaintained(dst []uint32) []uint32 {
	c.EachVoterMark(func(node uint32, _ core.Tick) { dst = append(dst, node) })
	return dst
}

// EachVoterMark calls f with each node of VotersMaintained and when its mark ends.
func (c *Control) EachVoterMark(f func(node uint32, until core.Tick)) {
	for _, m := range c.voterMarks {
		if !slices.ContainsFunc(c.audits, func(w auditWait) bool { return w.a.Node == m.node }) {
			f(m.node, m.until)
		}
	}
}

// downNode reports whether every disk of ids is down and none in maintenance.
func (c *Control) downNode(ids []uint32) bool {
	for _, id := range ids {
		_, maint := c.marked(id, false)
		if m, _ := c.det.Mark(id); m != chunkstore.MarkDown || maint {
			return false
		}
	}
	return true
}

// Hold holds the refills of node's down disks past refill_after until now+d, each disk's until it is
// up if that is sooner, or with end ends the hold, which the next Step commits; a member of a PG below min_live still refills after
// degraded_refill_after. ErrUnknownNode for a node with no disk; ErrNodeNotDown unless every disk
// of it is down. An end of no hold passes.
func (c *Control) Hold(now core.Tick, node uint32, d core.Tick, end bool) error {
	c.begin(now)
	ids := c.nodeDisks(node)
	if len(ids) == 0 {
		return ErrUnknownNode
	}
	if !end && !c.downNode(ids) {
		return ErrNodeNotDown
	}
	for _, id := range ids {
		c.unmark(id, true, now)
		if !end {
			c.refills = slices.DeleteFunc(c.refills, func(x uint32) bool { return x == id })
			c.marks = append(c.marks, diskMark{disk: id, hold: true, until: now + d})
		}
	}
	return nil
}

// Refill has the next Step refill the members of each disk of node at once, as if down for
// refill_after, ending any hold: each stays a leaving member until its replacement recovers, and
// the record commits the disk's age as at least refill_after, which a new leader takes as the ask. disks are the disks Step places over. ErrUnknownNode for a node with no
// disk; ErrNodeNotDown unless every disk of it is down; ErrNoRefillDisk when the table that would
// follow keeps a member of it that is not leaving, as one no eligible disk can take, or
// ErrSizeUnknown when it would not once an up disk's node reports its size.
func (c *Control) Refill(now core.Tick, node uint32, disks []chunkstore.Disk) error {
	c.begin(now)
	ids := c.nodeDisks(node)
	if len(ids) == 0 {
		return ErrUnknownNode
	}
	if !c.downNode(ids) {
		return ErrNodeNotDown
	}
	ds := c.poolDisks(disks)
	for i := range ds {
		ds[i].Refill = ds[i].Refill || slices.Contains(ids, ds[i].ID)
	}
	kept := func(ds []chunkstore.Disk) (core.PGID, bool) {
		for _, pt := range c.place(now, ds).Pools {
			for i, e := range pt.PGs {
				if slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return !m.Leaving && slices.Contains(ids, m.Disk) }) {
					return core.PGID{Pool: pt.ID, Index: uint32(i)}, true
				}
			}
		}
		return core.PGID{}, false
	}
	if pg, ok := kept(ds); ok {
		if sized, wait := sizedUp(ds); wait != 0 {
			if _, ok := kept(sized); !ok {
				return sizeUnknown(wait)
			}
		}
		return fmt.Errorf("%w: PG %s", ErrNoRefillDisk, pgName(pg))
	}
	for _, id := range ids {
		c.unmark(id, true, now)
		if !slices.Contains(c.refills, id) {
			c.refills = append(c.refills, id)
		}
	}
	return nil
}

// act takes node action a at now, disks being the disks Step places over.
func (c *Control) act(now core.Tick, a *Admin, disks []chunkstore.Disk) error {
	switch a.Op {
	case AdminMaintenance:
		return c.Maintenance(now, a.Node, a.For, a.End, a.Force)
	case AdminHold:
		return c.Hold(now, a.Node, a.For, a.End)
	case AdminRefill:
		return c.Refill(now, a.Node, disks)
	default:
		return c.OutOfService(now, a.Node, a.End)
	}
}

// Preview is the change to the committed table that placement over disks, the disks Step places
// over, makes once node action a takes effect, or the action's refusal. It stages nothing: it puts
// back the marks, refills, staged out-of-service facts and down counts of the node's disks the action changed.
func (c *Control) Preview(now core.Tick, a *Admin, disks []chunkstore.Disk) (chunkstore.Delta, error) {
	c.begin(now)
	marks, voters, refills, outs := slices.Clone(c.marks), slices.Clone(c.voterMarks), slices.Clone(c.refills), slices.Clone(c.outs)
	ids := c.nodeDisks(a.Node)
	since := make([]core.Tick, len(ids))
	for i, id := range ids {
		_, since[i] = c.det.Mark(id)
	}
	defer func() {
		c.marks, c.voterMarks, c.refills, c.outs = marks, voters, refills, outs
		for i, id := range ids {
			c.det.SetDownSince(id, since[i])
		}
	}()
	if err := c.act(now, a, disks); err != nil {
		return chunkstore.Delta{}, err
	}
	t := c.place(now, c.poolDisks(disks))
	return chunkstore.MakeDelta(&c.table, &t), nil
}

// poolInputs is pool cp's placement inputs over disks: those of its disk_class, and, draining, those
// of another class that hold a member of it in the committed table, so that a change of disk_class
// moves each member off as a drain does, never deleting a copy in the table that adds its
// replacement.
func (c *Control) poolInputs(cp PoolRecord, disks []chunkstore.Disk) chunkstore.PoolInputs {
	pin := chunkstore.PoolInputs{ID: cp.ID, Pool: cp.Pool}
	var pgs []chunkstore.PGEntry
	if j, ok := c.tablePool(cp.ID); ok && !c.plant.replaceUp {
		pgs = c.table.Pools[j].PGs
	}
	other := func(d chunkstore.Disk) bool { return cp.Pool.DiskClass != "" && d.Class != cp.Pool.DiskClass }
	n := 0
	for _, d := range disks {
		if other(d) {
			n = max(n, int(d.ID)+1)
		}
	}
	// Indexed by disk ID: the record numbers disks from 1 as they join, so n is about the disk count.
	held := make([]bool, n)
	for i := 0; i < len(pgs) && n > 0; i++ {
		for _, m := range pgs[i].Members {
			if int(m.Disk) < n {
				held[m.Disk] = true
			}
		}
	}
	for _, d := range disks {
		if other(d) {
			if !held[d.ID] {
				continue
			}
			d.Drain = true
		}
		pin.Disks = append(pin.Disks, d)
	}
	return pin
}

// place is the table Next computes from the committed one over ds, with the staged pools.
func (c *Control) place(now core.Tick, ds []chunkstore.Disk) chunkstore.Table {
	pools := c.nextPools()
	pin := make([]chunkstore.PoolInputs, len(pools))
	for i, cp := range pools {
		pin[i] = c.poolInputs(cp, ds)
		pin[i].Stuck = c.stuckPGs(cp.ID)
	}
	t, _, _ := chunkstore.Next(&c.table, &chunkstore.Inputs{Now: now, Pools: pin})
	return t
}

// Drainable checks a drain of disk id over disks, the disks Step places over: ErrNoDestination
// while a PG of the committed table has a member on it that placement finds no other disk for, as
// on three nodes under rep3, since a drain that cannot finish would only stop refills onto it;
// ErrSizeUnknown instead while placement would find one once an up disk's node reports its size.
func (c *Control) Drainable(id uint32, disks []chunkstore.Disk) error {
	ds := c.poolDisks(disks)
	for i := range ds {
		ds[i].Drain = ds[i].Drain || ds[i].ID == id
	}
	switch pg, none, wait := c.nowhere(id, ds); {
	case wait != 0:
		return sizeUnknown(wait)
	case none:
		return fmt.Errorf("%w: PG %s", ErrNoDestination, pgName(pg))
	}
	return nil
}

// NoDestination is the first PG of the committed table with a member on disk id, not leaving,
// that placement finds no other disk of disks for, false for none or while placement would find
// one once an up disk's node reports its size.
func (c *Control) NoDestination(id uint32, disks []chunkstore.Disk) (core.PGID, bool) {
	pg, none, _ := c.nowhere(id, c.poolDisks(disks))
	return pg, none
}

// nowhere is noDestination, but with none false and wait the first up disk of ds of no known size
// when sizing those disks finds every member a destination.
func (c *Control) nowhere(id uint32, ds []chunkstore.Disk) (pg core.PGID, none bool, wait uint32) {
	if pg, none = c.noDestination(id, ds); !none {
		return pg, false, 0
	}
	if sized, wait := sizedUp(ds); wait != 0 {
		if _, none := c.noDestination(id, sized); !none {
			return pg, false, wait
		}
	}
	return pg, true, 0
}

// sizedUp is ds with each up disk of no known size that does not drain given a size, as its
// node's next report will, and the first such disk, 0 for none: a leader that took over knows a
// disk's size once its node reports. Only whether a disk can take a member counts, so any size does.
func sizedUp(ds []chunkstore.Disk) ([]chunkstore.Disk, uint32) {
	out, first := slices.Clone(ds), uint32(0)
	for i := range out {
		if d := &out[i]; d.Blocks == 0 && !d.Drain && d.Mark == chunkstore.MarkUp {
			d.Blocks, first = math.MaxUint32, cmp.Or(first, d.ID)
		}
	}
	return out, first
}

func sizeUnknown(disk uint32) error {
	return fmt.Errorf("%w: disk %d has not reported its size", ErrSizeUnknown, disk)
}

func (c *Control) noDestination(id uint32, ds []chunkstore.Disk) (core.PGID, bool) {
	for _, cp := range c.nextPools() {
		j, ok := c.tablePool(cp.ID)
		if !ok {
			continue
		}
		pin := c.poolInputs(cp, ds)
		if pg, none := chunkstore.NoDestination(&c.table.Pools[j], &pin, id, c.now); none {
			return core.PGID{Pool: cp.ID, Index: pg}, true
		}
	}
	return core.PGID{}, false
}

// outFact is an out-of-service fact staged for node, or with !on its end.
type outFact struct {
	node uint32
	on   bool
}

func nodeKey(node uint32) []byte { return ctlKey(CtlNode, bigEndian.AppendUint32(nil, node)) }

// OutOfService stages node's out-of-service fact, or with end its end, which the next session
// Txn commits, checking the session table's head. From then on the leader refuses every session
// start from the node, and a start's Txn checks the node has no fact. ErrNodeNotDown while a disk
// of the node is up or in maintenance; ErrSessionsLive while a session of it is not fenced with
// its fence acknowledged, checked again when the Txn is made.
func (c *Control) OutOfService(now core.Tick, node uint32, end bool) error {
	c.begin(now)
	if !end {
		if !c.downNode(c.nodeDisks(node)) {
			return ErrNodeNotDown
		}
		if !fencedAll(&c.sess, node) {
			return ErrSessionsLive
		}
	}
	c.outs = slices.DeleteFunc(c.outs, func(o outFact) bool { return o.node == node })
	if slices.Contains(c.out, node) == end {
		c.outs = append(c.outs, outFact{node, !end})
	}
	return nil
}

// OutOfServiceNodes is the nodes whose out-of-service fact committed, in order.
func (c *Control) OutOfServiceNodes() []uint32 { return slices.Clone(c.out) }

// OutOfServiceStaged reports whether node's fact, or with !on its end, is staged.
func (c *Control) OutOfServiceStaged(node uint32, on bool) bool {
	return slices.Contains(c.outs, outFact{node, on})
}

// outOf reports whether node is out of service, or its fact is staged.
func (c *Control) outOf(node uint32) bool {
	return slices.Contains(c.out, node) || slices.Contains(c.outs, outFact{node, true})
}

// fencedAll reports whether every session of node in t is fenced at a version t acknowledged.
func fencedAll(t *SessionTable, node uint32) bool {
	return !slices.ContainsFunc(t.Sessions, func(e SessionEntry) bool { return e.Node == node && (e.Fenced == 0 || e.Fenced > t.Acked) })
}

// factOps appends the writes of the staged facts to a session Txn p makes, dropping a fact whose
// node has a session not fenced with its fence acknowledged.
func (c *Control) factOps(ops []Op, p *commit) []Op {
	c.outs = slices.DeleteFunc(c.outs, func(o outFact) bool { return o.on && !fencedAll(&c.sess, o.node) })
	for _, o := range c.outs {
		if len(ops) >= maxSessionOps {
			break
		}
		i, ok := slices.BinarySearch(p.next.out, o.node)
		if o.on && !ok {
			p.next.out = slices.Insert(slices.Clone(p.next.out), i, o.node)
			ops = append(ops, Put(nodeKey(o.node), []byte{1}))
		} else if !o.on && ok {
			p.next.out = slices.Delete(slices.Clone(p.next.out), i, i+1)
			ops = append(ops, Delete(nodeKey(o.node)))
		}
		p.facts = append(p.facts, o)
	}
	return ops
}

func nodeAction(op AdminOp) bool {
	return op == AdminMaintenance || op == AdminRefill || op == AdminHold || op == AdminOutOfService
}

// nodeSettled reports whether node action a has committed, and else whether the leader still
// stages it: a maintenance mark or a hold as asked, a refill, or the out-of-service fact; for a
// voter's mark, which nothing but its audit entry commits, that entry.
func (c *Control) nodeSettled(a *Admin) (done, waits bool) {
	if votersMark(a) {
		waits = c.auditing(a)
		return !waits, waits
	}
	if took(&c.ctlState, a, chunkstore.Pool{}) {
		return true, false
	}
	ids := c.nodeDisks(a.Node)
	switch a.Op {
	case AdminMaintenance, AdminHold:
		return false, !slices.ContainsFunc(ids, func(id uint32) bool { _, ok := c.marked(id, a.Op == AdminHold); return ok == a.End })
	case AdminRefill:
		return false, !slices.ContainsFunc(ids, func(id uint32) bool { return !slices.Contains(c.refills, id) })
	}
	return false, c.OutOfServiceStaged(a.Node, !a.End)
}
