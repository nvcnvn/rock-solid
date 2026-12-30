// Package ops is the operator's view of a cluster: the facts each node reports, their schema and decoders.
package ops

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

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
	// Dropped are the frames its loops dropped because they did not decode.
	Dropped []DroppedFrames `json:"dropped_frames,omitempty"`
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
// and how long it has waited, 0 for none, and the batches that failed after waiting a minute
// (loop.ErrBatchStarved) since the loop started; and the connections its driver closed for
// no_buffer while each link's closes came within the hour of each other, the newest's age and the
// pool run its frame waited for; and on a disk's loop, the most its log's recovery holds of the
// pool at once, which a restart refuses to start without, and the reserves the pool holds for chunk
// recovery and for cleaning, counted in its bytes, the bytes of them in use, and whether the last
// allocation refused was a recovery's, which may take its reserve; and the messages it did not send
// since the loop started because they are over core.MaxMsgData, and the longest's bytes.
type Loop struct {
	Loop           uint32    `json:"loop"`
	PoolBytes      uint64    `json:"pool_bytes"`
	Used           uint64    `json:"pool_used_bytes"`
	Live           uint64    `json:"pool_live_buffers"`
	LargestFree    uint64    `json:"pool_largest_free_bytes"`
	Refused        uint64    `json:"pool_refused"`
	WaitFrom       uint32    `json:"pool_wait_from_loop"`
	WaitBytes      uint64    `json:"pool_wait_bytes"`
	WaitUs         core.Tick `json:"pool_wait_us"`
	StarvedBatches uint64    `json:"pool_starved_batches"`
	NoBuffer       uint32    `json:"no_buffer_closes"`
	NoBufferUs     core.Tick `json:"last_no_buffer_age_us"`
	NoBufferRun    uint64    `json:"last_no_buffer_run_bytes"`
	RecoveryBytes  uint64    `json:"pool_recovery_bytes,omitempty"`
	ReserveBytes   uint64    `json:"pool_reserve_bytes,omitempty"`
	ReserveUsed    uint64    `json:"pool_reserve_used_bytes,omitempty"`
	RefusedReserve bool      `json:"pool_last_refused_reserve,omitempty"`
	TooLong        uint64    `json:"messages_too_long,omitempty"`
	Longest        uint64    `json:"longest_message_bytes,omitempty"`
}

// AppendLoop appends to dst loop's facts, its pool p's use, when p reports one.
func AppendLoop(dst []Loop, loop uint32, p core.BufPool) []Loop {
	r, ok := p.(interface{ Use() core.PoolUse })
	if !ok {
		return dst
	}
	u := r.Use()
	return append(dst, Loop{Loop: loop, PoolBytes: uint64(u.Bytes), Used: uint64(u.Used), Live: uint64(u.Live), LargestFree: uint64(u.LargestFree), Refused: uint64(u.Refused),
		ReserveBytes: uint64(u.Reserve), ReserveUsed: uint64(u.ReserveUsed), RefusedReserve: u.RefusedReserved, TooLong: uint64(u.TooLong), Longest: uint64(u.Longest)})
}

// Starved reports a loop whose driver closed a link for no_buffer twice, the last within age, for
// a frame its largest free run still cannot take: a run short for a moment only holds a link.
func (l *Loop) Starved(age core.Tick) bool {
	return l.NoBuffer >= 2 && l.NoBufferUs < age && l.LargestFree < l.NoBufferRun
}

// Full reports a pool past nine tenths used outside its reserve, at which a large frame or batch
// buffer may already find no run to fit in.
func (l *Loop) Full() bool {
	size := l.PoolBytes - l.ReserveBytes
	return size > 0 && (l.Used-l.ReserveUsed)*10 > size*9
}

// Text is the pool's use as status and explain print it.
func (l *Loop) Text() string {
	mib := func(b uint64) float64 { return float64(b) / (1 << 20) }
	t := fmt.Sprintf("buffer pool %.1f of %.1f MiB used in %d buffers, largest free run %d KiB, %d allocations refused since it started",
		mib(l.Used-l.ReserveUsed), mib(l.PoolBytes-l.ReserveBytes), l.Live, l.LargestFree>>10, l.Refused)
	if l.ReserveBytes > 0 {
		last := ""
		switch {
		case l.Refused > 0 && l.RefusedReserve:
			last = ", the last a recovery's, which may take the reserve"
		case l.Refused > 0:
			last = ", the last outside the reserve"
		}
		t += fmt.Sprintf("%s; reserves %.1f of %.1f MiB used", last, mib(l.ReserveUsed), mib(l.ReserveBytes))
	}
	if l.RecoveryBytes > 0 {
		t += fmt.Sprintf(", its disk's recovery taking up to %.1f MiB of it", mib(l.RecoveryBytes))
	}
	if l.WaitUs > 0 {
		t += fmt.Sprintf("; loop %d's batch of %d KiB has waited %s for room", l.WaitFrom, l.WaitBytes>>10, us(l.WaitUs))
	}
	if l.StarvedBatches > 0 {
		t += fmt.Sprintf("; %d batches from other loops failed after waiting a minute for room", l.StarvedBatches)
	}
	if l.NoBuffer > 0 {
		t += fmt.Sprintf("; its links closed %d times for want of a buffer, the last %s ago, for a frame of %d KiB", l.NoBuffer, us(l.NoBufferUs), l.NoBufferRun>>10)
	}
	if l.TooLong > 0 {
		t += "; " + l.TooLongText()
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

// Recorder is the flight recorder: its directory, "" while it is off, its last write's error, ""
// once a write succeeds, the lines its failed writes lost since the process started, and how
// long and how many bytes of files it keeps (-recorder-keep, -recorder-bytes), 0 from a release
// before it said so.
type Recorder struct {
	Dir       string `json:"dir" name:"yes"`
	Error     string `json:"error" name:"yes"`
	LinesLost uint64 `json:"lines_lost"`
	KeepS     uint64 `json:"keep_s"`
	KeepBytes uint64 `json:"keep_bytes"`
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
	// FormatError is why its -format failed once its ask cleared it to make a log: it stays up
	// with none, so it never votes.
	FormatError string `json:"format_error,omitempty" name:"no"`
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

// Map is the versions of the cluster map the node holds and the voter it reports to, 0 for none:
// the memberships the voters it reported to sent it since it started, the age of the last, and how long until it moves
// to the next voter if none comes, 0 once due or with no other voter.
type Map struct {
	Epoch           uint64    `json:"table_epoch"`
	Sessions        uint64    `json:"session_table_version"`
	ShardMap        uint64    `json:"shard_map_version"`
	Format          uint32    `json:"format_level,omitempty"`
	ReportsTo       uint32    `json:"reports_to"`
	Memberships     uint64    `json:"memberships"`
	MembershipAgeUs core.Tick `json:"membership_age_us"`
	MovesInUs       core.Tick `json:"moves_to_next_voter_in_us"`
	// SessionsMalformed counts the session tables the node dropped as malformed since it started.
	SessionsMalformed uint64 `json:"session_tables_malformed,omitempty"`
}

// Disk is one device as the loop that owns it holds it; MemberAckUs is from its replica's last
// heartbeat. IndexRuns is its chunk index's sorted runs, which grow without merges, IndexRunLimit
// the most it keeps once its merges catch up, its run limit, which tunes itself from its largest
// run, or the three below which it merges nothing, whichever is more, and IndexOverUs how long it has held more with no merge step installed, 0 while it holds no more; CleanerWaiting is its cleaner passes
// waiting on their job, which stay while the cleaner is stuck, and OldestJobUs the age of the
// oldest merge step or cleaner job out with a worker, 0 for none. ReadPerSec and WrittenPerSec are
// the bytes a second its store's reads and writes asked for over the last minute.
// HeaderCache is the record headers its store keeps, 0 when the cache is off, as when its pool
// could not hold it. SweepLeft is the chunk of a deleted volume it could not free for the longest, nil for none.
type Disk struct {
	Loop   uint32 `json:"loop"`
	Path   string `json:"path" name:"yes"`
	Device uint64 `json:"device,string" name:"yes"`
	State  string `json:"state" name:"no"`
	// Store is what its store does once the device opened, "" before: recovering or replaying its
	// log up to and past its index, serving, draining before an index rebuild, or failed. A store
	// rebuilding its index reads State open with Store not serving.
	Store       string     `json:"store_phase,omitempty" name:"no"`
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

	// Error is why the disk's store stopped, "" while it serves or opens, or, in State held, what the last try to open it said.
	Error string `json:"error,omitempty" name:"no"`
	// HeldUs is how long its node has waited for a device something else holds.
	HeldUs core.Tick `json:"held_us,omitempty"`
	// StartUs is how long a device in State recovering or formatting has been starting, and StartIdleUs how long the drive has left I/O of that start unanswered.
	StartUs     core.Tick `json:"start_us,omitempty"`
	StartIdleUs core.Tick `json:"start_idle_us,omitempty"`
	// HeldData is, once its start failed, whether the device ever held rock-solid data: no for a
	// blank device its format failed on, yes once its node read its superblock or log, else unknown.
	HeldData string `json:"held_data,omitempty" name:"no"`
	// Headerless is the LSN of the first log record its store's start dropped as a write a power cut
	// stopped, though the header of the record's segment was gone, 0 for none. A power cut leaves
	// that, and so does damage to a header that landed: the disk may then have forgotten acknowledged writes.
	Headerless uint64 `json:"headerless_lsn,omitempty"`

	IndexRuns      uint32      `json:"index_runs"`
	IndexRunLimit  uint32      `json:"index_run_limit"`
	IndexOverUs    core.Tick   `json:"index_over_limit_age_us"`
	CleanerWaiting uint32      `json:"cleaner_passes_waiting"`
	OldestJobUs    core.Tick   `json:"oldest_job_age_us"`
	HeaderCache    uint32      `json:"header_cache_blocks"`
	ReadPerSec     uint64      `json:"read_bytes_per_s"`
	WrittenPerSec  uint64      `json:"written_bytes_per_s"`
	Floor          ReplayFloor `json:"replay_floor"`
	Space          LogSpace    `json:"log_space"`
	LogFill        LogFill     `json:"log_fill"`
	Segments       Segments    `json:"segments"`
	Writes         LogWrites   `json:"log_writes"`
	Admission      Admission   `json:"admission,omitzero"`
	SweepLeft      *SweepLeft  `json:"sweep_left,omitempty"`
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
	// Repaired is the blocks read repair rewrote from another member's copy since the store opened.
	// Unrepaired is the blocks bad on the disk that no other member could give, each asked and
	// holding a bad copy too or another content: data lost, until written again; only blocks a read
	// or the scrub found since the store opened. UnrepairedChunks names the first
	// MaxUnrepairedChunks chunks they are in.
	Repaired         uint64  `json:"repaired_blocks"`
	Unrepaired       uint64  `json:"unrepaired_blocks"`
	UnrepairedChunks []Chunk `json:"unrepaired_chunks"`
	// ScrubPasses is the scrub's whole passes since the store opened, ScrubBlocks the blocks read in
	// its current pass, and ScrubAgeUs the age of its last whole pass, 0 before one.
	ScrubPasses uint32    `json:"scrub_passes"`
	ScrubBlocks uint64    `json:"scrub_pass_blocks"`
	ScrubAgeUs  core.Tick `json:"scrub_age_us"`
	WearPercent uint8     `json:"wear_percent"`
	// TemperatureK is the drive's composite temperature in kelvin at its last SMART read, 0 before one.
	TemperatureK    uint16 `json:"temperature_kelvin"`
	WrittenBytes    uint64 `json:"written_bytes"`
	WrittenDayBytes uint64 `json:"written_last_day_bytes"`
	RecoveryRate    uint64 `json:"recovery_bytes_per_s"`
	LastRebuildRate uint64 `json:"last_rebuild_bytes_per_s"`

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
// lacks any and Lacks[p] how many, and its writes in flight, ordered and not yet committed or dropped; the newest interval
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
	Lacks     []uint32  `json:"lacking_by_place,omitempty"`
	ReadLease core.Tick `json:"read_lease_left_us"`
	// PeerWaits are the disks a primary's peering asked and has not heard from: for its request,
	// or once it decided, with PeerPersist, for their persisted missing lists; PeerAsked is how
	// many times it asked them in that step, and PeerGivenUp whether an operator's give-up has it wait for every disk left.
	PeerWaits   []uint32 `json:"peering_waits,omitempty"`
	PeerAsked   uint32   `json:"peering_asked"`
	PeerPersist bool     `json:"peering_persist"`
	PeerGivenUp bool     `json:"peering_given_up"`
	// PeerLost is the disks that answered an undecided peering as past a lost record, so that none can say what the PG keeps.
	PeerLost []uint32 `json:"peering_lost,omitempty"`
	// PeerHeld is the disks among PeerWaits that alone can say whether a purge from before a metadata restore was answered, as every disk that answered was on a machine paused through it.
	PeerHeld []uint32 `json:"peering_held,omitempty"`
	// DownReplied is the places of an active primary's down members whose peering reply its decision
	// counted, and FullGone those that refused a recovery read at its table and interval: formatted again.
	DownReplied uint8 `json:"down_replied"`
	FullGone    uint8 `json:"full_gone"`
	// RecoveryReads are a primary's recovery reads out to other members, by source disk, each with
	// how many and the oldest's age.
	RecoveryReads []SourceReads `json:"recovery_reads,omitempty"`
	// UnfoundKept is, on a primary, the chunks its last decision left unfound, each with the version it kept, up to
	// chunkstore.MaxReportUnfound: while it peers again, those of the decision it served the interval before from.
	UnfoundKept []Listed `json:"unfound_kept,omitempty"`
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

// SourceReads is the recovery reads a primary has out to one source disk and the oldest's age.
type SourceReads struct {
	Disk        uint32    `json:"disk"`
	Reads       uint32    `json:"reads"`
	OldestAgeUs core.Tick `json:"oldest_age_us"`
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
	// Refused are the asks to evict a session the leader refused lately.
	Refused []RefusedEviction `json:"refused_evictions,omitempty"`
	// StagedCtl is the control-plane group's voters as a replacement the leader took stages them,
	// none once they commit, and StagedAddr the new voter's address.
	StagedCtl  []Voter `json:"staged_ctl_voters"`
	StagedAddr string  `json:"staged_voter_addr" name:"yes"`
	// RemovedVoters are the control-plane voters whose last report says a plan removed them, by node.
	RemovedVoters []RemovedVoter `json:"removed_voters"`
	// CutOff is set while the leader takes no silence for death, as it was cut off itself, and for a minute after the last of cuts that come back.
	CutOff *CutOff `json:"cut_off,omitempty"`
}

// CutOff is a leader that lost touch with most voters, or with more than half of the storage nodes at once, and so cannot tell
// a dead node from its own cut: how long ago that was last so, for how long yet it marks no disk down for its silence, and since when
// it has come back within a minute each time, 0 for a single cut.
type CutOff struct {
	AgeUs   core.Tick `json:"age_us"`
	LeftUs  core.Tick `json:"left_us"`
	AgainUs core.Tick `json:"again_us"`
}

// RemovedVoter is a control-plane voter's last report of its removal, which the leader keeps until
// the group commits the voter deleted, however long it is silent: its node and replica, the
// report's age, or NotHeard for one the committed record holds removed that this leader never
// heard, and whether the leader tells it, or would once it reports again, to delete itself,
// the plan that removed it being complete.
type RemovedVoter struct {
	Node       uint32    `json:"node"`
	Replica    uint64    `json:"replica"`
	HeardAgeUs core.Tick `json:"heard_age_us"`
	NotHeard   bool      `json:"not_heard_by_leader,omitempty"`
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
// heartbeat and of its down mark, and its marks within flap_window; NotHeard for one this leader's
// detector has heard no report of, whose heard age counts from its start.
type LeaderDisk struct {
	Disk       uint32    `json:"disk"`
	Mark       string    `json:"mark" name:"no"`
	HeardAgeUs core.Tick `json:"heard_age_us"`
	NotHeard   bool      `json:"not_heard_by_leader,omitempty"`
	DownAgeUs  core.Tick `json:"down_age_us"`
	Flaps      uint32    `json:"flaps"`
	// Stalled and Slow are set while the detector found the disk stalled or judged it slow within flap_window,
	// and Failed says why it found it failed within flap_window, "" if it did not. StallAgeUs is the age of its
	// last stall and StallIOUs how old its oldest I/O was then, both 0 if it never stalled.
	Stalled    bool      `json:"stalled_in_flap_window"`
	Slow       bool      `json:"slow_in_flap_window"`
	Failed     string    `json:"failed_in_flap_window,omitempty" name:"no"`
	StallAgeUs core.Tick `json:"stall_age_us,omitempty"`
	StallIOUs  core.Tick `json:"stall_io_us,omitempty"`
	// Cause, Damped, Normal and NormalAgeUs say why a down disk is held down and what its rejoin waits on:
	// "failed" (a stall again, past node_down_after or marked by an earlier leader, a failed log or fail-slow), "stalled" (a first short stall within flap_window), "full" (its heartbeats say its log is full) or "silent" (no heartbeat or probe answer),
	// whether flap damping holds it, and how long its heartbeats have been normal, which the waits count from.
	Cause       string    `json:"cause,omitempty" name:"no"`
	Damped      bool      `json:"damped,omitempty"`
	Normal      bool      `json:"normal,omitempty"`
	NormalAgeUs core.Tick `json:"normal_age_us,omitempty"`
	// Needed is set while a PG the down disk belongs to cannot serve without it, which lifts its rejoin's wait,
	// Refilled while placement would refill its member in each such PG, which keeps flap damping from lifting
	// all the same, and Nowhere names the first PG of the down disk whose member placement finds no disk for.
	Needed   bool    `json:"needed_by_pg,omitempty"`
	Refilled bool    `json:"refilled_elsewhere,omitempty"`
	Nowhere  *PGName `json:"no_destination,omitempty"`
	// SlowKept is set while the disk has been slow for slow_disk_window and stays up, as marking it down would leave a PG below min_live.
	SlowKept bool `json:"slow_kept,omitempty"`
	// Doubted is set while the disk, silent for node_down_after, stays up only as the leader was cut off itself (Leader.CutOff).
	Doubted bool    `json:"silence_doubted,omitempty"`
	Flicker Flicker `json:"flicker"`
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
	GrantLimit uint64 `json:"grant_limit_blocks"`
	// UnheardMounts is how many mounts the leader has not heard from since it took the lead, Unheard the
	// blocks it holds back for what they may still write, which the figures leave out, and WritesWait
	// whether a disk is at its limit only with those counted: writes that add data there wait.
	UnheardMounts uint32     `json:"unheard_mounts"`
	Unheard       uint64     `json:"unheard_blocks"`
	WritesWait    bool       `json:"writes_wait"`
	Disks         []PoolDisk `json:"disks"`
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
	// CheckIndex and CheckHash are the replica's last check since it started: the marker of the replica
	// comparison it hashed its state at, 0 for none, and the hash; CheckReplayed is whether the log it started with held
	// that marker. Checks is set by every build that reports them, for a replica that stopped too.
	Checks        bool   `json:"checks,omitempty"`
	CheckIndex    uint64 `json:"check_index,omitempty"`
	CheckHash     uint64 `json:"check_hash,omitempty"`
	CheckReplayed bool   `json:"check_replayed,omitempty"`
	// Error is why a replica stopped for good, a round, its runs or its blobs failing; it reports
	// nothing else but Checks. NamingRetries is how often its disk failed the round naming it for room.
	Error         string `json:"error,omitempty" name:"no"`
	NamingRetries uint32 `json:"naming_retries,omitempty"`
	// Restoring is whether a metadata restore made the group and has not loaded it whole, so that
	// its leader serves nobody, and RestoreIdleUs how long ago this replica, if it leads, last took
	// a Txn of the load, or started.
	Restoring     bool      `json:"restoring,omitempty"`
	RestoreIdleUs core.Tick `json:"restore_idle_us,omitempty"`
	// SessionsWant is the session table's version this leader waits for, holding requests of its clients
	// meanwhile, 0 for none, and SessionsWaitUs for how long.
	SessionsWant   uint64     `json:"sessions_want,omitempty"`
	SessionsWaitUs core.Tick  `json:"sessions_wait_us,omitempty"`
	Followers      []Follower `json:"followers,omitempty"`
	// Voters are the replica's applied configuration's voters, its incoming half while joint.
	Voters   []uint64 `json:"voters,omitempty"`
	Incoming []uint64 `json:"joint_incoming,omitempty"`
	Outgoing []uint64 `json:"joint_outgoing,omitempty"`
	// Purge is the state of the purger of a metadata group this replica leads on a storage node, nil for any other replica.
	Purge *PurgeFacts `json:"purge,omitempty"`
	// LeaderChanges are the last leaders the replica learned of since it started, newest first.
	LeaderChanges []LeaderChange `json:"leader_changes,omitempty"`
	// SlowestRoundUs is the longest the replica's disk took to make a round of its log durable
	// within the last minute or two, or the age of one still in flight if longer; on a storage node
	// the log is its disk's, which the disk's other replicas and its chunk store share.
	SlowestRoundUs core.Tick `json:"slowest_round_us,omitempty"`
	// RoundUs is how long the replica's round in flight has waited on its disk, in loop time
	// credited, 0 for none; HungAfterUs how long a leader's may wait before the leader takes its disk
	// for hung and steps down: 1 s, doubled for each round in a row past it, up to 4 s.
	RoundUs     core.Tick `json:"round_us,omitempty"`
	HungAfterUs core.Tick `json:"hung_after_us,omitempty"`
	// Closed is that the node keeps the replica closed until its delete, as the shard map names no
	// such group: it takes no message or timer, so it reports no leader.
	Closed bool `json:"closed,omitempty"`
}

// LeaderChange is a leader a replica learned of: its term, its replica ID and how long ago.
type LeaderChange struct {
	Term   uint64    `json:"term"`
	Leader uint64    `json:"leader"`
	AgeUs  core.Tick `json:"age_us"`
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

// MaxUnrepairedChunks is how many chunks holding unrepaired blocks a disk's facts name.
const MaxUnrepairedChunks = 16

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

// Add appends p's parts that one loop answers: its disks, members, replicas, loops, dropped frames, evictions asked and links, a
// link to a node already named keeping the most breaks any loop saw, since one fault breaks every
// loop's link at once, the newest break and close, and the longest hold and every loop's held
// bytes, the no_buffer and over-limit closes summed with the newest's age, the sends lost summed with the newest's age and why, and its table if newer.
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
			k.HeldUs, k.HeldBytes, k.HeldReserveBytes = max(k.HeldUs, l.HeldUs), k.HeldBytes+l.HeldBytes, k.HeldReserveBytes+l.HeldReserveBytes
			if l.NoBuffer > 0 && (k.NoBuffer == 0 || l.NoBufferAgeUs < k.NoBufferAgeUs) {
				k.NoBufferAgeUs = l.NoBufferAgeUs
			}
			k.NoBuffer += l.NoBuffer
			if l.OverLimit > 0 && (k.OverLimit == 0 || l.OverLimitAgeUs < k.OverLimitAgeUs) {
				k.OverLimitAgeUs = l.OverLimitAgeUs
			}
			k.OverLimit += l.OverLimit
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
	f.Dropped = append(f.Dropped, p.Dropped...)
	f.Evicted = append(f.Evicted, p.Evicted...)
	if p.Table.Epoch > f.Table.Epoch {
		f.Table = p.Table
	}
}

// Reset empties f for reuse, keeping its slices' arrays; its Table, Ctl, CtlVoter and Leader go, since a part
// hands out ones its loop keeps.
func (f *Facts) Reset() {
	*f = Facts{Node: Node{Roles: f.Node.Roles[:0], Flags: f.Node.Flags[:0], Hosts: f.Node.Hosts[:0]},
		Disks: f.Disks[:0], Members: f.Members[:0], Replicas: f.Replicas[:0], Mounts: f.Mounts[:0], Links: f.Links[:0], Dropped: f.Dropped[:0], Pairs: f.Pairs[:0], Loops: f.Loops[:0], Evicted: f.Evicted[:0]}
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
