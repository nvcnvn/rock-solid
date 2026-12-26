// Package trace holds the fixed-field records of events, actions, syscalls and outputs, their text lines and the rules that check them.
package trace

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Kind is what a record describes.
type Kind uint8

// Record kinds.
const (
	KindEvent Kind = iota + 1
	KindAction
	KindSyscall
	KindOutput
)

var kindText = [...]string{KindEvent: "event", KindAction: "action", KindSyscall: "syscall", KindOutput: "output"}

// String is the kind as a trace line writes it.
func (k Kind) String() string {
	if k == 0 || int(k) >= len(kindText) {
		return "kind(" + strconv.Itoa(int(k)) + ")"
	}
	return kindText[k]
}

// Name is the event, action, syscall or output a record holds; it fixes the record's kind and fields.
type Name uint8

// Record names, their fields in order.
const (
	// EvNetRecv: peer msg.
	EvNetRecv Name = iota + 1
	// EvPeerLost: peer.
	EvPeerLost
	// EvDiskDone: io err.
	EvDiskDone
	// EvTimer: timer.
	EvTimer
	// EvResumed has no fields.
	EvResumed
	// EvCrash, the simulator crashing the loop's node, has no fields.
	EvCrash
	// EvRestart, the simulator restarting the loop's node, has no fields.
	EvRestart
	// EvDrop, the simulator dropping a message the loop sent: peer msg.
	EvDrop
	// EvPause, the simulator standing the loop's node still: stop lost len, the clocks' sim/clock.Stop, whether its connections break, and the pause's length in real ticks.
	EvPause
	// EvResume, the simulator ending the node's pause, has no fields.
	EvResume
	// ActNetSend: peer msg.
	ActNetSend
	// ActDiskRead: io lba len.
	ActDiskRead
	// ActDiskWrite: round io lba len vec; round 0 is a write outside any round.
	ActDiskWrite
	// ActDiskFsync: round io linked; round 0 is a flush outside any round.
	ActDiskFsync
	// ActDiskTrim: io lba len.
	ActDiskTrim
	// ActSetTimer: timer at.
	ActSetTimer
	// ActEntry is one entry of a round's log record: round type vol inode index.
	ActEntry
	// SysEpollWait: ready.
	SysEpollWait
	// SysRead: fd bytes.
	SysRead
	// SysWritev: fd iov bytes.
	SysWritev
	// SysIOUringEnter: submit wait took errno, the entries and min_complete passed, the entries taken and the error returned.
	SysIOUringEnter
	// SysTimerfdSettime: at.
	SysTimerfdSettime
	// SysEventfdWrite: fd.
	SysEventfdWrite
	// SysEpollCtl: fd in out, adding fd to the loop's set or changing whether it waits for fd to be readable and writable.
	SysEpollCtl
	// SysClose: fd.
	SysClose
	// OutDurable: round lsn.
	OutDurable
	// OutFailed: err.
	OutFailed
	// OutCheckpointDone: lsn.
	OutCheckpointDone
	// OutTable, the control plane committing a table: epoch. Its changed entries follow.
	OutTable
	// OutEntry is a PG entry of the table before it: pg interval activated minlive.
	OutEntry
	// OutMember is one member of the entry before it, primary first: pg disk mark leaving.
	OutMember
	// OutAdopt, a replica taking a table: epoch.
	OutAdopt
	// OutSend, a client sending a write: id chunk pg span identity; span packs offset and length as off<<32 | len, identity
	// the session and incarnation as session<<32 | incarnation.
	OutSend
	// OutOrder, a primary ordering a client's write: id chunk version identity, identity as OutSend packs it.
	OutOrder
	// OutLogged, a disk's copy of a version durable: chunk version.
	OutLogged
	// OutCommitted, a client answered OK: chunk version.
	OutCommitted
	// OutReply, a member's answer to peering reaching its primary: pg interval disk decided lost. One OutReplyChunk per chunk follows.
	OutReply
	// OutReplyChunk is one chunk of the OutReply before it: disk chunk whole logged list; list is the listed version plus 1, or 0 for none.
	OutReplyChunk
	// OutDecide, a primary deciding peering: pg interval. One OutKept per chunk follows.
	OutDecide
	// OutKept is one chunk of the OutDecide before it: chunk kept.
	OutKept
	// OutPersisted, a member's missing list durable: pg interval disk.
	OutPersisted
	// OutActivate, a primary activating: pg interval.
	OutActivate
	// OutRecovered, a disk's copy of a chunk recovered: chunk version source interval, source the disk the image was read from, 0 when it needed none, and interval the one the write was ordered in.
	OutRecovered
	// OutReported, a primary reporting its interval recovered: pg interval.
	OutReported
	// OutAsk, a primary asking for a new interval: pg interval.
	OutAsk
	// OutFormat, a node starting on a disk formatted again: disk.
	OutFormat
	// OutLost, an operator declaring a disk lost: disk.
	OutLost
	// OutAccepted, a member taking a version into its store: chunk version.
	OutAccepted
	// OutMemberFail, a member refusing a version or failing to log it: chunk version gone recover unready, gone when the node's disk is no up member of the interval, so a formatted disk's successor, recover for a recovery write, unready when its store is not serving, as while it replays its log after a restart.
	OutMemberFail
	// OutRecovering, a disk's store taking a recovery write: chunk source interval version, the version it is logged under. A crash can leave it durable with no OutRecovered.
	OutRecovering
	// OutPast is a past interval of the OutEntry before it: pg interval minlive. Its members follow as OutMember.
	OutPast
	// OutFail, a primary ending a version that failed and every later one of its chunk: chunk version.
	OutFail
	// OutListed is one chunk of the missing list the OutDecide before it gave an up member: disk chunk version. They follow its OutKept.
	OutListed
	// OutRecoverOrder, a primary ordering a recovery write, whether or not it is a target: chunk source interval.
	OutRecoverOrder
	// OutHandoff, a loop handing a disk's owner its records: to disk records batch; to is the owner loop, batch counts the loop's batches for the disk.
	OutHandoff
	// OutNotice, a disk's owner telling a loop that its batches are durable or that its last is in a round: to disk lsn batches; to is the loop told, lsn the newest durable record, 0 when no batch is newly durable, batches the loop's durable batches for the disk.
	OutNotice
	// EvTake, a disk's owner taking a loop's records for a round: from disk records batch; from is the loop.
	EvTake
	// EvPoolWait, a disk's owner first finding its pool too full to copy a loop's batch: from disk records batch; from is the loop.
	EvPoolWait
	// OutRecoverRead, a member reading a chunk's image for its primary's recovery read: chunk interval.
	OutRecoverRead
	// OutRaftEntry, a Raft entry durable in a replica's log: index term kind change; kind 0 is a
	// command, 1 an empty entry, 2 a configuration change, whose change packs its count in bits 0-7
	// and each change's type and replica ID as type<<6 | id in the byte after.
	OutRaftEntry
	// OutRaftSnap, a replica's log replaced by a snapshot: index term voters outgoing learners, each
	// a bit set of replica IDs.
	OutRaftSnap
	// OutRaftState, a replica's Raft state after a pass that changed it: term lead commit applied
	// flags; term and commit are those of the newest hard state it took, and flags has bit 0 for
	// leading, 1 for knowing its removal, 2 halted and 3 deleted.
	OutRaftState
	// OutRaftForced, a test asking a leading replica to hand its leadership to replica to: to.
	OutRaftForced
	// OutRaftPlan, a test handing the replicas the voters it plans: voters boot, bit sets by
	// replica ID, boot the voters the group started with.
	OutRaftPlan
	// OutRaftSupport, a replica's support after a pass that changed it: lead fort end; lead is the
	// leader of its term it supports now, or 0, fort, while it leads, the bit set by replica ID of
	// the peers whose fortification of its term runs now, and end, when the support of the leader
	// it last had ended, why: a Support constant.
	OutRaftSupport
	// OutReanswer, a primary answering a client write sent again OK from its resend table: chunk version id.
	OutReanswer
	// OutStale, a primary answering a client write sent again Stale: id chunk identity, identity as OutSend packs it.
	OutStale
	// OutTrim, a disk's resend table raising a session's watermark in a chunk's PG: chunk identity oldest; oldest is the
	// session's oldest outstanding request ID, so the watermark is one below it.
	OutTrim
	// OutHeard, a client hearing a write answered OK: id version.
	OutHeard
	// OutResends, a harness listing a disk's resend table: disk. One OutResendEntry per entry follows.
	OutResends
	// OutResendEntry is one entry of the OutResends before it: disk chunk version identity request.
	OutResendEntry
	// OutPastRefused, a member refusing a version of an interval of its PG it has left: chunk version interval; interval
	// is a recovery write's, whose version may be an older one's, and 0 for a client's version.
	OutPastRefused
	// OutClock, a daemon's recorder pairing its clocks: boot raw wall run stalled; boot is
	// CLOCK_BOOTTIME and raw CLOCK_MONOTONIC_RAW in ticks, wall the wall clock in µs since 1970, run
	// the process's run ID, and stalled, in ticks, how long the process or its loop 0 ran nothing, ending at
	// most a recorder pass before it; 0 for no stall.
	OutClock
	// OutGap, records of the loop lost: lost. Its writers are a ring finding records overwritten
	// before the recorder read them, a loop turning PeerLost records away past 64 a second, and, on
	// the recorder's own loop, the recorder counting the lines of its writes that failed.
	OutGap
	// OutLeaseRates, a lease conformance run's clock rates for the node: raw slew; raw is CLOCK_MONOTONIC_RAW's rate in
	// per mille of real time and slew CLOCK_BOOTTIME's in per mille of the raw rate, plus 1000.
	OutLeaseRates
	// OutLeaseGrant, a holder taking a grant from grantor: grantor support bound margin held; bound and margin in parts per
	// million, held bit 0 for a window open after it and bit 1 for a lease.
	OutLeaseGrant
	// OutLeaseBeat, a grantor's heartbeat to holder, sent and taken at once (how 0), sent to a stopped holder (1), or
	// taken by the holder (2) from grantor: peer how held; peer is the holder for 0 and 1, the grantor for 2, and held
	// is the holder's as OutLeaseGrant gives it after the heartbeat.
	OutLeaseBeat
	// OutLeaseFault, a lease conformance run's fault on the node: fault cut; fault 1 is a suspend, 2 a wake with
	// CLOCK_BOOTTIME cut ticks short of the sleep, 3 a wake gaining nothing and delivering no Resumed, 4 a VM pause
	// and 5 its end.
	OutLeaseFault
	// OutLeaseHeld, the node's lease from grantor and grantor's grant to it, when either changed: grantor valid live.
	OutLeaseHeld
	// EvLinkClosed, a TCP driver ending its connection to a peer loop: peer why errno.
	EvLinkClosed
	// OutOwnFail, a primary's own log failing a client version it ordered: chunk version.
	OutOwnFail
	// OutFull, a disk's store turning Full: its log has no room for a PG's decision, or, copies 1, it
	// kept refusing recovery copies for room and logs decisions still.
	OutFull
	// OutFullRead, a primary's recovery read from a member down for a full log serving the kept version of a
	// chunk it left unfound, which finds the chunk: chunk disk.
	OutFullRead
	// OutRepaired, a read repair's copy of a bad block durable on the disk: chunk block, version the version of the
	// copy's bytes, the bad copy's, and mapped the version the live map stores the block at in the copy, 0 when it
	// mapped nothing.
	OutRepaired
	// OutReplyDoubt follows the OutReplyChunk of a chunk its member holds a version of in doubt: disk chunk doubt.
	OutReplyDoubt
	// OutBaseAsk, a disk asking another member for its copy of a block it found bad: chunk version block disk.
	OutBaseAsk
	// OutBaseAnswer, a disk taking a member's answer to its ask for a block: chunk version block node status;
	// node is the sender's, status the answer's.
	OutBaseAnswer
	// OutBaseEnd, a disk's asks for a block ending: chunk version block how; how is 0 for no member's copy with the
	// block not shown lost, 1 for the block listed lost, 2 for a member's copy taken.
	OutBaseEnd
	// OutRot, a harness making blocks of a disk bad until written: disk chunk block version; block is the chunk's block
	// whose extent holds the bad blocks, which may lie outside them, and version the version the disk's live map
	// stores that extent at.
	OutRot
	// OutFile is a file client's step on a file, by its mount's session: ino session step v w, step a FileStep, which says what v and w are.
	OutFile
	// OutLeft is a disk the OutEntry before it names as one its PG left: pg disk.
	OutLeft
	// OutPurge is a step of a group's files' owner or purger, or what an applied Txn left of a file: ino step a b c, step a PurgeStep, which says what a, b and c are.
	OutPurge
	// OutMapped, a disk answering peering for a chunk it holds later versions of than its index maps: disk chunk interval
	// mapped; mapped is the newest version its index maps, 0 for none.
	OutMapped
	numNames
)

// Why a replica's support of a leader ended, as RaftSupport's end gives it.
const (
	// SupportInTerm is an end in the support's term: the grant to the leader's node lapsed, or the
	// leader's node or the leader itself showed that it no longer leads.
	SupportInTerm = 1 + iota
	// SupportTerm is the replica's term moving past the support's on anything SupportVote is not.
	SupportTerm
	// SupportVote is the replica's term moving past the support's on what the support lets it vote
	// or campaign on: a transfer target's vote request, the supported leader's own, or a
	// MsgTimeoutNow.
	SupportVote
	// SupportForced is a SupportVote in the term after one a test forced a hand-off in.
	SupportForced
)

// MaxFields is the most fields a record holds.
const MaxFields = 5

type fieldType uint8

const (
	typeNum fieldType = iota
	typeBool
	typePeer
	typeMsg
	typeResult
	typeEntry
	typeTimer
	typeClose
)

type field struct {
	key string
	typ fieldType
}

type schema struct {
	text   string
	kind   Kind
	fields []field
}

var (
	fRound  = field{"round", typeNum}
	fIO     = field{"io", typeNum}
	fLBA    = field{"lba", typeNum}
	fLen    = field{"len", typeNum}
	fPeer   = field{"peer", typePeer}
	fMsg    = field{"msg", typeMsg}
	fTimer  = field{"timer", typeTimer}
	fAt     = field{"at", typeNum}
	fFD     = field{"fd", typeNum}
	fBytes  = field{"bytes", typeNum}
	fLSN    = field{"lsn", typeNum}
	fResult = field{"err", typeResult}
	fEpoch  = field{"epoch", typeNum}
	fPG     = field{"pg", typeNum}
	fIv     = field{"interval", typeNum}
	fDisk   = field{"disk", typeNum}
	fChunk  = field{"chunk", typeNum}
	fVer    = field{"version", typeNum}
	fTo     = field{"to", typeNum}
)

var schemas = [numNames]schema{
	EvNetRecv:         {"NetRecv", KindEvent, []field{fPeer, fMsg}},
	EvPeerLost:        {"PeerLost", KindEvent, []field{fPeer}},
	EvDiskDone:        {"DiskDone", KindEvent, []field{fIO, fResult}},
	EvTimer:           {"Timer", KindEvent, []field{fTimer}},
	EvResumed:         {"Resumed", KindEvent, nil},
	EvCrash:           {"Crash", KindEvent, nil},
	EvRestart:         {"Restart", KindEvent, nil},
	EvDrop:            {"Drop", KindEvent, []field{fPeer, fMsg}},
	EvPause:           {"Pause", KindEvent, []field{{"stop", typeNum}, {"lost", typeBool}, fLen}},
	EvResume:          {"Resume", KindEvent, nil},
	ActNetSend:        {"NetSend", KindAction, []field{fPeer, fMsg}},
	ActDiskRead:       {"DiskRead", KindAction, []field{fIO, fLBA, fLen}},
	ActDiskWrite:      {"DiskWrite", KindAction, []field{fRound, fIO, fLBA, fLen, {"vec", typeNum}}},
	ActDiskFsync:      {"DiskFsync", KindAction, []field{fRound, fIO, {"linked", typeBool}}},
	ActDiskTrim:       {"DiskTrim", KindAction, []field{fIO, fLBA, fLen}},
	ActSetTimer:       {"SetTimer", KindAction, []field{fTimer, fAt}},
	ActEntry:          {"Entry", KindAction, []field{fRound, {"type", typeEntry}, {"vol", typeNum}, {"inode", typeNum}, {"index", typeNum}}},
	SysEpollWait:      {"epoll_wait", KindSyscall, []field{{"ready", typeNum}}},
	SysRead:           {"read", KindSyscall, []field{fFD, fBytes}},
	SysWritev:         {"writev", KindSyscall, []field{fFD, {"iov", typeNum}, fBytes}},
	SysIOUringEnter:   {"io_uring_enter", KindSyscall, []field{{"submit", typeNum}, {"wait", typeNum}, {"took", typeNum}, {"errno", typeNum}}},
	SysTimerfdSettime: {"timerfd_settime", KindSyscall, []field{fAt}},
	SysEventfdWrite:   {"eventfd_write", KindSyscall, []field{fFD}},
	SysEpollCtl:       {"epoll_ctl", KindSyscall, []field{fFD, {"in", typeBool}, {"out", typeBool}}},
	SysClose:          {"close", KindSyscall, []field{fFD}},
	OutDurable:        {"Durable", KindOutput, []field{fRound, fLSN}},
	OutFailed:         {"Failed", KindOutput, []field{fResult}},
	OutCheckpointDone: {"CheckpointDone", KindOutput, []field{fLSN}},
	OutTable:          {"Table", KindOutput, []field{fEpoch}},
	OutEntry:          {"PGEntry", KindOutput, []field{fPG, fIv, {"activated", typeNum}, {"minlive", typeNum}}},
	OutMember:         {"Member", KindOutput, []field{fPG, fDisk, {"mark", typeNum}, {"leaving", typeBool}}},
	OutAdopt:          {"Adopt", KindOutput, []field{fEpoch}},
	OutSend:           {"Send", KindOutput, []field{{"id", typeNum}, fChunk, fPG, {"span", typeNum}, {"identity", typeNum}}},
	OutOrder:          {"Order", KindOutput, []field{{"id", typeNum}, fChunk, fVer, {"identity", typeNum}}},
	OutLogged:         {"Logged", KindOutput, []field{fChunk, fVer}},
	OutCommitted:      {"Committed", KindOutput, []field{fChunk, fVer}},
	OutReply:          {"PeerReply", KindOutput, []field{fPG, fIv, fDisk, {"decided", typeNum}, {"lost", typeBool}}},
	OutReplyChunk:     {"PeerChunk", KindOutput, []field{fDisk, fChunk, {"whole", typeNum}, {"logged", typeNum}, {"list", typeNum}}},
	OutDecide:         {"Decide", KindOutput, []field{fPG, fIv}},
	OutKept:           {"Kept", KindOutput, []field{fChunk, {"kept", typeNum}}},
	OutPersisted:      {"Persisted", KindOutput, []field{fPG, fIv, fDisk}},
	OutActivate:       {"Activate", KindOutput, []field{fPG, fIv}},
	OutRecovered:      {"Recovered", KindOutput, []field{fChunk, fVer, {"source", typeNum}, fIv}},
	OutReported:       {"Reported", KindOutput, []field{fPG, fIv}},
	OutAsk:            {"Ask", KindOutput, []field{fPG, fIv}},
	OutFormat:         {"Format", KindOutput, []field{fDisk}},
	OutLost:           {"Lost", KindOutput, []field{fDisk}},
	OutAccepted:       {"Accepted", KindOutput, []field{fChunk, fVer}},
	OutMemberFail:     {"MemberFail", KindOutput, []field{fChunk, fVer, {"gone", typeBool}, {"recover", typeBool}, {"unready", typeBool}}},
	OutRecovering:     {"Recovering", KindOutput, []field{fChunk, {"source", typeNum}, fIv, fVer}},
	OutPast:           {"PastInterval", KindOutput, []field{fPG, fIv, {"minlive", typeNum}}},
	OutFail:           {"Fail", KindOutput, []field{fChunk, fVer}},
	OutListed:         {"Listed", KindOutput, []field{fDisk, fChunk, fVer}},
	OutRecoverOrder:   {"RecoverOrder", KindOutput, []field{fChunk, {"source", typeNum}, fIv}},
	OutHandoff:        {"Handoff", KindOutput, []field{fTo, fDisk, {"records", typeNum}, {"batch", typeNum}}},
	OutNotice:         {"Notice", KindOutput, []field{fTo, fDisk, fLSN, {"batches", typeNum}}},
	EvTake:            {"Take", KindEvent, []field{{"from", typeNum}, fDisk, {"records", typeNum}, {"batch", typeNum}}},
	EvPoolWait:        {"PoolWait", KindEvent, []field{{"from", typeNum}, fDisk, {"records", typeNum}, {"batch", typeNum}}},
	OutRecoverRead:    {"RecoverRead", KindOutput, []field{fChunk, fIv}},
	OutRaftEntry:      {"RaftEntry", KindOutput, []field{{"index", typeNum}, {"term", typeNum}, {"kind", typeNum}, {"change", typeNum}}},
	OutRaftSnap:       {"RaftSnap", KindOutput, []field{{"index", typeNum}, {"term", typeNum}, {"voters", typeNum}, {"outgoing", typeNum}, {"learners", typeNum}}},
	OutRaftState:      {"RaftState", KindOutput, []field{{"term", typeNum}, {"lead", typeNum}, {"commit", typeNum}, {"applied", typeNum}, {"flags", typeNum}}},
	OutRaftForced:     {"RaftForced", KindOutput, []field{{"to", typeNum}}},
	OutRaftPlan:       {"RaftPlan", KindOutput, []field{{"voters", typeNum}, {"boot", typeNum}}},
	OutRaftSupport:    {"RaftSupport", KindOutput, []field{{"lead", typeNum}, {"fort", typeNum}, {"end", typeNum}}},
	OutReanswer:       {"Reanswer", KindOutput, []field{fChunk, fVer, {"id", typeNum}}},
	OutStale:          {"Stale", KindOutput, []field{{"id", typeNum}, fChunk, {"identity", typeNum}}},
	OutTrim:           {"Trim", KindOutput, []field{fChunk, {"identity", typeNum}, {"oldest", typeNum}}},
	OutHeard:          {"Heard", KindOutput, []field{{"id", typeNum}, fVer}},
	OutResends:        {"Resends", KindOutput, []field{fDisk}},
	OutResendEntry:    {"ResendEntry", KindOutput, []field{fDisk, fChunk, fVer, {"identity", typeNum}, {"request", typeNum}}},
	OutPastRefused:    {"PastRefused", KindOutput, []field{fChunk, fVer, fIv}},
	OutClock:          {"Clock", KindOutput, []field{{"boot", typeNum}, {"raw", typeNum}, {"wall", typeNum}, {"run", typeNum}, {"stalled", typeNum}}},
	OutGap:            {"Gap", KindOutput, []field{{"lost", typeNum}}},
	OutLeaseRates:     {"LeaseRates", KindOutput, []field{{"raw", typeNum}, {"slew", typeNum}}},
	OutLeaseGrant:     {"LeaseGrant", KindOutput, []field{{"grantor", typeNum}, {"support", typeNum}, {"bound", typeNum}, {"margin", typeNum}, {"held", typeNum}}},
	OutLeaseBeat:      {"LeaseBeat", KindOutput, []field{{"peer", typeNum}, {"how", typeNum}, {"held", typeNum}}},
	OutLeaseFault:     {"LeaseFault", KindOutput, []field{{"fault", typeNum}, {"cut", typeNum}}},
	OutLeaseHeld:      {"LeaseHeld", KindOutput, []field{{"grantor", typeNum}, {"valid", typeBool}, {"live", typeBool}}},
	EvLinkClosed:      {"LinkClosed", KindEvent, []field{fPeer, {"why", typeClose}, {"errno", typeNum}}},
	OutOwnFail:        {"OwnFail", KindOutput, []field{fChunk, fVer}},
	OutFull:           {"Full", KindOutput, []field{{"copies", typeNum}}},
	OutFullRead:       {"FullRead", KindOutput, []field{fChunk, fDisk}},
	OutRepaired:       {"Repaired", KindOutput, []field{fChunk, {"block", typeNum}, fVer, {"mapped", typeNum}}},
	OutReplyDoubt:     {"PeerDoubt", KindOutput, []field{fDisk, fChunk, {"doubt", typeNum}}},
	OutBaseAsk:        {"BaseAsk", KindOutput, []field{fChunk, fVer, {"block", typeNum}, fDisk}},
	OutBaseAnswer:     {"BaseAnswer", KindOutput, []field{fChunk, fVer, {"block", typeNum}, {"node", typeNum}, {"status", typeNum}}},
	OutBaseEnd:        {"BaseEnd", KindOutput, []field{fChunk, fVer, {"block", typeNum}, {"how", typeNum}}},
	OutFile:           {"File", KindOutput, []field{{"ino", typeNum}, {"session", typeNum}, {"step", typeNum}, {"v", typeNum}, {"w", typeNum}}},
	OutRot:            {"Rot", KindOutput, []field{fDisk, fChunk, {"block", typeNum}, fVer}},
	OutLeft:           {"Left", KindOutput, []field{fPG, fDisk}},
	OutPurge:          {"Purge", KindOutput, []field{{"ino", typeNum}, {"step", typeNum}, {"a", typeNum}, {"b", typeNum}, {"c", typeNum}}},
	OutMapped:         {"Mapped", KindOutput, []field{fDisk, fChunk, fIv, {"mapped", typeNum}}},
}

// persisted are the names a daemon's recorder keeps on disk: those whose rate follows membership and
// leadership rather than I/O.
var persisted = [numNames]bool{EvPeerLost: true, EvResumed: true, OutAdopt: true, OutAsk: true, OutDecide: true, OutActivate: true,
	OutReported: true, OutFormat: true, OutLost: true, OutRaftState: true, OutClock: true, OutGap: true, EvLinkClosed: true}

// Persisted reports whether a daemon's recorder keeps records of the name on disk.
func (n Name) Persisted() bool { return n < numNames && persisted[n] }

// Kind is the kind of record the name belongs to, or 0 for an unknown name.
func (n Name) Kind() Kind {
	if n == 0 || n >= numNames {
		return 0
	}
	return schemas[n].kind
}

// String is the name as a trace line writes it.
func (n Name) String() string {
	if n == 0 || n >= numNames {
		return "name(" + strconv.Itoa(int(n)) + ")"
	}
	return schemas[n].text
}

// Fields is the number of fields a record of this name holds.
func (n Name) Fields() int {
	if n == 0 || n >= numNames {
		return 0
	}
	return len(schemas[n].fields)
}

// Msg is the type of a network message, a msg field's value.
type Msg uint64

// Message types.
const (
	MsgWrite Msg = iota
	MsgWriteReply
	MsgRead
	MsgReadReply
	MsgPeering
	MsgPeeringReply
	MsgCut
	// MsgGroup is a daemon's Raft group message, and MsgChunk + k its chunkstore message of kind k,
	// MsgChunk itself one whose kind is unknown.
	MsgGroup
	MsgChunk
)

var msgText = []string{"write", "write_reply", "read", "read_reply", "peering", "peering_reply", "cut", "group",
	"chunk", "chunk_hello", "chunk_write", "chunk_replica_write", "chunk_punch", "chunk_replica_punch", "chunk_ack", "chunk_reply",
	"chunk_read", "chunk_read_reply", "chunk_lease_request", "chunk_grant", "chunk_heartbeat", "chunk_report",
	"chunk_member_timeout", "chunk_probe", "chunk_probe_reply", "chunk_peer", "chunk_peer_reply", "chunk_persist",
	"chunk_persist_ack", "chunk_recover", "chunk_recover_read"}

// Close is why a TCP driver ended a connection to a peer: the socket's end or error, or one of
// the driver's own limits.
type Close uint8

// Close reasons.
const (
	CloseNone Close = iota
	// ClosePeer is an end of stream: the peer closed it.
	ClosePeer
	// CloseReset is ECONNRESET or EPIPE.
	CloseReset
	// CloseTimeout is ETIMEDOUT: the socket's user timeout or keepalive gave up on the peer.
	CloseTimeout
	// CloseError is another socket error, its errno beside it.
	CloseError
	// CloseNoBuffer is the pool refusing a buffer for a batch to send or a frame read.
	CloseNoBuffer
	// CloseTooBig is a message over MaxData.
	CloseTooBig
	// CloseQueueFull is a send finding maxQueued bytes, or every iovec, queued on the connection.
	CloseQueueFull
	// CloseBadFrame is a frame that does not decode, or one out of turn on its connection.
	CloseBadFrame
	// CloseReplaced is the peer's newer connection taking its place.
	CloseReplaced
)

var closeText = []string{"none", "peer_closed", "reset", "timeout", "error", "no_buffer", "too_big", "queue_full", "bad_frame", "replaced"}

// OverLimit reports a close for more than a link holds or a message carries.
func (c Close) OverLimit() bool { return c == CloseTooBig || c == CloseQueueFull }

// Own reports a close for one of the driver's own limits or checks, not the socket's.
func (c Close) Own() bool { return c >= CloseNoBuffer }

// String is the reason as a trace line writes it.
func (c Close) String() string { return string(appendEnum(nil, closeText, uint64(c))) }

// Result is the outcome an err field holds; its first three values are core.DiskError's.
type Result uint64

// Results.
const (
	ResultOK      = Result(core.DiskOK)
	ResultIO      = Result(core.DiskIO)
	ResultRange   = Result(core.DiskInvalidRange)
	ResultNoSpace = ResultRange + 1
)

var resultText = []string{"ok", "io", "range", "nospace"}

// EntryType is the type of a log record entry, an Entry's type field.
type EntryType uint64

// Entry types.
const (
	EntryFreeze EntryType = iota
	EntryWrite
	EntryPunch
	EntryCopy
)

var entryText = []string{"freeze", "write", "punch", "copy"}

// Peer packs a peer loop into a peer field.
func Peer(id core.NodeID) uint64 { return uint64(id.Node)<<32 | uint64(id.Loop) }

// PeerID unpacks a peer field.
func PeerID(v uint64) core.NodeID { return core.NodeID{Node: uint32(v >> 32), Loop: uint32(v)} }

// Record is one line of a trace: when, which loop and pass, and a name with its fields in schema order.
type Record struct {
	Tick   core.Tick
	Pass   uint64
	Fields [MaxFields]uint64
	Node   uint32
	Loop   uint16
	Name   Name
	Sim    bool
}

// Kind is the kind of the record's name.
func (r *Record) Kind() Kind { return r.Name.Kind() }

// Append appends the record's text line, without a newline: `tick loop kind pass=N name key=value...`.
func (r *Record) Append(b []byte) []byte {
	b = strconv.AppendUint(b, uint64(r.Tick), 10)
	b = append(b, ' ')
	if r.Sim {
		b = strconv.AppendUint(b, uint64(r.Node), 10)
		b = append(b, '.')
	}
	b = strconv.AppendUint(b, uint64(r.Loop), 10)
	b = append(b, ' ')
	b = append(b, r.Name.Kind().String()...)
	b = append(b, " pass="...)
	b = strconv.AppendUint(b, r.Pass, 10)
	b = append(b, ' ')
	b = append(b, r.Name.String()...)
	if r.Name == 0 || r.Name >= numNames {
		return b
	}
	for i, f := range schemas[r.Name].fields {
		b = append(b, ' ')
		b = append(b, f.key...)
		b = append(b, '=')
		b = appendValue(b, f.typ, r.Fields[i])
	}
	return b
}

func appendValue(b []byte, t fieldType, v uint64) []byte {
	switch t {
	case typePeer:
		b = strconv.AppendUint(b, v>>32, 10)
		if loop := uint32(v); loop != 0 {
			b = append(b, '.')
			b = strconv.AppendUint(b, uint64(loop), 10)
		}
		return b
	case typeMsg:
		return appendEnum(b, msgText, v)
	case typeResult:
		return appendEnum(b, resultText, v)
	case typeEntry:
		return appendEnum(b, entryText, v)
	case typeClose:
		return appendEnum(b, closeText, v)
	case typeTimer:
		if name, index, ok := timerName(v); ok {
			b = append(b, name[:]...)
			if v>>32 != 0 {
				b = append(b, '+')
				b = strconv.AppendUint(b, index, 10)
			}
			return b
		}
	}
	return strconv.AppendUint(b, v, 10)
}

// timerName reads timer ID v as the four lowercase letters the daemon's timers are named by,
// as `poll` in its low half, or `meta` in its high half with the index of the replica or purger
// it belongs to in the low one, which print as `meta+2`.
func timerName(v uint64) (name [4]byte, index uint64, ok bool) {
	word, index := uint32(v), uint64(0)
	if v>>32 != 0 {
		word, index = uint32(v>>32), v&(1<<32-1)
	}
	for i := range name {
		c := byte(word >> (8 * (3 - i)))
		if c < 'a' || c > 'z' {
			return name, 0, false
		}
		name[i] = c
	}
	return name, index, true
}

func appendEnum(b []byte, names []string, v uint64) []byte {
	if v < uint64(len(names)) {
		return append(b, names[v]...)
	}
	return strconv.AppendUint(b, v, 10)
}

// ErrSyntax reports a trace line that is not a record's text form.
var ErrSyntax = errors.New("malformed trace line")

// UnknownNameError is Parse's error for a line whose name this release does not know, as a newer
// release's line has; Parse returns the line's tick, loop and pass with it. It is an ErrSyntax.
type UnknownNameError struct{ Name string }

func (e *UnknownNameError) Error() string {
	return fmt.Sprintf("%v: unknown name %q", ErrSyntax, e.Name)
}

func (e *UnknownNameError) Unwrap() error { return ErrSyntax }

// ErrExtraFields is Parse's error for a known name's line with fields past its schema's, as a newer
// release's line has; Parse returns the record of the fields it knows with it. It is an ErrSyntax.
var ErrExtraFields = fmt.Errorf("%w: extra fields", ErrSyntax)

// Parse reads one line, without its newline, into a record, accepting only the form Append writes.
func Parse(line []byte) (Record, error) {
	var r Record
	p := lineParser{rest: line}
	tick, err := p.number("tick", 64)
	if err != nil {
		return Record{}, err
	}
	r.Tick = core.Tick(tick)
	if err := p.loop(&r); err != nil {
		return Record{}, err
	}
	tok, err := p.token("kind")
	if err != nil {
		return Record{}, err
	}
	k := lookup(kindText[:], tok)
	if k < 0 {
		return Record{}, fmt.Errorf("%w: unknown kind %q", ErrSyntax, tok)
	}
	kind := Kind(k)
	pass, err := p.keyed("pass")
	if err != nil {
		return Record{}, err
	}
	if r.Pass, err = parseNumber(pass, 64); err != nil {
		return Record{}, fmt.Errorf("pass: %w", err)
	}
	tok, err = p.token("name")
	if err != nil {
		return Record{}, err
	}
	r.Name = lookupName(tok)
	if r.Name == 0 {
		return r, &UnknownNameError{Name: string(tok)}
	}
	if r.Name.Kind() != kind {
		return Record{}, fmt.Errorf("%w: %s is not a %s", ErrSyntax, r.Name, kind)
	}
	fields := schemas[r.Name].fields
	for i, f := range fields {
		if p.done() {
			return Record{}, fmt.Errorf("%w: %s is missing field %s", ErrSyntax, r.Name, f.key)
		}
		tok, err := p.token(f.key)
		if err != nil {
			return Record{}, err
		}
		key, val, ok := cut(tok, '=')
		if !ok {
			return Record{}, fmt.Errorf("%w: field %q has no value", ErrSyntax, tok)
		}
		if string(key) != f.key {
			if fieldIndex(fields, key) >= 0 {
				return Record{}, fmt.Errorf("%w: %s field %s out of order, want %s", ErrSyntax, r.Name, key, f.key)
			}
			return Record{}, fmt.Errorf("%w: %s has no field %s", ErrSyntax, r.Name, key)
		}
		if r.Fields[i], err = parseValue(f.typ, val); err != nil {
			return Record{}, fmt.Errorf("%s: %w", f.key, err)
		}
	}
	if p.done() {
		return r, nil
	}
	for !p.done() {
		tok, err := p.token("extra field")
		if err != nil {
			return Record{}, err
		}
		if key, _, ok := cut(tok, '='); !ok || len(key) == 0 || fieldIndex(fields, key) >= 0 {
			return Record{}, fmt.Errorf("%w: %s's extra field %q is no new key=value", ErrSyntax, r.Name, tok)
		}
	}
	return r, fmt.Errorf("%w after %s's fields", ErrExtraFields, r.Name)
}

type lineParser struct {
	rest []byte
}

func (p *lineParser) done() bool { return p.rest == nil }

func (p *lineParser) token(what string) ([]byte, error) {
	if p.rest == nil {
		return nil, fmt.Errorf("%w: missing %s", ErrSyntax, what)
	}
	tok, rest, more := cut(p.rest, ' ')
	if len(tok) == 0 {
		return nil, fmt.Errorf("%w: empty %s", ErrSyntax, what)
	}
	if more {
		p.rest = rest
	} else {
		p.rest = nil
	}
	return tok, nil
}

func (p *lineParser) number(what string, bits int) (uint64, error) {
	tok, err := p.token(what)
	if err != nil {
		return 0, err
	}
	v, err := parseNumber(tok, bits)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", what, err)
	}
	return v, nil
}

func (p *lineParser) keyed(key string) ([]byte, error) {
	tok, err := p.token(key)
	if err != nil {
		return nil, err
	}
	k, v, ok := cut(tok, '=')
	if !ok || string(k) != key {
		return nil, fmt.Errorf("%w: want %s=, got %q", ErrSyntax, key, tok)
	}
	return v, nil
}

func (p *lineParser) loop(r *Record) error {
	tok, err := p.token("loop")
	if err != nil {
		return err
	}
	node, loop, sim := cut(tok, '.')
	if sim {
		n, err := parseNumber(node, 32)
		if err != nil {
			return fmt.Errorf("node: %w", err)
		}
		r.Node, r.Sim = uint32(n), true
	} else {
		loop = node
	}
	l, err := parseNumber(loop, 16)
	if err != nil {
		return fmt.Errorf("loop: %w", err)
	}
	r.Loop = uint16(l)
	return nil
}

func parseValue(t fieldType, v []byte) (uint64, error) {
	switch t {
	case typeBool:
		if len(v) == 1 && (v[0] == '0' || v[0] == '1') {
			return uint64(v[0] - '0'), nil
		}
		return 0, fmt.Errorf("%w: %q is not 0 or 1", ErrSyntax, v)
	case typePeer:
		node, loop, dotted := cut(v, '.')
		n, err := parseNumber(node, 32)
		if err != nil {
			return 0, err
		}
		if !dotted {
			return n << 32, nil
		}
		l, err := parseNumber(loop, 32)
		if err != nil {
			return 0, err
		}
		if l == 0 {
			return 0, fmt.Errorf("%w: peer %q writes loop 0", ErrSyntax, v)
		}
		return n<<32 | l, nil
	case typeMsg:
		return parseEnum(msgText, v)
	case typeResult:
		return parseEnum(resultText, v)
	case typeEntry:
		return parseEnum(entryText, v)
	case typeClose:
		return parseEnum(closeText, v)
	case typeTimer:
		return parseTimer(v)
	}
	return parseNumber(v, 64)
}

// parseTimer reads the numbers and the names appendValue writes, a number only for an ID that
// has no name.
func parseTimer(v []byte) (uint64, error) {
	if len(v) < 4 || v[0] < 'a' || v[0] > 'z' {
		n, err := parseNumber(v, 64)
		if err != nil {
			return 0, err
		}
		if _, _, named := timerName(n); named {
			return 0, fmt.Errorf("%w: timer %q has a name", ErrSyntax, v)
		}
		return n, nil
	}
	name, index, high := cut(v[4:], '+')
	if len(name) != 0 || len(v) > 4 && !high {
		return 0, fmt.Errorf("%w: timer %q is not a name of four lowercase letters", ErrSyntax, v)
	}
	var word uint64
	for _, c := range v[:4] {
		if c < 'a' || c > 'z' {
			return 0, fmt.Errorf("%w: timer %q is not a name of four lowercase letters", ErrSyntax, v)
		}
		word = word<<8 | uint64(c)
	}
	if !high {
		return word, nil
	}
	i, err := parseNumber(index, 32)
	if err != nil {
		return 0, err
	}
	return word<<32 | i, nil
}

func parseEnum(names []string, v []byte) (uint64, error) {
	if i := lookup(names, v); i >= 0 {
		return uint64(i), nil
	}
	// A number below the names is still taken: a simulator writes its own message numbers here.
	if n, err := parseNumber(v, 64); err == nil {
		return n, nil
	}
	return 0, fmt.Errorf("%w: unknown value %q", ErrSyntax, v)
}

func parseNumber(s []byte, bits int) (uint64, error) {
	if len(s) == 0 || len(s) > 1 && s[0] == '0' {
		return 0, fmt.Errorf("%w: %q is not a canonical number", ErrSyntax, s)
	}
	var v uint64
	limit := uint64(1)<<bits - 1
	if bits == 64 {
		limit = ^uint64(0)
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("%w: %q is not a number", ErrSyntax, s)
		}
		d := uint64(c - '0')
		if v > (limit-d)/10 {
			return 0, fmt.Errorf("%w: %q overflows %d bits", ErrSyntax, s, bits)
		}
		v = v*10 + d
	}
	return v, nil
}

func cut(s []byte, sep byte) (before, after []byte, found bool) {
	for i, c := range s {
		if c == sep {
			return s[:i], s[i+1:], true
		}
	}
	return s, nil, false
}

func lookup(names []string, s []byte) int {
	for i, n := range names {
		if n != "" && n == string(s) {
			return i
		}
	}
	return -1
}

func lookupName(s []byte) Name {
	for n := Name(1); n < numNames; n++ {
		if schemas[n].text == string(s) {
			return n
		}
	}
	return 0
}

func fieldIndex(fields []field, key []byte) int {
	for i, f := range fields {
		if f.key == string(key) {
			return i
		}
	}
	return -1
}
