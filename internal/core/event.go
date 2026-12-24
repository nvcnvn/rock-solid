package core

import (
	"errors"
	"fmt"
	"time"
)

// Tick is a time in microseconds, which a state machine reads only from its Context.
type Tick uint64

// TickFromDuration converts a duration to ticks, truncating below a microsecond.
func TickFromDuration(d time.Duration) Tick { return Tick(d / time.Microsecond) }

// Millis is the tick in whole milliseconds.
func (t Tick) Millis() uint64 { return uint64(t) / 1000 }

// Duration converts ticks back to a duration.
func (t Tick) Duration() time.Duration { return time.Duration(t) * time.Microsecond }

// NodeID names a peer event loop: the node and the loop within it.
type NodeID struct {
	Node uint32
	Loop uint32
}

// IOID names one disk action, chosen by the machine that emits it.
type IOID uint64

// TimerID names one timer, chosen by the machine that arms it.
type TimerID uint64

// LBA is a block address on one disk.
type LBA uint64

// IOBuf is a handle to a block-aligned pool buffer: its slot and the slot's generation, so a stale handle is caught.
type IOBuf struct {
	Slot uint32
	Gen  uint32
}

// NoBuf is the zero handle, meaning no buffer.
var NoBuf = IOBuf{}

// BufPool hands out the driver-owned buffers that data crosses a driver in, so SPDK and RDMA register the pool once.
type BufPool interface {
	// Alloc returns a buffer of n bytes, rounded up to whole blocks, with undefined
	// contents. ErrPoolExhausted is an ordinary outcome the caller retries later.
	Alloc(n int) (IOBuf, error)
	// AllocZeroed is Alloc with the buffer zeroed.
	AllocZeroed(n int) (IOBuf, error)
	// AllocReserved is Alloc that takes the pool's reserve first, kept for the work that frees what
	// every other holder waits on: a chunk's recovery image, and every copy of it on its way, as a
	// frame sent or received or a log write.
	AllocReserved(n int) (IOBuf, error)
	// AllocCleaning is Alloc that falls back on blocks kept for the work that frees log space, which
	// writes waiting for that space must never hold.
	AllocCleaning(n int) (IOBuf, error)
	// AllocFor is Alloc for use u, refused while writes hold as much of the pool as u may bring them to, so that however
	// many come, reads and what keeps the cluster alive find buffers.
	AllocFor(n int, u BufUse) (IOBuf, error)
	// Bytes gives access to a buffer's memory; a freed or stale handle is a fatal error. It may be
	// called off the loop, as a worker running a job does, for a buffer the loop hands over and
	// neither frees nor touches until the job comes back, while the loop allocates and frees others.
	Bytes(b IOBuf) []byte
	// Shrink cuts a buffer to its first n bytes, rounded up to whole blocks, and returns the rest.
	Shrink(b IOBuf, n int)
	// Split cuts a buffer after its first n bytes, whole blocks, and returns the rest as a buffer of its own: in place, so
	// however full the pool, it is not refused.
	Split(b IOBuf, n int) IOBuf
	// Free returns a buffer; freeing twice or freeing a stale handle is a fatal error. A buffer a
	// driver keeps goes back once the driver releases it.
	Free(b IOBuf)
	// Keep takes a driver's reference on a buffer it reads after the action that named it, so the
	// owner's Free returns the buffer only once Release drops the reference.
	Keep(b IOBuf)
	// Release drops a reference Keep took.
	Release(b IOBuf)
	// TooLong notes a message of n bytes, over MaxMsgData, that was not sent.
	TooLong(n int)
	// LargestFree is the most bytes one Alloc can take now, a walk of the pool, off the data path.
	LargestFree() int
	// Size is the bytes Alloc can ever hand out: the pool's, less its reserve.
	Size() int
}

// BufUse is what a buffer is for, to BufPool.AllocFor. Every use but UseAny is a write's.
type BufUse uint8

const (
	// UseAny is everything else: reads, leases, Raft, acknowledgments, the disk log's own.
	UseAny BufUse = iota
	// UseWrite is a client's write as it arrives, taken in only with room for as much again, its UseWork.
	UseWrite
	// UseWork is what a primary makes of a client's write for its members: the buffer they are sent and frames of it.
	UseWork
	// UseCopy is a member's copy of a write as it arrives. It may take room clients' writes may not: those wait for copies on
	// other loops, so two loops full of them would otherwise keep each other's copies out for good.
	UseCopy
	useEnd
)

// PoolExhaustedError reports an allocation the pool cannot satisfy now: the bytes requested, the
// bytes free where it may allocate (0 when the pool's cap on buffers refused it), and whether it
// was AllocReserved's, which may take the reserve too, or AllocFor's, of what is kept from its use, which names no sizes.
type PoolExhaustedError struct {
	Requested int
	Available int
	Reserve   bool
	Kept      bool
}

// Error names the size requested and the bytes free to it.
func (e *PoolExhaustedError) Error() string {
	if e.Kept {
		return "buffer pool exhausted: the rest is kept from writes"
	}
	if e.Reserve {
		return fmt.Sprintf("buffer pool exhausted: requested %d bytes from the reserve, %d free with it", e.Requested, e.Available)
	}
	return fmt.Sprintf("buffer pool exhausted: requested %d bytes, %d free outside any reserve", e.Requested, e.Available)
}

// ErrPoolExhausted matches any PoolExhaustedError with errors.Is.
var ErrPoolExhausted = errors.New("buffer pool exhausted")

// Is lets errors.Is match ErrPoolExhausted.
func (e *PoolExhaustedError) Is(target error) bool { return target == ErrPoolExhausted }

// MaxInlineMsg is the largest control message carried inline; anything bigger travels as an IOBuf.
const MaxInlineMsg = 256

// MaxMsgData is the largest IOBuf a message carries between nodes.
const MaxMsgData = 16 << 20

// Msg is a control message: up to MaxInlineMsg inline bytes and optionally one pool buffer of data.
type Msg struct {
	Len  uint16
	Buf  IOBuf
	Body [MaxInlineMsg]byte
}

// ErrMsgTooLong reports an inline message over MaxInlineMsg bytes.
var ErrMsgTooLong = errors.New("inline message too long")

// SetInline copies b into the message's inline body.
func (m *Msg) SetInline(b []byte) error {
	if len(b) > MaxInlineMsg {
		return fmt.Errorf("%w: %d bytes", ErrMsgTooLong, len(b))
	}
	m.Len = uint16(copy(m.Body[:], b))
	return nil
}

// Inline returns the inline bytes.
func (m *Msg) Inline() []byte { return m.Body[:m.Len] }

// A message's first byte names its protocol, so one connection carries every protocol and each
// decoder refuses another's message: a chunkstore frame begins with ProtoChunk, inline or, when it
// has no inline bytes, in its buffer, and a Raft group's message, raftshard's or the sharded
// API's, begins its inline bytes with ProtoGroup.
const (
	ProtoChunk byte = 1
	ProtoGroup byte = 2
)

// Group reports whether m is a Raft group's message.
func (m *Msg) Group() bool { return m.Len > 0 && m.Body[0] == ProtoGroup }

// DiskError is the result of a disk action.
type DiskError uint8

// Disk action results.
const (
	DiskOK DiskError = iota
	DiskIO
	DiskInvalidRange
)

// Error names the error.
func (e DiskError) Error() string {
	switch e {
	case DiskOK:
		return "ok"
	case DiskIO:
		return "I/O error"
	case DiskInvalidRange:
		return "invalid block range"
	}
	return fmt.Sprintf("disk error %d", uint8(e))
}

// EventKind tags an Event.
type EventKind uint8

// Event kinds.
const (
	EvNone EventKind = iota
	EvNetRecv
	EvPeerLost
	EvDiskDone
	EvTimer
	EvResumed
	// EvHandoff hands a disk's owner loop a loop's records for it; the loop handles it and never delivers it.
	EvHandoff
	// EvNotice tells a loop that the records it handed a disk's owner are durable or in a round; the loop handles it and never delivers it.
	EvNotice
	// EvMail tells a disk's owner loop that a loop's shards reported Raft blobs dead; the loop handles it and never delivers it.
	EvMail
)

// Event is one input to a state machine. Which fields are set depends on Kind.
type Event struct {
	Kind  EventKind
	Peer  NodeID
	Msg   Msg
	IO    IOID
	Err   DiskError
	Timer TimerID
}

// ActionKind tags an Action.
type ActionKind uint8

// Action kinds.
const (
	ActNone ActionKind = iota
	ActNetSend
	ActDiskRead
	ActDiskWrite
	ActDiskFsync
	ActDiskTrim
	ActSetTimer
)

// IOVec is the first Len bytes of a pool buffer, one element of a vectored write.
type IOVec struct {
	Buf IOBuf
	Len uint32
}

// Action is one output of a state machine, executed by a driver: a DiskWrite gathers Vec, or Buf when Vec is empty; a DiskRead fills Buf; Len is in bytes; a SetTimer re-arms Timer at At; a DiskFsync makes durable every write completed before it runs, and with Linked set runs only once the DiskWrite just before it in the same output completes, and with Settle set flushes the device's volatile cache even on a disk whose writes carry FUA, as recovery's first flush must; a NetSend with Reply set expects no answer, as a reply to a request or a one-way message does, so the driver frees its Msg.Buf once sent. A NetSend with Established set goes out only on a connection already established, the peer's start known, and is dropped otherwise: it is never written by a connect that completes later, which may reach another start of the peer. A NetSend with Reserve set carries a recovery's image, which the driver sends and its receiver takes from the pool's reserve wherever its buffer lies.
type Action struct {
	Kind        ActionKind
	Peer        NodeID
	Msg         Msg
	IO          IOID
	LBA         LBA
	Buf         IOBuf
	Vec         []IOVec
	Len         uint64
	Linked      bool
	Reply       bool
	Established bool
	Reserve     bool
	Settle      bool
	Timer       TimerID
	At          Tick
}

// Context is what a state machine may read besides its event: the time on CLOCK_BOOTTIME and on CLOCK_MONOTONIC_RAW, the pool, and when its loop last stood still.
type Context struct {
	Now  Tick
	Raw  Tick
	Pool BufPool
	// Stood is Now at the end of the loop's latest stop, 0 for none: a pass that began StopAfter or
	// more on CLOCK_BOOTTIME past the deadline it waited for, or past the pass before when it did
	// not wait. SIGSTOP, a suspend or a starved process stops a loop; a stop that ends less than
	// StopAfter past the deadline is not seen, so it may be undercounted by up to the wait.
	Stood Tick
	// Slept is CLOCK_BOOTTIME less CLOCK_MONOTONIC, the time the host was suspended since boot,
	// and Marker the VMClock disruption marker, as the pass read them: what a process that
	// outlives none of its predecessor's clock readings compares to tell that the host stood
	// still since (Resumed).
	Slept  Tick
	Marker uint64
}

// StopAfter is how late a loop's pass must begin to count as a stop: far past a running loop's
// timer slack and pass length, well under a disk's member_timeout.
const StopAfter Tick = 200_000

// Clocks is one reading of every clock a loop reads together: CLOCK_BOOTTIME, CLOCK_MONOTONIC_RAW, CLOCK_MONOTONIC and the VMClock disruption marker.
type Clocks struct {
	Boot   Tick
	Raw    Tick
	Mono   Tick
	Marker uint64
}

// ResumeThreshold is the gain of CLOCK_BOOTTIME over CLOCK_MONOTONIC that loops and the simulator count as a suspend.
const ResumeThreshold Tick = 1_000_000

// PeerTimeout is how long a network driver keeps a connection whose peer acknowledges nothing,
// timed on a clock that may run 22.6% fast: a control-plane failover (ops.Failover, 7.5 s) on
// the fastest such clock, rounded up to whole seconds, so it ends no connection the core still
// counts on.
const PeerTimeout Tick = 10_000_000

// Resumed reports whether the node stood still between two readings of one boot: CLOCK_BOOTTIME gained at least threshold on CLOCK_MONOTONIC, which only a suspend makes it do, or the disruption marker changed. A lease clock that went back counts too, since a holder would otherwise end its leases late.
func Resumed(prev, cur Clocks, threshold Tick) bool {
	d := (cur.Boot - cur.Mono) - (prev.Boot - prev.Mono)
	return cur.Marker != prev.Marker || int64(d) >= int64(threshold) || cur.Boot < prev.Boot || cur.Raw < prev.Raw
}
