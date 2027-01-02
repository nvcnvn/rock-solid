package ops

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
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
// (5.5 s) and a collided campaign (2 s), the budget of "Timing" in docs/design/metastore-raft.md,
// with each durable round a takeover waits for taking a few milliseconds.
const Failover = 7500 * time.Millisecond

// SlowRound is how long a control-plane voter's disk may take to make a round durable before a
// failover past its budget names it: a takeover waits for three rounds in turn, and three of 100 ms
// fit in the 0.4 s between Failover and the 7.9 s after which every client's writes pause.
const SlowRound = 100 * time.Millisecond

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
	// Unanswered are the nodes that should be up and do not answer this collector, none for saved answers.
	Unanswered []Unanswered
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
	Schema  string        `json:"schema" name:"no"`
	Cluster string        `json:"cluster" name:"yes"`
	At      string        `json:"at" name:"no"`
	State   State         `json:"state"`
	Name    string        `json:"state_name" name:"no"`
	Summary string        `json:"summary" name:"yes"`
	Action  string        `json:"action" name:"yes"`
	Map     MapSource     `json:"cluster_map"`
	Nodes   []NodeStatus  `json:"nodes"`
	Disks   []DiskStatus  `json:"disks"`
	PGs     []PGStatus    `json:"pgs"`
	Groups  []GroupStatus `json:"groups"`
	// GroupsUnlisted reports that no control plane was read, which alone lists the metadata groups, so Groups lacks them.
	GroupsUnlisted bool          `json:"groups_unlisted"`
	Mounts         []MountStatus `json:"mounts"`
	Now            []Item        `json:"now"`
	Coming         []Item        `json:"coming_up"`
	Violations     []Violation   `json:"violations"`
	Pools          []PoolState   `json:"pools"`
	// Stuck is each PG a pool's Stuck condition names, with why it copies nothing.
	Stuck    []StuckPG      `json:"stuck_pgs"`
	Sessions []SessionEntry `json:"sessions"`
	// Rule is the rule of the first item now, the one Action and the summary name.
	Rule     string     `json:"rule" name:"no"`
	Capacity []Capacity `json:"capacity"`
	// PoolIO is each pool's latency and throughput, from its disks.
	PoolIO []PoolIO `json:"pool_io"`
	// Volumes are the volumes mounted or, while Kubernetes was read (KubeRead), named by a persistent volume.
	Volumes  []VolumeStatus `json:"volumes"`
	KubeRead bool           `json:"kubernetes_read"`
	Rebuilds []Rebuild      `json:"rebuilds"`
	// Retired are the disks the record holds gone, each with the disk its drive now reports as.
	Retired []RetiredDisk `json:"retired_disks"`
	// Evictions are the sessions the control-plane leader evicts, as it gave them.
	Evictions []Eviction `json:"evictions"`
	// GroupsShort is how many groups have fewer voters up than placed, and GroupsNoSpare the groups
	// that lose their majority if one more node stops: none means metadata can lose one more node.
	GroupsShort   uint32   `json:"groups_short_a_voter"`
	GroupsNoSpare []string `json:"groups_losing_majority_if_one_more_node_stops" name:"no"`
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
	// CtlVoter is a control-plane voter's ask while it has no log, whether it is fenced, and why its format failed.
	CtlVoter CtlVoter `json:"ctl_voter"`
	// Hosts are the nodes it holds an address for, from its flags or the control plane, as it reported them, and Dials
	// where it dials each, none it knows only as a peer that dialed in.
	Hosts    []uint32 `json:"hosts"`
	Dials    []Host   `json:"dials"`
	Recorder Recorder `json:"recorder"`
	// ReportsTo is the control-plane voter's node it sends its heartbeats to, 0 for none; Map holds the memberships
	// it got and when it moves to the next voter.
	ReportsTo uint32 `json:"reports_to"`
	Map       Map    `json:"map"`
	// Session is the client session it holds, with its grants.
	Session Session `json:"session"`
	// Loops are its event loops and their buffer pools, and Links its connections to its peers
	// that broke or closed in the last hour.
	Loops []Loop `json:"loops"`
	Links []Link `json:"links"`
	// Dropped are the frames its loops dropped because they did not decode.
	Dropped []DroppedFrames `json:"dropped_frames,omitempty"`
	// Devices are its devices as it reports them.
	Devices []DeviceStatus `json:"devices"`
	// MapRead reports that a cluster map was read, so Mark "" means the map does not name the node;
	// Unreached is why this collector has no report of it (CantReach), "" once read.
	MapRead   bool   `json:"map_read"`
	Unreached string `json:"cant_reach" name:"yes"`
	saved     bool
}

// DiskStatus is a disk: its node, the cluster map's mark, its down age, and the leader's last heartbeat
// age, NotHeard when the leader has had none since it took over.
type DiskStatus struct {
	Disk       uint32    `json:"disk"`
	Node       uint32    `json:"node"`
	Path       string    `json:"path" name:"yes"`
	Mark       string    `json:"mark" name:"no"`
	DownAgeUs  core.Tick `json:"down_age_us"`
	HeardAgeUs core.Tick `json:"heard_age_us"`
	NotHeard   bool      `json:"not_heard_by_leader,omitempty"`
	Flaps      uint32    `json:"flaps"`
	Drain      bool      `json:"drain"`
	// ClassDrain is why the disk drains with no operator's drain: its class is not that of a pool
	// whose members the committed table has on it, so placement moves them off.
	ClassDrain string `json:"class_drain" name:"no"`
	// Cause is why the leader holds a down disk down, "failed" (a stall found failed, a failed log or fail-slow), "stalled" (a stall not yet found failed), "full" (its log is full) or "silent"
	// (no heartbeat or probe answer), "" while
	// no leader that holds the disk down was read. Damped, Normal, NormalAgeUs, Needed and Refilled are what the disk's rejoin waits on, and SlowKept and Doubted, as LeaderDisk says.
	Cause       string    `json:"cause" name:"no"`
	Damped      bool      `json:"damped"`
	Normal      bool      `json:"normal"`
	NormalAgeUs core.Tick `json:"normal_age_us"`
	Needed      bool      `json:"needed_by_pg"`
	Refilled    bool      `json:"refilled_elsewhere"`
	SlowKept    bool      `json:"slow_kept"`
	Doubted     bool      `json:"silence_doubted,omitempty"`
	Flicker     Flicker   `json:"flicker"`
	// StallAgeUs and StallIOUs are the age of the disk's last stall and of its oldest I/O then, as LeaderDisk says.
	StallAgeUs core.Tick `json:"stall_age_us,omitempty"`
	StallIOUs  core.Tick `json:"stall_io_us,omitempty"`
	// Maintenance and Hold are an operator's mark and hold the disk record holds, each with its time left.
	Maintenance       bool      `json:"maintenance"`
	MaintenanceLeftUs core.Tick `json:"maintenance_left_us"`
	Hold              bool      `json:"hold"`
	HoldLeftUs        core.Tick `json:"hold_left_us"`
	// Failing is why the disk is failing, "" while it is not; Error why its store stopped, Floor
	// what holds its replay floor, Space its log's room, Blocks, Room and Fill its size, room and
	// live blocks, and LogFill what filled its log, from its node.
	Failing string `json:"failing" name:"no"`
	Error   string `json:"error" name:"no"`
	// Store is its store's phase, as Disk has it.
	Store   string      `json:"store_phase,omitempty" name:"no"`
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
	// Admission is its store's write admission, as Disk has it.
	Admission Admission `json:"admission,omitzero"`
	// Unreported is set while no read report of its node names it, so its fill, errors and SMART are not known.
	Unreported bool `json:"not_reported_by_its_node"`
	// OverTemperature is the drive's own warning that it is outside its temperature thresholds,
	// critical warning bit 1 of its SMART log.
	OverTemperature bool `json:"over_temperature"`
	// AckP99Us is the slowest 99th-percentile acknowledgment time a PG primary reports of it, 0 while none does.
	AckP99Us core.Tick `json:"member_ack_p99_us"`
	// IndexRuns, IndexRunLimit, IndexOverUs, OldestJobUs, ReadPerSec and WrittenPerSec are its
	// index's runs and merges, its oldest job out and its reads and writes, as Disk has them.
	IndexRuns     uint32    `json:"index_runs"`
	IndexRunLimit uint32    `json:"index_run_limit"`
	IndexOverUs   core.Tick `json:"index_over_limit_age_us"`
	OldestJobUs   core.Tick `json:"oldest_job_age_us"`
	ReadPerSec    uint64    `json:"read_bytes_per_s"`
	WrittenPerSec uint64    `json:"written_bytes_per_s"`
	// State is the disk's verdict, the worst of its Concerns, each why it is not healthy.
	State     State    `json:"state"`
	StateName string   `json:"state_name" name:"no"`
	Concerns  []string `json:"concerns" name:"no"`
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
	// PeerWaits, PeerAsked, PeerPersist, PeerGivenUp, PeerLost and PeerHeld are the wait of its primary not yet active, as Member has them.
	PeerWaits   []uint32 `json:"peering_waits"`
	PeerAsked   uint32   `json:"peering_asked"`
	PeerPersist bool     `json:"peering_persist"`
	PeerGivenUp bool     `json:"peering_given_up"`
	PeerLost    []uint32 `json:"peering_lost,omitempty"`
	PeerHeld    []uint32 `json:"peering_held,omitempty"`
	Writes      PGWrites `json:"writes,omitzero"`
	// UnfoundKept is its primary's UnfoundKept: the last decision's unfound chunks, still while the PG peers again.
	UnfoundKept []Listed `json:"unfound_kept,omitempty"`
}

// PGMember is a PG's member: its disk and node, its mark, whether it leaves or lacks copies, whether
// its disk's store rebuilds its index, serving nothing, and, from its primary's report, how many
// chunk copies it lacks.
type PGMember struct {
	Disk       uint32 `json:"disk"`
	Node       uint32 `json:"node"`
	Mark       string `json:"mark" name:"no"`
	Leaving    bool   `json:"leaving"`
	Short      bool   `json:"short"`
	Rebuilding bool   `json:"rebuilding_index,omitempty"`
	// Unreported is set on an up member whose node was read without its disk, so it counts as no clean copy.
	Unreported bool   `json:"not_reported_by_its_node,omitempty"`
	Lacking    uint32 `json:"lacking,omitempty"`
	// Unreached is set on a down member whose reply the active primary's decision did not count, and
	// Gone on one that refused a recovery read at the primary's table, formatted again; both only from the primary.
	Unreached bool `json:"unreached_at_peering"`
	Gone      bool `json:"answers_missing"`
	// Reads is the recovery reads the primary has out to it and ReadAgeUs the oldest's age, from the primary.
	Reads     uint32    `json:"recovery_reads,omitempty"`
	ReadAgeUs core.Tick `json:"oldest_recovery_read_age_us,omitempty"`
}

// view is the cluster map a status is computed from, beside the reads.
type view struct {
	in     *Input
	read   []*Facts
	ctl    *Ctl
	table  *Table
	leader *Leader
	src    MapSource
	// draws maps a CSI mount daemon's node ID to the indexes of the Kubernetes node and persistent
	// volume whose draw it is, built on first use.
	draws map[uint32][2]int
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

// tooOld is why n, unread, stops at each start: the release it last reported is below the format level; "" when it is not.
func (v *view) tooOld(st *Status, n NodeStatus) string {
	r := v.leaderRelease(n.Node)
	if n.Read || r == 0 || r >= st.Format {
		return ""
	}
	return fmt.Sprintf("; its last report ran release %d, below the cluster's format level %d, so it stops at its first answer until it runs release %d or later", r, st.Format, st.Format)
}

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
	for i := range st.Nodes {
		if n := &st.Nodes[i]; !n.Read {
			n.Unreached = n.CantReach()
		}
	}
	st.Disks, st.Retired = v.disks(), v.retired()
	st.PGs = v.pgs()
	st.Groups, st.GroupsUnlisted = v.groups(), v.ctl == nil
	if v.leader != nil {
		st.Pools = v.leader.Pools
	}
	for i := range st.Disks {
		st.diskVerdict(&st.Disks[i])
	}
	st.GroupsShort, st.GroupsNoSpare = metaVerdict(st.Groups)
	st.Mounts = v.mounts(st.Nodes)
	st.UpgradeInProgress = in.Upgrading
	if v.ctl != nil {
		st.Sessions, st.Format = v.ctl.Sessions.Sessions, v.ctl.Format
		st.UpgradeInProgress = st.UpgradeInProgress || st.Format != 0 && slices.ContainsFunc(st.Nodes, func(n NodeStatus) bool { return n.Release > st.Format })
	}
	st.Stuck = v.stuck(st)
	v.items(st)
	st.Capacity = capacities(st.Pools)
	st.PoolIO = st.poolIO()
	st.Volumes, st.KubeRead = volumes(st, in.Kube), in.Kube != nil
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
			n.Map = f.Map
			n.Loops, n.Links, n.Dropped, n.AnswerAgeUs = f.Loops, f.Links, f.Dropped, f.AgeUs
			if f.Formatting != nil {
				n.Formatting = *f.Formatting
			}
			if f.CtlVoter != nil {
				n.CtlVoter = *f.CtlVoter
			}
			for _, k := range f.Disks {
				n.Devices = append(n.Devices, DeviceStatus{Path: k.Path, Device: k.Device, Disk: k.Disk, State: k.State, Error: k.Error, HeldData: k.HeldData, HeldUs: k.HeldUs, StartUs: k.StartUs, StartIdleUs: k.StartIdleUs})
			}
			for _, h := range f.Node.Hosts {
				if !slices.Contains(n.Hosts, h.Node) {
					n.Hosts = append(n.Hosts, h.Node)
				}
				if h.Node != f.Node.ID && loopPort(h.Addr) != "" {
					n.Dials = append(n.Dials, h)
				}
			}
		}
	}
	for _, f := range v.read {
		for _, h := range f.Node.Hosts {
			if h.Node >= core.FirstClientNode {
				continue
			}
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
			host := v.host(*n)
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
// down, "" for a node with no disk in it, unless its control-plane voter is in maintenance.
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
	case up == 0 && down == 0 && v.leader != nil && slices.ContainsFunc(v.leader.VoterMarks, func(m VoterMark) bool { return m.Node == node }):
		return "maintenance"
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

// inMaint reports that the disk record holds a disk of node in maintenance, the operator's mark
// the table's member marks follow, so a disk's verdict and the maintenance rule read one fact.
func (v *view) inMaint(node uint32) bool {
	return slices.ContainsFunc(v.ctl.Disks, func(d RecordedDisk) bool { return d.Node == node && !d.Gone && d.Maintenance })
}

func (v *view) disks() []DiskStatus {
	if v.ctl == nil {
		return nil
	}
	var ds []DiskStatus
	why := v.classDrains()
	for _, d := range v.ctl.Disks {
		if d.Gone {
			continue
		}
		s := DiskStatus{Disk: d.Disk, Node: d.Node, Mark: "up", DownAgeUs: d.DownAgeUs, Drain: d.Drain,
			Maintenance: d.Maintenance, MaintenanceLeftUs: d.MaintenanceLeftUs, Hold: d.Hold, HoldLeftUs: d.HoldLeftUs}
		if !d.Up {
			s.Mark = "down"
		}
		if int(d.Disk) < len(why) {
			s.ClassDrain = why[d.Disk]
		}
		var ld *LeaderDisk
		if v.leader != nil {
			for i, l := range v.leader.Disks {
				if l.Disk == d.Disk {
					ld = &v.leader.Disks[i]
					s.Doubted = l.Doubted
					s.HeardAgeUs, s.NotHeard, s.Flaps, s.SlowKept, s.StallAgeUs, s.StallIOUs, s.Flicker = l.HeardAgeUs, l.NotHeard, l.Flaps, l.SlowKept, l.StallAgeUs, l.StallIOUs, l.Flicker
					if l.Mark == "down" {
						s.DownAgeUs = l.DownAgeUs
						s.Cause, s.Damped, s.Normal, s.NormalAgeUs, s.Needed, s.Refilled = l.Cause, l.Damped, l.Normal, l.NormalAgeUs, l.Needed, l.Refilled
					}
				}
			}
		}
		s.Unreported = true
		if f := v.facts(d.Node); f != nil {
			for _, k := range f.Disks {
				if k.Disk == d.Disk {
					s.Unreported = false
					s.Path, s.Health, s.Error, s.Store, s.Floor, s.Space = k.Path, k.Health, k.Error, k.Store, k.Floor, k.Space
					s.Blocks, s.Room, s.Fill, s.LogFill, s.Segments, s.Writes = k.Blocks, k.Room, k.Fill, k.LogFill, k.Segments, k.Writes
					s.IndexRuns, s.IndexRunLimit, s.IndexOverUs, s.OldestJobUs = k.IndexRuns, k.IndexRunLimit, k.IndexOverUs, k.OldestJobUs
					s.ReadPerSec, s.WrittenPerSec, s.Admission = k.ReadPerSec, k.WrittenPerSec, k.Admission
				}
			}
		}
		for _, f := range v.read {
			for _, k := range f.Disks {
				for _, l := range k.MemberAckUs {
					if l.Disk == d.Disk {
						s.AckP99Us = max(s.AckP99Us, l.Us)
					}
				}
			}
		}
		s.Failing, s.OverTemperature = Failing(&s.Health, ld), s.Health.CriticalWarning&temperatureWarning != 0
		if s.Failing == markedSlow && v.allSlow(d.Node) {
			s.Failing += linkSuspect
		}
		if s.Error != "" {
			s.Failing = "its store stopped: " + s.Error
		}
		ds = append(ds, s)
	}
	return ds
}

// classDrains is, indexed by disk ID, why each disk drains for the first pool of another class it
// holds a member of, in one pass over each classed pool's table.
func (v *view) classDrains() []string {
	n := 0
	for _, d := range v.ctl.Disks {
		n = max(n, int(d.Disk)+1)
	}
	class, why, other := make([]string, n), make([]string, n), make([]bool, n)
	for _, d := range v.ctl.Disks {
		class[d.Disk] = d.Class
	}
	for _, p := range v.ctl.Pools {
		if p.DiskClass == "" {
			continue
		}
		for i := range other {
			other[i] = class[i] != p.DiskClass
		}
		for _, t := range v.table.Pools {
			if t.Pool != p.Pool {
				continue
			}
			for _, e := range t.PGs {
				for _, m := range e.Members {
					if int(m.Disk) < n && other[m.Disk] && why[m.Disk] == "" {
						why[m.Disk] = fmt.Sprintf("its class %q is not pool %d's %q", class[m.Disk], p.Pool, p.DiskClass)
					}
				}
			}
		}
	}
	return why
}

// report is what the PG's primary says of it, else what its last heartbeat told the leader. A
// first up member whose node answered whole and lists itself primary of no such interval does not
// lead it, as a node restarted under its up mark does not until its new run takes the PG again:
// the leader's report is then the old run's, and the PG reads as peering, from "unled".
func (v *view) report(pool, pg uint32, e *PG) (rep LeadPG, from string) {
	interval := e.Interval
	if m := v.primary(pool, pg, interval); m != nil {
		return LeadPG{Pool: pool, PG: pg, Interval: interval, Active: m.Active, Unfound: m.Unfound, Lacking: m.Lacking, Short: m.Short}, "primary"
	}
	if i := slices.IndexFunc(e.Members, func(m TableMember) bool { return m.Mark == "up" }); i >= 0 && v.answeredWhole(v.diskNode(e.Members[i].Disk)) {
		return LeadPG{Pool: pool, PG: pg, Interval: interval}, "unled"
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

// readWithout reports whether disk's node was read and its answer does not name disk: its store
// is not running or its loop did not answer, so its copy serves nothing whatever the primary last
// counted, while a leader that just took over waits out its grace before it marks the disk down.
func (v *view) readWithout(disk uint32) bool {
	f := v.facts(v.diskNode(disk))
	return f != nil && !slices.ContainsFunc(f.Disks, func(d Disk) bool { return d.Disk == disk })
}

// answeredWhole reports whether node answered with every loop's part.
func (v *view) answeredWhole(node uint32) bool {
	return node != 0 && slices.ContainsFunc(v.read, func(f *Facts) bool { return f.Node.ID == node && len(f.Unanswered) == 0 })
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
			rep, from := v.report(p.Pool, uint32(i), &e)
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
			case e.Recovered:
				s.State = "recovered"
			default:
				s.State, s.Recovering = "active", rep.Lacking > 0
			}
			prim := v.primary(p.Pool, uint32(i), e.Interval)
			if prim != nil {
				if !prim.Active {
					s.PeerWaits, s.PeerAsked, s.PeerPersist, s.PeerGivenUp, s.PeerLost, s.PeerHeld = prim.PeerWaits, prim.PeerAsked, prim.PeerPersist, prim.PeerGivenUp, prim.PeerLost, prim.PeerHeld
				}
				s.UnfoundKept = prim.UnfoundKept
			}
			for k, m := range e.Members {
				pm := PGMember{Disk: m.Disk, Node: v.diskNode(m.Disk), Mark: m.Mark, Leaving: m.Leaving, Short: s.Known && rep.Short&(1<<k) != 0, Rebuilding: v.rebuilding(m.Disk)}
				if prim != nil && k < len(prim.Lacks) {
					pm.Lacking = prim.Lacks[k]
				}
				if prim != nil {
					if j := slices.IndexFunc(prim.RecoveryReads, func(r SourceReads) bool { return r.Disk == m.Disk }); j >= 0 {
						pm.Reads, pm.ReadAgeUs = prim.RecoveryReads[j].Reads, prim.RecoveryReads[j].OldestAgeUs
					}
				}
				if prim != nil && prim.Active && m.Mark == "down" {
					pm.Unreached, pm.Gone = prim.DownReplied&(1<<k) == 0, prim.FullGone&(1<<k) != 0
				}
				if m.Mark == "up" {
					s.Up++
					if pm.Unreported = v.readWithout(m.Disk); !pm.Short && !pm.Rebuilding && !pm.Unreported {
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

// NodeName is how the screens name a node.
func NodeName(id uint32) string { return fmt.Sprintf("node-%d", id) }
