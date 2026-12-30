package ops

import (
	"fmt"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// Segments is a disk log's segments by state, the reserve among the free, and its used ones by
// live share: LiveTenths[i] counts those whose live blocks fill at least i tenths of a segment.
// Streams are the used segments of the hot, cold and metadata streams and their live blocks: the
// chunk streams' count chunk data and the MetaStore's Raft blobs, RaftBlobBlocks of them; the
// metadata stream's every index's runs, the MetaStore replicas' among them, and the manifests.
// SlotsInUse are the chunk slots the log has in use, SlotsPerSegment those a slot segment holds, and
// SlotsReleasing those in use that the index emptied and the store has not given back yet
// (waiting_slots of them wait on the replay floor).
type Segments struct {
	Free            uint32       `json:"free"`
	Used            uint32       `json:"used"`
	Quarantined     uint32       `json:"quarantined"`
	Slot            uint32       `json:"slot"`
	LiveTenths      [10]uint32   `json:"used_by_live_tenth"`
	Streams         [3]StreamUse `json:"streams"`
	RaftBlobBlocks  uint64       `json:"raft_blob_blocks"`
	SlotsInUse      uint32       `json:"slots_in_use"`
	SlotsPerSegment uint32       `json:"slots_per_segment"`
	SlotsReleasing  uint32       `json:"slots_releasing"`
}

// StreamUse is a log stream's used segments and their live blocks.
type StreamUse struct {
	Stream string `json:"stream" name:"no"`
	Used   uint32 `json:"used"`
	Live   uint64 `json:"live_blocks"`
}

// LogWrites is the blocks a disk's log wrote since its store opened: Data those of ordinary items,
// Disk every block it asked the disk to write, so Disk over Data is the cleaner's write
// amplification, which drive wear is projected from.
type LogWrites struct {
	Data uint64 `json:"data_blocks"`
	Disk uint64 `json:"disk_blocks"`
}

// Admission is a store's write admission, a token bucket in blocks the cleaner's net freeing
// refills: whether chunk writes take tokens now, and the percent of the rate it hands out while
// they do (from half of clean_free free segments down to none it falls from 100 to 50); the net
// blocks a second the cleaner freed over the closed one-second windows, smoothed, 0 until one
// closed (measured); the tokens left as of its last refill, below 0 in debt; the net blocks, at
// most 0, the closed windows carry into the open one; the chunks whose next write it holds back,
// which stop their connections being read; and the blocks the cleaner freed and those its copies,
// checkpoints and merges spent in the open window, with its age. All 0 while the store does not serve.
type Admission struct {
	Charging     bool      `json:"charging"`
	Measured     bool      `json:"measured"`
	SharePercent uint32    `json:"share_percent"`
	RatePerSec   uint64    `json:"rate_blocks_per_s"`
	Tokens       float64   `json:"tokens_blocks"`
	Carry        float64   `json:"carry_blocks"`
	Held         uint32    `json:"held_chunks"`
	WindowFreed  uint64    `json:"window_freed_blocks"`
	WindowSpent  uint64    `json:"window_spent_blocks"`
	WindowAgeUs  core.Tick `json:"window_age_us"`
}

// LogFill is what filled a disk's log and what its cleaner and admission did about it: the blocks
// its used segments hold, against its live blocks (fill_blocks), and ⌊its blocks × the strictest
// write_limit of a pool with a member on it⌋, 0 while it holds none, which admission compares with
// fill_blocks plus the disk's share of the pool's grants, never with used_blocks; the first victim of the
// cleaner's last pass and its age, 0 for none since the store opened; while no pass runs, room is
// short and no segment is a candidate, the reason that keeps the most segments from the cleaner (as
// inspect's cleaner view names it), with their count; the index with the lowest replay point in the
// newest checkpoint, and that point; why admission last refused a write ("write_limit", or "no
// room" for writes failed for want of a free segment) and its age, "" for never; and the checkpoints
// that failed since the store opened, each tried again, and the last one's age.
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

	FailedCheckpoints     uint64    `json:"failed_checkpoints"`
	CheckpointFailedAgeUs core.Tick `json:"checkpoint_failed_age_us"`
}

// text is the fill, cleaner, admit and checkpt lines of explain disk for d, none before its log opens.
func (f LogFill) text(d DiskStatus, ago func(int64) string) string {
	if f.UsedBlocks == 0 {
		return ""
	}
	s := fmt.Sprintf("fill     %d live blocks; its used segments hold %d of its %d", d.Fill, f.UsedBlocks, d.Blocks)
	if f.LimitBlocks != 0 {
		s += fmt.Sprintf("; write_limit refuses writes once its live blocks and its share of the pool's grants reach %d, not its used segments", f.LimitBlocks)
	}
	s += fmt.Sprintf("; room %d outside the reserve\n", d.Room)
	switch {
	case f.NoVictim != "":
		s += fmt.Sprintf("cleaner  no victim: %d segments %s", f.NoVictimSegments, f.NoVictim)
		if f.FloorIndex != "" {
			s += fmt.Sprintf("; the newest checkpoint's lowest replay point is %s's, LSN %d", f.FloorIndex, f.FloorIndexLSN)
		}
		s += "\n"
	case f.Victim != 0:
		s += fmt.Sprintf("cleaner  last victim segment %d, picked at %s\n", f.Victim, ago(int64(f.VictimAgeUs)))
	}
	switch f.Refused {
	case chunkstore.RefusedLimit:
		s += fmt.Sprintf("admit    last refused a write past write_limit at %s\n", ago(int64(f.RefusedAgeUs)))
	case chunkstore.RefusedUnheard:
		s += fmt.Sprintf("admit    last had a write wait at %s, for mounts the control plane had not heard from\n", ago(int64(f.RefusedAgeUs)))
	case chunkstore.RefusedRoom:
		s += fmt.Sprintf("admit    last failed writes for want of a free segment at %s\n", ago(int64(f.RefusedAgeUs)))
	}
	if f.FailedCheckpoints > 0 {
		s += fmt.Sprintf("checkpt  %d failed since the disk opened, the last at %s\n", f.FailedCheckpoints, ago(int64(f.CheckpointFailedAgeUs)))
	}
	return s
}

// LogSpace is a disk log's room: its segments free (the reserve included), its reserve, the
// reserve segments lent to ordinary rounds since one was last free outside it, the manifest naming
// pending ("" none, "if room" for the replay floor, "strict" for a Raft shard, which stalls ordinary
// rounds for room once nothing is left to lend), whether items wait for room, the missing lists its
// store is persisting, and its LSNs: the newest durable record, the manifest a durable segment header
// names, which a restart loads, and the replay points of the oldest manifest a restart may load,
// below which the cleaner may take a segment, and of the newest durable one; Full while the store
// is full (chunkstore.Store.Full), for a decision or, with DecisionRoom, for a recovery copy, DecisionRoom while a PG's decision may open a segment, and Queued
// the items queued on its lanes, which a write waits behind, and StalledUs how long items have waited for room with nothing made
// durable meanwhile, 0 while none waits.
type LogSpace struct {
	FreeSegments    uint32    `json:"free_segments"`
	ReserveSegments uint32    `json:"reserve_segments"`
	LentSegments    uint32    `json:"lent_segments"`
	Naming          string    `json:"naming" name:"no"`
	Stalled         bool      `json:"stalled"`
	Persisting      uint32    `json:"persisting_missing_lists"`
	DurableLSN      uint64    `json:"durable_lsn"`
	NamedLSN        uint64    `json:"named_lsn"`
	FloorLSN        uint64    `json:"replay_floor_lsn"`
	NewestReplayLSN uint64    `json:"newest_replay_lsn"`
	Full            bool      `json:"full"`
	DecisionRoom    bool      `json:"decision_room"`
	Queued          uint32    `json:"queued_items"`
	StalledUs       core.Tick `json:"stalled_us"`
}

// ReplayFloor is what holds a disk's replay floor and what waits on it: the oldest write durable
// but not mapped, as a gated write its PG has not decided is, past which no checkpoint moves the
// floor (Held, whether gated, its PG and age, and whether its record failed to read when the store went to log it again), the log bytes the store's own writes made durable
// since it, relogs and cleaning aside (since the store opened, for a write replay held), the segments and chunk slots the
// cleaner keeps for the floor, whether the store is short of clean_free while they wait, and the
// disk's replay window, max_replay_bytes. Lost is the LSN of a durable record past the floor that
// the store's last replay could not read, 0 for none, and LostPGs the disk's PGs that answer
// peering as lost, from a replay that passed such a record, until each persists its next decision.
type ReplayFloor struct {
	Held         bool      `json:"held"`
	Gated        bool      `json:"gated"`
	Unreadable   bool      `json:"unreadable,omitempty"`
	Pool         uint32    `json:"pool"`
	PG           uint32    `json:"pg"`
	AgeUs        core.Tick `json:"age_us"`
	LagBytes     uint64    `json:"lag_bytes"`
	Segments     uint32    `json:"waiting_segments"`
	Slots        uint32    `json:"waiting_slots"`
	CleanerShort bool      `json:"cleaner_short"`
	WindowBytes  uint64    `json:"window_bytes"`
	Lost         uint64    `json:"lost_lsn,omitempty"`
	LostPGs      []PGName  `json:"lost_pgs,omitempty"`
}

// lostText is explain disk's line on a lost record its store's replay passed, "" for none.
func (f *ReplayFloor) lostText() string {
	if f.Lost == 0 && len(f.LostPGs) == 0 {
		return ""
	}
	s := "lost     an earlier replay passed a durable record it could not read; "
	if f.Lost != 0 {
		s = fmt.Sprintf("lost     replay passed a durable record at LSN %d it could not read; ", f.Lost)
	}
	if len(f.LostPGs) == 0 {
		return s + "every PG of the disk has decided since, listing it for what it may lack\n"
	}
	names := make([]string, len(f.LostPGs))
	for i, p := range f.LostPGs {
		names[i] = fmt.Sprintf("%d.%d", p.Pool, p.PG)
	}
	if len(names) == 1 {
		return s + fmt.Sprintf("PG %s answers peering as lost until it persists its next decision, which waits for another member of each interval the disk was up in and lists it for what it may lack\n", names[0])
	}
	return s + fmt.Sprintf("PGs %s answer peering as lost until each persists its next decision, which waits for another member of each interval the disk was up in and lists it for what it may lack\n", strings.Join(names, ", "))
}

// text is the explain line of a store whose admission charges writes or holds one back, "" otherwise.
func (a *Admission) text() string {
	if !a.Charging && a.Held == 0 {
		return ""
	}
	what := "charges writes"
	if a.Held > 0 {
		what = fmt.Sprintf("holds back the next write of %s", count(int(a.Held), "chunk"))
	}
	return fmt.Sprintf("admit    %s: %.0f tokens left at %d%% of the %d blocks/s the cleaner nets, carrying %.0f; its open window, %s old, freed %d blocks and spent %d\n",
		what, a.Tokens, a.SharePercent, a.RatePerSec, a.Carry, us(a.WindowAgeUs), a.WindowFreed, a.WindowSpent)
}
