package ops

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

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
// violations the auditor found; Saved marks reads that are saved answers, with no port probed.
type Input struct {
	Cluster string
	At      time.Time
	Reads   []Read
	Kube    *Kube
	// KubeErr is why Kube is nil.
	KubeErr     string
	NoLeaderFor time.Duration
	// Leaderless is how long this collector has read each metadata group with no leader and a
	// majority of its voters up.
	Leaderless []Leaderless
	Violations []Violation
	// Upgrading reports a walk of rock-solid upgrade unfinished on the collector's host.
	Upgrading bool
	Saved     bool
}

// Leaderless is a metadata group this collector has read with no leader for For.
type Leaderless struct {
	Group uint64
	For   time.Duration
}

// leaderless is how long this collector has read group without a leader, 0 for not before.
func (in *Input) leaderless(group uint64) time.Duration {
	if i := slices.IndexFunc(in.Leaderless, func(l Leaderless) bool { return l.Group == group }); i >= 0 {
		return in.Leaderless[i].For
	}
	return 0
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
	// Retired are the disks the record holds gone, each with the disk its drive now reports as.
	Retired []RetiredDisk `json:"retired_disks"`
	// Evictions are the sessions the control-plane leader evicts, as it gave them.
	Evictions []Eviction `json:"evictions"`
	// Format is the committed format level; UpgradeInProgress reports an upgrade walk unfinished on
	// this host or a node read on a release above the level, which finalize has yet to raise.
	Format            uint32 `json:"format_level"`
	UpgradeInProgress bool   `json:"upgrade_in_progress"`
}

// MapSource is where the cluster map came from: the leading voter, the voter with the highest
// applied index, the newest table a node holds, or none.
type MapSource struct {
	From    string `json:"from" name:"no"`
	Node    uint32 `json:"node"`
	Applied uint64 `json:"applied"`
	Epoch   uint64 `json:"table_epoch"`
}

// NodeStatus is a node: whether this collector read it, the cluster map's mark of it, its
// Kubernetes node's readiness and, unread, which of its ports accepted a connection.
type NodeStatus struct {
	Node    uint32   `json:"node"`
	Addr    string   `json:"addr" name:"yes"`
	Name    string   `json:"name" name:"yes"`
	Release uint32   `json:"release"`
	Build   string   `json:"build" name:"no"`
	Roles   []string `json:"roles" name:"no"`
	Read    bool     `json:"read"`
	Mark    string   `json:"mark" name:"no"`
	Kube    string   `json:"kubernetes" name:"no"`
	// OutOfService reports that the node's out-of-service fact committed: the leader refuses its session starts.
	OutOfService bool     `json:"out_of_service"`
	LoopPort     bool     `json:"loop_port"`
	AdminPort    bool     `json:"admin_port"`
	Error        string   `json:"error" name:"yes"`
	Unanswered   []uint32 `json:"unanswered_loops"`
	// AnswerAgeUs is how long before it was served its answer was built.
	AnswerAgeUs core.Tick `json:"answer_age_us"`
	// Answered reports that the node answered, but not with a report this collector reads: Error says why.
	Answered bool `json:"answered"`
	// Formatting is its disk file's format while it runs, before the node serves; Of is 0 otherwise.
	Formatting Formatting `json:"formatting"`
	// CtlVoter is a control-plane voter's ask while it has no log, and whether it is fenced.
	CtlVoter CtlVoter `json:"ctl_voter"`
	// Hosts are the nodes whose addresses its -peers and -ctl give, as it reported them.
	Hosts    []uint32 `json:"hosts"`
	Recorder Recorder `json:"recorder"`
	// ReportsTo is the control-plane voter's node it sends its heartbeats to, 0 for none.
	ReportsTo uint32 `json:"reports_to"`
	// Session is the client session it holds, with its grants.
	Session Session `json:"session"`
	// Loops are its event loops and their buffer pools, and Links its connections to its peers
	// that broke or closed in the last hour.
	Loops []Loop `json:"loops"`
	Links []Link `json:"links"`
	// Devices are its devices as it reports them.
	Devices []DeviceStatus `json:"devices"`
	// MapRead reports that a cluster map was read, so Mark "" means the map does not name the node;
	// Unreached is why this collector has no report of it (CantReach), "" once read.
	MapRead   bool   `json:"map_read"`
	Unreached string `json:"cant_reach" name:"yes"`
	saved     bool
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
	// Cause is why the leader holds a down disk down, "failed" (a stall, a failed log or fail-slow), "full" (its log is full), "silent"
	// (no heartbeat or probe answer) or "inherited" (down before this leader took over, held as failed), "" while
	// no leader that holds the disk down was read. Damped, Normal, NormalAgeUs, Needed and Refilled are what the disk's rejoin waits on, and SlowKept, as LeaderDisk says.
	Cause       string    `json:"cause" name:"no"`
	Damped      bool      `json:"damped"`
	Normal      bool      `json:"normal"`
	NormalAgeUs core.Tick `json:"normal_age_us"`
	Needed      bool      `json:"needed_by_pg"`
	Refilled    bool      `json:"refilled_elsewhere"`
	SlowKept    bool      `json:"slow_kept"`
	// Maintenance and Hold are an operator's mark and hold the disk record holds, each with its time left.
	Maintenance       bool      `json:"maintenance"`
	MaintenanceLeftUs core.Tick `json:"maintenance_left_us"`
	Hold              bool      `json:"hold"`
	HoldLeftUs        core.Tick `json:"hold_left_us"`
	// Failing is why the disk is failing, "" while it is not; Error why its store stopped, Floor
	// what holds its replay floor, Space its log's room, Blocks, Room and Fill its size, room and
	// live blocks, and LogFill what filled its log, from its node.
	Failing string      `json:"failing" name:"no"`
	Error   string      `json:"error" name:"no"`
	Health  DiskHealth  `json:"health"`
	Floor   ReplayFloor `json:"replay_floor"`
	Space   LogSpace    `json:"log_space"`
	Blocks  uint64      `json:"blocks"`
	Room    uint64      `json:"room_blocks"`
	Fill    uint64      `json:"fill_blocks"`
	LogFill LogFill     `json:"log_fill"`
	// Segments and Writes are its log's segments and writes, as Disk has them.
	Segments Segments  `json:"segments"`
	Writes   LogWrites `json:"log_writes"`
}

// PGStatus is a PG: its members, its clean copies of its worst chunk against replicas, and where
// that count came from (its primary, the leader's last heartbeat from it, or none: unknown).
type PGStatus struct {
	Pool       uint32 `json:"pool"`
	PG         uint32 `json:"pg"`
	Interval   uint32 `json:"interval"`
	Replicas   uint32 `json:"replicas"`
	MinLive    uint32 `json:"min_live"`
	Up         uint32 `json:"up"`
	Clean      uint32 `json:"clean"`
	Known      bool   `json:"known"`
	From       string `json:"from" name:"no"`
	State      string `json:"state" name:"no"`
	Unfound    uint32 `json:"unfound"`
	Recovering bool   `json:"recovering"`
	// Lacking is the chunk copies its members lack, as its primary or the leader last reported.
	Lacking uint32     `json:"lacking"`
	Health  State      `json:"health"`
	Members []PGMember `json:"members"`
	// PeerWaits, PeerAsked and PeerPersist are its peering primary's wait, as Member has them.
	PeerWaits   []uint32 `json:"peering_waits"`
	PeerAsked   uint32   `json:"peering_asked"`
	PeerPersist bool     `json:"peering_persist"`
	Writes      PGWrites `json:"writes,omitzero"`
}

// PGMember is a PG's member: its disk and node, its mark, and whether it leaves or lacks copies.
type PGMember struct {
	Disk    uint32 `json:"disk"`
	Node    uint32 `json:"node"`
	Mark    string `json:"mark" name:"no"`
	Leaving bool   `json:"leaving"`
	Short   bool   `json:"short"`
	// Unreached is set on a down member whose reply the active primary's decision did not count, and
	// Gone on one that refused a recovery read at the primary's table, formatted again; both only from the primary.
	Unreached bool `json:"unreached_at_peering"`
	Gone      bool `json:"answers_missing"`
}

// GroupStatus is a metadata group, or the control-plane group: its voters, how many are up and
// halted, the leader its replicas support, 0 for none, and each replica of a metadata group read.
type GroupStatus struct {
	Group    uint64         `json:"group"`
	Control  bool           `json:"control_plane"`
	Voters   []Voter        `json:"voters"`
	Replicas []GroupReplica `json:"replicas"`
	Up       uint32         `json:"up"`
	Halted   uint32         `json:"halted"`
	Leader   uint64         `json:"leader"`
	Health   State          `json:"health"`
	Text     string         `json:"text" name:"yes"`
	// Purge is the state of the group's purger on its leader's node, "" for the control-plane group and for a group
	// whose leader this collector did not read.
	Purge string `json:"purge" name:"no"`
	// Spare reports that the group keeps a majority of its voters up after one more of them stops.
	Spare bool `json:"keeps_majority_losing_one_more"`
	// VoterChanges are the control-plane group's voter replacements and deletions, none for a metadata group.
	VoterChanges []VoterChange `json:"voter_changes"`
	// AuditLog is the control-plane group's newest audit entries, as its committed state holds them.
	AuditLog []AuditRecord `json:"audit_log"`
	// purgeBad is whether Purge says the purger is missing or stalled, and lost whether the group
	// lost its majority for good.
	purgeBad, lost bool
	// seats are the voters of each half of its configuration, one half unless joint, as a stop counts them.
	seats [][]seat
	// leaderless is whether a metadata group's voters read name no leader while a majority is up,
	// and electing whether that alone keeps it from Healthy, within a failover's budget.
	leaderless, electing bool
}

// VoterChange is a control-plane voter's replacement or deletion: its node, whether it is done, and
// what it waits on.
type VoterChange struct {
	Node uint32 `json:"node"`
	Done bool   `json:"done"`
	Text string `json:"text" name:"yes"`
}

// Leaderless reports whether a metadata group's voters read name no leader while a majority of
// them is up: a collector reads it again after a failover to tell an election from a group that
// never elects.
func (g GroupStatus) Leaderless() bool { return g.leaderless }

// GroupReplica is a replica of a metadata group as its node reported it: its term, commit index and
// the leader it supports, 0 for none; and, as the group's leader read reports it, its Progress:
// "leader", "up to date", "catching up" by Behind entries, or "unknown".
type GroupReplica struct {
	ID       uint64   `json:"id"`
	Node     uint32   `json:"node"`
	Term     uint64   `json:"term"`
	Commit   uint64   `json:"commit"`
	Leader   uint64   `json:"leader"`
	Voters   []uint64 `json:"voters,omitempty"`
	Progress string   `json:"progress" name:"no"`
	Behind   uint64   `json:"entries_behind"`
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
// leaderRelease is the release of node's last report to the leader read, 0 for none.
func (v *view) leaderRelease(node uint32) uint32 {
	if v.leader == nil {
		return 0
	}
	if i := slices.IndexFunc(v.leader.Nodes, func(n LeaderNode) bool { return n.Node == node }); i >= 0 {
		return v.leader.Nodes[i].Release
	}
	return 0
}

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
	for i := range st.Nodes {
		if n := &st.Nodes[i]; !n.Read {
			n.Unreached = n.CantReach()
		}
	}
	st.Disks, st.Retired = v.disks(), v.retired()
	st.PGs = v.pgs()
	st.Groups = v.groups()
	st.Mounts = v.mounts()
	st.UpgradeInProgress = in.Upgrading
	if v.ctl != nil {
		st.Sessions, st.Format = v.ctl.Sessions.Sessions, v.ctl.Format
		st.UpgradeInProgress = st.UpgradeInProgress || st.Format != 0 && slices.ContainsFunc(st.Nodes, func(n NodeStatus) bool { return n.Release > st.Format })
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
			ns = append(ns, NodeStatus{Addr: r.Addr, Kube: "unknown", LoopPort: r.LoopPort, AdminPort: r.AdminPort, Answered: r.Answered, Error: r.Err})
			continue
		}
		n := add(r.Node)
		n.Addr, n.Read, n.LoopPort, n.AdminPort, n.Error = r.Addr, r.Facts != nil, r.LoopPort, r.AdminPort, r.Err
		n.Answered = r.Answered
		if f := r.Facts; f != nil {
			n.Release, n.Build, n.Roles, n.Unanswered, n.Recorder, n.ReportsTo, n.Session = f.Node.Release, f.Node.Build, f.Node.Roles, f.Unanswered, f.Recorder, f.Map.ReportsTo, f.Session
			n.Loops, n.Links, n.AnswerAgeUs = f.Loops, f.Links, f.AgeUs
			if f.Formatting != nil {
				n.Formatting = *f.Formatting
			}
			if f.CtlVoter != nil {
				n.CtlVoter = *f.CtlVoter
			}
			for _, k := range f.Disks {
				n.Devices = append(n.Devices, DeviceStatus{Path: k.Path, Device: k.Device, Disk: k.Disk, State: k.State, Error: k.Error, HeldData: k.HeldData})
			}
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
		n.Mark, n.MapRead = v.nodeMark(n.Node), v.ctl != nil
		n.saved = v.in.Saved
		n.OutOfService = v.ctl != nil && slices.Contains(v.ctl.OutOfService, n.Node)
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
		s := DiskStatus{Disk: d.Disk, Node: d.Node, Mark: "up", DownAgeUs: d.DownAgeUs, Drain: d.Drain,
			Maintenance: d.Maintenance, MaintenanceLeftUs: d.MaintenanceLeftUs, Hold: d.Hold, HoldLeftUs: d.HoldLeftUs}
		if !d.Up {
			s.Mark = "down"
		}
		var ld *LeaderDisk
		if v.leader != nil {
			for i, l := range v.leader.Disks {
				if l.Disk == d.Disk {
					ld = &v.leader.Disks[i]
					s.HeardAgeUs, s.Flaps, s.SlowKept = l.HeardAgeUs, l.Flaps, l.SlowKept
					if l.Mark == "down" {
						s.DownAgeUs = l.DownAgeUs
						s.Cause, s.Damped, s.Normal, s.NormalAgeUs, s.Needed, s.Refilled = l.Cause, l.Damped, l.Normal, l.NormalAgeUs, l.Needed, l.Refilled
					}
				}
			}
		}
		if f := v.facts(d.Node); f != nil {
			for _, k := range f.Disks {
				if k.Disk == d.Disk {
					s.Path, s.Health, s.Error, s.Floor, s.Space = k.Path, k.Health, k.Error, k.Floor, k.Space
					s.Blocks, s.Room, s.Fill, s.LogFill, s.Segments, s.Writes = k.Blocks, k.Room, k.Fill, k.LogFill, k.Segments, k.Writes
				}
			}
		}
		s.Failing = Failing(&s.Health, ld)
		if s.Error != "" {
			s.Failing = "its store stopped: " + s.Error
		}
		ds = append(ds, s)
	}
	return ds
}

// report is what the PG's primary says of it, else what its last heartbeat told the leader.
func (v *view) report(pool, pg, interval uint32) (rep LeadPG, from string) {
	if m := v.primary(pool, pg, interval); m != nil {
		return LeadPG{Pool: pool, PG: pg, Interval: interval, Active: m.Active, Unfound: m.Unfound, Lacking: m.Lacking, Short: m.Short}, "primary"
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

// primary is PG pool.pg's primary in interval as its node reports it, nil when none read does.
func (v *view) primary(pool, pg, interval uint32) *Member {
	for _, f := range v.read {
		for i := range f.Members {
			if m := &f.Members[i]; m.Pool == pool && m.PG == pg && m.Role == "primary" && m.Interval == interval {
				return m
			}
		}
	}
	return nil
}

func (v *view) pgs() []PGStatus {
	var out []PGStatus
	for _, p := range v.table.Pools {
		for i, e := range p.PGs {
			s := PGStatus{Pool: p.Pool, PG: uint32(i), Interval: e.Interval, Replicas: uint32(p.Replicas), MinLive: uint32(p.MinLive)}
			rep, from := v.report(p.Pool, uint32(i), e.Interval)
			s.Writes = v.writes(p.Pool, uint32(i), e.Interval)
			s.From, s.Known, s.Unfound, s.Lacking = from, from != "" && rep.Active, rep.Unfound, rep.Lacking
			stopped := !s.Known && v.stopped(p.Pool, uint32(i))
			switch {
			case stopped:
				s.State = "stopped"
			case from == "":
				s.State = "unknown"
			case !rep.Active:
				s.State = "peering"
				if m := v.primary(p.Pool, uint32(i), e.Interval); m != nil {
					s.PeerWaits, s.PeerAsked, s.PeerPersist = m.PeerWaits, m.PeerAsked, m.PeerPersist
				}
			case e.Recovered:
				s.State = "recovered"
			default:
				s.State, s.Recovering = "active", rep.Lacking > 0
			}
			prim := v.primary(p.Pool, uint32(i), e.Interval)
			for k, m := range e.Members {
				pm := PGMember{Disk: m.Disk, Node: v.diskNode(m.Disk), Mark: m.Mark, Leaving: m.Leaving, Short: s.Known && rep.Short&(1<<k) != 0}
				if prim != nil && prim.Active && m.Mark == "down" {
					pm.Unreached, pm.Gone = prim.DownReplied&(1<<k) == 0, prim.FullGone&(1<<k) != 0
				}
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
	pgItem("pg_peering", peering, "peering"+st.logFull(peering))
	pgItem("pg_unknown", unknown, "unknown: neither their primary nor the leader was read")
	st.stuckWrites()
	for _, g := range st.Groups {
		id := "group_short"
		switch {
		case g.Health == Healthy:
			continue
		case g.lost:
			id = "group_lost"
		case (g.Control && g.Leader == 0 || g.leaderless) && g.Health > Degraded:
			id = "no_leader"
		case g.Health > Degraded:
			id = "group_no_majority"
		case g.Control && g.Leader == 0 && g.Up == 0:
			if v.src.From != "none" {
				// The item below names it, with the table the map comes from instead.
				continue
			}
			id = "no_control_plane_read"
		case g.Control && g.Leader == 0 || g.electing:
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
			text, target := NodeName(n.Node)+" is down in the cluster map", explainNode(n.Node)
			if i := slices.IndexFunc(st.Disks, func(d DiskStatus) bool { return d.Node == n.Node && d.Damped }); i >= 0 {
				if d := st.Disks[i]; d.Needed && !d.Refilled {
					text += fmt.Sprintf("; flap damping holds disk %d, which a PG cannot serve without and placement cannot refill, so it rejoins at the leader's next pass once its heartbeats are normal", d.Disk)
				} else {
					text += fmt.Sprintf("; flap damping holds disk %d down until its heartbeats have been normal for flap_window", d.Disk)
				}
				target = fmt.Sprintf("rock-solid explain disk %d", st.Disks[i].Disk)
			}
			st.Now = append(st.Now, item("member_down", text, target))
		case !n.Read && n.Node != 0:
			text := n.CantReach()
			if r := v.leaderRelease(n.Node); r != 0 && r < st.Format {
				text += fmt.Sprintf("; its last report ran release %d, below the cluster's format level %d, so it stops at its first answer until it runs release %d or later", r, st.Format, st.Format)
			}
			if n.Mark == "" {
				if mounts := countMounts(st.Mounts, n.Node); mounts > 0 {
					text += "; the session table lists " + count(mounts, "mount") + " on it"
				}
			}
			st.Now = append(st.Now, item("node_unreached", text, explainNode(n.Node)))
		case n.Formatting.Of != 0:
			f := n.Formatting
			st.Now = append(st.Now, item("disk_formatting", fmt.Sprintf("%s is formatting its disk file %s before it serves: %s of %s written", NodeName(n.Node), f.Path, mib(f.Bytes), mib(f.Of)), explainNode(n.Node)))
		case n.CtlVoter.Fenced:
			text := fmt.Sprintf("%s lost its control-plane log, which a voter holding one recorded: the lost log may have voted, so it never starts under its node ID", NodeName(n.Node))
			ctl, rule := slices.IndexFunc(st.Groups, func(g GroupStatus) bool { return g.Control }), "voter_fenced"
			switch {
			case v.ctl == nil || ctl < 0:
			case slices.Contains(v.ctl.VotersFenced, n.Node):
				if i := slices.IndexFunc(st.Groups[ctl].VoterChanges, func(c VoterChange) bool { return c.Node == n.Node }); i >= 0 {
					c := st.Groups[ctl].VoterChanges[i]
					text += "; the group committed its fence: " + c.Text
					if c.Done {
						rule = "voter_replaced"
					}
				}
			default:
				text += "; the group has not committed its fence yet, which the leader does from the recording voter's next report: until then replace-voter refuses it"
			}
			st.Now = append(st.Now, item(rule, text, explainNode(n.Node)))
		case n.CtlVoter.Asking:
			text := NodeName(n.Node) + " has no control-plane log and asks every voter before it makes one"
			if v := n.CtlVoter.Silent; len(v) > 0 {
				text += fmt.Sprintf("; nodes %v have not answered", v)
			}
			if v := n.CtlVoter.NoLog; len(v) > 0 {
				text += fmt.Sprintf("; nodes %v answered with no log while a voter holding one recorded them, so their lost logs may have voted: it waits until they start or are replaced", v)
			}
			rule := "voter_asking"
			if len(n.CtlVoter.NoLog) > 0 {
				rule = "voter_waits_replace"
			}
			st.Now = append(st.Now, item(rule, text, explainNode(n.Node)))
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
		switch m.State {
		case "cut off":
			st.Now = append(st.Now, item("mount_cut_off", fmt.Sprintf("%s on %s is cut off", mountName(m), NodeName(m.Node)), "rock-solid explain mount "+mountArg(m)))
		case "waiting for volume record":
			st.Now = append(st.Now, item("mount_waiting", fmt.Sprintf("%s on %s waits for its volume record: %s", mountName(m), NodeName(m.Node), m.Why), "rock-solid explain mount "+mountArg(m)))
		case "refusing changes":
			st.Now = append(st.Now, item("mount_refusing_changes", fmt.Sprintf("%s on %s refuses changes: %s", mountName(m), NodeName(m.Node), m.Why), "rock-solid explain mount "+mountArg(m)))
		case "attach failed":
			st.Now = append(st.Now, item("mount_attach_failed", fmt.Sprintf("%s on %s failed to attach: %s", mountName(m), NodeName(m.Node), m.Why), "rock-solid explain mount "+mountArg(m)))
		}
		if m.Locks != "" {
			st.Now = append(st.Now, item("mount_locks_local", fmt.Sprintf("%s on %s takes locks on its node only, until it is mounted again", mountName(m), NodeName(m.Node)), "rock-solid explain mount "+mountArg(m)))
		}
	}
	v.ruleItems(st)
	slices.SortStableFunc(st.Now, func(a, b Item) int { return cmp.Compare(b.State, a.State) })
	v.rebuildItems(st)
	if v.leader != nil {
		st.Evictions = v.leader.Evictions
		for _, e := range v.leader.Evictions {
			at := v.in.At.Add(us(e.FenceInUs))
			text := fmt.Sprintf("session %d on %s is being evicted: the leader renews it no more and fences it at %s at the earliest", e.Session, NodeName(e.Node), Stamp(at))
			if e.AskedBy != 0 {
				text += fmt.Sprintf("; %s asked at %s", NodeName(e.AskedBy), Stamp(v.in.At.Add(-us(e.AgeUs))))
			}
			st.Coming = append(st.Coming, item("session_evicting", text, explainNode(e.Node)))
		}
	}
}

func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	if y, ok := strings.CutSuffix(what, "y"); ok {
		return fmt.Sprintf("%d %sies", n, y)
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
