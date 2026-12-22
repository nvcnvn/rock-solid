package ops

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
)

// RetiredDisk is a disk the record holds gone: its node, and Successor, the disk its drive reports
// as since it was formatted again, 0 when none did, as for a disk declared lost.
type RetiredDisk struct {
	Disk      uint32 `json:"disk"`
	Node      uint32 `json:"node"`
	Successor uint32 `json:"successor"`
}

func (r *RetiredDisk) text() string {
	if r.Successor == 0 {
		return fmt.Sprintf("disk %d  retired, was on %s\nretired  its log is gone, declared lost or replaced, and no disk reports from its drive\n", r.Disk, NodeName(r.Node))
	}
	return fmt.Sprintf("disk %d  retired, was on %s\nretired  its drive was formatted again and reports as disk %d: rock-solid explain disk %d\n", r.Disk, NodeName(r.Node), r.Successor, r.Successor)
}

func (v *view) retired() []RetiredDisk {
	if v.ctl == nil {
		return nil
	}
	var rs []RetiredDisk
	for _, d := range v.ctl.Disks {
		if d.Gone {
			rs = append(rs, RetiredDisk{Disk: d.Disk, Node: d.Node, Successor: v.successor(d)})
		}
	}
	return rs
}

// successor is the newest disk the record holds not gone on d's node and device after d, whose
// report of a new log retired d.
func (v *view) successor(d RecordedDisk) uint32 {
	var s uint32
	for _, x := range v.ctl.Disks {
		if x.Disk > d.Disk && !x.Gone && x.Device == d.Device && x.Node == d.Node {
			s = x.Disk
		}
	}
	return s
}

// rebuildItems forecasts each down disk's rebuild, or says why one whose time has passed has not
// started.
func (v *view) rebuildItems(st *Status) {
	for i := range st.Disks {
		d := &st.Disks[i]
		if d.Mark != "down" {
			continue
		}
		n, when := v.rebuildWhen(st, d)
		if n == 0 {
			continue
		}
		head := fmt.Sprintf("rebuild of %s on disk %d (%s)", count(n, "PG"), d.Disk, NodeName(d.Node))
		st.Coming = append(st.Coming, item("rebuild_pending", head+" "+cmp.Or(when, v.nowhere(d.Disk)), explainDisk(d.Disk)))
	}
}

// rebuildWhen is how many PGs down disk d is a member of, and when their rebuild starts: when its
// maintenance mark or hold ends, or refill_after after it went down; "" once it is due. Its age is
// the record's when that is older: `node refill` commits it as refill_after while the leader's
// detector still counts from the down mark.
func (v *view) rebuildWhen(st *Status, d *DiskStatus) (int, string) {
	n, after, age := 0, chunkstore.RefillAfter, d.DownAgeUs
	if i := slices.IndexFunc(v.ctl.Disks, func(r RecordedDisk) bool { return r.Disk == d.Disk }); i >= 0 {
		age = max(age, v.ctl.Disks[i].DownAgeUs)
	}
	for _, p := range st.PGs {
		if slices.ContainsFunc(p.Members, func(m PGMember) bool { return m.Disk == d.Disk && !m.Leaving }) {
			n++
			if p.Up < p.MinLive {
				after = chunkstore.DegradedRefillAfter
			}
		}
	}
	at := func(left int64) string { return Stamp(v.in.At.Add(time.Duration(left) * time.Microsecond)) }
	switch {
	case d.Maintenance:
		return n, "waits for its maintenance mark, which ends " + at(int64(d.MaintenanceLeftUs)) + ", or once the node is back"
	case d.Hold && after == chunkstore.RefillAfter:
		return n, "is held until " + at(int64(d.HoldLeftUs)) + ", or until it returns"
	case after > age:
		return n, "starts " + at(int64(after-age)) + " unless it returns"
	}
	return n, ""
}

// StuckPG is a PG its pool's Stuck condition names, having copied nothing for stuck_after, and
// why: Cause "waiting" while each member it lacks is on a down disk whose rebuild is not due yet
// and no member that is not down is short or leaving,
// "nowhere" while the leader's placement finds no disk to rebuild one on, else "stuck"; Why says
// which disk and when, or where placement looked, and Node is that disk's node.
type StuckPG struct {
	Pool  uint32 `json:"pool"`
	PG    uint32 `json:"pg"`
	Cause string `json:"cause" name:"no"`
	Why   string `json:"why" name:"no"`
	Node  uint32 `json:"node"`
}

func (v *view) stuck(st *Status) []StuckPG {
	var out []StuckPG
	for _, p := range st.Pools {
		for _, pg := range p.Stuck {
			s := StuckPG{Pool: p.Pool, PG: pg, Cause: "stuck"}
			if i := slices.IndexFunc(st.PGs, func(x PGStatus) bool { return x.Pool == p.Pool && x.PG == pg }); i >= 0 {
				s.Cause, s.Why, s.Node = v.stuckCause(st, st.PGs[i].Members)
			}
			out = append(out, s)
		}
	}
	return out
}

// stuckCause is why a stuck PG of members ms copies nothing, as StuckPG gives it.
func (v *view) stuckCause(st *Status, ms []PGMember) (string, string, uint32) {
	down, waits, lacks, why, node := 0, 0, false, "", uint32(0)
	for _, m := range ms {
		if m.Mark != "down" {
			lacks = lacks || m.Short || m.Leaving
			continue
		}
		down++
		j := slices.IndexFunc(st.Disks, func(d DiskStatus) bool { return d.Disk == m.Disk })
		if j < 0 {
			continue
		}
		d := &st.Disks[j]
		switch _, when := v.rebuildWhen(st, d); {
		case when == "" && v.placesNowhere(d.Disk):
			return "nowhere", fmt.Sprintf("disk %d (%s) %s", d.Disk, NodeName(d.Node), v.nowhere(d.Disk)), d.Node
		case when != "":
			waits++
			why, node = fmt.Sprintf("the rebuild of disk %d (%s), which %s", d.Disk, NodeName(d.Node), when), d.Node
		}
	}
	if waits > 0 && waits == down && !lacks {
		return "waiting", why, node
	}
	return "stuck", "", 0
}

// placesNowhere reports whether the leader's placement finds no disk to rebuild a PG of disk on.
func (v *view) placesNowhere(disk uint32) bool {
	return v.leader != nil && slices.ContainsFunc(v.leader.Disks, func(l LeaderDisk) bool { return l.Disk == disk && l.Nowhere != nil })
}

// stuckOf is pool's stuck PGs of cause, with the first one's Why and Node.
func (st *Status) stuckOf(pool uint32, cause string) ([]uint32, string, uint32) {
	var pgs []uint32
	var why string
	var node uint32
	for _, s := range st.Stuck {
		if s.Pool == pool && s.Cause == cause {
			if pgs = append(pgs, s.PG); len(pgs) == 1 {
				why, node = s.Why, s.Node
			}
		}
	}
	return pgs, why, node
}

// nowhere says why a due rebuild of disk's members has not started: the first PG the leader's
// placement finds no disk for, with its pool's failure-domain rule and the domains holding an up
// disk, or, with none, that the leader has not placed them yet.
func (v *view) nowhere(disk uint32) string {
	if v.ctl == nil || v.leader == nil {
		return "is due and has not started; no leading control-plane voter was read to say why"
	}
	i := slices.IndexFunc(v.leader.Disks, func(l LeaderDisk) bool { return l.Disk == disk })
	if i < 0 || v.leader.Disks[i].Nowhere == nil {
		return "is due and has not started: each of its PGs has a disk to refill on, so the leader's next pass places them"
	}
	pg := *v.leader.Disks[i].Nowhere
	text := fmt.Sprintf("has nowhere to go for PG %d.%d", pg.Pool, pg.PG)
	j := slices.IndexFunc(v.ctl.Pools, func(p Pool) bool { return p.Pool == pg.Pool })
	if j < 0 {
		return text
	}
	p := v.ctl.Pools[j]
	domain := cmp.Or(p.FailureDomain, chunkstore.DomainNode)
	var room []uint32
	for _, x := range v.ctl.Disks {
		of := x.Node
		if domain == chunkstore.DomainDisk {
			of = x.Disk
		}
		if x.Up && !x.Gone && !x.Drain && !x.Maintenance && (p.DiskClass == "" || x.Class == p.DiskClass) && !slices.Contains(room, of) {
			room = append(room, of)
		}
	}
	each := fmt.Sprintf("each of its %d copies on its own %s", p.Replicas, domain)
	if p.Data > 0 {
		each = fmt.Sprintf("its %d members at most %d to a %s", p.Data+p.Parity, p.MaxPerDomain, domain)
	}
	has := count(len(room), domain) + " have"
	if len(room) == 1 {
		has = "1 " + domain + " has"
	}
	return fmt.Sprintf("%s: pool %d puts %s, and only %s an up disk to take one", text, p.Pool, each, has)
}

// rebuilding reports whether d's store rebuilds its index from its log, so it serves nothing and
// its lost PGs and decided intervals read as none until it serves again.
func (d *DiskStatus) rebuilding() bool { return rebuildingPhase(d.Store) }

func rebuildingPhase(phase string) bool {
	return phase == "draining" || phase == "recovering" || phase == "replaying"
}

// rebuilding reports whether a read node's facts have disk's store rebuilding its index.
func (v *view) rebuilding(disk uint32) bool {
	return slices.ContainsFunc(v.read, func(f *Facts) bool {
		return slices.ContainsFunc(f.Disks, func(d Disk) bool { return d.Disk == disk && rebuildingPhase(d.Store) })
	})
}

// rebuildingText says what a rebuilding store with phase does.
func rebuildingText(phase string) string {
	what := map[string]string{"draining": "drains its log's writes in flight", "recovering": "recovers its log up to its index", "replaying": "replays its log past its index"}[phase]
	return "rebuilds its index from its log and serves nothing: it " + what + "; until it serves, the PGs it would answer peering of as lost are not known"
}

// stuckNow reports whether pool has a PG stuck or with nowhere to rebuild, not one that only waits
// for its rebuild.
func (st *Status) stuckNow(pool uint32) bool {
	return slices.ContainsFunc(st.Stuck, func(s StuckPG) bool { return s.Pool == pool && s.Cause != "waiting" })
}

// stuckLines are explain pool's lines of pool's stuck PGs by why.
func (st *Status) stuckLines(pool uint32) string {
	var b strings.Builder
	if pgs, _, _ := st.stuckOf(pool, "stuck"); len(pgs) > 0 {
		b.WriteString(fmt.Sprintf("stuck    PGs %v copied nothing for %s with nothing to wait for: explain pg says what each waits on\n", pgs, time.Duration(chunkstore.StuckAfter)*time.Microsecond))
	}
	if pgs, why, _ := st.stuckOf(pool, "nowhere"); len(pgs) > 0 {
		b.WriteString(fmt.Sprintf("nowhere  PGs %v: %s\n", pgs, why))
	}
	if pgs, why, _ := st.stuckOf(pool, "waiting"); len(pgs) > 0 {
		b.WriteString(fmt.Sprintf("waiting  PGs %v copy nothing until %s\n", pgs, why))
	}
	return b.String()
}
