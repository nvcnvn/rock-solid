package ops

import (
	"cmp"
	"fmt"
	"slices"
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
	for _, d := range st.Disks {
		if d.Mark != "down" {
			continue
		}
		n, after := 0, chunkstore.RefillAfter
		for _, p := range st.PGs {
			if slices.ContainsFunc(p.Members, func(m PGMember) bool { return m.Disk == d.Disk && !m.Leaving }) {
				n++
				if p.Up < p.MinLive {
					after = chunkstore.DegradedRefillAfter
				}
			}
		}
		if n == 0 {
			continue
		}
		head := fmt.Sprintf("rebuild of %s on disk %d (%s)", count(n, "PG"), d.Disk, NodeName(d.Node))
		at := func(left int64) string { return Stamp(v.in.At.Add(time.Duration(left) * time.Microsecond)) }
		var text string
		switch {
		case d.Maintenance:
			text = head + " waits for its maintenance mark, which ends " + at(int64(d.MaintenanceLeftUs))
		case d.Hold && after == chunkstore.RefillAfter:
			text = head + " is held until " + at(int64(d.HoldLeftUs))
		case after > d.DownAgeUs:
			text = head + " starts " + at(int64(after-d.DownAgeUs)) + " unless it returns"
		default:
			text = head + " " + v.nowhere(st, d.Disk)
		}
		st.Coming = append(st.Coming, item("rebuild_pending", text, explainDisk(d.Disk)))
	}
}

// nowhere says why a due rebuild of disk's members has not started: the first pool whose failure
// domains leave a PG of it no disk to refill on, or, with a disk for each, that the leader has not
// placed them yet.
//
// ponytail: eligibility is placement's (chunkstore placer.eligible) over the record's marks, less
// the log reserve and the target, which only the leader's fills give; a full disk the pool still
// counts reads as a destination.
func (v *view) nowhere(st *Status, disk uint32) string {
	if v.ctl == nil {
		return "is due and has not started; no control-plane voter was read to say why"
	}
	rec := func(id uint32) *RecordedDisk {
		i := slices.IndexFunc(v.ctl.Disks, func(x RecordedDisk) bool { return x.Disk == id })
		if i < 0 {
			return nil
		}
		return &v.ctl.Disks[i]
	}
	for _, p := range v.ctl.Pools {
		domain, per, width := cmp.Or(p.FailureDomain, chunkstore.DomainNode), max(p.MaxPerDomain, 1), p.Data+p.Parity
		if width == 0 {
			per, width = 1, p.Replicas
		}
		of := func(x *RecordedDisk) uint32 {
			if domain == chunkstore.DomainDisk {
				return x.Disk
			}
			return x.Node
		}
		var room []uint32
		for i := range v.ctl.Disks {
			x := &v.ctl.Disks[i]
			if x.Up && !x.Gone && !x.Drain && !x.Maintenance && (p.DiskClass == "" || x.Class == p.DiskClass) && !slices.Contains(room, of(x)) {
				room = append(room, of(x))
			}
		}
		stuck := 0
		for _, pg := range st.PGs {
			if pg.Pool != p.Pool || !slices.ContainsFunc(pg.Members, func(m PGMember) bool { return m.Disk == disk && !m.Leaving }) {
				continue
			}
			free := false
			for _, dom := range room {
				used := 0
				for _, m := range pg.Members {
					if x := rec(m.Disk); m.Disk != disk && !m.Leaving && x != nil && of(x) == dom {
						used++
					}
				}
				free = free || used < int(per)
			}
			if !free {
				stuck++
			}
		}
		if stuck > 0 {
			each := fmt.Sprintf("each of its %d copies on its own %s", width, domain)
			if per > 1 {
				each = fmt.Sprintf("its %d members at most %d to a %s", width, per, domain)
			}
			has := count(len(room), domain) + " have"
			if len(room) == 1 {
				has = "1 " + domain + " has"
			}
			return fmt.Sprintf("has nowhere to go for %s: pool %d puts %s, and only %s an up disk to take one", count(stuck, "PG"), p.Pool, each, has)
		}
	}
	return "is due and has not started: each of its PGs has a disk to refill on, so the leader's next pass places them"
}
