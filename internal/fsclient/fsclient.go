// Package fsclient is the daemon's sans-IO half of one FUSE mount: the Machine, decoded requests in
// and MetaStore reads and Txns, chunk-client calls and FUSE replies out, and the Mount that makes
// those calls through a meta.Client and a chunk client, request frames in and actions and reply
// frames out.
package fsclient

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// The errnos the machine answers with.
const (
	EPERM        fuseproto.Errno = 1
	ENOENT       fuseproto.Errno = 2
	EIO          fuseproto.Errno = 5
	ENXIO        fuseproto.Errno = 6
	E2BIG        fuseproto.Errno = 7
	EACCES       fuseproto.Errno = 13
	EEXIST       fuseproto.Errno = 17
	ENOTDIR      fuseproto.Errno = 20
	EISDIR       fuseproto.Errno = 21
	EINVAL       fuseproto.Errno = 22
	EFBIG        fuseproto.Errno = 27
	ENOSPC       fuseproto.Errno = 28
	ERANGE       fuseproto.Errno = 34
	ENAMETOOLONG fuseproto.Errno = 36
	ENOTEMPTY    fuseproto.Errno = 39
	ENODATA      fuseproto.Errno = 61
	EPROTO       fuseproto.Errno = 71
	EOPNOTSUPP   fuseproto.Errno = 95
	ESTALE       fuseproto.Errno = 116
)

// oExcl and oTrunc are open(2)'s O_EXCL and O_TRUNC.
const (
	oExcl  = 0o200
	oTrunc = 0o1000
)

// NameMax is the longest name a directory entry takes.
const NameMax = 255

// maxRaise is the most chunks one raise of alloc_end adds.
const maxRaise = 16

// Config is a mount's volume and session.
type Config struct {
	Volume    uint32
	Pool      core.PoolID
	CaseIndex bool
	Session   uint64
	Mount     uint32
	// SlotLimit is where the volume's shard's slots end.
	SlotLimit uint32
	// Strict sets every timeout handed the kernel to 0.
	Strict bool
	// Grants are the node's space grants, which WRITEs are buffered under, up to WriteBack bytes of
	// the loop's pool; with none every WRITE goes through.
	Grants    *meta.GrantClient
	WriteBack int
	// Kept is where the write-back buffers outlive the daemon; with none they are of the loop's pool.
	Kept Kept
	// Size is the volume's size in bytes, which WRITEs may not extend its files past; 0 for none.
	Size uint64
	// Exported is that the kernel's connection has FUSE_EXPORT_SUPPORT, so that entries carry a
	// generation: without it the kernel holds inodes an older daemon gave generation 0.
	Exported bool
	// Trace takes the machine's records, trace.OutFile's; nil records none.
	Trace func(trace.Record)
	// syncAfter and mtimeStep are what a run of tests shortens the constants of the same names to.
	syncAfter core.Tick
	mtimeStep int64
}

// plants are bugs a test plants.
type plants struct {
	// raiseAfterWrite raises alloc_end after the chunk write past it rather than before.
	raiseAfterWrite bool
	// noIDBase starts a fenced session's chunk client numbering at 0, noAbandon leaves the old
	// client's parts in flight, dropRefused completes no chunk of a call the client refused, and
	// retryLasting sends again a Read answered with an error that lasts.
	noIDBase, noAbandon, dropRefused, retryLasting bool
	// entryCached gives a regular file's entry the attribute timeout, and attrPastLease gives every
	// timeout in full though the session lease ends sooner.
	entryCached, attrPastLease bool
	// staleKept drops the whole stale check: attributes fetched before the machine's own change,
	// or before a later request for the inode, are written as fetched.
	staleKept bool
	// lapsedAttrs answers a LOOKUP or GETATTR while the session lease has lapsed.
	lapsedAttrs bool
	// readPastWrite sends a READ without waiting for the WRITEs of its bytes sent before it,
	// resentUnsorted serves the requests the kernel resent in the order it resent them, and
	// lastingMissing takes a Read answered with an error that lasts as finding no key.
	// oldestResending names an oldest request while the kernel may resend a lower one (replay's neg-no-window).
	readPastWrite, resentUnsorted, lastingMissing, oldestResending bool
	// readFromBuffer answers a READ with the bytes the write-back buffer or its flush in flight holds,
	// not from the chunks once the flush is answered (neg-read-from-buffer).
	readFromBuffer bool
	// adoptedTrusted has a successor show the stored mtime of a file it adopts with no writes owed.
	adoptedTrusted bool
	// readTakenAsShown counts the first mtime a successor reads of a file as one its kernel was shown.
	readTakenAsShown bool
	// lastShownOnly keeps a change under an mtime set back off the last mtime shown alone, not off an earlier one
	// the kernel kept when it discarded an answer.
	lastShownOnly bool
	// statUnderLockStored shows a stat under a lock the stored mtime though reads are owed another (neg-set-times-stat).
	statUnderLockStored bool
	// noRegister registers no open at the owner, openUnheld holds an open's or CREATE's inode only
	// behind a release in flight, not until its registration is answered, fencedServed serves a
	// handle of a session the mount has left, and handOutStale hands out a handle for an open
	// registered under a session the mount has since left.
	noRegister, openUnheld, fencedServed, handOutStale bool
	// noReclaim re-registers none of the mount's open files when a new owner asks, and handOutFirst
	// marks no open in flight then, so the old owner's answer hands out its handle.
	noReclaim, handOutFirst bool
	// keepOnResume drops none of the kernel's pages on a resume, and writeLapsed sends a chunk write
	// while the lease has lapsed.
	keepOnResume, writeLapsed bool
	// noCut keeps the bytes a node wrote past a truncate's size when its drain takes the size
	// (neg-no-cut), extendOverPurge extends a file without waiting for its purge
	// (neg-extend-over-purge), and lateAskCuts cuts at every ask of a truncate's drain what the node
	// wrote since too (neg-drain-late-ask). replyCuts goes by the purge entry the reply shows
	// (neg-drain-reply-lost), and clockCtime gives a truncate the clock's ctime.
	// readPastPurge reads the node's writes past the size with no look at the purge entry
	// (neg-read-past-purge), and settleHides ends a read at the size beside a settle's entry too
	// (neg-read-settle-hides).
	noCut, extendOverPurge, lateAskCuts, replyCuts, clockCtime, readPastPurge, settleHides bool
	// replayCuts takes a cut answered from a predecessor's record for one made just now, which ends
	// the claim of the writes since (neg-replayed-cut), and interruptsCalls answers EINTR to any
	// interrupted call, though its Txn is on its way (neg-unlock-over-txn). replayShowsCut leaves the
	// claims made before a cut its record answers to the purge's drain (neg-replayed-cut-shown), and
	// replayReadsOnce ends claims by an entry the node found gone since (neg-replayed-cut-reads).
	replayCuts, interruptsCalls, replayShowsCut, replayReadsOnce bool
	// unsettled goes on over a gap that holds bytes (neg-extend-unsettled); lookOnce looks at what the
	// node held alone (neg-look-held); lookUnread trusts its hole (neg-look-unread); markHeld answers
	// a drain with the size it holds (neg-mark-held-size); settleCuts drops the claims
	// (neg-settle-cuts-claims); settlesOn finds bytes in every gap, so that a call settles for ever.
	unsettled, lookOnce, lookUnread, markHeld, settleCuts, settlesOn bool
	// silentFlush tells the owner nothing while a drain waits for a disk (neg-silent-flush),
	// and wordWedged says it does whenever a WRITE of the file is in flight, though the drain does
	// not wait for it (neg-word-wedged).
	silentFlush, wordWedged bool
	// flushesDir has a CREATE that truncates a file flush the file's bytes to its directory (#416).
	flushesDir bool
	// unclearedGrow adds chunks to a restored file as the disks hold them (neg-grow-uncleared);
	// clearUnversioned punches them at any version (neg-grow-unversioned); clearUnread trusts the
	// attributes held before the versions were read (neg-grow-unread); unheldShown reads a chunk
	// outside the allocation (neg-grow-reads-disk).
	unclearedGrow, clearUnversioned, clearUnread, unheldShown bool
	// noDrain and noMark are the shard's: its purger frees a range before the openers' drains
	// (neg-no-drain), and it keeps no mark of the records it drops (replay's neg-no-mark).
	// shortRead answers a READ of a page from 16 KiB on, every other one, empty, short of the size.
	noDrain, noMark, shortRead bool
	// noIncFence serves a resumed session before its incarnation is acknowledged
	// (neg-no-incarnation-fence).
	noIncFence bool
	// stateAfterReplies writes the mount's state after the replies of a pass rather than before.
	stateAfterReplies bool
	// dropEveryTake has a successor drop every adopted file at its take, whether or not the host
	// slept since its predecessor's state.
	dropEveryTake bool
	// failedOpenKept keeps the handle a resent OPEN or CREATE that fails handed out at its first send,
	// and lostReadShort answers a READ through a handle holding a loss empty rather than failing it.
	failedOpenKept, lostReadShort bool
	// lossToOwnOnly sets a failed flush's EIO on the flushing request's handle alone, lossToAll on
	// every handle of the mount, lossKept reports it at every FLUSH and FSYNC rather than once, and
	// flushDropped fails a flush the chunk client refused for want of pool rather than sending it
	// again. lateFsyncClean has a handle opened after a loss take none of it, and
	// lateReadServed reads a file with a loss no FSYNC reported, and reportTellsAll reads through a handle opened before another's FSYNC reported the loss.
	// leftForgetsLoss notes no loss as the mount's session ends.
	lossToOwnOnly, lossToAll, lossKept, flushDropped, lateFsyncClean, lateReadServed, reportTellsAll, leftForgetsLoss bool
	// refusedAcked answers a WRITE sent through that a disk refused for space as done, and
	// refusedCounted fails it but counts it for the size the next commit sets.
	// refusedSyncAcked is refusedAcked for a WRITE that syncs alone.
	refusedAcked, refusedCounted, refusedSyncAcked bool
	// answerClearsLater has a commit's answer clear the mark of the writes acknowledged since it
	// was sent too, and timesLeaveWrites a utimes leave the writes before it to a later commit.
	answerClearsLater, timesLeaveWrites bool
	// lateReadTaken stores the attributes a read brings over later ones taken while it was in flight,
	// and lateTxnTaken those the answer of the node's own Txn does.
	lateReadTaken, lateTxnTaken bool
	// keepsAtAnswer counts the page drop of an open as done once the open is answered, and keepsAlways
	// answers every open with keep_cache.
	keepsAtAnswer, keepsAlways bool
	// ctimeAlone has a rename's or setxattr's answer raise the held ctime and leave the rest as it was.
	ctimeAlone bool
	// cutUnmarked has the answer of the node's own call bring another node's cut unmarked, so an
	// extension does not wait for its purge.
	cutUnmarked bool
	// cutAsShown marks a truncate's own cut only where the node shows a size past it as the answer comes.
	cutAsShown bool
	// truncShownSkipped takes a truncate to the size of the node's own uncommitted writes for one
	// that changes nothing.
	truncShownSkipped bool
	// truncKeepsClaim leaves the node its claim on the size its own truncate committed.
	truncKeepsClaim bool
	// commitKeepsClaim leaves the node its claim on the size its own commit or raise stored while it wrote on.
	commitKeepsClaim bool
	// freesFirst has a release free the key before it commits the file's writes, and settleFreesFirst
	// the recall script's last daemon do so for the key its predecessor left.
	freesFirst, settleFreesFirst bool
	// raiseLetsGo has a write whose raise of the allocation is answered let go of the file before it
	// sends its data, so that a drain waiting for the file misses it. syncsNothing answers a FLUSH
	// or FSYNC with nothing committed, datasyncUnstamped an FDATASYNC of writes inside the size,
	// flushSkipped commits writes still in the write-back buffer, and
	// releaseDropsWrites ends the claim on what no flush committed at a file's last RELEASE.
	// releaseWaits answers a RELEASE only once its commit ended, and unheldForgets has a successor
	// release a handle whose RELEASE was answered with no word of the commit its file owes.
	// readersWait has the FLUSH of a handle opened read-only commit what others wrote.
	// goneKeeps releases no handle once the mount's connection ended.
	raiseLetsGo, syncsNothing, datasyncUnstamped, flushSkipped, releaseDropsWrites, releaseWaits, unheldForgets, readersWait, goneKeeps bool
	// lockUnacked frees a fenced session's lock keys before its fence is acknowledged, lockLocal
	// grants over a conflicting owner of the mount, locksDropped adopts no predecessor's lock, and
	// lockNoWriter writes lock keys that name no daemon, and leftForgotten keeps no lock of a
	// session the mount left, leftSticks never forgets one, flockReleaseLost lets go of no flock at its open file's RELEASE, and
	// lockFloorLost takes no lock floor from a lock request's scan, floorHandoffLost none from a
	// predecessor, and releaseFloorLost raises none when it unlocks a predecessor's lock, and
	// releaseFloorEarly raises it to the node's acknowledged version as its scan returns, and
	// downgradeFloorLost raises none when it lowers a predecessor's exclusive lock to shared, and
	// foundKeyOwned takes a predecessor's key the adopted state did not list for the daemon's own, and
	// settleLost never lowers a key a request left stronger than its owners need, and carriesOnce
	// lowers a key once one commit ended, without the writes other owners let go of meanwhile, and
	// releaseForgetsLoss lets go after a failed commit with the node's claim on its writes kept.
	// unsureTrusted answers a lock request from memory under an unsure key, unsureGranted grants a downgrade that another node's
	// key refuses under one, and unsureLeft settles no key a failed lock request may have left.
	lockUnacked, lockLocal, locksDropped, lockNoWriter, leftForgotten, leftSticks, flockReleaseLost, lockFloorLost, floorHandoffLost,
	releaseFloorLost, releaseFloorEarly, downgradeFloorLost, foundKeyOwned, settleLost, carriesOnce, releaseForgetsLoss bool
	unsureTrusted, unsureGranted, unsureLeft bool
	// succeedsUnseen serves before the node's session table shows the mount's predecessor gone, and
	// names no version that does.
	succeedsUnseen bool
	// lockKeepsAttrs takes a lock key without dropping the kernel's attributes of the file,
	// lockKeepsPages with the attributes dropped alone, never its pages,
	// lockKeepsKernelSize with the kernel asking for no attributes after the drop, lockSizeKnown with that request answered at the size
	// held, and lockAsksOnce with the first answer good, taken or not, lockZeroStored raises the size by a zero, lockAnswersOthers with others' attribute requests answered meanwhile, lockKeepsSize without dropping the daemon's own, so its READ judges by the size held before
	// the grant, truncHeldSize judges a SETATTR's resize by the size held, sizeOwn commits the node's own end as the size, below
	// another node's committed end, and appendAtKernel writes an O_APPEND WRITE at the offset the
	// kernel sent, and keyDropsAsked drops the kernel's attributes as a settle finds a key while
	// an attribute request of the file is in hand, and setBackUnseen takes a file whose mtime
	// another node set back after a write for unchanged.
	lockKeepsAttrs, lockKeepsPages, lockKeepsSize, lockKeepsKernelSize, lockSizeKnown, lockAsksOnce, lockZeroStored, lockAnswersOthers, truncHeldSize, sizeOwn, appendAtKernel, keyDropsAsked, setBackUnseen bool
	// ownUnchecked has a commit whose node keeps the kernel's mtime not compare the file's times, setattrKeepsSeen has a
	// SETATTR's answer count as one that drops the pages, and owedIsSeen has a kernel owed another mtime kept at its own.
	ownUnchecked, setattrKeepsSeen, owedIsSeen bool
	// piecesApart places each WRITE of an append at the end alone, and undoCuts takes the kernel's undoing
	// of a failed direct write for a program's truncate, undoFlagAlone only of one without O_DIRECT.
	piecesApart, undoCuts, undoFlagAlone bool
	// syncOwed counts a WRITE that syncs as answered once its bytes landed.
	syncOwed bool
	// stopBuffers buffers WRITEs on once the daemon is to stop.
	stopBuffers bool
	// listedLate buffers an append before a state lists it (neg-append-again).
	listedLate bool
	// leftKeepsGeneration leaves a session under the generation of its entries (neg-leave-keeps-generation).
	leftKeepsGeneration bool
	// The order of writes of a kept buffer, each rule left out (docs/design/kept-buffers.md): entryFirst sets an entry before
	// its bytes are in place (neg-entry-before-data), entryNoEnd drops the end of the writes with their bytes
	// (neg-entry-no-end), clearedAtSend ends the entry as its flush is sent (neg-clear-at-send), clearedUntold before the
	// state tells of its loss (neg-clear-before-loss), changedCommitClears as a commit's check fails
	// (neg-commit-changed-clears), and coveredKept leaves one whose size the store had already (neg-covered-kept).
	entryFirst, entryNoEnd, clearedAtSend, clearedUntold, changedCommitClears, coveredKept bool
	// behindJoins has a write join the chunk a flush in flight carries (neg-behind-joins), and behindCleared that flush's answer
	// let go of the chunk buffered behind it too (neg-behind-cleared).
	// refusedClears has a write the grant does not take let go of the chunks in flight.
	behindJoins, behindCleared, refusedClears bool
	// closedUnsettled closes a file at its owner with what it owes still buffered (neg-close-unsettled), sizeUnchecked has a
	// commit compare no size (neg-commit-size-unchecked).
	closedUnsettled, sizeUnchecked bool
	// entryNoCtime takes kept writes for newer than any truncate (neg-entry-no-ctime), endedKept those of a session that
	// ended for the next one's (neg-flush-new-session), and appendForgotten lists no append a predecessor placed
	// (neg-append-forgotten).
	entryNoCtime, endedKept, appendForgotten bool
	// startUnsized leaves the size out of what a mount's start takes from the volume's record, and
	// overQuota lets a write grow the volume past the room its last sum left.
	startUnsized, overQuota bool
	// noRegrow keeps a running mount's size when a sum's record read brings a larger one,
	// oldSizeCheck checks writes against the size the session started with, and ownOvershoot
	// leaves the mount's growth since its last sum out of the room.
	noRegrow, oldSizeCheck, ownOvershoot bool
}

// Machine serves one mount. Each request names its inodes by FUSE node ID, which is the inode ID.
type Machine struct {
	cfg     Config
	alloc   meta.Allocator
	nodes   map[uint64]*node
	handles map[uint64]*handle
	freeFh  []*handle
	// held is the inodes with handles under the session, which a new owner's re-registration names.
	held   []uint64
	nextFh uint64
	// unsyncedFiles are the files with writes to commit unasked, the first due first past unsyncedGone looked at
	// already, syncing how many such commits are under way, and wall the clock's time at the last request.
	unsyncedFiles []unsyncedFile
	unsyncedGone  int
	syncing       int
	wall          int64
	// files is the numbers of the file handles in handles, and changed is set when they, or whether
	// their files lost writes, change.
	files   []uint64
	changed bool
	// halted says that a state written in the middle of a step failed (tellNow): the kept area stays as a successor is to
	// find it, and the daemon sends nothing of the step.
	halted bool
	// ops are the requests in hand, the oldest first.
	ops     []*op
	free    []*op
	waits   map[uint64]wait
	next    uint64
	seq     uint64
	blocked []*op
	plant   plants
	// stopping is set once the daemon is to stop (quit).
	stopping bool
	// resending is set from a request the kernel resent after a restart until one it did not.
	resending bool
	// looked is the entry the last LOOKUP read, which an UNLINK or RMDIR of the name until its
	// until takes instead of reading it again, as the kernel looks a file's name up just before.
	// ponytail: one entry; a few when parallel unlinks in one directory miss it.
	looked struct {
		dir, child, mode uint64
		name             []byte
		until            core.Tick
	}
	// pool is the loop's, which READ replies and WRITEs waiting for a raise take their data from.
	pool core.BufPool
	// appends are the O_APPEND WRITEs placed and in hand, or not yet known to be answered.
	appends []placed
	// left is the session lease's time left at the call in hand, parked the READs whose
	// chunks, and the LOOKUPs and GETATTRs whose fetch, answered once it had run out, to read again
	// when it runs, and ran seq when it last ran again, before which every fetch is stale.
	left   core.Tick
	parked []*op
	ran    uint64
	// behind are the READs waiting for WRITEs of their bytes sent before them.
	behind []*op
	// grantBehind are the requests whose answers wait for a lock to be granted (behindGrant).
	grantBehind []*op
	// tick is the call in hand's ctx.Now, and lat the latencies of the kernel's requests finished in
	// the mount's open rate window.
	tick core.Tick
	lat  core.LatHist
	// wbBytes is the pool bytes the files' write-back buffers hold.
	wbBytes int
	use     usage
	// locks are the files the mount's lock owners hold or wait on, and sessions the newest
	// session table the node holds, once sessKnown, which says whose lock keys are free. lockVal
	// is the value of the lock keys the daemon writes, naming it among its session's daemons;
	// lockRng draws the waits before refusals, seeded by the session. floor is the newest lock
	// floor a lock request read (meta.LockFloor), which the mount's chunk writes and reads name.
	// inc is the incarnation a successor runs its resumed session under, incAt the version of the
	// first session table that lists it, and incWait set while an unlock or downgrade of a
	// predecessor's lock waits for that table. gen is the generation of the shard map the mount goes
	// by, which each metadata restore raises.
	locks        []*fileLocks
	sessions     chunkstore.SessionTable
	sessKnown    bool
	floor        uint64
	gen          uint64
	lockVal      []byte
	inc, incAt   uint64
	incWait      bool
	lockRng      *core.Rand
	locksRefused uint64
	// losses are the writes lost with no handle open to report it since the last Losses, and
	// lostFiles how many the machine ever counted. unreported are the losses no FSYNC reported,
	// and forgotten how many it let go of past MaxUnreported. forgottenCalls are the calls failed as meta.ErrForgotten.
	losses         []Loss
	unreported     unreportedList
	lostFiles      uint64
	forgotten      uint64
	forgottenCalls uint64
	failures       [causes]failures
	// gone is set once the kernel ended the mount's connection (Gone).
	gone bool
	// leftLocks are the locks owners took under a session the mount has left: the fence freed
	// their keys, but each owner's process relies on its lock until it lets go, and may write
	// meanwhile through a file it opens under the next session, so the mount changes nothing.
	leftLocks []Lock
	// firstSent are the sessions the mount left with requests in hand, lastID the highest number of
	// a request the machine took.
	firstSent []FirstSent
	lastID    uint64
	// unordered is set once the kernel numbered a request below one the mount took before it.
	unordered bool
}

type op struct {
	req fuseproto.Request
	now int64
	// since is when the machine took it.
	since core.Tick
	seq   uint64
	// step is where the request is; pending counts the answers it waits for.
	step    int
	pending int
	// writing is set while a chunk write or punch of its own is in flight, chunk its lowest chunk
	// not landed. ponytail: a punch of more than two chunks landing out of order may name one that
	// landed; keep a set if an operator is ever misled.
	writing bool
	chunk   uint32
	got     [4]got
	scan    []meta.KV
	vbuf    []byte
	names   []byte
	data    []byte
	reply   []byte
	// buf holds a READ's reply or a WRITE's data, off the Go heap; data aliases a WRITE's. src
	// holds what a COPY_FILE_RANGE, copy, read while it writes it.
	buf   core.IOBuf
	src   core.IOBuf
	copy  bool
	fetch uint64
	// rides is a LOOKUP or GETATTR whose fetch went stale waiting for another's later one, to
	// take its answer; woken one given it, or left without one, to run again.
	rides, woken bool
	// purgeAt is the sequence at which its read of the file's purge entry was sent.
	purgeAt uint64
	// cleared is its file's as readLeft read the purge entry.
	cleared uint64
	// resolved is a LOOKUP that has read its entry; again a request retried after a check failed;
	// lost a FLUSH or FSYNC that commits and then answers its handle's lost writes' EIO. writes is the
	// node's count of writes the commit was built with, and wctime the ctime of the attributes a
	// WRITE was sent or buffered under; quits marks a commit Quit started,
	// syncs one SyncUnsynced did.
	resolved bool
	again    bool
	lost     fuseproto.Errno
	over     uint64
	ask      meta.DrainAsk
	omode    uint64
	writes   uint64
	quits    bool
	syncs    bool
	fields   [6]meta.Field
	wctime   int64
	child    uint64
	mode     uint64
	fresh    bool
	slot     uint32
	attr     meta.Attr
	mreq     meta.Request
	// session is the mount's when it took the request.
	session uint64
	fs      meta.FS
	errno   fuseproto.Errno
	// asked is a CREATE that asked for its opener's credentials, or a SETATTR for its call, known that it has them in creds;
	// trunc one with O_TRUNC that truncates the file it opens as a SETATTR of size 0 would.
	asked, known, trunc bool
	// opens is a resent CREATE that opens the file its name holds before it would make one, under
	// the second replay ID, whose record may be its first send's truncate.
	opens bool
	// placed is set once an O_APPEND WRITE has its offset, sent by the kernel at from, and by it at
	// low the first of its call the mount placed; from is also the size a SETATTR through a handle came with.
	placed    bool
	from, low uint64
	// write is an FSYNC made of a WRITE, which its answer answers (syncWrite).
	write bool
	// carry is a SETATTR of times that commits the node's writes acknowledged before it.
	carry bool
	// cuts is a call whose Txn cuts the file below the size the node showed as it was built, which may leave a purge.
	cuts  bool
	creds Creds
	// xval is a SETXATTR's value.
	xval []byte
	// anc is a rename's ancestors of its new parent, climb the next to read, and waitP whether
	// its read is out.
	anc   []meta.Ancestor
	climb uint64
	waitP bool
	// local is the errno a resent request decided before its probe, settled one the store
	// recorded an answer of, and replayed one its replay record answered. copied is one whose Txn
	// went again, so that a copy of it may reach the store later, and earlier one whose record is of a Txn it built before
	// its last. rebuilt counts how often it was built again, from other attributes, beside such a copy.
	local                              fuseproto.Errno
	settled, replayed, copied, earlier bool
	rebuilt                            uint64
	// traced is the file of its Txn in flight that a trace has a record of, 0 for none, and
	// tracedAs that record's step; under is the session a trace has o's steps under, the mount's
	// when o came or, later, when it last sent a Txn or an open. twice is set once that Txn, having no
	// replay key, went again: the first copy may be what fails the second's check.
	traced, under uint64
	twice         bool
	tracedAs      trace.FileStep
	// opening is the file whose open of o's in flight a trace has a record of, 0 for none.
	opening uint64
	// rereads counts a pieced read's reads again from its head.
	rereads int
	// flush is set while a flush of its file's buffer that it sent is in flight, failed with flushErr; granting once its WRITE asked the grant to buffer it; sized once
	// its growth of a file counted against the volume's size.
	flush, granting, sized bool
	flushErr               fuseproto.Errno
	cause                  cause
	look                   look
	clear                  clearing
	// lmode is the mode a lock request gives the session's key, under lsess; intr is set once the
	// kernel interrupts it, carried the turn of the file's locks when the last commit it waited for
	// before weakening the key began (carry), 0 for none, dropped once it dropped its owner's flock
	// until the key settles, and retrying once a settle of the key goes again after a refusal that
	// clears (settleAgain); lpoll is how long a SETLKW held out by another session waits to read
	// the keys again, and ppoll how long an extension has waited polling its file's pending purge entry.
	lmode byte
	// kept is granted's, while the grant waits for its file's drop.
	kept bool
	sizing
	lsess    uint64
	intr     bool
	carried  uint64
	alone    bool   // its commit fails if another node changed the file since the attributes it was built from
	left     uint64 // the inode stepReread or stepShown reads
	unheard  bool   // a new owner asked for the opens since a CREATE that cuts its file registered it
	dropped  bool
	ended    bool // a lock request that is done, though still listed while those behind it run
	retrying bool
	lpoll    core.Tick
	ppoll    core.Tick
}

// New is a mount's machine.
func New(cfg Config) *Machine {
	m := &Machine{cfg: cfg, nodes: map[uint64]*node{}, handles: map[uint64]*handle{}, waits: map[uint64]wait{}}
	m.nodes[meta.RootInode] = &node{lookups: 1}
	return m
}

// SetSession makes session the one the replay keys of later requests name, as after a fence. It
// drops the old session's writes no commit carried. The one state write that names the new session tells of them and voids
// their entries, so that no successor flushes them under it: the old one's fence let another node write since.
func (m *Machine) SetSession(session uint64, out *Output) {
	left := session != m.cfg.Session
	held := m.held
	for _, ino := range held {
		n := m.nodes[ino]
		if left {
			m.dropped(n, ino)
		}
		lower(n, ino, 0, out)
		n.wrote = false
	}
	m.cfg.Session, m.held, m.changed = session, nil, true
	if left {
		m.dropLocks(out)
		m.newGeneration()
		m.tellNow()
	}
	for _, ino := range held {
		m.unbuffer(m.nodes[ino])
	}
}

// Pending is the requests in hand.
func (m *Machine) Pending() int { return len(m.ops) }

func (m *Machine) token(o *op, slot int, kind waitKind) uint64 {
	m.next++
	m.waits[m.next] = wait{o, slot, kind}
	o.pending++
	return m.next
}

func (m *Machine) newOp() *op {
	var o *op
	if k := len(m.free); k > 0 {
		o, m.free = m.free[k-1], m.free[:k-1]
		if o.step != 0 || o.pending != 0 || o.req.Unique != 0 {
			panic("fsclient: a request was changed after it ended")
		}
	} else {
		o = &op{buf: core.NoBuf, src: core.NoBuf}
	}
	o.since, o.under, o.session = m.tick, m.cfg.Session, m.cfg.Session
	m.ops = append(m.ops, o)
	return o
}

// done ends o; its reply is already out.
func (m *Machine) done(o *op) {
	if o.req.Opcode < opDrain {
		m.lat.Add(m.tick - min(o.since, m.tick))
	}
	if o.syncs {
		m.syncing--
	}
	for i, p := range m.ops {
		if p == o {
			m.ops = append(m.ops[:i], m.ops[i+1:]...)
			break
		}
	}
	for _, b := range [...]core.IOBuf{o.buf, o.src} {
		if b != core.NoBuf {
			m.pool.Free(b)
		}
	}
	*o = op{src: core.NoBuf, scan: o.scan[:0], vbuf: o.vbuf[:0], xval: o.xval[:0], anc: o.anc[:0], names: o.names[:0], reply: o.reply[:0], fs: o.fs, buf: core.NoBuf, creds: Creds{Groups: o.creds.Groups[:0]}}
	m.free = append(m.free, o)
}

func (m *Machine) fail(o *op, errno fuseproto.Errno, out *Output) {
	m.unanswered(o, trace.FileUnanswered)
	if (o.req.Opcode == fuseproto.OpWrite && !o.copy || o.write) && m.undoesWrite(o) {
		m.toUndo(o)
	}
	if m.fenced(&o.req) {
		errno, o.cause = EIO, causeSession
		m.refusedSync(o)
	} else if m.unsure(o) {
		m.probe(o, errno, out)
		return
	}
	var fh uint64
	if o.req.Opcode == fuseproto.OpOpen || o.req.Opcode == fuseproto.OpCreate {
		fh = m.resent(&o.req)
	}
	if o.req.Unique != 0 {
		m.synced(o, trace.FileUnsynced)
		m.countFailure(o, errno)
		out.Replies = fuseproto.AppendError(out.Replies, o.req.Unique, errno)
	} else if o.syncs {
		m.unsyncedFailed(o)
	} else if ownCommit(o) {
		if !o.quits && !m.plant.releaseForgetsLoss {
			m.commitLost(o, errno, out)
		}
	} else if fl := m.fileLocks(o.req.NodeID, lockKind(&o.req), false); fl != nil && locking(o) && o.req.LockOwner != 0 {
		// A close's unlock lets go as Linux does, and its key is settled after it (weaken).
		o.dropped = true
		if fl.releasing == o {
			fl.releasing = nil
		}
		m.granted(o, fl, false, out)
		return
	}
	m.end(o, out)
	if fh != 0 && !m.plant.failedOpenKept {
		m.unheld(fh, out)
	}
}

// interrupt fails the SETLK or SETLKW unique names with EINTR: at once while it waits on the file, or
// once its read or Txn in flight answers and it holds no lock. One already answered is gone. One
// that, when it would fail, unlocks, asks for no more than its owner holds or lowers the session's
// key runs to its end (uninterruptible), as Linux never blocks one: its process relies on no more
// than it asked for, so failing it would keep a lock nobody lets go of, or one meta no longer
// backs. That is judged then, not as the interrupt comes, since a request of the owner's ahead of
// it, an unlock or a flock upgrade, can make it an acquire meanwhile. A call on a name ends with
// EINTR in place of its next try (run).
func (m *Machine) interrupt(unique uint64, out *Output) {
	if m.plant.interruptsCalls {
		m.interruptAny(unique, out)
	}
	i := slices.IndexFunc(m.ops, func(o *op) bool {
		return o.req.Unique&^fuseproto.UniqueResend == unique&^fuseproto.UniqueResend
	})
	if i < 0 {
		return
	}
	o := m.ops[i]
	o.intr = true
	if o.req.Opcode != fuseproto.OpSetlkw && o.req.Opcode != fuseproto.OpSetlk {
		return
	}
	fl := m.fileLocks(o.req.NodeID, lockKind(&o.req), false)
	if o.pending == 0 && fl != nil && slices.Contains(fl.waiting, o) && !fl.uninterruptible(&o.req) {
		m.fail(o, EINTR, out)
	}
}

// interruptAny is the plant interruptsCalls.
func (m *Machine) interruptAny(unique uint64, out *Output) {
	for _, o := range m.ops {
		if o.req.Unique == unique && !locking(o) {
			out.Replies = fuseproto.AppendError(out.Replies, unique, EINTR)
			o.req.Unique = 0
		}
	}
}

func (m *Machine) empty(o *op, out *Output) {
	switch {
	case o.req.Unique == 0:
	case o.lost != 0:
		if o.write && m.undoesWrite(o) {
			m.toUndo(o)
		}
		m.synced(o, trace.FileUnsynced)
		o.cause = causeLost
		m.countFailure(o, o.lost)
		out.Replies = fuseproto.AppendError(out.Replies, o.req.Unique, o.lost)
	default:
		m.synced(o, trace.FileSynced)
		if o.write {
			out.Replies = fuseproto.AppendWrite(out.Replies, o.req.Unique, o.req.Size)
			break
		}
		out.Replies = fuseproto.AppendEmpty(out.Replies, o.req.Unique)
	}
	m.end(o, out)
}

// end ends o once its reply is out, handing its inode to the next request waiting for it.
func (m *Machine) end(o *op, out *Output) {
	m.unlock(o, out)
	write, commit, kernels, ino := o.req.Opcode == fuseproto.OpWrite, ownCommit(o), o.req.Unique != 0, o.req.NodeID
	grant := o.raises
	m.done(o)
	if write {
		m.wroteFile(ino, out)
	}
	if grant != nil {
		grant.pending--
		m.run(grant, out)
	}
	if commit {
		for _, fl := range slices.Clone(m.locks) {
			if fl.ino == ino {
				m.wake(fl, out)
			}
		}
		m.committedFile(ino, out)
	}
	if m.gone && kernels {
		m.releaseGone(out)
	}
}

// Request takes a decoded request read at wall-clock time now, in nanoseconds since the epoch;
// its frame need live only through the call.
func (m *Machine) Request(ctx *core.Context, now int64, r *fuseproto.Request, out *Output) {
	m.pool, m.tick = ctx.Pool, ctx.Now
	switch r.Opcode {
	case fuseproto.OpForget:
		m.forget(r.NodeID, r.NLookup)
		return
	case fuseproto.OpBatchForget:
		for i := range r.ForgetCount() {
			m.forget(r.Forget(i))
		}
		return
	case fuseproto.OpInterrupt:
		m.interrupt(r.Interrupted, out)
		return
	}
	m.letGo(r)
	m.seq, m.wall = m.seq+1, now
	m.resending = r.Unique&fuseproto.UniqueResend != 0
	o := m.newOp()
	o.req, o.now, o.seq = *r, now, m.seq
	o.names = append(append(o.names[:0], r.Name...), r.NewName...)
	o.req.Name, o.req.NewName = o.names[:len(r.Name):len(r.Name)], o.names[len(r.Name):]
	o.req.Data = nil
	if r.Opcode == fuseproto.OpSetxattr {
		o.xval = append(o.xval[:0], r.Data...)
	}
	if r.Opcode != fuseproto.OpLookup && r.NodeID != 0 {
		m.node(r.NodeID).last = m.seq
	}
	m.mutating(o)
	if h := m.handles[r.Fh]; h != nil && !mapped(r) {
		if n := m.nodes[h.ino]; n != nil && r.Opcode != fuseproto.OpRelease {
			n.returned(h)
		}
		if r.Opcode == fuseproto.OpWrite {
			direct := r.Flags&openDirect != 0 // Before any refusal, as the kernel undoes a refused one too (mayUndo).
			h.odirect, m.changed = direct, m.changed || h.odirect != direct
		}
	}
	if m.fenced(r) || len(m.leftLocks) > 0 && changes(r) {
		m.failFor(o, causeSession, EIO, out)
		return
	}
	if r.Opcode == fuseproto.OpRead || r.Opcode == fuseproto.OpWrite {
		h := m.handles[r.Fh]
		m.node(r.NodeID).transfer(r, now, h != nil && h.direct)
	}
	o.lost = m.lost(r)
	m.synced(o, trace.FileSync)
	if r.Opcode == fuseproto.OpFlush {
		m.unlockOwner(r.NodeID, r.LockOwner, 0, out)
	}
	if r.Opcode == fuseproto.OpSetlk || r.Opcode == fuseproto.OpSetlkw {
		o.dropped = m.dropFlock(r)
	}
	if r.Opcode == fuseproto.OpRelease {
		m.unlockOpenFile(r.NodeID, r.Fh, out)
	}
	if r.Opcode == fuseproto.OpRelease && r.OpFlags&fuseproto.ReleaseFlockUnlock != 0 && !m.plant.flockReleaseLost {
		m.unlockOwner(r.NodeID, r.LockOwner, meta.LockFlock, out)
	}
	if r.Opcode == fuseproto.OpWrite {
		m.write(o, r.Data, out)
		return
	}
	m.run(o, out)
}

// ReadDone answers Read token with the keys found and their values, which need live only through the call.
func (m *Machine) ReadDone(ctx *core.Context, token uint64, kvs []meta.KV, out *Output) {
	m.pool, m.tick = ctx.Pool, ctx.Now
	w, ok := m.waits[token]
	if !ok {
		return
	}
	delete(m.waits, token)
	o := w.o
	o.pending--
	ino, dir := attrWait(o)
	if w.slot == attrSlot {
		m.tookScan(o, kvs)
	} else if w.slot < 0 {
		for _, kv := range kvs {
			start := len(o.vbuf)
			o.vbuf = append(append(o.vbuf, kv.Key...), kv.Value...)
			o.scan = append(o.scan, meta.KV{Key: o.vbuf[start : start+len(kv.Key)], Value: o.vbuf[start+len(kv.Key) : len(o.vbuf)]})
		}
	} else if len(kvs) > 0 {
		start := len(o.vbuf)
		o.vbuf = append(o.vbuf, kvs[0].Value...)
		o.got[w.slot] = got{o.vbuf[start:len(o.vbuf):len(o.vbuf)], true}
	} else {
		o.got[w.slot] = got{}
	}
	if o.look.busy {
		m.lookDone(o, out)
		return
	}
	m.run(o, out)
	if ino != 0 {
		m.unride(ino, dir, out)
	}
}

// ReadFailed fails Read token with an error that lasts: its request is answered EIO once every
// other answer it waits for is in.
func (m *Machine) ReadFailed(ctx *core.Context, token uint64, out *Output) {
	m.pool, m.tick = ctx.Pool, ctx.Now
	w, ok := m.waits[token]
	if !ok {
		return
	}
	delete(m.waits, token)
	w.o.pending--
	w.o.errno, w.o.cause = EIO, causeMeta
	ino, dir := attrWait(w.o)
	m.run(w.o, out)
	if ino != 0 {
		m.unride(ino, dir, out)
	}
}

// failed ends o, whose Read failed: a drain unanswered, which its owner asks again; an internal
// read of the shard's f key as a slot reservation that got no answer; any other request with its
// errno.
func (m *Machine) failed(o *op, out *Output) {
	if o.req.Opcode == opDrain {
		m.note(o, trace.FileRefused, o.req.NodeID, uint64(trace.FileDrain))
		n := m.node(o.req.NodeID)
		n.draining = false
		m.keep(n)
		m.end(o, out)
		return
	}
	if o.req.Opcode == opStill {
		m.done(o)
		return
	}
	if o.req.Opcode == opSum {
		m.sumEnded(o, out)
		return
	}
	if o.req.Opcode == opVolume {
		m.use.recording = false
		m.internalDone(o, out)
		return
	}
	if o.req.Opcode == opSize {
		m.sizeEnded(o, out)
		return
	}
	if o.req.Opcode == opReadFree {
		m.alloc.SlotsFailed()
		m.internalDone(o, out)
		return
	}
	m.fail(o, o.errno, out)
}

func (m *Machine) internalDone(o *op, out *Output) {
	m.done(o)
	b := m.blocked
	m.blocked = nil
	for _, p := range b {
		m.run(p, out)
	}
}

// run moves o on from its step, once every answer it waits for is in.
func (m *Machine) run(o *op, out *Output) {
	if o.pending > 0 {
		return
	}
	if o.step == stepShown && !m.tookShown(o, out) {
		return
	}
	if o.errno != 0 {
		m.failed(o, out)
		return
	}
	if o.step == 0 {
		o.vbuf, o.scan = o.vbuf[:0], o.scan[:0]
		if o.again && o.intr && onName(o) {
			m.fail(o, EINTR, out)
			return
		}
	}
	if o.step == stepReread && !m.tookLeft(o, out) {
		return
	}
	switch o.req.Opcode {
	case opSum:
		m.sumStep(o, out)
	case opVolume:
		m.recordStep(o, out)
	case opSize:
		m.sizeStep(o, out)
	case opDrain:
		m.drain(o, out)
	case opStill:
		m.done(o)
	case opBehind:
		ino := o.req.NodeID
		m.end(o, out)
		if n := m.nodes[ino]; n != nil {
			m.drop(ino, n)
		}
	case opReadFree:
		m.alloc.FreeRead(o.got[0].ok)
		if m.alloc.Free() {
			m.done(o)
			m.internal(opReserveSlots, 0, out)
		} else {
			m.internalDone(o, out)
		}
	case fuseproto.OpLookup:
		m.lookup(o, out)
	case fuseproto.OpGetattr, fuseproto.OpStatx:
		m.getattr(o, out)
	case fuseproto.OpOpen:
		m.open(o, out)
	case fuseproto.OpOpendir:
		out.Replies = fuseproto.AppendOpen(out.Replies, o.req.Unique, fuseproto.Open{Fh: m.handle(o.req.NodeID, false)})
		m.done(o)
	case fuseproto.OpReaddirplus:
		m.readdir(o, out)
	case fuseproto.OpRelease, fuseproto.OpReleasedir:
		m.release(o, out)
	case fuseproto.OpStatfs:
		m.statfs(o, out)
	case fuseproto.OpCreate, fuseproto.OpMkdir, fuseproto.OpSymlink, fuseproto.OpMknod:
		if o.trunc {
			m.setattr(o, out)
			return
		}
		m.create(o, out)
	case fuseproto.OpUnlink, fuseproto.OpRmdir:
		m.unlink(o, out)
	case fuseproto.OpRename:
		m.rename(o, out)
	case fuseproto.OpLink:
		m.link(o, out)
	case fuseproto.OpReadlink:
		m.readlink(o, out)
	case fuseproto.OpGetxattr:
		m.getxattr(o, out)
	case fuseproto.OpListxattr:
		m.listxattr(o, out)
	case fuseproto.OpSetxattr, fuseproto.OpRemovexattr:
		m.setxattr(o, out)
	case fuseproto.OpSetattr:
		m.setattr(o, out)
	case fuseproto.OpRead:
		m.read(o, out)
	case fuseproto.OpWrite:
		m.raised(o, out)
	case fuseproto.OpFlush, fuseproto.OpFsync:
		m.commit(o, out)
	case fuseproto.OpSetlk, fuseproto.OpSetlkw:
		m.setlk(o, out)
	case fuseproto.OpGetlk:
		m.getlk(o, out)
	default:
		m.perCall(o, out)
	}
}
