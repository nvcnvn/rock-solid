package ops

import (
	"cmp"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// DiffV1 is the schema of `rock-solid facts --diff -o json`.
const DiffV1 = "rock-solid.io/facts-diff/v1"

// The classes of a disagreement: the protocol settles it by its deadline, nothing in the cluster
// will, or the protocol forbids it.
const (
	Settling = "settling"
	Act      = "act"
	Never    = "never"
)

// heartbeat is how often a node reports to the control-plane leader (chunkstore.RetryAfter).
const heartbeat = time.Duration(chunkstore.RetryAfter) * time.Microsecond

// SessionHeartbeat is how often a client daemon renews its session, meta.ClientLease.Heartbeat.
const SessionHeartbeat = time.Second

// ReadAgain is how long a one-shot read waits to read again when a row's age is this collector's
// own: two heartbeats, the shortest deadline the design gives, past a node's answer age.
const ReadAgain = 2*heartbeat + AnswerAge

// lagStall is the collector's own rule for a replica catching up: act once its match has not
// advanced for this long.
const lagStall = time.Minute

// Diff is `rock-solid facts --diff`: every disagreement between the node reports and the cluster
// map, and the disks read with their daemon stopped set beside it.
type Diff struct {
	Schema  string    `json:"schema" name:"no"`
	Cluster string    `json:"cluster" name:"yes"`
	At      string    `json:"at" name:"no"`
	Map     MapSource `json:"cluster_map"`
	Rows    []Row     `json:"rows"`
	Unknown []string  `json:"unknown" name:"yes"`
	// Unread are the nodes this collector knows of that did not answer.
	Unread []uint32 `json:"unread_nodes"`
	// Kubernetes is why no Kubernetes object was read, "" when they were.
	Kubernetes string      `json:"kubernetes" name:"yes"`
	Inspected  []Inspected `json:"inspected"`
	// reach names the nodes whose can't-reach lines open Unknown.
	reach []string
}

// Row is one disagreement: what disagrees and where, its class, since when (from a fact, or this
// collector's first sight of it), its deadline, what it means and what to do.
type Row struct {
	Kind      string `json:"kind" name:"no"`
	Class     string `json:"class" name:"no"`
	Node      uint32 `json:"node"`
	Subject   string `json:"subject" name:"yes"`
	Epoch     uint64 `json:"epoch"`
	Lag       uint64 `json:"lag"`
	Text      string `json:"text" name:"yes"`
	Since     string `json:"since" name:"no"`
	SinceFrom string `json:"since_from" name:"no"`
	Deadline  string `json:"deadline" name:"no"`
	Meaning   string `json:"meaning" name:"yes"`
	Action    string `json:"action" name:"yes"`
	Meanwhile string `json:"meanwhile" name:"yes"`
	// Unconfirmed is set on a never row only one read holds, which is settling until a second does.
	Unconfirmed bool `json:"unconfirmed"`
}

// Inspected is a disk read with its daemon stopped, set beside the cluster map as its node's
// report: the disk the record holds under its log ID (0 for none), its node and mark, and what it
// holds of each PG and replica against the map and the reads.
type Inspected struct {
	ReadAt   string             `json:"read_at" name:"no"`
	Path     string             `json:"path" name:"yes"`
	Disk     uint32             `json:"disk"`
	Node     uint32             `json:"node"`
	Mark     string             `json:"mark" name:"no"`
	Torn     uint32             `json:"torn_records"`
	Chunks   uint32             `json:"chunks"`
	PGs      []InspectedPG      `json:"pgs"`
	Replicas []InspectedReplica `json:"replicas"`
}

// InspectedPG is a PG of an inspected disk: the newest interval it persisted a decision for and the
// writes logged since, its listed chunks, and the map's interval and whether the map has a member on
// the disk.
type InspectedPG struct {
	Pool          uint32 `json:"pool"`
	PG            uint32 `json:"pg"`
	Decided       uint32 `json:"decided"`
	SinceDecision uint32 `json:"writes_since_decision"`
	Listed        uint32 `json:"listed_chunks"`
	Interval      uint32 `json:"map_interval"`
	Member        bool   `json:"map_member"`
}

// InspectedReplica is a replica of an inspected disk beside its group's leader's commit as read, 0
// for a leader not read.
type InspectedReplica struct {
	Group        uint64 `json:"group"`
	ID           uint64 `json:"id"`
	Term         uint64 `json:"term"`
	Vote         uint64 `json:"vote"`
	Commit       uint64 `json:"commit"`
	Last         uint64 `json:"last_index"`
	LeaderCommit uint64 `json:"leader_commit"`
}

// Seen is what a collector remembers between its reads: when it first saw each disagreement no
// fact dates, and the match of each replica catching up.
type Seen struct {
	// Watch is set for a collector that reads every few seconds for good, which alone can judge a
	// lag's minute.
	Watch bool
	rows  []seen
}

type seen struct {
	key   string
	at    time.Time
	match uint64
}

// row is a Row being built: its age from a fact, or -1 for this collector's first sight; its
// deadline after since, 0 for none; whether the control-plane leader keeps that deadline; for a
// replica catching up, its match, whose advance starts its first sight over.
type row struct {
	Row
	age    time.Duration
	settle time.Duration
	leader bool
	match  uint64
}

type differ struct {
	v     *view
	st    *Status
	at    time.Time
	was   []seen
	now   []seen
	rows  []Row
	watch bool
}

// Diff compares in's reads with its cluster map, setting the disks of added beside it.
func (s *Seen) Diff(in *Input, added []Inspect) *Diff {
	d := &differ{v: newView(in), st: Assess(in), at: in.At, was: s.rows, watch: s.Watch}
	d.noLeader()
	d.tables()
	d.sessions()
	d.downMembers()
	d.recovery()
	d.lags()
	d.openDisks()
	d.softState()
	d.halted()
	d.purgers()
	d.attached()
	s.rows = d.now
	order := map[string]int{Never: 0, Act: 1, Settling: 2}
	slices.SortStableFunc(d.rows, func(a, b Row) int { return cmp.Compare(order[a.Class], order[b.Class]) })
	out := &Diff{Schema: DiffV1, Cluster: in.Cluster, At: Stamp(in.At), Map: d.v.src, Rows: d.rows}
	for _, n := range d.st.Nodes {
		if n.Read {
			continue
		}
		if n.Node != 0 {
			out.Unread = append(out.Unread, n.Node)
		}
		u := n.CantReach()
		if n.Error != "" {
			u += ": " + n.Error
		}
		out.Unknown = append(out.Unknown, u+", so its reports are not checked")
		out.reach = append(out.reach, n.name())
	}
	switch k := in.Kube; {
	case k == nil:
		out.Kubernetes = cmp.Or(in.KubeErr, "no Kubernetes read")
	case k.AttachmentsErr != "":
		out.Unknown = append(out.Unknown, "Kubernetes volume attachments: "+k.AttachmentsErr+"; no volume attached to a node whose session is fenced is checked")
	}
	for i := range added {
		out.Inspected = append(out.Inspected, d.inspected(&added[i]))
	}
	noNull(reflect.ValueOf(out))
	return out
}

// add dates r and classes it. A row this collector dates keeps its first sight while the previous
// read held it under the same leader (and a replica's match did not advance), and its deadline
// allows for a node's answer age; a never row is one only once two reads in a row hold it, since
// a node's answer can be up to AnswerAge old. A row the reports date is dated to the second up, so
// a watched deadline does not move with the second the reads fall in.
func (d *differ) add(r row) {
	key := fmt.Sprintf("%s/%d/%s/%d", r.Kind, r.Node, r.Subject, r.Epoch)
	if r.leader && d.v.src.From == "leader" {
		key += "/" + NodeName(d.v.src.Node)
	}
	since := d.at.Add(-r.age)
	if t := since.Truncate(time.Second); !t.Equal(since) {
		since = t.Add(time.Second)
	}
	r.SinceFrom = "facts"
	if r.age < 0 {
		since, r.SinceFrom = d.at, "collector"
		i := slices.IndexFunc(d.was, func(x seen) bool { return x.key == key })
		if i >= 0 && r.match <= d.was[i].match {
			since = d.was[i].at
		}
		d.now = append(d.now, seen{key, since, r.match})
		if r.settle > 0 {
			r.settle += AnswerAge
		}
		if r.Class == Never && i < 0 {
			r.Class, r.Unconfirmed = Settling, true
			r.Meanwhile = "none until a second read sees it too, which confirms it as never"
		}
	}
	r.Since = Stamp(since)
	if r.leader && d.v.src.From != "leader" {
		r.settle, r.Deadline = 0, "unknown"
		if r.Class == Settling {
			r.Meanwhile = "none: its deadline waits on a control-plane leader, which none is; see the no-leader row"
		}
	}
	if r.settle > 0 {
		r.Deadline = Stamp(since.Add(r.settle))
	}
	if r.Class == Settling && r.settle > 0 && !d.at.Before(since.Add(r.settle)) {
		r.Class, r.Meanwhile = Act, ""
	}
	if r.Class == Settling && r.Meanwhile == "" {
		r.Meanwhile = "none: the protocol settles it"
		if r.Deadline != "" {
			r.Meanwhile += " by " + r.Deadline
		}
	}
	d.rows = append(d.rows, r.Row)
}

// noLeader is a row for a control plane with no leader this collector reads, which settles within
// a failover, as status's "electing a leader" does; with no node read it is act at once, as
// status's state 5 is, since no node answering is no election to wait out.
func (d *differ) noLeader() {
	if d.v.src.From == "leader" {
		return
	}
	r := row{Row: Row{Kind: "no-leader", Class: Settling, Subject: "the control plane",
		Text:    "no control-plane leader answers this collector; the cluster map is " + d.v.src.text(),
		Meaning: "while no leader leads, the control plane commits nothing: no table delta, mark, refill, fence or session renewal, so the rows that wait on it have no deadline; a leader unreachable from here alone reads the same",
		Action:  "rock-solid explain group control-plane"}, age: -1, settle: Failover}
	if len(d.v.read) == 0 {
		r.Class, r.settle, r.Text = Act, 0, "no node answered this collector, so it read no cluster map and no report"
		r.Meaning = "this collector knows nothing of the cluster: not whether its data is safe, nor whether its nodes are down or only out of this machine's reach"
		r.Action = "check that this machine reaches the nodes' admin ports (--nodes, --admin-port), then rock-solid status"
	}
	r.Text += d.v.unreadLead()
	d.add(r)
	if slow, last := d.v.slowVoter(), &d.rows[len(d.rows)-1]; slow != "" && last.Class == Act {
		last.Text += "; " + slow
		last.Action = "check that voter's disk for I/O pressure or a failing drive, then rock-solid explain group control-plane"
	}
}

func us(t core.Tick) time.Duration { return time.Duration(t) * time.Microsecond }

func explainNode(n uint32) string { return "rock-solid explain node " + NodeName(n) }

// leaderName is the control-plane leader as read, "the control-plane leader" without one.
func (d *differ) leaderName() string {
	if d.v.src.From == "leader" {
		return "the control-plane leader " + NodeName(d.v.src.Node)
	}
	return "the control-plane leader"
}

func (d *differ) tables() {
	k := d.v.ctl
	if k == nil {
		return
	}
	for _, f := range d.v.read {
		if f.Ctl != nil {
			continue
		}
		n := NodeName(f.Node.ID)
		if f.Map.Epoch < k.Table.Epoch {
			d.add(row{Row: Row{Kind: "old-table", Class: Settling, Node: f.Node.ID, Subject: n, Epoch: f.Map.Epoch,
				Text:    fmt.Sprintf("%s holds table %d; the cluster map is at table %d", n, f.Map.Epoch, k.Table.Epoch),
				Meaning: "it places I/O by the older table until a later delta reaches it or, by its second heartbeat behind, the leader sends it the whole table, and members it hosts serve the older interval",
				Action:  fmt.Sprintf("check that %s reaches %s: %s", n, d.leaderName(), explainNode(f.Node.ID))}, age: -1, settle: 2 * heartbeat, leader: true})
		}
		if f.Map.Sessions < k.Sessions.Version {
			act := fmt.Sprintf("check that %s reaches %s: %s", n, d.leaderName(), explainNode(f.Node.ID))
			if f.Map.SessionsMalformed != 0 {
				act = fmt.Sprintf("%s dropped %d session tables as malformed: run the leader's release on it", n, f.Map.SessionsMalformed)
			}
			d.add(row{Row: Row{Kind: "old-session-table", Class: Settling, Node: f.Node.ID, Subject: n, Epoch: f.Map.Sessions,
				Text:    fmt.Sprintf("%s holds session table %d; the cluster map is at %d", n, f.Map.Sessions, k.Sessions.Version),
				Meaning: "the newer table's fences are not acknowledged until every node holds it",
				Action:  act}, age: -1, settle: 2 * heartbeat, leader: true})
		}
	}
}

// mountsOf names the mounts of node's session as status names them.
func (d *differ) mountsOf(node uint32) string {
	var ms []string
	for _, m := range d.st.Mounts {
		if m.Node == node && m.Volume != 0 {
			ms = append(ms, mountName(m))
		}
	}
	if len(ms) == 0 {
		return "its mounts are"
	}
	return strings.Join(ms, ", ") + map[bool]string{true: " is", false: " are"}[len(ms) == 1]
}

func (d *differ) sessions() {
	for _, f := range d.v.read {
		id := f.Session.ID
		if !d.v.fenced(id) {
			continue
		}
		n := NodeName(f.Node.ID)
		subject := fmt.Sprintf("session %d", id)
		if f.Session.LeaseLeftUs == 0 {
			d.add(row{Row: Row{Kind: "fenced-session", Class: Settling, Node: f.Node.ID, Subject: subject,
				Text: fmt.Sprintf("the cluster map fenced session %d of %s; its daemon reports its own lease ended and has not learned of the fence", id, n),
				Meaning: fmt.Sprintf("%s cut off: the daemon issues nothing under the session since its lease ended, and once it learns of the fence every call on a handle opened before it fails with EIO, so applications must reopen their files and retry what failed",
					d.mountsOf(f.Node.ID)),
				Action: fmt.Sprintf("check that %s reaches %s: %s", n, d.leaderName(), explainNode(f.Node.ID))}, age: -1, settle: 2 * SessionHeartbeat, leader: true})
			continue
		}
		d.add(row{Row: Row{Kind: "fenced-session-lease-running", Class: Never, Node: f.Node.ID, Subject: subject,
			Text: fmt.Sprintf("the cluster map fenced session %d of %s; its daemon reports its own lease running for %s more", id, n, us(f.Session.LeaseLeftUs).Round(time.Millisecond)),
			Meaning: fmt.Sprintf("no session is fenced while its client's own lease runs (Sessions and fencing), so this is a fact the protocol forbids; %s cut off, and storage nodes holding the fence refuse the session",
				d.mountsOf(f.Node.ID)),
			Action: "collect a support bundle before changing anything: rock-solid support-bundle --since " + d.at.Add(-time.Hour).UTC().Format(time.RFC3339)}, age: -1})
	}
}

// pgList names PGs as status does, the first few by number.
func pgList(names []string) string {
	if len(names) == 1 {
		return "PG " + names[0]
	}
	s := fmt.Sprintf("%d PGs (%s", len(names), strings.Join(names[:min(len(names), 5)], ", "))
	if len(names) > 5 {
		s += fmt.Sprintf(" and %d more", len(names)-5)
	}
	return s + ")"
}

func (d *differ) downMembers() {
	for _, k := range d.st.Disks {
		if k.Mark != "down" {
			continue
		}
		var pgs []string
		settle := us(chunkstore.RefillAfter)
		for _, p := range d.st.PGs {
			if slices.ContainsFunc(p.Members, func(m PGMember) bool { return m.Disk == k.Disk && !m.Leaving }) {
				pgs = append(pgs, fmt.Sprintf("%d.%d", p.Pool, p.PG))
				if p.Up < p.MinLive {
					settle = us(chunkstore.DegradedRefillAfter)
				}
			}
		}
		if len(pgs) == 0 {
			continue
		}
		disk := fmt.Sprintf("disk %d", k.Disk)
		d.add(row{Row: Row{Kind: "member-down", Class: Settling, Node: k.Node, Subject: disk,
			Text:    fmt.Sprintf("%s (%s) is down in the cluster map; %s keep a member on it awaiting refill", disk, NodeName(k.Node), pgList(pgs)),
			Meaning: "its PGs run a copy short until the disk returns or refill places a new member, refill_after from the down mark (degraded_refill_after in a PG below min_live)",
			Action:  "refill is overdue, so no disk could take the members: add a disk or check the pool's failure domains: rock-solid explain " + disk},
			age: us(k.DownAgeUs), settle: settle, leader: true})
	}
}

func (d *differ) recovery() {
	pools := map[uint32][]uint32{}
	if d.v.leader != nil {
		for _, p := range d.v.leader.Pools {
			pools[p.Pool] = p.Stuck
		}
	}
	type pool struct {
		pool         uint32
		listing, stk []string
	}
	var ps []pool
	for _, p := range d.st.PGs {
		lacking := p.Known && slices.ContainsFunc(p.Members, func(m PGMember) bool { return m.Short })
		stuck := slices.Contains(pools[p.Pool], p.PG)
		if !lacking && !stuck {
			continue
		}
		i := slices.IndexFunc(ps, func(x pool) bool { return x.pool == p.Pool })
		if i < 0 {
			ps, i = append(ps, pool{pool: p.Pool}), len(ps)
		}
		name := fmt.Sprintf("%d.%d", p.Pool, p.PG)
		if stuck {
			ps[i].stk = append(ps[i].stk, name)
		} else {
			ps[i].listing = append(ps[i].listing, name)
		}
	}
	for _, p := range ps {
		subject := fmt.Sprintf("pool %d", p.pool)
		if len(p.listing) > 0 {
			d.add(row{Row: Row{Kind: "recovering", Class: Settling, Subject: subject,
				Text:    fmt.Sprintf("%s list chunks their members lack; recovery is under way", pgList(p.listing)),
				Meaning: "they run a clean copy short of what the cluster map places until recovery copies the chunks; there is no fixed deadline, and the pool raises Stuck if a copy stops",
				Action:  "if its pool raises Stuck: rock-solid explain pg " + p.listing[0]}, age: -1})
		}
		if len(p.stk) > 0 {
			d.add(row{Row: Row{Kind: "stuck", Class: Act, Subject: subject,
				Text:    fmt.Sprintf("%s need copying and copied nothing for stuck_after: the pool raises Stuck", pgList(p.stk)),
				Meaning: "they stay a clean copy short until something changes: a member at its log reserve, a source down, or a disk the pool cannot place on",
				Action:  "rock-solid explain pg " + p.stk[0]}, age: -1})
		}
	}
}

// groupName is how the screens name group g.
func (d *differ) groupName(g uint64) string {
	if g == d.st.Groups[0].Group {
		return "the control-plane group"
	}
	return fmt.Sprintf("metadata group %d", g)
}

func (d *differ) groupArg(g uint64) string {
	if g == d.st.Groups[0].Group {
		return "control-plane"
	}
	return strconv.FormatUint(g, 10)
}

// replicaNode is the node of group g's replica id in the shard map, 0 for one it lacks.
func (d *differ) replicaNode(g, id uint64) uint32 {
	if d.v.ctl != nil {
		for _, x := range d.v.ctl.Groups {
			if i := slices.IndexFunc(x.Voters, func(v Voter) bool { return v.ID == id }); x.Group == g && i >= 0 {
				return x.Voters[i].Node
			}
		}
	}
	for _, f := range d.v.read {
		if slices.ContainsFunc(f.Replicas, func(r Replica) bool { return r.Group == g && r.ID == id }) {
			return f.Node.ID
		}
	}
	return 0
}

func (d *differ) lags() {
	for _, f := range d.v.read {
		for _, r := range f.Replicas {
			if r.Leader != r.ID {
				continue
			}
			for _, fl := range r.Followers {
				lag := r.Commit - min(fl.Match, r.Commit)
				if lag == 0 {
					continue
				}
				group := d.groupName(r.Group)
				x := row{Row: Row{Kind: "catching-up", Class: Settling, Node: d.replicaNode(r.Group, fl.ID), Subject: fmt.Sprintf("replica %d of %s", fl.ID, group), Lag: lag,
					Text:      fmt.Sprintf("replica %d of %s is catching up, %s behind its leader on %s", fl.ID, group, count(int(lag), "update"), NodeName(f.Node.ID)),
					Meaning:   "its group has one replica fewer up to date, so it tolerates one failure fewer before its updates stop",
					Action:    "its match has not advanced for a minute: rock-solid explain group " + d.groupArg(r.Group),
					Meanwhile: "none in the protocol; this collector's own rule makes it act once its match has not advanced for a minute"}, age: -1, settle: lagStall, match: fl.Match}
				if !d.watch {
					x.settle = 0
					x.Meaning += "; only `rock-solid facts --diff --watch`, which reads every 2 s, can judge whether it stalls"
				}
				d.add(x)
			}
		}
	}
}

func (d *differ) openDisks() {
	for _, f := range d.v.read {
		for _, k := range f.Disks {
			i := slices.IndexFunc(d.st.Disks, func(s DiskStatus) bool { return s.Disk == k.Disk })
			if k.State != "open" || i < 0 || d.st.Disks[i].Mark != "down" {
				continue
			}
			s, n := d.st.Disks[i], NodeName(f.Node.ID)
			settle, why := us(chunkstore.NodeDownAfter), "its next heartbeat to the leader marks it up, within node_down_after"
			if s.Flaps >= chunkstore.FlapCount {
				settle, why = us(chunkstore.FlapWindow), "flap damping holds it down until it has stayed normal for flap_window"
			}
			past, act := d.unheard(f.Node.ID, k.Disk, k.Loop)
			d.add(row{Row: Row{Kind: "down-disk-open", Class: Settling, Node: f.Node.ID, Subject: fmt.Sprintf("disk %d", k.Disk),
				Text:    fmt.Sprintf("disk %d is down in the cluster map; %s reports it open", k.Disk, n),
				Meaning: why + "; past that, " + past,
				Action:  act + ": " + explainNode(f.Node.ID)},
				age: min(us(s.DownAgeUs), us(f.Node.UptimeUs)), settle: settle, leader: true})
		}
	}
}

// unheard says which heartbeat of node the leader misses for disk, which loop owns, and what to
// check: the disk's own, from its loop, while the node's report, from its first loop, reaches the
// leader, as when the disk loop's pool is full (issue #26); or both, a network or leader matter.
func (d *differ) unheard(node, disk, loop uint32) (past, act string) {
	n := NodeName(node)
	hb := fmt.Sprintf("loop %d's heartbeat for disk %d", loop, disk)
	var l *LeaderNode
	if d.v.leader != nil {
		if i := slices.IndexFunc(d.v.leader.Nodes, func(x LeaderNode) bool { return x.Node == node }); i >= 0 {
			l = &d.v.leader.Nodes[i]
		}
	}
	switch {
	case d.v.leader == nil:
		return fmt.Sprintf("%s reaches this collector, but the leader does not hear %s; read the leader to tell whether it hears the node's report", n, hb),
			fmt.Sprintf("check loop %d on %s and the network to %s", loop, n, d.leaderName())
	case l != nil && l.HeardAgeUs < chunkstore.NodeDownAfter:
		return fmt.Sprintf("%s's report reaches the leader (heard %s ago) but %s does not", n, us(l.HeardAgeUs), hb),
			fmt.Sprintf("check loop %d on %s, its buffer pool and its link to %s", loop, n, d.leaderName())
	}
	return fmt.Sprintf("%s reaches this collector but neither its report nor %s reaches the leader", n, hb),
		fmt.Sprintf("check the network between %s and %s", n, d.leaderName())
}

func (d *differ) softState() {
	l := d.v.leader
	if l == nil {
		return
	}
	var missing []string
	for _, k := range d.v.ctl.Disks {
		if k.Up && !k.Gone && !slices.ContainsFunc(l.Disks, func(x LeaderDisk) bool { return x.Disk == k.Disk }) {
			missing = append(missing, fmt.Sprintf("disk %d (%s)", k.Disk, NodeName(k.Node)))
		}
	}
	var pools []string
	for _, p := range l.Pools {
		if !p.Ready {
			pools = append(pools, strconv.FormatUint(uint64(p.Pool), 10))
		}
	}
	if len(missing) == 0 && len(pools) == 0 {
		return
	}
	var what []string
	if len(missing) > 0 {
		what = append(what, "no heartbeat of "+strings.Join(missing, ", "))
	}
	if len(pools) > 0 {
		what = append(what, "no capacity figures for pool "+strings.Join(pools, ", "))
	}
	d.add(row{Row: Row{Kind: "leader-soft-state", Class: Settling, Node: d.v.src.Node, Subject: "the leader's soft state",
		Text:    fmt.Sprintf("%s holds %s", d.leaderName(), strings.Join(what, " and ")),
		Meaning: "a leader learns sizes, fills and failed devices from each node's reports after a failover; until then such a disk takes no new PG and no part in its pools' figures, grants or capacity conditions, no balancing move happens anywhere in its pools (drains go on), and `rock-solid disk failed` answers short",
		Action:  "check that those disks' nodes reach the leader: rock-solid status"}, age: -1, settle: 2 * heartbeat})
}

// purgers raises a row for each led group, not halted, whose purger is missing or holds entries it has not finished
// for a second; the first settles for purgeSeen, since a leader starts its purger at its next event after its node
// receives the table, and the second turns to Act past purgeStallAfter.
func (d *differ) purgers() {
	for _, f := range d.v.read {
		for _, r := range f.Replicas {
			p := r.Purge
			if p == nil || r.Leader != r.ID || r.HaltIndex != 0 || !p.HasTable {
				continue
			}
			group, n := d.groupName(r.Group), NodeName(f.Node.ID)
			subject := fmt.Sprintf("the purger of %s", group)
			action := "rock-solid explain group " + d.groupArg(r.Group)
			stalled := time.Duration(p.StalledUs) * time.Microsecond
			switch {
			case !p.Running:
				d.add(row{Row: Row{Kind: "purger-missing", Class: Settling, Node: f.Node.ID, Subject: subject,
					Text:      fmt.Sprintf("%s leads %s and holds a placement table, but runs no purger for it", n, group),
					Meaning:   "no purge entry of the group is run: the chunks of files unlinked or truncated stay, and a write that waits on a truncate's purge waits for ever",
					Action:    action,
					Meanwhile: "none: the leader starts its purger at its next event once its node holds the table"}, age: -1, settle: purgeSeen})
			case p.Pending > 0 && p.held() >= purgeSeen:
				d.add(row{Row: Row{Kind: "purge-pending", Class: Settling, Node: f.Node.ID, Subject: subject,
					Text:      fmt.Sprintf("%s's purger of %s holds %s, none finished for %s", n, group, count(int(p.Pending), "purge entry"), stalled.Round(time.Second)),
					Meaning:   "a truncate's entry waits for every mount that had the file open to answer its drain or be fenced, up to recall_timeout plus session_lease, or for as long as the mount's writes of the file wait for disks; a write extending the file waits for the entry",
					Action:    action + ": a drain waits on a mount, or a chunk's PG does not serve",
					Meanwhile: "none: the purger runs the entry once its drain ends and its chunks' PGs serve"}, age: p.held(), settle: purgeStallAfter})
			}
		}
	}
}

func (d *differ) halted() {
	for _, f := range d.v.read {
		for _, r := range f.Replicas {
			if r.HaltIndex == 0 {
				continue
			}
			group, n := d.groupName(r.Group), NodeName(f.Node.ID)
			x := row{Row: Row{Kind: "halted", Class: Act, Node: f.Node.ID, Subject: fmt.Sprintf("replica %d of %s", r.ID, group),
				Text:    fmt.Sprintf("replica %d of %s on %s halted at entry %d, which its release cannot decode", r.ID, group, n, r.HaltIndex),
				Meaning: "it counts toward no majority; the control plane replaces it after refill_after, by the deadline, but the release mix that halted it remains",
				Action:  fmt.Sprintf("check that %s runs the release of its group's other voters: rock-solid explain group %s", n, d.groupArg(r.Group))},
				age: us(r.HaltAgeUs), settle: us(chunkstore.RefillAfter), leader: true}
			if r.HaltCause == "comparison" {
				x.Kind = "halted-by-comparison"
				x.Text = fmt.Sprintf("replica %d of %s on %s halted at entry %d, a replica comparison's verdict: its state differs from its group's majority, or no state had a majority", r.ID, group, n, r.HaltIndex)
				x.Meaning = "it counts toward no majority; the control plane replaces it after refill_after, by the deadline, from a voter still running, once a metadata node holds none of its group's voters (on three metadata nodes, not until one is free), but what set its state apart, a release that applies an update differently or a key changed on its disk, remains"
				x.Action = fmt.Sprintf("check that %s runs the release of its group's other voters, and collect a support bundle for the halt's facts and recorder files; it keeps no replica's state, which the replacement deletes: rock-solid support-bundle --since %s", n, d.at.Add(-us(r.HaltAgeUs)-time.Hour).UTC().Format(time.RFC3339))
			}
			if r.HaltCause == "lost log" {
				x.Kind = "halted-lost-log"
				x.Text = fmt.Sprintf("replica %d of %s on %s halted: its leader's heartbeat showed its disk lost writes it had acknowledged, under the same log", r.ID, group, n)
				x.Meaning = "it counts toward no majority; the control plane replaces it after refill_after, by the deadline, on another node, but the disk that lost them, a write cache that lied or an older image restored, remains"
				x.Action = fmt.Sprintf("check %s's disk for a volatile write cache or a restored image before it holds another voter: rock-solid explain group %s", n, d.groupArg(r.Group))
			}
			d.add(x)
		}
	}
}

func (d *differ) attached() {
	k, ctl := d.v.in.Kube, d.v.ctl
	if k == nil || ctl == nil {
		return
	}
	for _, a := range k.Attachments {
		i := slices.IndexFunc(d.st.Nodes, func(n NodeStatus) bool { return n.Name != "" && n.Name == a.Node })
		if !a.Attached || i < 0 {
			continue
		}
		node := d.st.Nodes[i].Node
		ss := slices.DeleteFunc(slices.Clone(ctl.Sessions.Sessions), func(e SessionEntry) bool { return e.Node != node })
		if !slices.ContainsFunc(ss, func(e SessionEntry) bool { return e.Fenced != 0 }) || slices.ContainsFunc(ss, func(e SessionEntry) bool { return e.Fenced == 0 }) {
			continue
		}
		vol := a.Volume
		if j := slices.IndexFunc(k.Volumes, func(v KubeVolume) bool { return v.Name == a.Volume }); j >= 0 && k.Volumes[j].Claim != "" {
			vol = k.Volumes[j].Claim
		}
		n := NodeName(node)
		x := row{Row: Row{Kind: "attached-to-fenced", Class: Act, Node: node, Subject: "volume " + vol,
			Text: fmt.Sprintf("Kubernetes attaches volume %s to %s (%s), whose session the cluster map fenced", vol, a.Node, n),
			Meaning: fmt.Sprintf("its mount on %s is cut off, and Kubernetes keeps a StatefulSet's pod off other nodes until %s returns or is marked out of service (a Deployment's pod is replaced elsewhere regardless, and a ReadWriteMany volume attaches to each node that uses it); the mark is safe only while %s stays off, since a node that comes back starts a new session and its old pods' processes would reopen their files",
				n, n, n),
			Action: fmt.Sprintf("bring %s back; if it will not return, power it off, keep it off until its pods run elsewhere, and mark it out of service, removing the taint once it returns:\nkubectl taint nodes %s node.kubernetes.io/out-of-service=nodeshutdown:NoExecute",
				n, a.Node)}, age: -1}
		if slices.ContainsFunc(d.rows, func(r Row) bool { return r.Kind == "fenced-session" && r.Node == node }) {
			x.Class, x.settle, x.leader = Settling, 2*SessionHeartbeat, true
		}
		d.add(x)
	}
}

func (d *differ) inspected(in *Inspect) Inspected {
	out := Inspected{ReadAt: in.Wall, Path: in.Disk.Path, Torn: in.Torn, Chunks: in.Chunks, PGs: []InspectedPG{}, Replicas: []InspectedReplica{}}
	if t, err := time.Parse(time.RFC3339Nano, in.Wall); err == nil {
		out.ReadAt = Stamp(t)
	}
	if k := d.v.ctl; k != nil {
		if i := slices.IndexFunc(k.Disks, func(x RecordedDisk) bool { return x.Log == in.Disk.Log }); i >= 0 {
			out.Disk, out.Node = k.Disks[i].Disk, k.Disks[i].Node
			out.Mark = map[bool]string{true: "up", false: "down"}[k.Disks[i].Up]
			if k.Disks[i].Gone {
				out.Mark = "gone"
			}
		}
	}
	for _, m := range in.Members {
		p := InspectedPG{Pool: m.Pool, PG: m.PG, Decided: m.Decided, SinceDecision: m.SinceDecision}
		for _, l := range in.Listed {
			if l.Pool == m.Pool && l.PG == m.PG {
				p.Listed++
			}
		}
		for _, t := range d.v.table.Pools {
			if t.Pool == m.Pool && int(m.PG) < len(t.PGs) {
				e := t.PGs[m.PG]
				p.Interval, p.Member = e.Interval, out.Disk != 0 && slices.ContainsFunc(e.Members, func(x TableMember) bool { return x.Disk == out.Disk })
			}
		}
		out.PGs = append(out.PGs, p)
	}
	for _, r := range in.Replicas {
		x := InspectedReplica{Group: r.Group, ID: r.ID, Term: r.Term, Vote: r.Vote, Commit: r.Commit, Last: r.Last}
		for _, f := range d.v.read {
			for _, y := range f.Replicas {
				if y.Group == r.Group && y.Leader == y.ID {
					x.LeaderCommit = y.Commit
				}
			}
		}
		out.Replicas = append(out.Replicas, x)
	}
	return out
}

// Text is the diff as `rock-solid facts --diff` prints it: every row past settling, a count of
// those still settling, and each inspected disk.
func (df *Diff) Text() string {
	var b strings.Builder
	w := func(format string, a ...any) { b.WriteString(fmt.Sprintf(format, a...)) }
	w("%s · %s · cluster map: %s\n", df.Cluster, df.At, df.Map.text())
	settling, unconfirmed, due := 0, 0, ""
	for _, r := range df.Rows {
		if r.Unconfirmed {
			unconfirmed++
			continue
		}
		if r.Class == Settling {
			settling++
			if r.Deadline != "" && r.Deadline != "unknown" && (due == "" || r.Deadline < due) {
				due = r.Deadline
			}
			continue
		}
		w("%-8s %s\n", strings.ToUpper(r.Class), r.Text)
		w("         since %s (%s)", r.Since, map[string]string{"facts": "from the reports", "collector": "first seen by this collector"}[r.SinceFrom])
		if r.Deadline != "" {
			w(", deadline %s", r.Deadline)
		}
		w("\n         %s\n         → %s\n", r.Meaning, strings.ReplaceAll(r.Action, "\n", "\n           "))
	}
	switch {
	case settling > 0:
		w("%s settling, hidden until their deadlines pass", count(settling, "disagreement"))
		if due != "" {
			w(", the first at %s", due)
		}
		w(" (-o json lists them)\n")
	case len(df.Rows) == 0 && len(df.Unknown) == 0:
		b.WriteString("no disagreement: every node report agrees with the cluster map\n")
	case len(df.Rows) == unconfirmed:
		b.WriteString("no disagreement among the reports read\n")
	}
	if unconfirmed > 0 {
		w("%s, not confirmed: run again\n", count(unconfirmed, "possible never row"))
	}
	if df.Kubernetes != "" {
		w("%s\n", df.Kubernetes)
	}
	unknown := df.Unknown
	if len(df.reach) > 3 {
		w("%-8s %d nodes or addresses did not answer, so their reports are not checked: %s (rock-solid facts --diff -o json says how each failed)\n", "UNKNOWN", len(df.reach), strings.Join(df.reach, ", "))
		unknown = unknown[len(df.reach):]
	}
	for _, u := range unknown {
		w("%-8s %s\n", "UNKNOWN", u)
	}
	for _, in := range df.Inspected {
		disk := "a disk the disk record lacks"
		if in.Disk != 0 {
			disk = fmt.Sprintf("disk %d (%s, %s in the cluster map)", in.Disk, NodeName(in.Node), in.Mark)
		}
		w("inspected %s at %s, %s, read from its disk at %s: %d torn records, %d chunks\n", in.Path, disk, "its daemon stopped", in.ReadAt, in.Torn, in.Chunks)
		for _, p := range in.PGs {
			m := "no member on this disk"
			if p.Member {
				m = "a member on this disk"
			}
			w("  PG %d.%d  decided interval %d, %d writes since; %d listed chunks; the cluster map: interval %d, %s\n",
				p.Pool, p.PG, p.Decided, p.SinceDecision, p.Listed, p.Interval, m)
		}
		for _, r := range in.Replicas {
			lead := "its leader not read"
			if r.LeaderCommit != 0 {
				lead = fmt.Sprintf("its leader's commit %d", r.LeaderCommit)
			}
			w("  replica %d of group %d  term %d, vote %d, commit %d, last index %d; %s\n", r.ID, r.Group, r.Term, r.Vote, r.Commit, r.Last, lead)
		}
	}
	return b.String()
}

// Shown reports whether the diff holds a row past settling or a never row not yet confirmed.
func (df *Diff) Shown() bool {
	return slices.ContainsFunc(df.Rows, func(r Row) bool { return r.Class != Settling || r.Unconfirmed })
}

// Wait is how long a one-shot read waits before it reads again: a failover while no leader
// answers, ReadAgain while another row this collector dates settles by a deadline or is a never
// row seen once, 0 for no second read.
func (df *Diff) Wait() time.Duration {
	if slices.ContainsFunc(df.Rows, func(r Row) bool { return r.Kind == "no-leader" && r.Class == Settling }) {
		return Failover + AnswerAge
	}
	if slices.ContainsFunc(df.Rows, func(r Row) bool {
		return r.SinceFrom == "collector" && r.Class == Settling && (r.Deadline != "" && r.Deadline != "unknown" || r.Unconfirmed)
	}) {
		return ReadAgain
	}
	return 0
}

// DecodeInspect decodes what `rock-solid inspect` printed.
func DecodeInspect(b []byte) (Inspect, error) {
	var in Inspect
	return in, decode(b, &in, &in.Schema, InspectV1)
}

// KubeAttachment is a VolumeAttachment: the Kubernetes node, the persistent volume and whether it is attached.
type KubeAttachment struct {
	Node, Volume string
	Attached     bool
}

// DecodeAttachments decodes the list `kubectl get volumeattachments -o json` printed.
func DecodeAttachments(b []byte) ([]KubeAttachment, error) {
	var l struct {
		Items []struct {
			Spec struct {
				NodeName string `json:"nodeName"`
				Source   struct {
					PV string `json:"persistentVolumeName"`
				} `json:"source"`
			} `json:"spec"`
			Status struct {
				Attached bool `json:"attached"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, fmt.Errorf("ops: kubectl: %w", err)
	}
	var out []KubeAttachment
	for _, it := range l.Items {
		out = append(out, KubeAttachment{Node: it.Spec.NodeName, Volume: it.Spec.Source.PV, Attached: it.Status.Attached})
	}
	return out, nil
}
