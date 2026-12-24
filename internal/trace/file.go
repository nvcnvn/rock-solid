package trace

// FileStep is a step of OutFile. Where w is dirty, it is 1 when the mount holds writes of the file no commit carried.
type FileStep uint64

// File steps.
const (
	// FileOpening: 0 0, an open sent to the file's owner.
	FileOpening FileStep = iota + 1
	// FileOpened: 0 dirty, a handle handed out.
	FileOpened
	// FileReleased: 0 dirty, a handle released, dirty before what the last release drops.
	FileReleased
	// FileSent: end start<<1|dirty, a write of the bytes from start to end sent to its chunks' primaries.
	FileSent
	// FileUnwritten: end start<<1|dirty, one that failed, or whose session the mount left.
	FileUnwritten
	// FileWrote: end start<<1|dirty, a write acknowledged.
	FileWrote
	// FileBuffered: end start<<1|dirty, a write taken into the write-back buffer, acknowledged.
	FileBuffered
	// FileRaise: size was, a Txn sent that raises the allocation and, over was, the size to that of the writes so far, with no mtime. A FileCommitted answers it.
	FileRaise
	// FileCommit: size was, a Txn sent that commits the writes so far, setting size where it finds was.
	FileCommit
	// FileCommitted: size dirty, its answer taken.
	FileCommitted
	// FileRefused: step dirty, a Txn or read recorded as step refused: it changed nothing.
	FileRefused
	// FileLost: 0 dirty, the mount's claim on the writes no commit carried given up, their handles told.
	FileLost
	// FileFlushed: 0 dirty, the end of a chunk write of all the write-back buffer held.
	FileFlushed
	// FileSync: id dirty, a FLUSH or FSYNC taken, with 2 beside dirty for a WRITE that syncs, right after its FileWrote:
	// the write is answered with the sync.
	FileSync
	// FileSynced: id dirty, one answered with no error.
	FileSynced
	// FileUnsynced: id dirty, one answered with an error.
	FileUnsynced
	// FileTruncate: size was, a Txn sent that sets a caller's size and leaves a purge entry past it,
	// was the size the mount compared it with.
	FileTruncate
	// FileResize: as FileTruncate, but it leaves none: the file grows, or has nothing allocated to cut.
	FileResize
	// FileTruncated: size dirty, the answer of either taken.
	FileTruncated
	// FileTimes: size was, a Txn sent that sets a caller's mtime and commits the writes so far.
	FileTimes
	// FileTimed: size dirty, its answer taken.
	FileTimed
	// FileLocked: mode dirty, the session's lock key taken, mode as meta.Holder has it.
	FileLocked
	// FileSettled: mode dirty, a key found held, a predecessor's or one whose answer was lost.
	FileSettled
	// FileRekeyed: mode dirty, the key's mode changed.
	FileRekeyed
	// FileLockShared: mode dirty, a lock granted under the key the session holds.
	FileLockShared
	// FileUnlockShared: left dirty, a lock let go of that leaves the key as it is, and how many owners
	// hold one then, but for one whose release of the key runs.
	FileUnlockShared
	// FileUnlock: 0 dirty, a release of the key starts.
	FileUnlock
	// FileKept: 0 dirty, it ends with the key kept for another process of the mount.
	FileKept
	// FileFree: 0 dirty, a Txn sent that deletes the key.
	FileFree
	// FileUnlocked: 0 dirty, its answer taken, or the key found gone.
	FileUnlocked
	// FileDrain: term|drain<<32 dirty, the answer to a drain asked by the owner of term sent, with 2 beside dirty when it was
	// asked for a settle, which cuts none.
	FileDrain
	// FileDrained: size cut, the attributes read with that answer taken, cut 1 when they show a truncate's purge pending.
	FileDrained
	// FileAdopted: lost dirty, a successor took over the mount and its handles of the file, lost 1 when it tells one that writes are lost.
	FileAdopted
	// FileFenced: 0 0, the session fenced, with ino 0.
	FileFenced
	// FileSettles: end stale<<1|write, a Txn sent that has the bytes in the file's gap settled, found up to
	// byte stale, for a write up to byte end, or, write 0, a call that sets the size to end.
	FileSettles
	// FileResends: first request, a Txn sent under the replay key of a request that session first sent, with ino 0.
	FileResends
	// FileUnanswered: step dirty, a Txn recorded as step ended with no answer that says whether it changed anything.
	FileUnanswered
	// FileUndone: size dirty, the kernel's truncate after a failed direct write taken, which leaves the node's uncommitted writes no size past size.
	FileUndone
	// FileShown: 0 dirty, a LOOKUP or GETATTR answered while the session's lease has run out, which no mount may do.
	FileShown
	// FileGapSettled: end dirty, the answer of a FileSettles taken that put the entry, end as there.
	FileGapSettled
	// FileGone: 0 dirty, a sync found the file freed, as its owner may once the session is fenced and no name is left,
	// and has nothing to commit.
	FileGone
)
