package ops

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// StatusV1 is the schema of `rock-solid status -o json`.
const StatusV1 = "rock-solid.io/status/v1"

// State is a status's state, which is also its exit code; the highest that applies wins.
type State = uint8

// The states.
const (
	Healthy State = iota
	Degraded
	AtRisk
	Unavailable
	SafetyFailed
	NotEnoughRead
)

// ExitUsage is the exit code of a command line status cannot parse, sysexits.h's EX_USAGE.
const ExitUsage = 64

var stateNames = [...]string{"healthy", "degraded", "at risk", "unavailable", "safety check failed", "not enough read"}

// StateName is state's name as the screens print it.
func StateName(s State) string { return stateNames[s] }

// Failover is the longest a control-plane failover takes: a lapsed grant under a slewed clock
// (5.5 s) and a collided campaign (2 s), the budget of "Timing" in docs/design/metastore-raft.md.
const Failover = 7500 * time.Millisecond

// Input is what a status is computed from: the reads, the Kubernetes objects (nil while the API
// does not answer), how long this collector has seen the control plane without a leader, and the
// violations the auditor found.
type Input struct {
	Cluster string
	At      time.Time
	Reads   []Read
	Kube    *Kube
	// KubeErr is why Kube is nil.
	KubeErr     string
	NoLeaderFor time.Duration
	Violations  []Violation
}

// Violation is a fact the protocol forbids, named after the property it breaks.
type Violation struct {
	Check string `json:"check" name:"no"`
	Text  string `json:"text" name:"yes"`
}

// Status is the collector's view: one state, a sentence, the items behind it and what each thing is.
type Status struct {
	Schema     string         `json:"schema" name:"no"`
	Cluster    string         `json:"cluster" name:"yes"`
	At         string         `json:"at" name:"no"`
	State      State          `json:"state"`
	Name       string         `json:"state_name" name:"no"`
	Summary    string         `json:"summary" name:"yes"`
	Action     string         `json:"action" name:"yes"`
	Map        MapSource      `json:"cluster_map"`
	Nodes      []NodeStatus   `json:"nodes"`
	Disks      []DiskStatus   `json:"disks"`
	PGs        []PGStatus     `json:"pgs"`
	Groups     []GroupStatus  `json:"groups"`
	Mounts     []MountStatus  `json:"mounts"`
	Now        []Item         `json:"now"`
	Coming     []Item         `json:"coming_up"`
	Violations []Violation    `json:"violations"`
	Pools      []PoolState    `json:"pools"`
	Sessions   []SessionEntry `json:"sessions"`
	// Rule is the rule of the first item now, the one Action and the summary name.
	Rule     string     `json:"rule" name:"no"`
	Capacity []Capacity `json:"capacity"`
	Rebuilds []Rebuild  `json:"rebuilds"`
}

// MapSource is where the cluster map came from: the leading voter, the voter with the highest
// applied index, the newest table a node holds, or none.
type MapSource struct {
	From    string `json:"from" name:"no"`
	Node    uint32 `json:"node"`
	Applied uint64 `json:"applied"`
	Epoch   uint64 `json:"table_epoch"`
}

// Item is one thing behind the state, the rule it comes from, and the command that explains it.
type Item struct {
	State   State  `json:"state"`
	Name    string `json:"state_name" name:"no"`
	Rule    string `json:"rule" name:"no"`
	Text    string `json:"text" name:"yes"`
	Explain string `json:"explain" name:"yes"`
}

// NodeStatus is a node: whether this collector read it, the cluster map's mark of it, its
// Kubernetes node's readiness and, unread, which of its ports accepted a connection.
type NodeStatus struct {
	Node       uint32   `json:"node"`
	Addr       string   `json:"addr" name:"yes"`
	Name       string   `json:"name" name:"yes"`
	Release    uint32   `json:"release"`
	Roles      []string `json:"roles" name:"no"`
	Read       bool     `json:"read"`
	Mark       string   `json:"mark" name:"no"`
	Kube       string   `json:"kubernetes" name:"no"`
	LoopPort   bool     `json:"loop_port"`
	AdminPort  bool     `json:"admin_port"`
	Error      string   `json:"error" name:"yes"`
	Unanswered []uint32 `json:"unanswered_loops"`
	// Hosts are the nodes whose addresses its -peers and -ctl give, as it reported them.
	Hosts    []uint32 `json:"hosts"`
	Recorder Recorder `json:"recorder"`
	// ReportsTo is the control-plane voter's node it sends its heartbeats to, 0 for none.
	ReportsTo uint32 `json:"reports_to"`
}

// DiskStatus is a disk: its node, the cluster map's mark, its down age, and the leader's last heartbeat age.
type DiskStatus struct {
	Disk       uint32    `json:"disk"`
	Node       uint32    `json:"node"`
	Path       string    `json:"path" name:"yes"`
	Mark       string    `json:"mark" name:"no"`
	DownAgeUs  core.Tick `json:"down_age_us"`
	HeardAgeUs core.Tick `json:"heard_age_us"`
	Flaps      uint32    `json:"flaps"`
	Drain      bool      `json:"drain"`
	// Failing is why the disk is failing, "" while it is not.
	Failing string     `json:"failing" name:"no"`
	Health  DiskHealth `json:"health"`
}

// PGStatus is a PG: its members, its clean copies of its worst chunk against replicas, and where
// that count came from (its primary, the leader's last heartbeat from it, or none: unknown).
type PGStatus struct {
	Pool       uint32     `json:"pool"`
	PG         uint32     `json:"pg"`
	Interval   uint32     `json:"interval"`
	Replicas   uint32     `json:"replicas"`
	MinLive    uint32     `json:"min_live"`
	Up         uint32     `json:"up"`
	Clean      uint32     `json:"clean"`
	Known      bool       `json:"known"`
	From       string     `json:"from" name:"no"`
	State      string     `json:"state" name:"no"`
	Unfound    uint32     `json:"unfound"`
	Recovering bool       `json:"recovering"`
	Health     State      `json:"health"`
	Members    []PGMember `json:"members"`
}

// PGMember is a PG's member: its disk and node, its mark, and whether it leaves or lacks copies.
type PGMember struct {
	Disk    uint32 `json:"disk"`
	Node    uint32 `json:"node"`
	Mark    string `json:"mark" name:"no"`
	Leaving bool   `json:"leaving"`
	Short   bool   `json:"short"`
}

// GroupStatus is a metadata group, or the control-plane group: its voters, how many are up and
// halted, and the leader its replicas support, 0 for none.
type GroupStatus struct {
	Group   uint64  `json:"group"`
	Control bool    `json:"control_plane"`
	Voters  []Voter `json:"voters"`
	Up      uint32  `json:"up"`
	Halted  uint32  `json:"halted"`
	Leader  uint64  `json:"leader"`
	Health  State   `json:"health"`
	Text    string  `json:"text" name:"yes"`
}

// MountStatus is a mount: its node, volume and the pod from its publish path, its session, and
// whether it works, is cut off (its session fenced) or is on a node this collector cannot reach.
type MountStatus struct {
	Node    uint32 `json:"node"`
	Volume  uint32 `json:"volume"`
	Name    string `json:"name" name:"yes"`
	Pod     string `json:"pod" name:"yes"`
	Path    string `json:"path" name:"yes"`
	Session uint64 `json:"session"`
	State   string `json:"state" name:"no"`
}

// view is the cluster map a status is computed from, beside the reads.
type view struct {
	in     *Input
	read   []*Facts
	ctl    *Ctl
	table  *Table
	leader *Leader
	src    MapSource
}

func newView(in *Input) *view {
	v := &view{in: in}
	var best *Facts
	for i := range in.Reads {
		f := in.Reads[i].Facts
		if f == nil {
			continue
		}
		v.read = append(v.read, f)
		if f.Ctl == nil || len(f.Replicas) == 0 {
			continue
		}
		r := f.Replicas[0]
		if f.Leader != nil && r.Leader == r.ID && r.Lease {
			v.ctl, v.leader, v.src = f.Ctl, f.Leader, MapSource{From: "leader", Node: f.Node.ID, Applied: r.Applied}
		}
		if best == nil || r.Applied > best.Replicas[0].Applied {
			best = f
		}
	}
	switch {
	case v.ctl == nil && best != nil:
		v.ctl, v.src = best.Ctl, MapSource{From: "voter", Node: best.Node.ID, Applied: best.Replicas[0].Applied}
	case v.ctl == nil:
		v.src.From = "none"
		for _, f := range v.read {
			if f.Table.Epoch > v.src.Epoch {
				v.table, v.src = &f.Table, MapSource{From: "table", Node: f.Node.ID, Epoch: f.Table.Epoch}
			}
		}
	}
	if v.ctl != nil {
		v.table, v.src.Epoch = &v.ctl.Table, v.ctl.Table.Epoch
	}
	if v.table == nil {
		v.table = &Table{}
	}
	return v
}

// diskNode is the node of disk id: the disk record's, or the read node reporting it.
func (v *view) diskNode(id uint32) uint32 {
	if v.ctl != nil {
		for _, d := range v.ctl.Disks {
			if d.Disk == id {
				return d.Node
			}
		}
	}
	for _, f := range v.read {
		if slices.ContainsFunc(f.Disks, func(d Disk) bool { return d.Disk == id }) {
			return f.Node.ID
		}
	}
	return 0
}

func (v *view) facts(node uint32) *Facts {
	for _, f := range v.read {
		if f.Node.ID == node {
			return f
		}
	}
	return nil
}

func (v *view) ctlRead() bool {
	return slices.ContainsFunc(v.read, func(f *Facts) bool { return slices.Contains(f.Node.Roles, "control-plane") })
}

// Assess computes the status of in.
func Assess(in *Input) *Status {
	v := newView(in)
	st := &Status{Schema: StatusV1, Cluster: in.Cluster, At: Stamp(in.At), Map: v.src, Violations: in.Violations}
	st.Nodes = v.nodes()
	st.Disks = v.disks()
	st.PGs = v.pgs()
	st.Groups = v.groups()
	st.Mounts = v.mounts()
	if v.ctl != nil {
		st.Sessions = v.ctl.Sessions.Sessions
	}
	if v.leader != nil {
		st.Pools = v.leader.Pools
	}
	v.items(st)
	st.Capacity = capacities(st.Pools)
	st.Rebuilds = v.rebuilds(st)
	for _, it := range st.Now {
		st.State = max(st.State, it.State)
	}
	st.Name = StateName(st.State)
	st.Summary = v.summary(st)
	if len(st.Now) > 0 {
		st.Action, st.Rule = st.Now[0].Explain, st.Now[0].Rule
	}
	noNull(reflect.ValueOf(st))
	return st
}

// noNull makes every nil slice under v empty, so -o json gives [] for an empty list, never null.
func noNull(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			noNull(v.Elem())
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				noNull(v.Field(i))
			}
		}
	case reflect.Slice:
		if v.IsNil() {
			v.Set(reflect.MakeSlice(v.Type(), 0, 0))
		}
		for i := range v.Len() {
			noNull(v.Index(i))
		}
	}
}

// Stamp is t as the command line prints every time: absolute, in UTC.
func Stamp(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05 UTC") }

// notEnough reports state 5: no control-plane voter answered and the nodes that answered hold
// fewer than half the newest table's disks.
func (v *view) notEnough() bool {
	if v.ctlRead() {
		return false
	}
	var disks, read []uint32
	for _, p := range v.table.Pools {
		for _, g := range p.PGs {
			for _, m := range g.Members {
				if slices.Contains(disks, m.Disk) {
					continue
				}
				disks = append(disks, m.Disk)
				if v.facts(v.diskNode(m.Disk)) != nil {
					read = append(read, m.Disk)
				}
			}
		}
	}
	return 2*len(read) < len(disks) || len(v.read) == 0
}

func (v *view) nodes() []NodeStatus {
	var ns []NodeStatus
	add := func(id uint32) *NodeStatus {
		if i := slices.IndexFunc(ns, func(n NodeStatus) bool { return n.Node == id }); i >= 0 {
			return &ns[i]
		}
		ns = append(ns, NodeStatus{Node: id, Kube: "unknown"})
		return &ns[len(ns)-1]
	}
	for _, r := range v.in.Reads {
		if r.Node == 0 && r.Facts == nil {
			ns = append(ns, NodeStatus{Addr: r.Addr, Kube: "unknown", LoopPort: r.LoopPort, AdminPort: r.AdminPort, Error: r.Err})
			continue
		}
		n := add(r.Node)
		n.Addr, n.Read, n.LoopPort, n.AdminPort, n.Error = r.Addr, r.Facts != nil, r.LoopPort, r.AdminPort, r.Err
		if f := r.Facts; f != nil {
			n.Release, n.Roles, n.Unanswered, n.Recorder, n.ReportsTo = f.Node.Release, f.Node.Roles, f.Unanswered, f.Recorder, f.Map.ReportsTo
			for _, h := range f.Node.Hosts {
				if !slices.Contains(n.Hosts, h.Node) {
					n.Hosts = append(n.Hosts, h.Node)
				}
			}
		}
	}
	for _, f := range v.read {
		for _, h := range f.Node.Hosts {
			n := add(h.Node)
			if h.Ctl && !slices.Contains(n.Roles, "control-plane") && !n.Read {
				n.Roles = append(n.Roles, "control-plane")
			}
		}
	}
	if v.ctl != nil {
		for _, d := range v.ctl.Disks {
			if !d.Gone {
				add(d.Node)
			}
		}
	}
	slices.SortFunc(ns, func(a, b NodeStatus) int { return cmp.Compare(a.Node, b.Node) })
	for i := range ns {
		n := &ns[i]
		n.Mark = v.nodeMark(n.Node)
		if v.in.Kube != nil {
			n.Kube = "no such node"
			host, _, _ := splitPort(n.Addr)
			for _, k := range v.in.Kube.Nodes {
				if host != "" && slices.Contains(k.Addrs, host) {
					n.Name, n.Kube = k.Name, map[string]string{"True": "Ready", "False": "NotReady"}[k.Ready]
					if n.Kube == "" {
						n.Kube = "Unknown"
					}
				}
			}
		}
	}
	return ns
}

// nodeMark is the cluster map's mark of a node: down when every disk the disk record has on it is
// down, "" for a node with no disk in it.
func (v *view) nodeMark(node uint32) string {
	if v.ctl == nil {
		return ""
	}
	up, down := 0, 0
	for _, d := range v.ctl.Disks {
		if d.Node == node && !d.Gone {
			if d.Up {
				up++
			} else {
				down++
			}
		}
	}
	switch {
	case up == 0 && down == 0:
		return ""
	case up == 0:
		return "down"
	case down > 0:
		return "disk down"
	}
	if v.inMaint(node) {
		return "maintenance"
	}
	return "up"
}

func (v *view) inMaint(node uint32) bool {
	for _, p := range v.table.Pools {
		for _, g := range p.PGs {
			for _, m := range g.Members {
				if m.Mark == "maintenance" && v.diskNode(m.Disk) == node {
					return true
				}
			}
		}
	}
	return false
}

func (v *view) disks() []DiskStatus {
	if v.ctl == nil {
		return nil
	}
	var ds []DiskStatus
	for _, d := range v.ctl.Disks {
		if d.Gone {
			continue
		}
		s := DiskStatus{Disk: d.Disk, Node: d.Node, Mark: "up", DownAgeUs: d.DownAgeUs, Drain: d.Drain}
		if !d.Up {
			s.Mark = "down"
		}
		var ld *LeaderDisk
		if v.leader != nil {
			for i, l := range v.leader.Disks {
				if l.Disk == d.Disk {
					ld = &v.leader.Disks[i]
					s.HeardAgeUs, s.Flaps = l.HeardAgeUs, l.Flaps
					if l.Mark == "down" {
						s.DownAgeUs = l.DownAgeUs
					}
				}
			}
		}
		if f := v.facts(d.Node); f != nil {
			for _, k := range f.Disks {
				if k.Disk == d.Disk {
					s.Path, s.Health = k.Path, k.Health
				}
			}
		}
		s.Failing = Failing(&s.Health, ld)
		ds = append(ds, s)
	}
	return ds
}

// report is what the PG's primary says of it, else what its last heartbeat told the leader.
func (v *view) report(pool, pg, interval uint32) (rep LeadPG, from string) {
	for _, f := range v.read {
		for _, m := range f.Members {
			if m.Pool == pool && m.PG == pg && m.Role == "primary" && m.Interval == interval {
				return LeadPG{Pool: pool, PG: pg, Interval: interval, Active: m.Active, Unfound: m.Unfound, Lacking: m.Lacking, Short: m.Short}, "primary"
			}
		}
	}
	if v.leader != nil {
		for _, l := range v.leader.PGs {
			if l.Pool == pool && l.PG == pg && l.Interval == interval {
				return l, "leader"
			}
		}
	}
	return LeadPG{}, ""
}

func (v *view) pgs() []PGStatus {
	var out []PGStatus
	for _, p := range v.table.Pools {
		for i, e := range p.PGs {
			s := PGStatus{Pool: p.Pool, PG: uint32(i), Interval: e.Interval, Replicas: uint32(p.Replicas), MinLive: uint32(p.MinLive)}
			rep, from := v.report(p.Pool, uint32(i), e.Interval)
			s.From, s.Known, s.Unfound = from, from != "" && rep.Active, rep.Unfound
			stopped := !s.Known && v.stopped(p.Pool, uint32(i))
			switch {
			case stopped:
				s.State = "stopped"
			case from == "":
				s.State = "unknown"
			case !rep.Active:
				s.State = "peering"
			case e.Recovered:
				s.State = "recovered"
			default:
				s.State, s.Recovering = "active", rep.Lacking > 0
			}
			for k, m := range e.Members {
				pm := PGMember{Disk: m.Disk, Node: v.diskNode(m.Disk), Mark: m.Mark, Leaving: m.Leaving, Short: s.Known && rep.Short&(1<<k) != 0}
				if m.Mark == "up" {
					s.Up++
					if !pm.Short {
						s.Clean++
					}
				}
				s.Members = append(s.Members, pm)
			}
			switch {
			case s.Up < s.MinLive, stopped, s.Known && s.Unfound > 0:
				s.Health = Unavailable
			case s.Clean < s.Replicas && s.Replicas >= 2 && s.Clean <= 1:
				s.Health = AtRisk
			case s.Clean < s.Replicas, !s.Known:
				s.Health = Degraded
			}
			out = append(out, s)
		}
	}
	return out
}

// stopped reports whether the leader holds PG pool.pg stopped: no active primary reports its current interval.
func (v *view) stopped(pool, pg uint32) bool {
	if v.leader == nil {
		return false
	}
	for _, p := range v.leader.Pools {
		if p.Pool == pool && slices.ContainsFunc(p.Blocked, func(b Blocked) bool { return b.PG == pg && b.Stopped }) {
			return true
		}
	}
	return false
}

// notReadyGrace is how long a pool's figures may stay not ready before status names it: a failover's
// leader waits a report from each node and fill_cover, and marks an unreported node's disks down
// after node_down_after.
const notReadyGrace = core.Tick(10_000_000)

// groupVoters is meta.Voters, the voters the leader places in every metadata group.
const groupVoters = 3

// rate is s's health from its n voters, live of them up and not halted, those halted for causes.
func (s *GroupStatus) rate(n, live uint32, causes []string) {
	switch {
	case n == 0:
		s.Health, s.Text = Degraded, "no voter placed yet: no node that holds metadata has joined"
	case 2*live <= n:
		s.Health, s.Text = Unavailable, fmt.Sprintf("%d of %d voters up", live, n)
		if s.Halted > 0 {
			s.Text += " and not halted"
		}
		s.Text += ", no majority"
		if s.Halted > 0 {
			s.Text += fmt.Sprintf("; %d halted%s", s.Halted, haltWhy(causes, s.Halted >= n))
		}
	case s.Halted > 0:
		s.Health, s.Text = Degraded, fmt.Sprintf("%d of %d voters halted%s", s.Halted, n, haltWhy(causes, false))
	case live < n:
		s.Health, s.Text = Degraded, fmt.Sprintf("short a voter: %d of %d up", live, n)
	default:
		s.Health, s.Text = Healthy, "healthy"
	}
}

// haltWhy is how a group's voters halted, at an entry their release cannot decode or by a replica
// comparison, with what to do about each; all is whether every voter halted.
func haltWhy(causes []string, all bool) string {
	var why []string
	if slices.Contains(causes, "decode") {
		why = append(why, "at an entry their release cannot decode, so run the release of the group's other voters on their nodes")
	}
	switch {
	case slices.Contains(causes, "comparison") && all:
		why = append(why, "by a replica comparison, which replaces none of them, so the group stays down, each replica's state on its disk, until it is recovered from a chosen replica or a metadata export, which no command does yet: keep those disks, check that their nodes run one release, and collect a support bundle, which keeps no replica's state: rock-solid support-bundle")
	case slices.Contains(causes, "comparison"):
		why = append(why, "by a replica comparison, so check that their nodes run the release of the group's other voters; the replacement deletes their state, and a support bundle keeps no replica's state: rock-solid support-bundle")
	}
	if len(why) == 0 {
		return ""
	}
	return " " + strings.Join(why, ", and ")
}

func (v *view) groups() []GroupStatus {
	cg := v.controlGroup()
	out := []GroupStatus{cg}
	if v.ctl == nil {
		return out
	}
	for _, g := range v.ctl.Groups {
		if g.Group == cg.Group {
			continue
		}
		s := GroupStatus{Group: g.Group, Voters: g.Voters}
		var live uint32
		var causes []string
		for _, vt := range g.Voters {
			up := slices.ContainsFunc(v.ctl.Disks, func(d RecordedDisk) bool { return d.Disk == vt.Disk && d.Up && !d.Gone })
			halted := false
			for _, f := range v.read {
				for _, r := range f.Replicas {
					if r.Group == g.Group && r.ID == vt.ID {
						if r.HaltIndex != 0 {
							halted, causes = true, append(causes, r.HaltCause)
						}
						s.Leader = max(s.Leader, r.Leader)
					}
				}
			}
			if up {
				s.Up++
			}
			if halted {
				s.Halted++
			}
			if up && !halted {
				live++
			}
		}
		s.rate(uint32(len(g.Voters)), live, causes)
		if n := len(g.Voters); s.Health == Healthy && n < groupVoters {
			s.Health, s.Text = Degraded, fmt.Sprintf("%d of %d voters placed, so one node stopping leaves it without a majority: a cluster needs three nodes that hold metadata", n, groupVoters)
		}
		out = append(out, s)
	}
	return out
}

// controlGroup is the control-plane group as its voters answered: a leader under its lease and the
// followers whose fortification of it runs, or how long none has been seen, each half of a joint
// configuration rated by its own majority. Up is the voters live under the leader, without one those
// that answered.
func (v *view) controlGroup() GroupStatus {
	s := GroupStatus{Control: true}
	var lead *Replica
	var halted []uint64
	var causes []string
	for _, f := range v.read {
		if !slices.Contains(f.Node.Roles, "control-plane") {
			for _, h := range f.Node.Hosts {
				if h.Ctl && !slices.ContainsFunc(s.Voters, func(x Voter) bool { return x.Node == h.Node }) {
					s.Voters = append(s.Voters, Voter{Node: h.Node})
				}
			}
			continue
		}
		if !slices.ContainsFunc(s.Voters, func(x Voter) bool { return x.Node == f.Node.ID }) {
			s.Voters = append(s.Voters, Voter{Node: f.Node.ID})
		}
		s.Up++
		if len(f.Replicas) > 0 {
			r := f.Replicas[0]
			s.Group = r.Group
			if i := slices.IndexFunc(s.Voters, func(x Voter) bool { return x.Node == f.Node.ID }); i >= 0 {
				s.Voters[i].ID = r.ID
			}
			if r.Leader == r.ID && r.Lease {
				s.Leader, lead = r.ID, &f.Replicas[0]
			}
			if r.HaltIndex != 0 {
				halted, causes = append(halted, r.ID), append(causes, r.HaltCause)
			}
		}
	}
	if v.ctl != nil {
		for _, g := range v.ctl.Groups {
			for _, vt := range g.Voters {
				if i := slices.IndexFunc(s.Voters, func(x Voter) bool { return x.Node == vt.Node }); g.Group == s.Group && i >= 0 {
					s.Voters[i].ID = vt.ID
				} else if g.Group == s.Group {
					s.Voters = append(s.Voters, vt)
				}
			}
		}
	}
	slices.SortFunc(s.Voters, func(a, b Voter) int { return cmp.Compare(a.Node, b.Node) })
	switch {
	case lead != nil:
		s.Up, s.Halted = 1, uint32(len(halted))
		voters := []uint64{lead.ID}
		for _, fl := range lead.Followers {
			if !fl.Learner {
				voters = append(voters, fl.ID)
				if fl.Live {
					s.Up++
				}
			}
		}
		halves := [][]uint64{voters}
		if len(lead.Outgoing) > 0 {
			halves = [][]uint64{lead.Incoming, lead.Outgoing}
		}
		worst := s
		for i, half := range halves {
			var live uint32
			for _, id := range half {
				if (id == lead.ID || slices.ContainsFunc(lead.Followers, func(fl Follower) bool { return fl.ID == id && fl.Live })) && !slices.Contains(halted, id) {
					live++
				}
			}
			h := s
			h.rate(uint32(len(half)), live, causes)
			if len(halves) > 1 {
				h.Text = [...]string{"incoming half: ", "outgoing half: "}[i] + h.Text
			}
			if i == 0 || h.Health > worst.Health {
				worst = h
			}
		}
		s.Health, s.Text = worst.Health, worst.Text
		if s.Health == Healthy {
			s.Text = "leader under its lease"
		} else {
			s.Text = "leader under its lease; " + s.Text
		}
	case s.Up == 0:
		s.Health, s.Text = Degraded, "no voter answered"
	case v.in.NoLeaderFor > Failover:
		s.Health, s.Text = Unavailable, fmt.Sprintf("no leader for %s, longer than a failover takes: no session renews, every mount's writes pause", v.in.NoLeaderFor.Round(time.Second))
	default:
		s.Health, s.Text = Degraded, "electing a leader"
	}
	return s
}

func (v *view) mounts() []MountStatus {
	var out []MountStatus
	for _, f := range v.read {
		for _, m := range f.Mounts {
			s := MountStatus{Node: f.Node.ID, Volume: m.Volume, Path: m.Path, Session: f.Session.ID, State: "working"}
			if v.fenced(f.Session.ID) {
				s.State = "cut off"
			}
			if k := v.in.Kube; k != nil {
				for _, p := range k.Pods {
					if p.UID != "" && strings.Contains(m.Path, "/pods/"+p.UID+"/") {
						s.Pod = p.Namespace + "/" + p.Name
					}
				}
				for _, pv := range k.Volumes {
					if pv.Handle == strconv.FormatUint(uint64(m.Volume), 10) {
						s.Name = pv.Claim
					}
				}
			}
			out = append(out, s)
		}
	}
	if v.ctl != nil {
		for _, e := range v.ctl.Sessions.Sessions {
			if v.facts(e.Node) == nil {
				m := MountStatus{Node: e.Node, Session: e.ID, State: "can't reach"}
				if e.Fenced != 0 {
					m.State = "cut off"
				}
				out = append(out, m)
			}
		}
	}
	return out
}

func (v *view) fenced(session uint64) bool {
	if v.ctl == nil || session == 0 {
		return false
	}
	i := slices.IndexFunc(v.ctl.Sessions.Sessions, func(e SessionEntry) bool { return e.ID == session })
	return i >= 0 && v.ctl.Sessions.Sessions[i].Fenced != 0
}

// NodeName is how the screens name a node.
func NodeName(id uint32) string { return fmt.Sprintf("node-%d", id) }

func (v *view) items(st *Status) {
	var unknown, peering, short, risk, riskUnknown, below, stopped, unfound []string
	for _, p := range st.PGs {
		name := fmt.Sprintf("%d.%d", p.Pool, p.PG)
		switch {
		case p.Up < p.MinLive:
			below = append(below, name)
		case p.State == "stopped":
			stopped = append(stopped, name)
		case p.Known && p.Unfound > 0:
			unfound = append(unfound, name)
		case p.Health == AtRisk && !p.Known:
			riskUnknown = append(riskUnknown, name)
		case p.State == "unknown":
			unknown = append(unknown, name)
		case p.State == "peering":
			peering = append(peering, name)
		case p.Health == AtRisk:
			risk = append(risk, name)
		case p.Health == Degraded:
			short = append(short, name)
		}
	}
	pgItem := func(id string, pgs []string, what string) {
		if len(pgs) > 0 {
			st.Now = append(st.Now, item(id, fmt.Sprintf("%s %s", count(len(pgs), "PG"), what), "rock-solid explain pg "+pgs[0]))
		}
	}
	pgItem("pg_unavailable", below, "below min_live: their writes stop")
	pgItem("pg_unavailable", stopped, "stopped: no active primary serves their current interval")
	pgItem("unfound", unfound, "with unfound chunks")
	pgItem("one_clean_copy", risk, "with one clean copy of some chunk")
	pgItem("one_clean_copy", riskUnknown, "with one member up, their copies unknown")
	pgItem("pg_short", short, "with fewer clean copies than they should have")
	pgItem("pg_peering", peering, "peering")
	pgItem("pg_unknown", unknown, "unknown: neither their primary nor the leader was read")
	for _, g := range st.Groups {
		id := "group_short"
		switch {
		case g.Health == Healthy:
			continue
		case g.Control && g.Leader == 0 && g.Health > Degraded:
			id = "no_leader"
		case g.Health > Degraded:
			id = "group_no_majority"
		case g.Control && g.Leader == 0 && g.Up == 0:
			if v.src.From != "none" {
				// The item below names it, with the table the map comes from instead.
				continue
			}
			id = "no_control_plane_read"
		case g.Control && g.Leader == 0:
			id = "electing"
		case g.Halted > 0:
			id = "halted_replica"
		}
		st.Now = append(st.Now, item(id, groupName(g)+": "+g.Text, "rock-solid explain group "+groupArg(g)))
	}
	if len(v.in.Violations) > 0 {
		st.Now = append(st.Now, item("safety_check_failed", fmt.Sprintf("the auditor found %s, first %s", count(len(v.in.Violations), "violation"), v.in.Violations[0].Check), ""))
	}
	if v.notEnough() {
		st.Now = append(st.Now, item("not_enough_read", "no control-plane voter answered and the nodes read hold fewer than half the newest table's disks", ""))
	}
	if v.ctl == nil && v.src.From != "none" {
		st.Now = append(st.Now, item("no_control_plane_read", fmt.Sprintf("no control-plane voter answered: the cluster map is %s's table %d, without sessions or groups", NodeName(v.src.Node), v.src.Epoch), ""))
	}
	for _, n := range st.Nodes {
		switch {
		case n.Mark == "down":
			st.Now = append(st.Now, item("member_down", NodeName(n.Node)+" is down in the cluster map", explainNode(n.Node)))
		case !n.Read && n.Mark != "":
			st.Now = append(st.Now, item("node_unreached", n.CantReach(), explainNode(n.Node)))
		case len(n.Unanswered) > 0:
			st.Now = append(st.Now, item("loops_unanswered", fmt.Sprintf("%s: loops %v did not answer in time", NodeName(n.Node), n.Unanswered), explainNode(n.Node)))
		}
	}
	for _, r := range v.in.Reads {
		if f := r.Facts; f != nil && f.Recorder.Error != "" {
			st.Now = append(st.Now, item("recorder_not_writing", fmt.Sprintf("%s: the flight recorder is not writing: %s, %d lines lost", NodeName(r.Node), f.Recorder.Error, f.Recorder.LinesLost), explainNode(r.Node)))
		}
	}
	var unsized []uint32
	for _, p := range st.Pools {
		if p.Full {
			st.Now = append(st.Now, item("pool_full", fmt.Sprintf("pool %d is full: its writes stop", p.Pool), ""))
		}
		if !p.Ready {
			if p.NotReadyUs < notReadyGrace {
				continue
			}
			waits := "its disks' fills"
			if len(p.Unsized) > 0 {
				var ds []string
				for _, d := range p.Unsized {
					ds = append(ds, strconv.FormatUint(uint64(d), 10))
				}
				waits = "disk " + ds[0] + "'s size"
				if len(ds) > 1 {
					waits = "the sizes of disks " + strings.Join(ds, ", ")
				}
			}
			st.Now = append(st.Now, item("pool_not_ready", fmt.Sprintf("pool %d: figures not ready, waiting on %s", p.Pool, waits), ""))
		}
		for _, d := range p.Unsized {
			if !slices.Contains(unsized, d) {
				unsized = append(unsized, d)
				st.Now = append(st.Now, item("disk_unsized", fmt.Sprintf("disk %d: size unknown, its node has not reported to this leader", d), explainDisk(d)))
			}
		}
	}
	for _, m := range st.Mounts {
		if m.State == "cut off" {
			st.Now = append(st.Now, item("mount_cut_off", fmt.Sprintf("%s on %s is cut off", mountName(m), NodeName(m.Node)), "rock-solid explain mount "+mountArg(m)))
		}
	}
	v.ruleItems(st)
	slices.SortStableFunc(st.Now, func(a, b Item) int { return cmp.Compare(b.State, a.State) })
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
		if n > 0 {
			at := v.in.At.Add(time.Duration(max(after-d.DownAgeUs, 0)) * time.Microsecond)
			st.Coming = append(st.Coming, item("rebuild_pending", fmt.Sprintf("rebuild of %s on disk %d (%s) starts %s unless it returns", count(n, "PG"), d.Disk, NodeName(d.Node), Stamp(at)), explainDisk(d.Disk)))
		}
	}
}

func mountName(m MountStatus) string {
	switch {
	case m.Pod != "":
		return m.Pod + "'s mount of volume " + cmp.Or(m.Name, strconv.FormatUint(uint64(m.Volume), 10))
	case m.Volume != 0:
		return "the mount of volume " + cmp.Or(m.Name, strconv.FormatUint(uint64(m.Volume), 10))
	}
	return fmt.Sprintf("session %d", m.Session)
}

func mountArg(m MountStatus) string {
	if m.Pod != "" {
		return m.Pod
	}
	return strconv.FormatUint(uint64(m.Volume), 10)
}

func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

func (v *view) summary(st *Status) string {
	switch st.State {
	case Healthy:
		if len(st.PGs) == 0 {
			return "No pool yet, so no PG holds data; every group has all its voters."
		}
		return "Every PG has all its copies and every group all its voters."
	case NotEnoughRead:
		return "No control-plane voter answered and the nodes that did hold fewer than half the newest table's disks: this collector cannot tell a current cluster map from a stale one."
	case SafetyFailed:
		return "The auditor found a fact the protocol forbids: collect a support bundle before changing anything."
	}
	var b strings.Builder
	switch st.State {
	case Degraded:
		b.WriteString(pgSafety(st))
	case AtRisk:
		b.WriteString("One more failure can lose acknowledged writes.")
	case Unavailable:
		b.WriteString("Some data cannot be read or written.")
	}
	if len(st.Now) > 0 {
		b.WriteString(" " + st.Now[0].Text + ".")
		if st.State != Degraded && !strings.HasPrefix(st.Now[0].Explain, "rock-solid explain pg ") {
			b.WriteString(" PGs: " + pgSafety(st))
		}
	}
	if len(st.Coming) > 0 {
		b.WriteString(" Next: " + st.Coming[0].Text + ".")
	}
	return b.String()
}

// pgSafety is whether the PGs' data is safe, as far as this collector knows.
func pgSafety(st *Status) string {
	switch {
	case len(st.PGs) == 0:
		return "No pool yet, so no PG holds data."
	case slices.ContainsFunc(st.PGs, func(p PGStatus) bool { return p.Health >= AtRisk }):
		return "Some PG can lose acknowledged writes to one more failure, or cannot be read or written."
	case !slices.ContainsFunc(st.PGs, func(p PGStatus) bool { return p.Known }):
		return "Whether the data is safe is not known: no PG's copies are known."
	case slices.ContainsFunc(st.PGs, func(p PGStatus) bool { return !p.Known && p.Up < p.Replicas }):
		return "Whether the data is safe is not known: some PG with a member down in the cluster map has its copies unknown."
	}
	return "Data is safe: of the PGs known, every chunk has two clean copies or the one its pool keeps."
}
