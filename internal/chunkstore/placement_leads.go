package chunkstore

import "slices"

// leadUnit is one PG led, as leadsOver counts: a multiple of every PG width up to maxMembers.
const leadUnit = 840

// leadsOver is, by disk, the PGs it leads less its share, in leadUnits: a PG of n members adds 1/n to each one's share, so the shares follow the members, which follow capacity.
func (pl *placer) leadsOver() []int {
	over := make([]int, len(pl.disks))
	for i := range pl.entries {
		ms := pl.entries[i].Members
		for j, m := range ms {
			if k := pl.find(m.Disk); k >= 0 {
				over[k] -= leadUnit / len(ms)
				if j == 0 {
					over[k] += leadUnit
				}
			}
		}
	}
	return over
}

// betterLead is the place of e's member furthest below its share of leads and how far below its first member that is; handing it the lead evens the two only when that is above one leadUnit.
func (pl *placer) betterLead(e *PGEntry, over []int) (place, gap int) {
	if len(e.Members) == 0 {
		return 0, 0
	}
	first := pl.find(e.Members[0].Disk)
	if first < 0 {
		return 0, 0
	}
	for j, m := range e.Members {
		if k := pl.find(m.Disk); k >= 0 && over[first]-over[k] > gap {
			place, gap = j, over[first]-over[k]
		}
	}
	return place, gap
}

// handLead puts e's member at place first, the others keeping their order.
func (pl *placer) handLead(e *PGEntry, place int, over []int) {
	m := e.Members[place]
	over[pl.find(e.Members[0].Disk)] -= leadUnit
	over[pl.find(m.Disk)] += leadUnit
	e.Members = slices.Insert(slices.Delete(e.Members, place, place+1), 0, m)
}

// orderNew orders the members of PGs no table held before so that each disk leads its share. Each hand-over lowers Σ over², so the loop ends.
func (pl *placer) orderNew() {
	if !slices.ContainsFunc(pl.base, func(b PGEntry) bool { return b.Interval == 0 }) {
		return
	}
	over := pl.leadsOver()
	for again := true; again; {
		again = false
		for i := range pl.entries {
			if pl.base[i].Interval > 0 {
				continue
			}
			if place, gap := pl.betterLead(&pl.entries[i], over); gap > leadUnit {
				pl.handLead(&pl.entries[i], place, over)
				again = true
			}
		}
	}
}

// leadMoves is the most PGs of a pool one table hands to another of their members to lead.
const leadMoves = 4

// evenLeads hands up to leadMoves unpinned PGs to a member further below its share of leads, the widest gaps first, and returns how many. Every PG must be recovered and its members unchanged since, so all are up and none is leaving, and no hand-over meets a copy, a member behind or a member's restart, and the next ones wait until these have recovered. A gap of one leadUnit or less stays, so no lead goes back.
func (pl *placer) evenLeads() int {
	if pl.pool.Data > 0 {
		return 0
	}
	for i := range pl.entries {
		e := &pl.entries[i]
		if !e.Recovered || !slices.Equal(e.Members, pl.base[i].Members) {
			return 0
		}
	}
	over := pl.leadsOver()
	for n := range leadMoves {
		pg, to, widest := -1, 0, leadUnit
		for i := range pl.entries {
			if pl.entries[i].Pinned {
				continue
			}
			if place, gap := pl.betterLead(&pl.entries[i], over); gap > widest {
				pg, to, widest = i, place, gap
			}
		}
		if pg < 0 {
			return n
		}
		pl.handLead(&pl.entries[pg], to, over)
	}
	return leadMoves
}
