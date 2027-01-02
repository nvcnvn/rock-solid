package trace

// PurgeStep is a step of OutPurge.
type PurgeStep uint64

// Purge steps. A step of a group rather than of a file has ino 0.
const (
	// PurgeTxn: index i|term<<32 session|request<<32, the i-th Txn of the log's entry of term at index applied,
	// of the request its replay key names and the session that one was first sent under, 0 with no key. What it
	// left of each file it names follows.
	PurgeTxn PurgeStep = iota + 1
	// PurgeSize: size links ctime, what a file has of each.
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
	// PurgeNoEntries: first last 0, no purge entry pending of any file from first to last.
	PurgeNoEntries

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
	// PurgeAsks: session mount 0, a create applied whose Txn asks for the create's open.
	PurgeAsks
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

	// PurgeRun: i n start, a file's entry taken as the i-th of a run of n, its punches from byte start.
	PurgeRun
	// PurgePunch: chunk<<32|offset token floor<<32|incarnation, a punch asked of the host.
	PurgePunch
	// PurgePunched: token ok 0, its answer.
	PurgePunched
	// PurgeStays: chunk 0 0, a file's entry left on the list, out of its run, as its chunk's punch was not answered in time.
	PurgeStays

	// PurgeWrote: end 0 0, a run's own write of a file up to byte end reached the chunk's store.
	PurgeWrote
	// PurgeLanded: chunk<<32|offset incarnation token, a punch reached a store, which took it or, token 0, refused it.
	PurgeLanded
	// PurgeFresh: chunk 0 0, the store of a file's chunk restarted: it knows no purger's term.
	PurgeFresh
)
