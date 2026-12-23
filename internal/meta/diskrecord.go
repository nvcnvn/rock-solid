package meta

import (
	"bytes"
	"encoding/binary"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// AgeStep is how often a down disk's age commits by itself: it is written again each time it grows by a step, and with every
// other change of the record, so a leader counts on from the last write.
const AgeStep = core.Tick(60_000_000)

// DiskEntry is a disk as the record commits it: Up and Gone as the record has them, DownSince unset, its age while down and not gone, its drain,
// and whether an operator marked it in maintenance or held its refills, each with the time left in whole AgeSteps.
type DiskEntry struct {
	chunkstore.RecordedDisk
	Age                 core.Tick
	Drain               bool
	Maint, Hold         bool
	MaintLeft, HoldLeft core.Tick
}

// detect starts the failure detector over the committed record at now. Every detector of a lease
// marks a disk it has not yet heard from silent only once both clocks show MoveAfter, a heartbeat
// and node_down_after since the first one started: a node talking to the old leader, or sent to it
// by a follower that has not heard of the failover, waits MoveAfter there if it fell silent. The
// disks of a node in c.quiet, which spoke to this voter until it fell silent, get no such wait, but a heartbeat at least:
// the leader may have stood still since an earlier detector of its lease.
func (c *Control) detect(now core.Tick) {
	ds := make([]chunkstore.RecordedDisk, len(c.disks))
	gap := core.Tick(0)
	if c.recordAt != 0 {
		gap = now - min(c.recordAt, now)
	}
	for i, e := range c.disks {
		ds[i] = e.RecordedDisk
		ds[i].Flickers = nil
		old := gap
		if n := len(e.Flickers); n > 0 && !e.Out && (c.recordAt == 0 || c.recordLate) {
			// One missed is better than a healthy disk out of use for flickers of days ago. A down disk's entry is written each AgeStep, so an out disk's ages are right.
			old = max(gap, chunkstore.MaxFlickerWindow+healthStep-min(e.Flickers[n-1], chunkstore.MaxFlickerWindow))
		}
		for _, age := range e.Flickers {
			ds[i].Flickers = append(ds[i].Flickers, now-old-age)
		}
		if !e.Up {
			ds[i].DownSince = now - min(e.Age+gap, now)
			if e.Age >= chunkstore.RefillAfter && !e.Gone && !slices.Contains(c.refills, e.ID) {
				// A clock that reads less than the age could not count it; the disk refills at once.
				c.refills = append(c.refills, e.ID)
			}
		} else if e.Maint && e.Cause == chunkstore.DownSilent {
			// The record holds a disk in maintenance up while it is away (holdDown), and its silence as its cause.
			ds[i].Up, ds[i].DownSince = false, now
		} else if markedDown(&c.table, e.ID) && names(&c.table, e.ID, false) {
			// A step over several tables holds the record up until the last PG's mark, so it names no cause: the disk is held as if stalled, and no flicker counted.
			ds[i].Up, ds[i].DownSince, ds[i].Cause, ds[i].Weighed = false, now, chunkstore.DownStalled, true
		}
	}
	c.rec = chunkstore.NewDiskRecord(ds)
	c.det = chunkstore.NewDetector(&c.rec, now, &c.probes)
	if c.round == 1 {
		c.grace = chunkstore.Grace{Boot: now + MoveAfter + chunkstore.RetryAfter + chunkstore.NodeDownAfter}
		if c.plant.lateGrace {
			c.grace.Boot += 5_000_000
		}
	}
	c.det.Await(&c.grace)
	for _, n := range c.quiet {
		n.last.Boot = max(n.last.Boot, now-min(now, chunkstore.NodeDownAfter-chunkstore.RetryAfter))
		c.eachDiskOf(n.id, func(id uint32) { c.det.Quiet(id, n.last) })
	}
	if c.pin == nil {
		disks := c.poolDisks(c.AppendDisks(nil))
		for _, cp := range c.pools {
			c.pin = append(c.pin, c.poolInputs(cp, disks))
		}
	}
	c.det.View(&c.table, c.pin)
	for _, id := range c.resets {
		c.det.TakeBack(id)
	}
}

// eachDiskOf calls f with each disk the record has on node.
func (c *Control) eachDiskOf(node uint32, f func(id uint32)) {
	for _, d := range c.rec.Disks() {
		if d.Node == node && !d.Gone {
			f(d.ID)
		}
	}
}

// spoke ends the silence of node, one of c.quiet's, at its first report to this leader.
func (c *Control) spoke(now core.Tick, node uint32) {
	i := slices.IndexFunc(c.quiet, func(n quietNode) bool { return n.id == node })
	if i < 0 {
		return
	}
	c.quiet = slices.Delete(c.quiet, i, i+1)
	c.eachDiskOf(node, func(id uint32) { c.det.Spoke(id, now) })
}

// quietNode is a node that spoke to this voter before it led and not since, and when it last did.
type quietNode struct {
	id   uint32
	last lease.Time
}

// quietNodes are the nodes that spoke to this voter within MoveAfter, a failover's budget, on both its clocks. Every live
// node reports to every voter, so one that died with the old leader needs no grace: it counts as silent from its last
// report, or from the end of this loop's latest stop, with a heartbeat left at least. One silent here for longer may have
// spoken to the old leader until it died, over a link this voter lacks, and keeps the grace, as does one not heard since the
// voter was last cut off itself.
func (h *CtlHost) quietNodes(ctx *core.Context) []quietNode {
	h.hearing(ctx)
	var quiet []quietNode
	age := min(ctx.Now-ctx.Stood, chunkstore.NodeDownAfter-chunkstore.RetryAfter)
	for _, n := range h.nodes {
		if n.heard > h.cut && ctx.Now < n.heard+MoveAfter && ctx.Raw < n.raw+MoveAfter {
			quiet = append(quiet, quietNode{n.at.Node, lease.Time{Boot: max(n.heard, ctx.Now-min(age, ctx.Now)), Raw: max(n.raw, ctx.Raw-min(age, ctx.Raw))}})
		}
	}
	return quiet
}

// hearing sets cut to now unless more than half of the nodes with disks that spoke within MoveAfter did so within two
// heartbeats: the voter is cut off itself then, or was until now, and which node fell silent it cannot tell.
func (h *CtlHost) hearing(ctx *core.Context) {
	near, all := 0, 0
	for _, n := range h.nodes {
		if age := ctx.Now - n.heard; len(n.loops) > 0 && age < MoveAfter {
			all++
			if age < 2*chunkstore.RetryAfter {
				near++
			}
		}
	}
	if 2*near <= all {
		h.cut = ctx.Now
	}
}

// liveRecord is the record with each disk's mark from the detector.
func (c *Control) liveRecord() []chunkstore.RecordedDisk {
	ds := slices.Clone(c.rec.Disks())
	for i := range ds {
		if !ds[i].Gone {
			m, since := c.det.Mark(ds[i].ID)
			ds[i].Up, ds[i].DownSince = m == chunkstore.MarkUp, since
			ds[i].Health = c.det.Health(ds[i].ID)
		} else {
			ds[i].Health = chunkstore.Health{}
		}
	}
	return ds
}

// healthStep is how finely the record keeps the ages of a disk's flickers.
const healthStep = core.Tick(1_000_000)

// diskView is the live record as it commits at now: each disk's age while down, its flickers' ages in whole healthSteps.
func (c *Control) diskView(live []chunkstore.RecordedDisk, now core.Tick) []DiskEntry {
	v := make([]DiskEntry, len(live))
	for i, d := range live {
		v[i] = DiskEntry{RecordedDisk: d, Drain: !d.Gone && slices.Contains(c.drains, d.ID)}
		v[i].Flickers = nil
		for _, at := range d.Flickers {
			v[i].Flickers = append(v[i].Flickers, (now-at)/healthStep*healthStep)
		}
		if !d.Up && !d.Gone {
			v[i].Age = now - min(d.DownSince, now)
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

// bare is e without what is written only beside another change: a cause found later, but for the silence of a disk in maintenance, whose return ends the mark, and ages that grow, a down disk's within an AgeStep.
func bare(e DiskEntry) []byte {
	e.Age = e.Age / AgeStep * AgeStep
	h := chunkstore.Health{Out: e.Out}
	if e.Maint && e.Cause == chunkstore.DownSilent {
		h.Cause = e.Cause
	}
	e.Health = h
	return appendDisk(nil, &e)
}

// memberOps appends the writes of the disks whose entry n changes, the record's version and the format level. A write to one
// disk writes every disk whose flickers have aged, since the next leader counts each age on from the record's last version.
func (c *Control) memberOps(ops []Op, n *ctlState) []Op {
	changed := false
	for i := range n.disks {
		changed = changed || i >= len(c.disks) || !bytes.Equal(bare(n.disks[i]), bare(c.disks[i])) ||
			slices.Contains(c.resets, n.disks[i].ID) && !bytes.Equal(appendDisk(nil, &n.disks[i]), appendDisk(nil, &c.disks[i]))
	}
	if !changed {
		n.disks = slices.Clone(c.disks)
	}
	for i := range n.disks {
		e := appendDisk(nil, &n.disks[i])
		if i >= len(c.disks) || !bytes.Equal(e, appendDisk(nil, &c.disks[i])) {
			ops = append(ops, Put(diskKey(n.disks[i].ID), e))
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
// acknowledgment counts a disk down in the record as holding every version. One in maintenance has as
// its cause only whether its node was silent, which is all a later leader reads of it.
func (c *Control) holdDown(n *ctlState) bool {
	held := false
	for i := range min(len(n.disks), len(c.disks)) {
		if d := &n.disks[i]; c.disks[i].Up && !d.Up && !d.Gone && names(&n.table, d.ID, false) {
			d.Up, d.Age, held = true, 0, true
			if d.Maint {
				d.Cause = 0
				if c.det.Silent(d.ID) {
					d.Cause = chunkstore.DownSilent
				}
			}
		}
	}
	return held
}

// mostHealth is the longest Health an entry holds.
var mostHealth = chunkstore.Health{Cause: chunkstore.DownSlow, Damped: true, Weighed: true, Out: true, Flickers: slices.Repeat([]core.Tick{1 << 45}, chunkstore.MaxFlickers)}

func diskKey(id uint32) []byte { return ctlKey(CtlMembership, bigEndian.AppendUint32(nil, id)) }

const (
	diskUp = 1 << iota
	diskGone
	diskDrain
	diskMaint
	diskHold
	diskHealth
)

// A disk's health byte: its cause in the low bits, then whether flap damping holds it, its mark was weighed and it is out of use.
const (
	healthCause   = 1<<4 - 1
	healthDamped  = 1 << 4
	healthWeighed = 1 << 5
	healthOut     = 1 << 6
)

func healthByte(h *chunkstore.Health) byte {
	b := byte(h.Cause)
	if h.Damped {
		b |= healthDamped
	}
	if h.Weighed {
		b |= healthWeighed
	}
	if h.Out {
		b |= healthOut
	}
	return b
}

// A disk's entry: its log ID and device, 8 bytes each, its node as a uvarint, a flags byte of up,
// gone, drain, maintenance, hold and health, its age while down in ticks as a uvarint, its class as length
// and bytes, then the maintenance and the hold's time left in ticks as uvarints, each if set,
// and, with health, the health byte, the count of its flickers and their ages in healthSteps, as uvarints.
func appendDisk(dst []byte, e *DiskEntry) []byte {
	dst = bigEndian.AppendUint64(bigEndian.AppendUint64(dst, e.Log), e.Device)
	dst = binary.AppendUvarint(dst, uint64(e.Node))
	f, health := byte(0), healthByte(&e.Health)
	for i, b := range [...]bool{e.Up, e.Gone, e.Drain, e.Maint, e.Hold, health != 0 || len(e.Flickers) > 0} {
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
	if f&diskHealth != 0 {
		dst = binary.AppendUvarint(append(dst, health), uint64(len(e.Flickers)))
		for _, age := range e.Flickers {
			dst = binary.AppendUvarint(dst, uint64(age/healthStep))
		}
	}
	return dst
}

// decodeDisk decodes disk id's entry; ErrMalformed for a disk up and gone, drained, in maintenance, held or with health once gone, an
// age while up, more than MaxFlickers flickers, or anything appendDisk would not write.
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
	if f&diskHealth != 0 {
		h := d.byte()
		e.Health = chunkstore.Health{Cause: chunkstore.DownCause(h & healthCause), Damped: h&healthDamped != 0, Weighed: h&healthWeighed != 0, Out: h&healthOut != 0}
		n := d.uvarint()
		d.bad = d.bad || n > chunkstore.MaxFlickers || e.Cause > chunkstore.DownSlow
		for ; n > 0 && !d.bad; n-- {
			e.Flickers = append(e.Flickers, core.Tick(d.uvarint())*healthStep)
		}
	}
	if d.bad || len(d.b) != 0 || node > 1<<32-1 || f >= 1<<6 || e.Up && (e.Gone || e.Age != 0) || e.Gone && (e.Drain || e.Maint || e.Hold || f&diskHealth != 0) || !bytes.Equal(appendDisk(nil, &e), b) {
		return DiskEntry{}, ErrMalformed
	}
	return e, nil
}

// ExportedDisk is the control plane's entry of a disk, from an export's pair of key k, false for a
// pair of another kind.
func ExportedDisk(k *Key, value []byte) (DiskEntry, bool, error) {
	if k.Space != SpaceCtl || k.Tag != CtlMembership || len(k.Name) != 4 {
		return DiskEntry{}, false, nil
	}
	e, err := decodeDisk(bigEndian.Uint32(k.Name), value)
	return e, true, err
}
