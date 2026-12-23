package trace

// PurgeStep is a step of OutPurge.
type PurgeStep uint64

// Purge steps. A step of a group rather than of a file has ino 0.
const (
	// PurgeTxn: index i session, the i-th Txn of the log's entry at index applied, by a mount of
	// session, 0 for a server's own. What it left of each file it names follows.
	PurgeTxn PurgeStep = iota + 1
	// PurgeSize: size links 0, a file's size and its links.
	PurgeSize
	// PurgeAlloc: end hole holeEnd, the chunks its allocation holds.
	PurgeAlloc
	// PurgeGone: 0 0 0, a file's keys gone.
	PurgeGone
	// PurgeEntry: start end settles, its purge entry; PurgeEntryHole follows.
	PurgeEntry
	// PurgeEntryHole: hole holeEnd 0, the entry's hole.
	PurgeEntryHole
	// PurgeNoEntry: 0 0 0, no purge entry pending.
	PurgeNoEntry

	// PurgeBegins: session 0 0, a session in the control plane's table from now on.
	PurgeBegins
	// PurgeFences: session version 0, the control plane fences a session in version of its table.
	PurgeFences
	// PurgeTable: version acked 0, a server's session table and its newest acknowledged version.
	PurgeTable

	// PurgeOwns: term 0 0, a server owns a group's files in term, its registry empty, its grace period begun.
	PurgeOwns
	// PurgeGraceEnds: term 0 0, that grace period over.
	PurgeGraceEnds
	// PurgeOpen: session mount registered, an open answered, registered 0 for a file with no link.
	PurgeOpen
	// PurgeReopen: session mount 0, an open registered again.
	PurgeReopen
	// PurgeReclaimed: session term counted, the end of a session's re-registration.
	PurgeReclaimed
	// PurgeClose: session mount 0, an open deregistered.
	PurgeClose
	// PurgeLeft: session mount 0, an open dropped as its session's fence is acknowledged.
	PurgeLeft

	// PurgeDrain: id waits 0, a drain begun that waits on so many mounts.
	PurgeDrain
	// PurgeCounted: session id mark, a mount's answer to drain id counted.
	PurgeCounted
	// PurgeUncounted: session id mark, one that counts for no drain.
	PurgeUncounted

	// PurgeRun: i n start, a file's entry taken as the i-th of a run of n, its punches from byte start.
	PurgeRun
	// PurgePunch: chunk<<32|offset token floor, a punch asked of the host.
	PurgePunch
	// PurgePunched: token ok 0, its answer.
	PurgePunched
	// PurgeProgressed: again ok 0, the Txn that records progress answered: ok as its check held, again as the purger goes on in the entry.
	PurgeProgressed
	// PurgeRemoved: ok 0 0, the Txn that removes a run answered.
	PurgeRemoved
	// PurgeAbandoned: 0 0 0, a run given up once its punches were answered.
	PurgeAbandoned
	// PurgeDropped: term 0 0, the purger of term gone, its term or its shard's lead over.
	PurgeDropped
)
