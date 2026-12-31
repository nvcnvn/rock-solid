package ops

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// ExplainV1 is the schema of `rock-solid explain -o json`.
const ExplainV1 = "rock-solid.io/explain/v1"

// ExplainDoc is what `rock-solid explain` says of one thing, for a reader that renders it: its
// kind and name as asked, the status it was explained from (cluster and time), the text's lines as
// the CLI prints them, title first, the status object behind them (the PG, the node with its disks,
// the disk or the disk the record holds gone, the pool, the group, or the mounts of a mount or
// volume) and each verdict the text draws from other objects: the items coming up that name it;
// for a PG its acting primary (its first member up, 0 for none) and each member's recovery-source
// verdict; for a disk the PGs naming it, whether the PG of the gated write holding its replay floor
// no longer names it, and, down, why the leader holds it down and what its return waits on; for a
// node the sessions the leader evicts there; for a pool that its leader gives no raw size, so its
// raw, usable, grant cap and fit figures are not known. Now and Coming are the items now and
// coming up that name it, for a PG those naming its members' disks too; a PG's Mounts are those of its pool's volumes, PeeringWaited the disks its
// peering waits on, and NoAddressFor the nodes of members its primary's node has no address for; a
// disk's OneCopyLeft the PGs left with one clean copy or none if it is lost, OnlyCopy those of them
// whose pool keeps one copy, lost with it, CopiesUnknown those whose copies no report gives, and its write
// amplification with its verdict and why.
type ExplainDoc struct {
	Schema  string        `json:"schema" name:"no"`
	Cluster string        `json:"cluster" name:"yes"`
	At      string        `json:"at" name:"no"`
	Kind    string        `json:"kind" name:"no"`
	Name    string        `json:"name" name:"yes"`
	Lines   []string      `json:"lines" name:"yes"`
	PG      *PGStatus     `json:"pg,omitempty"`
	Node    *NodeStatus   `json:"node,omitempty"`
	Disks   []DiskStatus  `json:"disks,omitempty"`
	Retired *RetiredDisk  `json:"retired,omitempty"`
	Pool    *PoolState    `json:"pool,omitempty"`
	Group   *GroupStatus  `json:"group,omitempty"`
	Mounts  []MountStatus `json:"mounts,omitempty"`

	OneCopyLeft    []PGName     `json:"pgs_left_one_copy_if_lost,omitempty"`
	OnlyCopy       []PGName     `json:"pgs_of_one_copy_pools,omitempty"`
	CopiesUnknown  []PGName     `json:"pgs_copies_unknown,omitempty"`
	WriteAmp       float64      `json:"write_amplification,omitempty"`
	WriteAmpIs     string       `json:"write_amplification_verdict,omitempty" name:"no"`
	WriteAmpWhy    string       `json:"write_amplification_why,omitempty" name:"no"`
	Now            []Item       `json:"now,omitempty"`
	Coming         []Item       `json:"coming_up,omitempty"`
	PeeringWaited  []WaitedDisk `json:"peering_waited_disks,omitempty"`
	NoAddressFor   []uint32     `json:"primary_has_no_address_for,omitempty"`
	ActingPrimary  uint32       `json:"acting_primary_disk,omitempty"`
	Sources        []Source     `json:"sources,omitempty"`
	PGs            []PGName     `json:"pgs,omitempty"`
	FloorUnnamed   bool         `json:"floor_pg_no_longer_names_disk,omitempty"`
	Cause          string       `json:"cause,omitempty" name:"no"`
	Rejoin         string       `json:"rejoin,omitempty" name:"no"`
	Evictions      []Eviction   `json:"evictions,omitempty"`
	FiguresUnknown bool         `json:"figures_unknown,omitempty"`
}

// Source is whether a PG's member on Disk can be a recovery source: Verdict is yes, no, not yet,
// unknown, "for what it holds" or "for what it held clean at peering", and Why says why.
type Source struct {
	Disk    uint32 `json:"disk"`
	Verdict string `json:"verdict" name:"no"`
	Why     string `json:"why" name:"no"`
}

// PGName names a PG.
type PGName struct {
	Pool uint32 `json:"pool"`
	PG   uint32 `json:"pg"`
}

// ExplainDoc is Explain's answer of kind and name as a document.
func (st *Status) ExplainDoc(kind, name string) (*ExplainDoc, error) {
	text, err := st.Explain(kind, name)
	if err != nil {
		return nil, err
	}
	d := &ExplainDoc{Schema: ExplainV1, Cluster: st.Cluster, At: st.At, Kind: kind, Name: name, Lines: strings.Split(strings.TrimSuffix(text, "\n"), "\n")}
	cmd := "rock-solid explain " + kind + " " + name
	switch kind {
	case "pg":
		if i := slices.IndexFunc(st.PGs, func(p PGStatus) bool { return strconv.Itoa(int(p.Pool))+"."+strconv.Itoa(int(p.PG)) == name }); i >= 0 {
			p := &st.PGs[i]
			d.PG = p
			if k := slices.IndexFunc(p.Members, func(m PGMember) bool { return m.Mark == "up" }); k >= 0 {
				d.ActingPrimary = p.Members[k].Disk
				if p.Health != Healthy {
					d.NoAddressFor = st.noAddressFor(p.Members[k].Node, p.Members)
				}
			}
			for _, m := range p.Members {
				v, why, _ := strings.Cut(st.sourceText(p, m), ": ")
				d.Sources = append(d.Sources, Source{Disk: m.Disk, Verdict: v, Why: why})
			}
			if p.waits() {
				d.PeeringWaited = st.peeringDisks(p.PeerWaits)
			}
			d.Mounts = st.poolMounts(p.Pool)
		}
	case "node":
		if i := slices.IndexFunc(st.Nodes, func(n NodeStatus) bool {
			return strconv.Itoa(int(n.Node)) == strings.TrimPrefix(name, "node-") || n.Addr == name
		}); i >= 0 {
			d.Node, cmd = &st.Nodes[i], explainNode(st.Nodes[i].Node)
			for _, e := range st.Evictions {
				if e.Node == d.Node.Node {
					d.Evictions = append(d.Evictions, e)
				}
			}
			for _, k := range st.Disks {
				if k.Node == d.Node.Node {
					d.Disks = append(d.Disks, k)
				}
			}
		}
	case "disk":
		if i := slices.IndexFunc(st.Disks, func(k DiskStatus) bool { return strconv.Itoa(int(k.Disk)) == name }); i >= 0 {
			k := st.Disks[i]
			d.Disks, d.PGs, d.FloorUnnamed = []DiskStatus{k}, st.pgsOf(k.Disk), st.floorUnnamed(&k)
			d.OneCopyLeft, d.CopiesUnknown = st.oneCopyLeft(k.Disk)
			d.OnlyCopy, _ = st.splitOneCopy(k.Disk, d.OneCopyLeft)
			d.WriteAmp, d.WriteAmpIs, d.WriteAmpWhy = k.writeAmp()
			if k.Mark == "down" {
				for l := range strings.Lines(k.rejoinText()) {
					switch f, v, _ := strings.Cut(strings.TrimSuffix(l, "\n"), " "); f {
					case "cause":
						d.Cause = strings.TrimSpace(v)
					case "rejoin":
						d.Rejoin = strings.TrimSpace(v)
					}
				}
			}
		} else if r := slices.IndexFunc(st.Retired, func(k RetiredDisk) bool { return strconv.Itoa(int(k.Disk)) == name }); r >= 0 {
			d.Retired = &st.Retired[r]
		}
	case "pool":
		if i := slices.IndexFunc(st.Pools, func(p PoolState) bool { return strconv.Itoa(int(p.Pool)) == name }); i >= 0 {
			d.Pool, d.FiguresUnknown = &st.Pools[i], st.Pools[i].Ready && st.Pools[i].Raw == 0
		}
	case "group":
		if i := slices.IndexFunc(st.Groups, func(g GroupStatus) bool {
			return g.Control && name == "control-plane" || !g.Control && strconv.FormatUint(g.Group, 10) == name
		}); i >= 0 {
			d.Group = &st.Groups[i]
		}
	case "mount", "volume":
		for _, m := range st.Mounts {
			if st.explains(kind, name, m) {
				d.Mounts = append(d.Mounts, m)
			}
		}
	}
	if kind == "disk" && len(d.Disks) == 1 {
		d.Now = st.diskNow(&d.Disks[0])
	} else {
		for _, it := range st.Now {
			if it.Explain == cmd {
				d.Now = append(d.Now, it)
			}
		}
	}
	if d.PG != nil {
		d.Coming = st.pgComing(d.PG)
	} else {
		for _, it := range st.Coming {
			if it.Explain == cmd {
				d.Coming = append(d.Coming, it)
			}
		}
	}
	return d, nil
}

// diskNow is the items now that name disk k, its node, a PG with a member on it or a pool holding it.
func (st *Status) diskNow(k *DiskStatus) []Item {
	var out []Item
	for _, it := range st.Now {
		if it.Explain == explainDisk(k.Disk) || st.aboutDisk(k, it) {
			out = append(out, it)
		}
	}
	return out
}

// aboutDisk reports that item it names disk k's node, a PG with a member on k or a pool holding k,
// so the disk's document lists the items behind its concerns.
func (st *Status) aboutDisk(k *DiskStatus, it Item) bool {
	if it.Explain == explainNode(k.Node) {
		return true
	}
	if slices.ContainsFunc(st.pgsOf(k.Disk), func(p PGName) bool { return it.Explain == fmt.Sprintf("rock-solid explain pg %d.%d", p.Pool, p.PG) }) {
		return true
	}
	pool, ok := strings.CutPrefix(it.Explain, "rock-solid explain pool ")
	return ok && st.poolHas(k.Disk, func(p *PoolState) bool { return strconv.Itoa(int(p.Pool)) == pool })
}

// pgComing is the items coming up that name PG p or one of its members' disks, whose deadlines it waits on.
func (st *Status) pgComing(p *PGStatus) []Item {
	var out []Item
	for _, it := range st.Coming {
		if it.Explain == fmt.Sprintf("rock-solid explain pg %d.%d", p.Pool, p.PG) ||
			slices.ContainsFunc(p.Members, func(m PGMember) bool { return it.Explain == fmt.Sprintf("rock-solid explain disk %d", m.Disk) }) {
			out = append(out, it)
		}
	}
	return out
}

// poolMounts is the mounts of pool's volumes, as far as their nodes name the pool.
func (st *Status) poolMounts(pool uint32) []MountStatus {
	var out []MountStatus
	for _, m := range st.Mounts {
		if m.Pool == pool {
			out = append(out, m)
		}
	}
	return out
}

// pgsOf is the PGs with a member on disk.
func (st *Status) pgsOf(disk uint32) []PGName {
	var out []PGName
	for _, p := range st.PGs {
		if slices.ContainsFunc(p.Members, func(m PGMember) bool { return m.Disk == disk }) {
			out = append(out, PGName{p.Pool, p.PG})
		}
	}
	return out
}

// pgNames is pgs as pool.pg, space-separated.
func pgNames(pgs []PGName) string {
	s := make([]string, len(pgs))
	for i, p := range pgs {
		s[i] = fmt.Sprintf("%d.%d", p.Pool, p.PG)
	}
	return strings.Join(s, " ")
}

// oneCopyLeft is the PGs with a member on disk left with one clean copy of some chunk, or none,
// if disk is lost: those with at most one clean copy off it, whatever its own copy's state. Unknown
// is those whose copies no report gives, never counted safe.
func (st *Status) oneCopyLeft(disk uint32) (one, unknown []PGName) {
	for _, p := range st.PGs {
		off, on := cleanOff(&p, disk)
		switch {
		case !on:
		case !p.Known:
			unknown = append(unknown, PGName{p.Pool, p.PG})
		case off <= 1:
			one = append(one, PGName{p.Pool, p.PG})
		}
	}
	return one, unknown
}

// ifLost is what losing disk costs its PGs: those of one-copy pools go with it, others are left
// with one clean copy or none, and no report gives the copies of some.
func (st *Status) ifLost(disk uint32) string {
	one, unknown := st.oneCopyLeft(disk)
	single, rest := st.splitOneCopy(disk, one)
	if len(single) > 0 && len(rest)+len(unknown) == 0 && len(single) == len(st.pgsOf(disk)) {
		return "every PG it holds (one copy)"
	}
	var lost []string
	if len(single) > 0 {
		lost = append(lost, "PGs of one-copy pools, lost with it: "+pgNames(single))
	}
	if len(rest) > 0 {
		lost = append(lost, "PGs left with one clean copy or none: "+pgNames(rest))
	}
	if len(unknown) > 0 {
		lost = append(lost, "PGs whose copies no report gives: "+pgNames(unknown))
	}
	return cmp.Or(strings.Join(lost, "; "), "every PG it holds keeps two clean copies or more")
}

// splitOneCopy splits PGs of st.PGs into those of pools that keep one copy whose only clean copy is on
// disk, lost with it, and the rest: a one-copy PG moving off disk has a clean copy on its new member.
func (st *Status) splitOneCopy(disk uint32, pgs []PGName) (single, rest []PGName) {
	for _, n := range pgs {
		i := slices.IndexFunc(st.PGs, func(p PGStatus) bool { return p.Pool == n.Pool && p.PG == n.PG })
		if off, _ := cleanOff(&st.PGs[i], disk); st.PGs[i].Replicas == 1 && off == 0 {
			single = append(single, n)
		} else {
			rest = append(rest, n)
		}
	}
	return single, rest
}

// writesText is explain disk's writes line, as the disk page gives it: not reported for a disk
// its node's report does not name, not measured before its log wrote data.
func (d *DiskStatus) writesText() string {
	a, verdict, why := d.writeAmp()
	switch {
	case d.Unreported:
		return "writes   not reported: its node was not read, or its report does not name it\n"
	case a == 0:
		return "writes   not measured: its log has written no data since its store opened, or its node runs a release before the counters\n"
	}
	return fmt.Sprintf("writes   amplification %.1f since its store opened, the blocks it wrote over the data blocks it was given: %s, %s\n", a, verdict, why)
}

// streamsText is explain disk's lines on its log's streams and chunk slots, those its node reports.
func (g Segments) streamsText() string {
	var b strings.Builder
	if g.Streams[0].Stream != "" {
		var each []string
		for _, s := range g.Streams {
			each = append(each, fmt.Sprintf("%s %d used, %d live blocks", s.Stream, s.Used, s.Live))
		}
		b.WriteString(fmt.Sprintf("streams  %s; %d live blocks of MetaStore Raft blobs among the chunk streams'\n", strings.Join(each, "; "), g.RaftBlobBlocks))
	}
	if g.SlotsPerSegment > 0 {
		b.WriteString(fmt.Sprintf("slots    %d of %d chunk slots in use, %d a slot segment; %d of them emptied and not given back yet\n",
			g.SlotsInUse, g.Slot*g.SlotsPerSegment, g.SlotsPerSegment, g.SlotsReleasing))
	}
	return b.String()
}

// slotsWait is explain disk's floor line for chunk slots waiting on a replay floor not held past
// its window: an emptied slot is given back once the floor passes the write that emptied it, which
// a checkpoint does after about max_replay_bytes more log, or sooner when the store is short of room;
// while an undecided gated write holds the floor, not before its PG decides it.
func (f ReplayFloor) slotsWait() string {
	after := "free once the floor passes the writes that emptied them"
	switch {
	case f.Held && f.Gated:
		after = fmt.Sprintf("free once PG %d.%d decides the gated write holding the floor, and a checkpoint passes them", f.Pool, f.PG)
	case f.WindowBytes != 0:
		after = fmt.Sprintf("free after about %s more log (max_replay_bytes)", mib(f.WindowBytes))
	}
	return fmt.Sprintf("floor    %s wait for the replay floor: %s, or sooner once the store is short of room\n", count(int(f.Slots), "chunk slot"), after)
}

// diskVerdict sets d's State to the worst of its Concerns, each rated as the rule that fires on the
// same fact rates it, so no disk reads worse than status on the same facts, nor better than an
// item naming it: down in the cluster map (member_down); silent, but the leader was cut off itself (leader_cut_off); holding blocks no copy can give
// (unrepaired_block); rebuilding its index (disk_rebuilding); past a lost record, with PGs it answers peering of as lost (disk_lost_record); failing (failing_disk, or failing_needed while a degraded PG or group keeps
// a copy on it); its size unknown to the leader (disk_unsized); at its write limit or within 10
// points of it, rated by its pool's condition as the leader counts it (pool_full, near_full), and
// only informing before the leader has raised one; not reported by its node, so nothing below can
// be told (node_unreached); write amplification "high" once its data written reaches a tenth of
// its size, so a near-empty or just-opened store's headers and manifests do not count, or
// reaching its rated endurance within a year (wear, a forecast, so both only inform); past its
// rated endurance (worn_out); its replay floor held past two windows (floor_held); a merge step or
// cleaner job out, or its index over the runs it keeps with no merge step, past StuckWork, or its log short of room with nothing written past StuckLog (disk_work_stuck); outside its temperature thresholds by the drive's own warning
// (over_temperature); in maintenance on the disk record (maintenance); and, while up, PGs its loss
// leaves with fewer clean copies than their pool keeps after one loss, at most two (pg_short, as
// they are short already), or whose copies no report gives (pg_unknown). Draining, by an operator
// or as its class is not its pool's, only informs, as no rule raises a move.
func (st *Status) diskVerdict(d *DiskStatus) {
	d.State, d.Concerns = Healthy, nil
	raise := func(rule, text string) {
		if rule != "" {
			d.State = max(d.State, RuleByID(rule).Raises)
		}
		d.Concerns = append(d.Concerns, text)
	}
	up := d.Mark == "up"
	if !up {
		raise("member_down", d.Mark+" in the cluster map")
	}
	if d.Doubted {
		raise("leader_cut_off", "silent, kept up only as the leader was cut off itself")
	}
	if d.Health.Unrepaired > 0 {
		raise("unrepaired_block", unrepaired(&d.Health))
	}
	if d.rebuilding() {
		raise("disk_rebuilding", rebuildingText(d.Store))
	}
	if n := len(d.Floor.LostPGs); n > 0 {
		raise("disk_lost_record", fmt.Sprintf("past a record its replay could not read, %s answer peering as lost", count(n, "PG")))
	}
	if d.Failing != "" {
		rule := "failing_disk"
		if up && st.keepsNeededCopy(d.Disk) {
			rule = "failing_needed"
		}
		raise(rule, "failing: "+d.Failing)
	}
	if f := &d.Flicker; f.Out {
		raise("disk_out", st.flickerText(d))
	} else if f.warned() {
		raise("flickering_disk", st.flickerText(d))
	}
	if up && d.Unreported {
		raise("node_unreached", "not reported by its node: its fill, errors and SMART are not known")
	}
	if st.poolHas(d.Disk, func(p *PoolState) bool { return slices.Contains(p.Unsized, d.Disk) }) {
		raise("disk_unsized", "size unknown to the leader: its node has not reported to it")
	}
	if d.Blocks > 0 && d.LogFill.LimitBlocks > 0 {
		fill, limit := 100*float64(d.Fill)/float64(d.Blocks), 100*float64(d.LogFill.LimitBlocks)/float64(d.Blocks)
		// The disk's own fill names it; its pool's condition, as the leader counts it, rates it.
		fullRule, nearRule := "", ""
		if st.poolHas(d.Disk, func(p *PoolState) bool { return p.NearFull || p.Full }) {
			fullRule, nearRule = "near_full", "near_full"
		}
		if st.poolHas(d.Disk, func(p *PoolState) bool { return p.Full }) {
			fullRule = "pool_full"
		}
		switch {
		case d.Fill >= d.LogFill.LimitBlocks:
			raise(fullRule, fmt.Sprintf("full: %.0f%% live, at its %.0f%% write limit, so its pool refuses writes that add data", fill, limit))
		case fill >= limit-10:
			raise(nearRule, fmt.Sprintf("near full: %.0f%% live against its %.0f%% write limit", fill, limit))
		}
	}
	if a, verdict, _ := d.writeAmp(); verdict == "high" && d.Blocks > 0 && d.Writes.Data >= d.Blocks/10 {
		raise("wear", fmt.Sprintf("wears fast: write amplification %.1f", a))
	}
	if h := &d.Health; h.WearPercent >= 100 {
		raise("worn_out", fmt.Sprintf("past its rated endurance: %d%% used", h.WearPercent))
	} else if days, ok := WearDays(h); ok && days < 365 {
		raise("wear", fmt.Sprintf("reaches its wear rating in %d days", days))
	}
	if why := d.floorHeld(); why != "" {
		raise("floor_held", strings.TrimPrefix(why, "has its "))
	}
	if why := d.workStuck(); why != "" {
		raise("disk_work_stuck", strings.TrimPrefix(why, "has "))
	}
	if d.OverTemperature {
		raise("over_temperature", "outside its temperature thresholds, by the drive's own warning")
	}
	if d.Drain || d.ClassDrain != "" {
		raise("", strings.TrimSuffix("draining: "+d.ClassDrain, ": "))
	}
	if d.Maintenance {
		raise("maintenance", "in maintenance")
	}
	if !up {
		d.StateName = StateName(d.State)
		return
	}
	var short []PGName
	for _, p := range st.PGs {
		if off, on := cleanOff(&p, d.Disk); on && p.Known && off < min(max(p.Replicas, 1)-1, 2) {
			short = append(short, PGName{p.Pool, p.PG})
		}
	}
	if len(short) > 0 {
		raise("pg_short", fmt.Sprintf("if it fails, %s left with one clean copy or none: %s", count(len(short), "PG"), pgNames(short)))
	}
	if _, unknown := st.oneCopyLeft(d.Disk); len(unknown) > 0 {
		raise("pg_unknown", fmt.Sprintf("no report gives the copies of %s: %s", count(len(unknown), "PG"), pgNames(unknown)))
	}
	d.StateName = StateName(d.State)
}

// poolHas reports that a pool holding disk, among its disks or by a PG member there, meets cond.
func (st *Status) poolHas(disk uint32, cond func(*PoolState) bool) bool {
	for i := range st.Pools {
		p := &st.Pools[i]
		holds := slices.Contains(p.Unsized, disk) || slices.ContainsFunc(p.Disks, func(d PoolDisk) bool { return d.Disk == disk }) ||
			slices.ContainsFunc(st.PGs, func(g PGStatus) bool {
				return g.Pool == p.Pool && slices.ContainsFunc(g.Members, func(m PGMember) bool { return m.Disk == disk })
			})
		if holds && cond(p) {
			return true
		}
	}
	return false
}

// keepsNeededCopy reports that a degraded PG keeps a clean copy on disk, or a degraded group a
// voter, the failing_needed predicate.
func (st *Status) keepsNeededCopy(disk uint32) bool {
	for i := range st.PGs {
		if p := &st.PGs[i]; slices.ContainsFunc(p.Members, func(m PGMember) bool { return m.Disk == disk && p.needsCopyOn(m) }) {
			return true
		}
	}
	for _, g := range st.Groups {
		if g.Health == Degraded && slices.ContainsFunc(g.Voters, func(vt Voter) bool { return vt.Disk == disk }) {
			return true
		}
	}
	return false
}

// needsCopyOn reports that p, degraded with its copies known, keeps a copy on m, up, clean and staying.
func (p *PGStatus) needsCopyOn(m PGMember) bool {
	return p.Health == Degraded && p.Known && m.Mark == "up" && !m.Short && !m.Leaving
}

// cleanOff is p's clean copies off disk, and whether p has a member there.
func cleanOff(p *PGStatus, disk uint32) (uint32, bool) {
	i := slices.IndexFunc(p.Members, func(m PGMember) bool { return m.Disk == disk })
	if i < 0 {
		return 0, false
	}
	off := p.Clean
	if m := p.Members[i]; m.Mark == "up" && !m.Short && !m.Rebuilding && off > 0 {
		off--
	}
	return off, true
}

// writeAmp is d's write amplification since its store opened, with its verdict and why: the cost
// of uniform random overwrites at each fill in "Fill sets drive wear" (docs/design/capacity.md),
// beside d's fill now and, past 80%, its write limit; 0 before its log wrote data.
func (d *DiskStatus) writeAmp() (float64, string, string) {
	if d.Writes.Data == 0 {
		return 0, "", ""
	}
	a := float64(d.Writes.Disk) / float64(d.Writes.Data)
	verdict, why := "low", "under 3, what uniform random overwrites cost a disk under about 77% full"
	switch {
	case a >= 5:
		verdict, why = "high", "5 or more, what uniform random overwrites cost a disk past about 81% full (11.4 at 90%): the drive wears that many times faster than its data is written"
	case a >= 3:
		verdict, why = "moderate", "3 to 5, what uniform random overwrites cost a disk between about 77% and 81% full: the drive wears that many times faster than its data is written"
	}
	if d.Blocks == 0 {
		return a, verdict, why
	}
	why += fmt.Sprintf("; it is %.0f%% full now", 100*float64(d.Fill)/float64(d.Blocks))
	if l := 100 * float64(d.LogFill.LimitBlocks) / float64(d.Blocks); a >= 3 && l > 80 {
		why += fmt.Sprintf(" and its write limit lets it reach %.0f%%: a pool write_limit of 80%% keeps it under about 4.5", l)
	}
	return a, verdict, why
}

// floorUnnamed reports that the gated write holding d's replay floor is of a PG that no longer
// names d, so d's store drops it once the PG activates an interval without it.
func (st *Status) floorUnnamed(d *DiskStatus) bool {
	f := d.Floor
	i := slices.IndexFunc(st.PGs, func(p PGStatus) bool { return p.Pool == f.Pool && p.PG == f.PG })
	return f.Held && f.Gated && i >= 0 && !slices.ContainsFunc(st.PGs[i].Members, func(m PGMember) bool { return m.Disk == d.Disk })
}

// led counts the PGs of pool that disk leads: its first member up serves a PG's reads.
func (st *Status) led(pool, disk uint32) int {
	n := 0
	for i := range st.PGs {
		p := &st.PGs[i]
		if j := slices.IndexFunc(p.Members, func(m PGMember) bool { return m.Mark == "up" }); p.Pool == pool && j >= 0 && p.Members[j].Disk == disk {
			n++
		}
	}
	return n
}
