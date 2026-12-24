package ops

// Inspect is one disk read with its daemon stopped, at Wall: the records its recovery erased as
// a crash's torn tail, the first record it passed as lost that its index may miss (0 for none), the lost records a
// node's start would give up for good, the disk, the PGs and MetaStore replicas it holds, and each chunk its PGs'
// missing lists name. It holds only what the disk can say: what lives in a node's table or memory
// (the node, its map, roles, intervals, leaders) is absent, not zero.
type Inspect struct {
	Schema   string           `json:"schema" name:"no"`
	Wall     string           `json:"wall" name:"no"`
	Torn     uint32           `json:"torn_records"`
	LostLSN  uint64           `json:"lost_lsn"`
	GaveUp   []InspectLost    `json:"records_given_up"`
	Disk     InspectDisk      `json:"disk"`
	PGCount  uint32           `json:"pg_count"`
	Chunks   uint32           `json:"chunks"`
	Members  []InspectMember  `json:"members"`
	Replicas []InspectReplica `json:"replicas"`
	Listed   []Listed         `json:"listed"`
	Cleaner  InspectCleaner   `json:"cleaner"`
}

// InspectLost is a lost log record and a block, of 4 KiB from the start of the device, that may have held it.
type InspectLost struct {
	LSN   uint64 `json:"lsn"`
	Block uint64 `json:"block"`
}

// InspectCleaner is the disk's log as recovery left it, as its cleaner would judge it: its room,
// each lane's open segment and the blocks left in it, how many segments each reason keeps from the
// next pass ("candidate" for those it may take), and each segment that is not free with its state,
// stream, live blocks, newest record's LSN, what copying or rewriting it would cost once known, and
// the reason.
type InspectCleaner struct {
	Space    LogSpace         `json:"log_space"`
	Lanes    []CleanerLane    `json:"lanes"`
	Why      []CleanerCount   `json:"why"`
	Segments []CleanerSegment `json:"segments"`
}

// CleanerLane is a log lane, the segment it has open (0 for none) and the blocks left in it.
type CleanerLane struct {
	Lane       string `json:"lane" name:"no"`
	Segment    uint32 `json:"segment"`
	RoomBlocks uint32 `json:"room_blocks"`
}

// CleanerCount is how many segments a reason keeps from the cleaner's next pass.
type CleanerCount struct {
	Why      string `json:"why" name:"no"`
	Segments uint32 `json:"segments"`
}

// CleanerSegment is a segment that is not free as the cleaner would judge it.
type CleanerSegment struct {
	Segment uint32 `json:"segment"`
	State   string `json:"state" name:"no"`
	Stream  string `json:"stream" name:"no"`
	Live    uint32 `json:"live_blocks"`
	Newest  uint64 `json:"newest_lsn"`
	Cost    uint64 `json:"cost_blocks"`
	Why     string `json:"why" name:"no"`
}

// InspectDisk is the disk as its superblock and recovered log say; Fill counts the mapped versions
// of blocks, not those of the writes replay holds, which only the next decision maps.
type InspectDisk struct {
	Path    string `json:"path" name:"yes"`
	Device  uint64 `json:"device,string" name:"yes"`
	Log     uint64 `json:"log,string" name:"no"`
	Blocks  uint64 `json:"blocks"`
	Reserve uint64 `json:"reserve_blocks"`
	Fill    uint64 `json:"fill_blocks"`
	// OpenInFree are the lanes the recovered log has open in a segment it marks free, and
	// FreeUnderHeader its free segments whose first block still holds its header at the loaded
	// manifest's NextSeq or more, which the next start would take for used segments: both are
	// inconsistencies of the log (issue #76), [] on a sound disk.
	OpenInFree      []InspectLane `json:"lanes_open_in_free_segments"`
	FreeUnderHeader []uint32      `json:"free_segments_under_current_headers"`
}

// InspectLane is a log lane and the segment it has open.
type InspectLane struct {
	Lane    uint32 `json:"lane"`
	Segment uint32 `json:"segment"`
}

// InspectMember is a PG the disk persisted a decision for or holds a chunk of, numbered under
// Inspect.PGCount: the newest interval whose decision it persisted and the writes logged since
// that replay found past the disk's last checkpoint, held for the next decision to settle.
type InspectMember struct {
	Pool          uint32 `json:"pool"`
	PG            uint32 `json:"pg"`
	Decided       uint32 `json:"decided"`
	SinceDecision uint32 `json:"writes_since_decision"`
}

// InspectReplica is a MetaStore replica the disk holds, as its runs and Raft records restore it:
// its durable hard state, its last index and the base its runs hold.
type InspectReplica struct {
	Group  uint64 `json:"group"`
	ID     uint64 `json:"id"`
	Term   uint64 `json:"term"`
	Vote   uint64 `json:"vote"`
	Commit uint64 `json:"commit"`
	Last   uint64 `json:"last_index"`
	Base   uint64 `json:"base_index"`
}
