package chunkstore

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// StallScratch holds the arrays of Stalls between calls, so a pool within its fill margins costs
// no allocation.
type StallScratch struct {
	pl placer
	tb targetBuf
}

// maxStalls bounds the disks Stalls explains, so a leader's facts stay small on a pool far from
// balance.
const maxStalls = 8

// Stalls says why balance leaves disks of the pool in, whose PGs t holds, outside their fill
// margins at now, one line per such disk, up to maxStalls: its members against its target and
// margin, that it drains when its class is not the pool's, and for each other disk why no member
// moves between the two, as balance and move judge it: a destination down, taking no members, at
// its log reserve or at its margin's top, a source at its margin's bottom or with no up member, or
// per PG it holds, pinned, not recovered or moving, already on the destination, or the
// destination's failure domain full; "movable" counts the PGs the next table may move. Nil while
// every disk is within its margin.
func (s *StallScratch) Stalls(t *PoolTable, in *PoolInputs, now core.Tick) []string {
	pl := &s.pl
	*pl = placer{pool: in.Pool, now: now, disks: append(pl.disks[:0], in.Disks...), base: t.PGs, entries: t.PGs, load: zeroed(pl.load, len(in.Disks))}
	slices.SortFunc(pl.disks, func(a, b Disk) int { return cmp.Compare(a.ID, b.ID) })
	pl.target = in.Pool.targetsIn(&s.tb, pl.disks, now)
	for _, e := range t.PGs {
		for _, m := range e.Members {
			if k := pl.find(m.Disk); k >= 0 && !m.Leaving {
				pl.load[k]++
			}
		}
	}
	if pl.converged() {
		return nil
	}
	if i := slices.IndexFunc(pl.disks, func(d Disk) bool { return d.Blocks == 0 && !d.sheds(now) }); i >= 0 {
		return []string{fmt.Sprintf("disk %d's size is unknown, so only disks that shed their members are sources", pl.disks[i].ID)}
	}
	var out []string
	for k, d := range pl.disks {
		t, n := pl.target[k], float64(pl.load[k])
		above := t == 0 && n > 0 || t > 0 && n > t+margin(t)
		if !above && (t == 0 || n >= t-margin(t)) {
			continue
		}
		if len(out) == maxStalls {
			return append(out, "more disks are outside their margins")
		}
		line := fmt.Sprintf("disk %d holds %d members, target %.1f ± %.1f", d.ID, pl.load[k], t, margin(t))
		if c := in.Pool.DiskClass; c != "" && d.Class != c {
			line += fmt.Sprintf(", draining as its class %q is not the pool's %q", d.Class, c)
		}
		way := "to"
		if !above {
			way = "from"
		}
		var whys []string
		var ids [][]string
		for j, o := range pl.disks {
			if j == k {
				continue
			}
			why := pl.refusal(k, j)
			if !above {
				why = pl.refusal(j, k)
			}
			if i := slices.Index(whys, why); i >= 0 {
				ids[i] = append(ids[i], fmt.Sprint(o.ID))
			} else {
				whys, ids = append(whys, why), append(ids, []string{fmt.Sprint(o.ID)})
			}
		}
		for i, why := range whys {
			s := "disk"
			if len(ids[i]) > 1 {
				s = "disks"
			}
			line += fmt.Sprintf("; %s %s %s: %s", way, s, strings.Join(ids[i], ", "), why)
		}
		out = append(out, line)
	}
	return out
}

// refusal is why balance moves no member from disk src to disk dst, or "movable for N PGs".
func (pl *placer) refusal(src, dst int) string {
	d := &pl.disks[dst]
	ts, ns := pl.target[src], float64(pl.load[src])
	td, nd := pl.target[dst], float64(pl.load[dst])
	srcAfter := math.Inf(1)
	if ts > 0 {
		srcAfter = (ns - 1) / ts
	}
	whole := pl.ratio(src) > 1 && (nd+1)/td < srcAfter-1e-9
	nearer := ns-1 >= ts-margin(ts) && nd+1 <= td+margin(td)
	switch {
	case d.Mark == MarkDown:
		return "destination down"
	case d.Mark != MarkUp:
		return "destination in maintenance"
	case td == 0:
		return "destination takes no members"
	case d.atReserve():
		return "destination at its log reserve"
	case ns == 0:
		return "source holds no members"
	case !whole && !nearer && nd+1 > td+margin(td):
		return "destination at its margin's top"
	case !whole && !nearer:
		return "source at its margin's bottom"
	}
	var why []string
	var count []int
	note := func(w string) {
		if i := slices.Index(why, w); i >= 0 {
			count[i]++
		} else {
			why, count = append(why, w), append(count, 1)
		}
	}
	id := pl.disks[src].ID
	for i := range pl.entries {
		e := &pl.entries[i]
		j := slices.Index(e.Members, Member{Disk: id, Mark: MarkUp})
		switch {
		case j < 0:
		case e.Pinned:
			note("pinned")
		case !e.Recovered || e.leaving() >= 0:
			note("not recovered or moving")
		case slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == d.ID }):
			note("already on the destination")
		case !pl.room(e, dst, j):
			note("failure domain full")
		default:
			note("movable")
		}
	}
	if len(why) == 0 {
		return "source holds no up member"
	}
	for i, w := range why {
		why[i] = fmt.Sprintf("%s for %d PG", w, count[i])
		if count[i] > 1 {
			why[i] += "s"
		}
	}
	return strings.Join(why, ", ")
}
