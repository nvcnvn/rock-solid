// Package ops is the operator's view of a cluster: the facts each node reports, their schema and decoders.
package ops

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// FactsV1 is the schema every v1 answer of GET /facts names; PGFactsV1 that of /facts/pg/<pool>.<pg>;
// InspectV1 that of what `rock-solid inspect` prints; BundleV1 that of a support bundle's manifest.
const (
	FactsV1   = "rock-solid.io/facts/v1"
	PGFactsV1 = "rock-solid.io/facts-pg/v1"
	InspectV1 = "rock-solid.io/inspect/v1"
	BundleV1  = "rock-solid.io/support-bundle/v1"
)

// Facts is what a node reports of itself; within v1 fields are only added, and a string's name tag drives redaction.
type Facts struct {
	Schema string `json:"schema" name:"no"`
	// AgeUs is how long before it was served the answer was built, absent for 0: a node serves
	// one built answer for up to a second.
	AgeUs    core.Tick `json:"answer_age_us,omitempty"`
	Node     Node      `json:"node"`
	Map      Map       `json:"cluster_map"`
	Disks    []Disk    `json:"disks"`
	Members  []Member  `json:"members"`
	Replicas []Replica `json:"replicas"`
	Session  Session   `json:"session,omitzero"`
	Mounts   []Mount   `json:"mounts"`
	// Table is the newest placement table the node's disks hold.
	Table Table `json:"table,omitzero"`
	// Ctl is a control-plane voter's committed ctl/ state, and Leader the soft state it holds while it leads.
	Ctl    *Ctl    `json:"ctl,omitempty"`
	Leader *Leader `json:"leader,omitempty"`
	// Formatting is set while a control-plane voter started with -format writes its disk file, before it serves.
	Formatting *Formatting `json:"formatting,omitempty"`
	// CtlVoter is a control-plane voter's state outside its replica.
	CtlVoter *CtlVoter `json:"ctl_voter,omitempty"`
	// Recorder is the flight recorder's state.
	Recorder Recorder `json:"recorder"`
	// Unanswered are the loops that did not answer within the node's wait: their disks, members
	// and replicas are missing from the answer, not absent from the node.
	Unanswered []uint32 `json:"unanswered_loops"`
	// Links are the node's connections to its peers that broke in the last hour.
	Links []Link `json:"links"`
	// Pairs are the lease pairs of the node's loops with their peers' loops.
	Pairs []Pair `json:"loop_pairs"`
	// Loops are the node's event loops and their buffer pools.
	Loops []Loop `json:"loops"`
	// Evicted are the newest evictions the node's MetaStore owners asked of the control plane.
	Evicted []EvictAsk `json:"evictions_asked"`
}

// Loop is one of the node's event loops and its buffer pool: its bytes, the bytes and buffers
// handed out, the longest free run one buffer can take, and the allocations it refused since the
// loop started, each a request it could not meet: a batch buffer a send fell back from, a held
// link's retry, a frame dropped or a write refused; and the oldest batch of records another loop
// handed its disk that waits for room in the pool to be copied in, its loop, the bytes it needs
// and how long it has waited, 0 for none; and the connections its driver closed for no_buffer
// while each link's closes came within the hour of each other, the newest's age and the pool run
// its frame waited for.
type Loop struct {
	Loop        uint32    `json:"loop"`
	PoolBytes   uint64    `json:"pool_bytes"`
	Used        uint64    `json:"pool_used_bytes"`
	Live        uint64    `json:"pool_live_buffers"`
	LargestFree uint64    `json:"pool_largest_free_bytes"`
	Refused     uint64    `json:"pool_refused"`
	WaitFrom    uint32    `json:"pool_wait_from_loop"`
	WaitBytes   uint64    `json:"pool_wait_bytes"`
	WaitUs      core.Tick `json:"pool_wait_us"`
	NoBuffer    uint32    `json:"no_buffer_closes"`
	NoBufferUs  core.Tick `json:"last_no_buffer_age_us"`
	NoBufferRun uint64    `json:"last_no_buffer_run_bytes"`
}

// AppendLoop appends to dst loop's facts, its pool p's use, when p reports one.
func AppendLoop(dst []Loop, loop uint32, p core.BufPool) []Loop {
	r, ok := p.(interface{ Use() core.PoolUse })
	if !ok {
		return dst
	}
	u := r.Use()
	return append(dst, Loop{Loop: loop, PoolBytes: uint64(u.Bytes), Used: uint64(u.Used), Live: uint64(u.Live), LargestFree: uint64(u.LargestFree), Refused: uint64(u.Refused)})
}

// Starved reports a loop whose driver closed a link for no_buffer twice, the last within age, for
// a frame its largest free run still cannot take: a run short for a moment only holds a link.
func (l *Loop) Starved(age core.Tick) bool {
	return l.NoBuffer >= 2 && l.NoBufferUs < age && l.LargestFree < l.NoBufferRun
}

// Full reports a pool past nine tenths used, at which a large frame or batch buffer may already
// find no run to fit in.
func (l *Loop) Full() bool { return l.PoolBytes > 0 && l.Used*10 > l.PoolBytes*9 }

// Text is the pool's use as status and explain print it.
func (l *Loop) Text() string {
	mib := func(b uint64) float64 { return float64(b) / (1 << 20) }
	t := fmt.Sprintf("buffer pool %.1f of %.1f MiB used in %d buffers, largest free run %d KiB, %d allocations refused since it started",
		mib(l.Used), mib(l.PoolBytes), l.Live, l.LargestFree>>10, l.Refused)
	if l.WaitUs > 0 {
		t += fmt.Sprintf("; loop %d's batch of %d KiB has waited %s for room", l.WaitFrom, l.WaitBytes>>10, us(l.WaitUs))
	}
	if l.NoBuffer > 0 {
		t += fmt.Sprintf("; its links closed %d times for want of a buffer, the last %s ago, for a frame of %d KiB", l.NoBuffer, us(l.NoBufferUs), l.NoBufferRun>>10)
	}
	return t
}

// Pair is one of the node's loops paired with a peer's loop: the lease the loop holds from the
// peer, its time left, support epoch, margin and rate bound in parts per million, whether the
// margin widened past lease_drift, the step checks that tripped on the peer and the shortest round
// trip of a grant; and the grant the loop gives the peer, its support epoch and time left.
type Pair struct {
	Loop         uint32    `json:"loop"`
	Peer         uint32    `json:"peer_node"`
	PeerLoop     uint32    `json:"peer_loop"`
	HeldLeft     core.Tick `json:"held_left_us"`
	HeldSupport  uint64    `json:"held_support"`
	Margin       uint64    `json:"margin_ppm"`
	Bound        uint64    `json:"rate_bound_ppm"`
	Widened      bool      `json:"widened"`
	Trips        uint64    `json:"step_check_trips"`
	RTT          core.Tick `json:"shortest_round_trip_us"`
	GivenLeft    core.Tick `json:"given_left_us"`
	GivenSupport uint64    `json:"given_support"`
}

// AppendPairs appends to dst loop's pairs with the peers its holder h asked or its grantor g
// granted, read at t.
func AppendPairs(dst []Pair, loop uint32, h *lease.Holder, g *lease.Grantor, t lease.Time) []Pair {
	at := func(p core.NodeID) *Pair {
		for i := range dst {
			if x := &dst[i]; x.Loop == loop && x.Peer == p.Node && x.PeerLoop == p.Loop {
				return x
			}
		}
		dst = append(dst, Pair{Loop: loop, Peer: p.Node, PeerLoop: p.Loop})
		return &dst[len(dst)-1]
	}
	if h != nil {
		h.EachHeld(t, func(x lease.Held) {
			p := at(x.Peer)
			p.HeldLeft, p.HeldSupport, p.Margin, p.Bound, p.Widened, p.Trips, p.RTT = x.Left, x.Support, x.Margin, x.Bound, x.Widened, x.Trips, x.RTT
		})
	}
	if g != nil {
		g.EachGiven(t, func(x lease.Given) {
			p := at(x.Peer)
			p.GivenLeft, p.GivenSupport = x.Left, x.Support
		})
	}
	return dst
}

// Link is the node's connection to a peer node: how many times it broke in the last hour and how
// long ago it last broke, and why and how long ago it last closed within the hour, "" for no close:
// an end or error of the socket (peer_closed, reset, timeout, error with its errno) or a limit of
// the node's own driver (no_buffer, too_big, queue_full, bad_frame, replaced); and while one of its
// loops' connections is held for a pool buffer, the longest such hold so far and the bytes the held
// connections keep waiting on the Go heap; and the connections its loops closed for no_buffer while
// those closes came within the hour of each other, and the newest one's age; and the sends its loops lost for want of a connection
// since the node started, the newest within the hour, its age and why: the last dial's errno
// name, the dialer's error such as "no address for 3:0", hello_not_queued when the connection took no
// hello, or dial_backoff while it waits to dial again.
type Link struct {
	Node           uint32    `json:"node"`
	LostHour       uint32    `json:"lost_last_hour"`
	LastBreakAgeUs core.Tick `json:"last_break_age_us"`
	LastClose      string    `json:"last_close" name:"no"`
	LastCloseAgeUs core.Tick `json:"last_close_age_us"`
	HeldUs         core.Tick `json:"held_us"`
	HeldBytes      uint64    `json:"held_bytes"`
	NoBuffer       uint32    `json:"no_buffer_closes"`
	NoBufferAgeUs  core.Tick `json:"last_no_buffer_age_us"`
	SendsLost      uint64    `json:"sends_lost"`
	SendLostAgeUs  core.Tick `json:"last_send_lost_age_us"`
	SendLost       string    `json:"last_send_lost" name:"no"`
}

// Closed is the link's last close as status and explain print it.
func (l *Link) Closed() string {
	if l.LastClose == "" {
		return ""
	}
	return fmt.Sprintf("last closed %s ago: %s", us(l.LastCloseAgeUs), l.LastClose)
}

// Held is the link's hold as explain prints it, "" while none of its connections is held.
func (l *Link) Held() string {
	if l.HeldUs == 0 {
		return ""
	}
	return fmt.Sprintf("held %s for a buffer, %.1f MiB waiting", us(l.HeldUs), float64(l.HeldBytes)/(1<<20))
}

// Recorder is the flight recorder: its directory, "" while it is off, its last write's error, ""
// once a write succeeds, and the lines its failed writes lost since the process started.
type Recorder struct {
	Dir       string `json:"dir" name:"yes"`
	Error     string `json:"error" name:"yes"`
	LinesLost uint64 `json:"lines_lost"`
}

// CtlVoter is a control-plane voter's state outside its replica. Asking is set while it has no log and
// asks every voter before it makes one: it waits on the voters whose answer it lacks (Silent), and
// on those that answered with no log while a voter holding one recorded them (NoLog), whose lost log
// may have voted. Fenced is set once a voter holding a log recorded its own lost log: it never
// starts under its node ID again. Foreign counts the frames it dropped for naming a log of their
// sender other than the one it recorded, or none. Removed is set once a plan removed it: it asks
// the voters it knows, in DeletionRound, 0 before the leader tells it to delete itself, which
// voters each recorded or holds fenced; Answered are those that answered the round and Unheld its
// records no answer holds yet, and it deletes itself once none is left. DeletionDurable is set
// once its deletion is durable: it tells the voters until an answer holds it deleted, then stops.
type CtlVoter struct {
	Asking  bool     `json:"asking"`
	Silent  []uint32 `json:"silent"`
	NoLog   []uint32 `json:"named_no_log"`
	Fenced  bool     `json:"fenced"`
	Foreign uint64   `json:"foreign_frames"`

	Removed         bool     `json:"removed"`
	DeletionRound   uint64   `json:"deletion_round"`
	Answered        []uint32 `json:"deletion_answered"`
	Unheld          []uint32 `json:"deletion_unheld"`
	DeletionDurable bool     `json:"deletion_durable"`
	// DeletionError is why the voter could not tell which records no answer holds: its applied voter sets do not decode.
	DeletionError string `json:"deletion_error" name:"no"`
}

// Formatting is the disk file a voter's -format writes and how far it got.
type Formatting struct {
	Path  string `json:"path" name:"yes"`
	Bytes uint64 `json:"bytes_written"`
	Of    uint64 `json:"bytes"`
}

// Node is the process: its identity, release and build, clocks at the answer, flags and the hosts it knows. BootUs
// and RawUs are loop 0's clocks as it filled its part; BuiltUs is CLOCK_BOOTTIME when the answer
// was built, which a daemon serves for up to a second, so a reader on its host sees the answer's age.
type Node struct {
	ID       uint32    `json:"id"`
	Release  uint32    `json:"release"`
	Build    string    `json:"build,omitempty" name:"no"`
	Roles    []string  `json:"roles" name:"no"`
	Run      uint64    `json:"run,string" name:"no"`
	UptimeUs core.Tick `json:"uptime_us"`
	BootUs   core.Tick `json:"boottime_us"`
	RawUs    core.Tick `json:"monotonic_raw_us"`
	BuiltUs  core.Tick `json:"answer_built_us"`
	Wall     string    `json:"wall" name:"no"`
	Flags    []Flag    `json:"flags"`
	Hosts    []Host    `json:"hosts"`
}

// Flag is a command-line flag the process runs with.
type Flag struct {
	Name  string `json:"name" name:"no"`
	Value string `json:"value" name:"yes"`
}

// Host is a daemon the node knows the address of, by node ID: its loop address, port 0 for one a
// voter knows only as the peer that dialed it.
type Host struct {
	Node uint32 `json:"node"`
	Addr string `json:"addr" name:"yes"`
	Ctl  bool   `json:"ctl"`
}

// Map is the versions of the cluster map the node holds and the voter it reports to, 0 for none.
type Map struct {
	Epoch     uint64 `json:"table_epoch"`
	Sessions  uint64 `json:"session_table_version"`
	ShardMap  uint64 `json:"shard_map_version"`
	Format    uint32 `json:"format_level,omitempty"`
	ReportsTo uint32 `json:"reports_to"`
	// SessionsMalformed counts the session tables the node dropped as malformed since it started.
	SessionsMalformed uint64 `json:"session_tables_malformed,omitempty"`
}

// Disk is one device as the loop that owns it holds it; MemberAckUs is from its replica's last
// heartbeat. IndexRuns is its chunk index's sorted runs, which grow without merges, and
// CleanerWaiting its cleaner passes waiting on their job, which stay while the cleaner is stuck.
// HeaderCache is the record headers its store keeps, 0 when the cache is off, as when its pool
// could not hold it.
type Disk struct {
	Loop        uint32     `json:"loop"`
	Path        string     `json:"path" name:"yes"`
	Device      uint64     `json:"device,string" name:"yes"`
	State       string     `json:"state" name:"no"`
	Disk        uint32     `json:"disk"`
	Log         uint64     `json:"log,string" name:"no"`
	Blocks      uint64     `json:"blocks"`
	Reserve     uint64     `json:"reserve_blocks"`
	Room        uint64     `json:"room_blocks"`
	Fill        uint64     `json:"fill_blocks"`
	OldestIOUs  core.Tick  `json:"oldest_io_age_us"`
	Run         uint64     `json:"run,string" name:"no"`
	Epoch       uint64     `json:"table_epoch"`
	Sessions    uint64     `json:"session_table_version"`
	MemberAckUs []Latency  `json:"member_ack_p99"`
	Health      DiskHealth `json:"health"`

	// Error is why the disk's store stopped, "" while it serves or opens.
	Error string `json:"error,omitempty" name:"no"`
	// HeldData is, once its start failed, whether the device ever held rock-solid data: no for a
	// blank device its format failed on, yes once its node read its superblock or log, else unknown.
	HeldData string `json:"held_data,omitempty" name:"no"`

	IndexRuns      uint32      `json:"index_runs"`
	CleanerWaiting uint32      `json:"cleaner_passes_waiting"`
	HeaderCache    uint32      `json:"header_cache_blocks"`
	Floor          ReplayFloor `json:"replay_floor"`
	Space          LogSpace    `json:"log_space"`
	LogFill        LogFill     `json:"log_fill"`
}

// LogFill is what filled a disk's log and what its cleaner and admission did about it: the blocks
// its used segments hold, against its live blocks (fill_blocks), and ⌊its blocks × the strictest
// write_limit of a pool with a member on it⌋, 0 while it holds none, which admission compares with
// fill_blocks plus the disk's share of the pool's grants, never with used_blocks; the first victim of the
// cleaner's last pass and its age, 0 for none since the store opened; while no pass runs, room is
// short and no segment is a candidate, the reason that keeps the most segments from the cleaner (as
// inspect's cleaner view names it), with their count; the index with the lowest replay point in the
// newest checkpoint, and that point; and why admission last refused a write ("write_limit", or "no
// room" for writes failed for want of a free segment) and its age, "" for never.
type LogFill struct {
	UsedBlocks       uint64    `json:"used_blocks"`
	LimitBlocks      uint64    `json:"limit_blocks"`
	Victim           uint32    `json:"last_victim"`
	VictimAgeUs      core.Tick `json:"last_victim_age_us"`
	NoVictim         string    `json:"no_victim" name:"no"`
	NoVictimSegments uint32    `json:"no_victim_segments"`
	FloorIndex       string    `json:"floor_index" name:"no"`
	FloorIndexLSN    uint64    `json:"floor_index_lsn"`
	Refused          string    `json:"refused" name:"no"`
	RefusedAgeUs     core.Tick `json:"refused_age_us"`
}

// LogSpace is a disk log's room: its segments free (the reserve included), its reserve, the
// reserve segments lent to ordinary rounds since one was last free outside it, the manifest naming
// pending ("" none, "if room" for the replay floor, "strict" for a Raft shard, which stalls ordinary
// rounds for room once nothing is left to lend), whether items wait for room, the missing lists its
// store is persisting, and its LSNs: the newest durable record, the manifest a durable segment header
// names, which a restart loads, and the replay points of the oldest manifest a restart may load,
// below which the cleaner may take a segment, and of the newest durable one; Full while the store
// is full (chunkstore.Store.Full), DecisionRoom while a PG's decision may open a segment, and Queued
// the items queued on its lanes, which a write waits behind.
type LogSpace struct {
	FreeSegments    uint32 `json:"free_segments"`
	ReserveSegments uint32 `json:"reserve_segments"`
	LentSegments    uint32 `json:"lent_segments"`
	Naming          string `json:"naming" name:"no"`
	Stalled         bool   `json:"stalled"`
	Persisting      uint32 `json:"persisting_missing_lists"`
	DurableLSN      uint64 `json:"durable_lsn"`
	NamedLSN        uint64 `json:"named_lsn"`
	FloorLSN        uint64 `json:"replay_floor_lsn"`
	NewestReplayLSN uint64 `json:"newest_replay_lsn"`
	Full            bool   `json:"full"`
	DecisionRoom    bool   `json:"decision_room"`
	Queued          uint32 `json:"queued_items"`
}

// ReplayFloor is what holds a disk's replay floor and what waits on it: the oldest write durable
// but not mapped, as a gated write its PG has not decided is, past which no checkpoint moves the
// floor (Held, whether gated, its PG and age), the log bytes the store's own writes made durable
// since it, relogs and cleaning aside (since the store opened, for a write replay held), the segments and chunk slots the
// cleaner keeps for the floor, whether the store is short of clean_free while they wait, and the
// disk's replay window, max_replay_bytes.
type ReplayFloor struct {
	Held         bool      `json:"held"`
	Gated        bool      `json:"gated"`
	Pool         uint32    `json:"pool"`
	PG           uint32    `json:"pg"`
	AgeUs        core.Tick `json:"age_us"`
	LagBytes     uint64    `json:"lag_bytes"`
	Segments     uint32    `json:"waiting_segments"`
	Slots        uint32    `json:"waiting_slots"`
	CleanerShort bool      `json:"cleaner_short"`
	WindowBytes  uint64    `json:"window_bytes"`
}

// DiskHealth is what the failing predicate and the wear forecast read of a disk: its NVMe critical
// warning, media errors and their growth over the last day, its store's I/O errors and checksum
// failures since it opened and the age of the last of each, its wear against its rating and what it was written in the last day,
// and its recovery rate over the last minute and of its last rebuild. SMART fields stay 0 for a
// device that does not report them, and SMARTError says why.
type DiskHealth struct {
	CriticalWarning    uint8     `json:"critical_warning"`
	MediaErrors        uint64    `json:"media_errors"`
	MediaErrorsDay     uint64    `json:"media_errors_last_day"`
	IOErrors           uint32    `json:"io_errors"`
	IOErrorAgeUs       core.Tick `json:"io_error_age_us"`
	ChecksumErrors     uint32    `json:"checksum_errors"`
	ChecksumErrorAgeUs core.Tick `json:"checksum_error_age_us"`
	WearPercent        uint8     `json:"wear_percent"`
	WrittenBytes       uint64    `json:"written_bytes"`
	WrittenDayBytes    uint64    `json:"written_last_day_bytes"`
	RecoveryRate       uint64    `json:"recovery_bytes_per_s"`
	LastRebuildRate    uint64    `json:"last_rebuild_bytes_per_s"`

	// SMARTError is why the last SMART read failed, "" when it did not: not NVMe, no
	// CAP_SYS_ADMIN, the controller's NVMe status, a timeout, or not read yet. The SMART fields
	// are the last good read's, 0 before one, and SMARTAgeUs is its age.
	SMARTError string    `json:"smart_error" name:"no"`
	SMARTAgeUs core.Tick `json:"smart_age_us"`
}

// Latency is a member disk's 99th-percentile acknowledgment time.
type Latency struct {
	Disk uint32    `json:"disk"`
	Us   core.Tick `json:"us"`
}

// Member is a PG member on one of the node's disks: its role (primary, member or leaving) and, as
// primary, its state now: peering, active or recovered (its interval reported recovered), the copies
// its members lack, Short's bit p set for the member at place p of the interval's members while it
// lacks any, and its writes in flight, ordered and not yet committed or dropped; the newest interval
// whose decision its disk persisted and its table's last activated interval; and, while it serves
// the PG's reads on its other members' leases, the time left of the soonest to end.
type Member struct {
	Disk      uint32    `json:"disk"`
	Pool      uint32    `json:"pool"`
	PG        uint32    `json:"pg"`
	Interval  uint32    `json:"interval"`
	Role      string    `json:"role" name:"no"`
	Active    bool      `json:"active"`
	Unfound   uint32    `json:"unfound"`
	Lacking   uint32    `json:"lacking"`
	InFlight  uint32    `json:"in_flight_writes"`
	Decided   uint32    `json:"decided"`
	Activated uint32    `json:"activated"`
	State     string    `json:"state" name:"no"`
	Short     uint8     `json:"short"`
	ReadLease core.Tick `json:"read_lease_left_us"`
	// PeerWaits are the disks a primary's peering asked and has not heard from: for its request,
	// or once it decided, with PeerPersist, for their persisted missing lists; PeerAsked is how
	// many times it asked them in that step.
	PeerWaits   []uint32 `json:"peering_waits,omitempty"`
	PeerAsked   uint32   `json:"peering_asked"`
	PeerPersist bool     `json:"peering_persist"`
	// DownReplied is the places of an active primary's down members whose peering reply its decision
	// counted, and FullGone those that refused a recovery read at its table and interval: formatted again.
	DownReplied uint8 `json:"down_replied"`
	FullGone    uint8 `json:"full_gone"`
	// Writes are the client writes and punches a primary took and has not answered, which
	// in_flight_writes, the store's ordered count on any member, leaves out until its store orders
	// them; OldestWriteAgeUs the oldest's age, OldestWriteHeld whether the primary holds it until the
	// PG peers, its chunk recovers or a new interval, and OldestWriteWaits the disks it waits on once
	// sent: the members that have not acknowledged it and the primary's own until its log holds it.
	Writes           uint32    `json:"primary_writes"`
	OldestWriteAgeUs core.Tick `json:"oldest_write_age_us"`
	OldestWriteHeld  bool      `json:"oldest_write_held,omitempty"`
	OldestWriteWaits []uint32  `json:"oldest_write_waits,omitempty"`
}

// Recovering reports a primary's recovery under way: it is active and its members still lack copies.
func (m *Member) Recovering() bool { return m.Active && m.Lacking > 0 }

// Table is a placement table with every member's mark: up, down or maintenance.
type Table struct {
	Epoch uint64      `json:"epoch"`
	Pools []PoolTable `json:"pools"`
}

// IsZero reports a node that holds no table.
func (t Table) IsZero() bool { return t.Epoch == 0 }

// PoolTable is a pool's part of a table.
type PoolTable struct {
	Pool     uint32 `json:"pool"`
	Replicas uint8  `json:"replicas"`
	MinLive  uint8  `json:"min_live"`
	PGs      []PG   `json:"pgs"`
}

// PG is a PG's entry: its members in order (its primary is the first member up), its interval, its last activated one and
// whether its primary reported the interval recovered.
type PG struct {
	Interval  uint32        `json:"interval"`
	Activated uint32        `json:"activated"`
	Recovered bool          `json:"recovered"`
	Members   []TableMember `json:"members"`
}

// TableMember is a member's disk, its mark and whether it is leaving.
type TableMember struct {
	Disk    uint32 `json:"disk"`
	Mark    string `json:"mark" name:"no"`
	Leaving bool   `json:"leaving"`
}

// Ctl is the control plane's committed state as a voter's replica holds it.
type Ctl struct {
	Format   uint32         `json:"format_level"`
	Pools    []Pool         `json:"pools"`
	Table    Table          `json:"table"`
	Disks    []RecordedDisk `json:"disk_record"`
	Sessions SessionTable   `json:"session_table"`
	MapV     uint64         `json:"shard_map_version"`
	Groups   []Group        `json:"shard_map"`
	// OutOfService is the nodes whose out-of-service fact committed, whose session starts the leader refuses.
	OutOfService []uint32 `json:"out_of_service"`
	Export       Export   `json:"metadata_export"`
	// VotersFenced and VotersDeleted are the control-plane voters, by node, the group committed
	// fenced and deleted, which never start under their node IDs again; VoterAddrs are the
	// addresses of the voters a replacement added.
	VotersFenced  []uint32 `json:"voters_fenced"`
	VotersDeleted []uint32 `json:"voters_deleted"`
	VoterAddrs    []Host   `json:"voter_addrs"`
	// AuditLog is the newest MaxAuditLog entries of the audit log, oldest first.
	AuditLog []AuditRecord `json:"audit_log"`
}

// Export is the newest metadata export the control plane recorded: when it was taken and when the
// newest verified one was, in Unix seconds, 0 for none, whether it verified, and the seconds within
// which its exporter runs the next.
type Export struct {
	At           uint64 `json:"at"`
	Verified     bool   `json:"verified"`
	LastVerified uint64 `json:"last_verified_at"`
	Every        uint64 `json:"every_s"`
}

// Pool is a pool's settings; MaxPerDomain is an erasure-coded pool's most members of a PG in one failure domain.
type Pool struct {
	Pool          uint32 `json:"pool"`
	Replicas      uint32 `json:"replicas"`
	MinLive       uint32 `json:"min_live"`
	Data          uint32 `json:"data"`
	Parity        uint32 `json:"parity"`
	MaxPerDomain  uint32 `json:"max_per_domain"`
	FailureDomain string `json:"failure_domain" name:"no"`
	DiskClass     string `json:"disk_class" name:"no"`
	PGCount       uint32 `json:"pg_count"`
}

// RecordedDisk is a disk in the disk record: its node and device, up, gone, its class, its age
// while down, its drain, and an operator's maintenance mark and hold with each one's time left,
// rounded down to a minute.
type RecordedDisk struct {
	Disk      uint32    `json:"disk"`
	Log       uint64    `json:"log,string" name:"no"`
	Node      uint32    `json:"node"`
	Device    uint64    `json:"device,string" name:"yes"`
	Up        bool      `json:"up"`
	Gone      bool      `json:"gone"`
	Class     string    `json:"class" name:"no"`
	DownAgeUs core.Tick `json:"down_age_us"`
	Drain     bool      `json:"drain"`

	Maintenance       bool      `json:"maintenance"`
	MaintenanceLeftUs core.Tick `json:"maintenance_left_us"`
	Hold              bool      `json:"hold"`
	HoldLeftUs        core.Tick `json:"hold_left_us"`
}

// SessionTable is the committed session table; a session's Fenced is the version that fenced it, 0 while live.
type SessionTable struct {
	Version  uint64         `json:"version"`
	Acked    uint64         `json:"acked"`
	Next     uint64         `json:"next"`
	Sessions []SessionEntry `json:"sessions"`
}

// SessionEntry is one session of the table.
type SessionEntry struct {
	ID          uint64 `json:"id"`
	Node        uint32 `json:"node"`
	Incarnation uint64 `json:"incarnation"`
	Fenced      uint64 `json:"fenced"`
}

// Group is a metadata group's voters in the shard map.
type Group struct {
	Group  uint64  `json:"group"`
	Voters []Voter `json:"voters"`
}

// Voter is a group's voter: its replica ID, node and disk.
type Voter struct {
	ID   uint64 `json:"id"`
	Node uint32 `json:"node"`
	Disk uint32 `json:"disk"`
}

// Leader is the control-plane leader's soft state: each disk's heartbeat age, mark and flaps, the
// age of each node's last report, what each primary's heartbeat last said of its PGs, and each
// pool's conditions and capacity.
type Leader struct {
	Disks     []LeaderDisk `json:"disks"`
	Nodes     []LeaderNode `json:"nodes"`
	PGs       []LeadPG     `json:"pgs"`
	Pools     []PoolState  `json:"pools"`
	Evictions []Eviction   `json:"evictions"`
	// StagedCtl is the control-plane group's voters as a replacement the leader took stages them,
	// none once they commit, and StagedAddr the new voter's address.
	StagedCtl  []Voter `json:"staged_ctl_voters"`
	StagedAddr string  `json:"staged_voter_addr" name:"yes"`
	// RemovedVoters are the control-plane voters whose last report says a plan removed them, by node.
	RemovedVoters []RemovedVoter `json:"removed_voters"`
}

// RemovedVoter is a control-plane voter's last report of its removal, which the leader keeps until
// the group commits the voter deleted, however long it is silent: its node and replica, the
// report's age, and whether the leader tells it, or would once it reports again, to delete itself,
// the plan that removed it being complete.
type RemovedVoter struct {
	Node       uint32    `json:"node"`
	Replica    uint64    `json:"replica"`
	HeardAgeUs core.Tick `json:"heard_age_us"`
	Told       bool      `json:"told_to_delete"`
}

// EvictAsk is an eviction a MetaStore group's owner on the node asked of the control plane, AgeUs
// ago, and why: its session did not re-register with the group's new owner within a lease, or its
// mount did not answer a purge's drain of an inode within recall_timeout. A node keeps its newest
// 16 per loop, from its start.
type EvictAsk struct {
	Session uint64    `json:"session"`
	Group   uint64    `json:"group"`
	Reason  string    `json:"reason" name:"no"`
	Volume  uint32    `json:"volume,omitempty"`
	Inode   uint64    `json:"inode,omitempty,string" name:"no"`
	AgeUs   core.Tick `json:"age_us"`
}

// Eviction is a live session the leader evicts, as a lock's owner asked of a holder that stopped
// answering it: the leader renews it no more, and fences it once its wait since its last renewal
// passes on both of the leader's clocks, FenceInUs from the answer at the earliest. AskedBy is the
// node that first asked and AgeUs how long ago. The leader alone counts it, and a new leader forgets it.
type Eviction struct {
	Session   uint64    `json:"session"`
	Node      uint32    `json:"node"`
	FenceInUs core.Tick `json:"fence_in_us"`
	AskedBy   uint32    `json:"asked_by"`
	AgeUs     core.Tick `json:"age_us"`
}

// LeaderNode is a node the leader took a report from, which its first loop sends, the release that
// report gave and how long ago it took the last; a disk's own heartbeat comes from the disk's loop.
type LeaderNode struct {
	Node       uint32    `json:"node"`
	Release    uint32    `json:"release,omitempty"`
	HeardAgeUs core.Tick `json:"heard_age_us"`
}

// LeaderDisk is a disk as the leader's failure detection holds it: its mark, the age of its last
// heartbeat and of its down mark, and its marks within flap_window.
type LeaderDisk struct {
	Disk       uint32    `json:"disk"`
	Mark       string    `json:"mark" name:"no"`
	HeardAgeUs core.Tick `json:"heard_age_us"`
	DownAgeUs  core.Tick `json:"down_age_us"`
	Flaps      uint32    `json:"flaps"`
	// Stalled and Slow are set while the detector marked the disk stalled or slow within flap_window.
	Stalled bool `json:"stalled_in_flap_window"`
	Slow    bool `json:"slow_in_flap_window"`
	// Cause, Damped, Normal and NormalAgeUs say why a down disk is held down and what its rejoin waits on:
	// "failed" (a stall, a failed log or fail-slow), "full" (its heartbeats say its log is full), "silent" (no heartbeat or probe answer) or "inherited"
	// (down before this leader took over, held as failed), whether flap damping holds it, and how long its heartbeats have been normal, which the waits count from.
	Cause       string    `json:"cause,omitempty" name:"no"`
	Damped      bool      `json:"damped,omitempty"`
	Normal      bool      `json:"normal,omitempty"`
	NormalAgeUs core.Tick `json:"normal_age_us,omitempty"`
	// Needed is set while a PG the down disk belongs to cannot serve without it, which lifts its
	// rejoin's wait, and Refilled while placement would refill its member in each such PG, which
	// keeps flap damping from lifting all the same.
	Needed   bool `json:"needed_by_pg,omitempty"`
	Refilled bool `json:"refilled_elsewhere,omitempty"`
	// SlowKept is set while the disk has been slow for slow_disk_window and stays up, as marking it down would leave a PG below min_live.
	SlowKept bool `json:"slow_kept,omitempty"`
}

// LeadPG is a PG as its primary's last heartbeat reported it, Short as Member's.
type LeadPG struct {
	Pool     uint32 `json:"pool"`
	PG       uint32 `json:"pg"`
	Interval uint32 `json:"interval"`
	Active   bool   `json:"active"`
	Unfound  uint32 `json:"unfound"`
	Lacking  uint32 `json:"lacking"`
	Short    uint8  `json:"short"`
}

// PoolState is a pool's conditions and capacity figures in blocks, Ready false before the leader
// has a fill of every disk holding a member of it, for NotReadyUs; Unsized lists the disks the
// figures leave out, whose size the leader has not learned since it took over.
type PoolState struct {
	Pool       uint32    `json:"pool"`
	Ready      bool      `json:"ready"`
	Full       bool      `json:"full"`
	NearFull   bool      `json:"near_full"`
	Stuck      []uint32  `json:"stuck"`
	Capacity   uint64    `json:"capacity_blocks"`
	Held       uint64    `json:"held_blocks"`
	Available  uint64    `json:"available_blocks"`
	Blocked    []Blocked `json:"blocked"`
	Unsized    []uint32  `json:"unsized_disks"`
	NotReadyUs core.Tick `json:"not_ready_age_us"`
	// The figures of "What a pool reports" in design.md, and the write limit, a percentage of each disk's size.
	Raw             uint64 `json:"raw_blocks"`
	Balanced        uint64 `json:"balanced_blocks"`
	Reprotectable   uint64 `json:"reprotectable_blocks"`
	WriteLimit      uint8  `json:"write_limit_percent"`
	Stranded        bool   `json:"stranded"`
	Unbalanced      bool   `json:"unbalanced"`
	CannotReprotect bool   `json:"cannot_reprotect"`
	// ReprotectCopying is how many PGs copy while CannotReprotect keeps the value last evaluated
	// while no PG copied, 0 while it is evaluated on the figures.
	ReprotectCopying uint32 `json:"cannot_reprotect_copying_pgs"`
	// GrantLimit is the most the leader lets the pool's space grants total, 0 while it grants nothing.
	GrantLimit uint64     `json:"grant_limit_blocks"`
	Disks      []PoolDisk `json:"disks"`
	// Domains is the pool's own data on each failure domain's disks. Held is their total over the
	// pool's overhead, off what applications stored while a member refills or a PG moves.
	Domains []PoolDomain `json:"domains"`
	// Stalls says, per disk outside its fill margin, why balance moves no member to or from it
	// (chunkstore.Stalls).
	Stalls []string `json:"placement_stalls" name:"no"`
}

// PoolDisk is the pool's data on one of its disks, the disk's members of the pool and, for an up
// disk, its grant gap (g_d of the disk cap in file-frontend.md) and the log reserve its node reported,
// as the leader counts them.
type PoolDisk struct {
	Disk    uint32 `json:"disk"`
	Data    uint64 `json:"data_blocks"`
	Members uint32 `json:"members"`
	Gap     uint64 `json:"grant_gap_blocks"`
	Reserve uint64 `json:"reserve_blocks"`
}

// PoolDomain is the pool's own data on a failure domain's disks.
type PoolDomain struct {
	Domain uint32 `json:"domain"`
	Data   uint64 `json:"data_blocks"`
}

// Blocked is a PG of the pool's Blocked condition: its unfound chunks, unknown while Stopped (no
// active primary reports its current interval), and its candidates, the members' disks down or in maintenance.
type Blocked struct {
	PG         uint32   `json:"pg"`
	Unfound    uint32   `json:"unfound"`
	Stopped    bool     `json:"stopped"`
	Candidates []uint32 `json:"candidates"`
}

// Replica is a metadata or control-plane replica's Raft state and its state machine's applied
// index, which stops at a halt; a leader adds its followers' match indexes and, while its
// configuration is joint, the voters of its incoming and outgoing halves.
type Replica struct {
	Group     uint64    `json:"group"`
	ID        uint64    `json:"id"`
	Loop      uint32    `json:"loop"`
	Term      uint64    `json:"term"`
	Leader    uint64    `json:"leader"`
	Commit    uint64    `json:"commit"`
	Applied   uint64    `json:"applied"`
	Lease     bool      `json:"leader_lease"`
	HaltIndex uint64    `json:"halt_index,omitempty"`
	HaltCause string    `json:"halt_cause,omitempty" name:"no"`
	HaltAgeUs core.Tick `json:"halt_age_us,omitempty"`
	// Error is why a replica stopped for good, its disk failing one of its rounds or its runs or
	// blobs not restoring on replay; such a replica reports nothing else.
	Error     string     `json:"error,omitempty" name:"no"`
	Followers []Follower `json:"followers,omitempty"`
	// Voters are the replica's applied configuration's voters, its incoming half while joint.
	Voters   []uint64 `json:"voters,omitempty"`
	Incoming []uint64 `json:"joint_incoming,omitempty"`
	Outgoing []uint64 `json:"joint_outgoing,omitempty"`
	// Purge is the state of the purger of a metadata group this replica leads on a storage node, nil for any other replica.
	Purge *PurgeFacts `json:"purge,omitempty"`
}

// PurgeFacts is a led group's purger: whether one runs, whether its node holds the placement table it waits for
// before it starts and, while it holds none, how long it has been up without, the purge entries its last scan
// found, and how long it has gone without finding none, recording progress or removing a run while some are.
type PurgeFacts struct {
	Running   bool      `json:"running"`
	HasTable  bool      `json:"has_table"`
	NoTableUs core.Tick `json:"no_table_us"`
	Pending   uint32    `json:"pending"`
	StalledUs core.Tick `json:"stalled_us"`
}

// Follower is a follower's match index, as its leader tracks it, whether its fortification of
// the leader's term runs now, and whether it is a learner, which counts toward no majority.
type Follower struct {
	ID      uint64 `json:"id"`
	Match   uint64 `json:"match"`
	Live    bool   `json:"live"`
	Learner bool   `json:"learner,omitempty"`
}

// Session is the client session the node holds, its renewal age on CLOCK_MONOTONIC_RAW and 0 before one,
// and the space grants it holds in each pool it writes to.
type Session struct {
	ID           uint64    `json:"id"`
	Incarnation  uint64    `json:"incarnation"`
	LeaseLeftUs  core.Tick `json:"lease_left_us"`
	RenewalAgeUs core.Tick `json:"renewal_age_us"`
	Grants       []Grant   `json:"grants"`
}

// Grant is a pool's space grant as the node's daemon holds it, in blocks: the grant from the last
// answer it took, what it holds buffered, and the blocks flushed since the heartbeat that answer
// named.
type Grant struct {
	Pool     uint32 `json:"pool"`
	Grant    uint64 `json:"grant_blocks"`
	Buffered uint64 `json:"buffered_blocks"`
	Flushed  uint64 `json:"flushed_since_answer_blocks"`
}

// Budget is the blocks the grant's holder may flush and buffer since the answer: (1 + reuse
// budget) grants. A state past it, or buffering past the grant, may follow an answer that shrank
// the grant, so it is no verdict on the holder.
func (g *Grant) Budget() uint64 { return (1 + chunkstore.ReuseBudget) * g.Grant }

// Mount is a volume the node mounts, and where; its state, one of starting, waiting for volume
// record, mounted, refusing changes, attach failed and stopped (its release below the format
// level); Error why it waits, refuses, failed or stopped; Locks "node-local until remount" for a
// mount whose INIT left locks to its node's kernel; LocksRefused the times another session's lock
// refused one of its lock requests since the daemon started; SessionAgeUs how long ago it took its
// session, Previous the session before it and PreviousFencedAgeUs how long ago it learned an owner
// fenced that one (0 if it never did, as when it resumed it); and InHand,
// while mounted, the daemon's state line by line: its session and lease, the Reads and Txns it
// waits on, and each request in hand with the step it is at, the first MaxInHand lines, with
// Oldest the request in hand the longest, a SETLKW waiting for its holder aside, with its step, and OldestAgeUs how long;
// Ops its requests in hand and Handles its marked handles (MountOp, MountHandle); Answered the requests it answered
// since it started and AnsweredPerSec their rate between the last two facts reads at least 10 s apart, so slow tells
// from stuck; CacheUs how long the kernel may now cache attributes and directory entries (a file's entry is never
// cached), and Strict whether the mount caches nothing.
type Mount struct {
	Volume       uint32   `json:"volume"`
	Path         string   `json:"path" name:"yes"`
	State        string   `json:"state,omitempty" name:"no"`
	Error        string   `json:"error,omitempty" name:"no"`
	Locks        string   `json:"locks,omitempty" name:"no"`
	LocksRefused uint64   `json:"locks_refused,omitempty" name:"no"`
	InHand       []string `json:"in_hand,omitempty" name:"no"`

	SessionAgeUs        core.Tick `json:"session_age_us,omitempty"`
	Previous            uint64    `json:"previous_session,omitempty"`
	PreviousFencedAgeUs core.Tick `json:"previous_fenced_age_us,omitempty"`
	Oldest              string    `json:"oldest_in_hand,omitempty" name:"no"`
	OldestAgeUs         core.Tick `json:"oldest_age_us,omitempty"`

	Ops            []MountOp     `json:"ops,omitempty"`
	Handles        []MountHandle `json:"handles,omitempty"`
	Answered       uint64        `json:"answered"`
	AnsweredPerSec uint64        `json:"answered_per_s"`
	CacheUs        core.Tick     `json:"cache_us"`
	Strict         bool          `json:"strict"`
}

// MaxInHand is the most lines of a mount's state its facts show, and MaxMountLines the most
// requests in hand and marked handles.
const (
	MaxInHand     = 200
	MaxMountLines = 32
)

// PGFacts is the node's answer on /facts/pg/<pool>.<pg>: its members of the PG and, as primary, up to chunkstore.MaxReportUnfound unfound chunks.
type PGFacts struct {
	Schema  string   `json:"schema" name:"no"`
	Node    uint32   `json:"node"`
	Pool    uint32   `json:"pool"`
	PG      uint32   `json:"pg"`
	Members []Member `json:"members"`
	Unfound []Chunk  `json:"unfound"`
	// Unanswered are the loops that did not answer within the node's wait.
	Unanswered []uint32 `json:"unanswered_loops"`
}

// Chunk names a chunk by volume, inode and index.
type Chunk struct {
	Volume uint32 `json:"volume"`
	Inode  uint64 `json:"inode,string" name:"no"`
	Index  uint32 `json:"index"`
}

// Listed is a chunk the missing list of a PG names, with the version the list kept.
type Listed struct {
	Pool  uint32 `json:"pool"`
	PG    uint32 `json:"pg"`
	Chunk Chunk  `json:"chunk"`
	Kept  uint64 `json:"kept,string" name:"no"`
}

// Add appends p's parts that one loop answers: its disks, members, replicas, loops, evictions asked and links, a
// link to a node already named keeping the most breaks any loop saw, since one fault breaks every
// loop's link at once, the newest break and close, and the longest hold and every loop's held
// bytes, the no_buffer closes summed with the newest's age, the sends lost summed with the newest's age and why, and its table if newer.
func (f *Facts) Add(p *Facts) {
	for _, l := range p.Links {
		if i := slices.IndexFunc(f.Links, func(k Link) bool { return k.Node == l.Node }); i >= 0 {
			k := &f.Links[i]
			if l.LostHour > 0 && (k.LostHour == 0 || l.LastBreakAgeUs < k.LastBreakAgeUs) {
				k.LastBreakAgeUs = l.LastBreakAgeUs
			}
			k.LostHour = max(k.LostHour, l.LostHour)
			if l.LastClose != "" && (k.LastClose == "" || l.LastCloseAgeUs < k.LastCloseAgeUs) {
				k.LastClose, k.LastCloseAgeUs = l.LastClose, l.LastCloseAgeUs
			}
			k.HeldUs, k.HeldBytes = max(k.HeldUs, l.HeldUs), k.HeldBytes+l.HeldBytes
			if l.NoBuffer > 0 && (k.NoBuffer == 0 || l.NoBufferAgeUs < k.NoBufferAgeUs) {
				k.NoBufferAgeUs = l.NoBufferAgeUs
			}
			k.NoBuffer += l.NoBuffer
			if l.SendsLost > 0 && (k.SendsLost == 0 || l.SendLostAgeUs < k.SendLostAgeUs) {
				k.SendLost, k.SendLostAgeUs = l.SendLost, l.SendLostAgeUs
			}
			k.SendsLost += l.SendsLost
		} else {
			f.Links = append(f.Links, l)
		}
	}
	f.Disks = append(f.Disks, p.Disks...)
	f.Members = append(f.Members, p.Members...)
	f.Replicas = append(f.Replicas, p.Replicas...)
	f.Pairs = append(f.Pairs, p.Pairs...)
	f.Loops = append(f.Loops, p.Loops...)
	f.Evicted = append(f.Evicted, p.Evicted...)
	if p.Table.Epoch > f.Table.Epoch {
		f.Table = p.Table
	}
}

// Reset empties f for reuse, keeping its slices' arrays; its Table, Ctl and Leader go, since a part
// hands out ones its loop keeps.
func (f *Facts) Reset() {
	*f = Facts{Node: Node{Roles: f.Node.Roles[:0], Flags: f.Node.Flags[:0], Hosts: f.Node.Hosts[:0]},
		Disks: f.Disks[:0], Members: f.Members[:0], Replicas: f.Replicas[:0], Mounts: f.Mounts[:0], Links: f.Links[:0], Pairs: f.Pairs[:0], Loops: f.Loops[:0], Evicted: f.Evicted[:0]}
}

// ErrSchema reports an answer that names a schema other than the one asked for.
var ErrSchema = errors.New("ops: not a v1 answer")

// DecodeFacts decodes a v1 answer, ignoring fields a later v1 release added.
func DecodeFacts(b []byte) (Facts, error) {
	var f Facts
	if err := decode(b, &f, &f.Schema, FactsV1); err != nil {
		return Facts{}, err
	}
	return f, nil
}

// DecodePGFacts decodes a facts-pg/v1 answer, ignoring fields a later v1 release added.
func DecodePGFacts(b []byte) (PGFacts, error) {
	var p PGFacts
	if err := decode(b, &p, &p.Schema, PGFactsV1); err != nil {
		return PGFacts{}, err
	}
	return p, nil
}

func decode(b []byte, v any, schema *string, want string) error {
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("ops: %s: %w", want, err)
	}
	if *schema != want {
		return fmt.Errorf("%w: schema %q, not %q", ErrSchema, *schema, want)
	}
	return nil
}

// AnswerAge is how old a node's answer to GET /facts can be: it builds at most one a second.
const AnswerAge = time.Second

// Cache holds the last answer built and when, so a node builds at most one a second.
type Cache struct {
	at   core.Tick
	body []byte
}

// Fresh is the answer built within a second before now, or nil.
func (c *Cache) Fresh(now core.Tick) []byte {
	if c.body == nil || now-c.at >= core.Tick(AnswerAge/time.Microsecond) {
		return nil
	}
	return c.body
}

// At is when the answer it holds was built.
func (c *Cache) At() core.Tick { return c.at }

// Keep takes body, built at now.
func (c *Cache) Keep(now core.Tick, body []byte) { c.at, c.body = now, body }
