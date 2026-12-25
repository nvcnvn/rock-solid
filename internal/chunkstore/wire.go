package chunkstore

import (
	"encoding/binary"
	"errors"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// WireVersion is the first byte of every message, its protocol byte.
const WireVersion = core.ProtoChunk

var (
	// ErrMalformed reports a message that does not decode.
	ErrMalformed = errors.New("chunkstore: malformed message")
	// ErrWireVersion reports a message of another wire version.
	ErrWireVersion = errors.New("chunkstore: message of another wire version")
)

// Kind tags a message; zero is never a kind.
type Kind uint8

// Message kinds.
const (
	KindHello Kind = iota + 1
	KindWrite
	KindReplicaWrite
	KindPunch
	KindReplicaPunch
	KindAck
	KindReply
	KindRead
	KindReadReply
	KindLeaseRequest
	KindGrant
	KindHeartbeat
	KindReport
	KindMemberTimeout
	KindProbe
	KindProbeReply
	KindPeer
	KindPeerReply
	KindPersist
	KindPersistAck
	KindRecover
	KindRecoverRead
	kindEnd
)

// Status is how a Response answers.
type Status uint8

// Reply statuses.
const (
	StatusOK Status = iota
	StatusNoSpace
	StatusRefused
	StatusMismatch
	StatusMissing
	StatusUnfound
	StatusStale
	// StatusDeleted answers a write of a volume being deleted.
	StatusDeleted
	// StatusUntaken refuses a client's write as StatusRefused does, and says that the primary ordered nothing for
	// this copy of it and keeps none.
	StatusUntaken
)

func replyTakes(k Kind, st Status) bool {
	var set uint16
	switch k {
	case KindAck:
		set = 1<<StatusOK | 1<<StatusNoSpace | 1<<StatusRefused
	case KindReply:
		set = 1<<StatusOK | 1<<StatusNoSpace | 1<<StatusRefused | 1<<StatusMismatch | 1<<StatusUnfound | 1<<StatusStale | 1<<StatusDeleted | 1<<StatusUntaken
	case KindReadReply:
		set = 1<<StatusOK | 1<<StatusRefused | 1<<StatusMissing | 1<<StatusUnfound
	}
	return st < 16 && set&(1<<st) != 0
}

const headSize = 10

var le = binary.LittleEndian

// MakeVersion packs interval k and counter n into the version k.n.
func MakeVersion(interval, counter uint32) uint64 { return uint64(interval)<<32 | uint64(counter) }

func validVersion(v uint64) bool { return (v>>32 == 0) == (uint32(v) == 0) }

func validRange(off, n uint32) bool { return n > 0 && uint64(off)+uint64(n) <= core.ChunkSize }

func dataBytes(off, n uint32) int {
	first, last := spanOf(off, n)
	return (int(last) - int(first) + 1) * core.BlockSize
}

// edgeBytes is the data of a member's punch: the blocks its range covers in part, merged by the primary.
func edgeBytes(off, n uint32) int {
	first, last := spanOf(off, n)
	edges := 0
	if _, _, part := partial(off, n, first); part {
		edges++
	}
	if _, _, part := partial(off, n, last); part && last != first {
		edges++
	}
	return edges * core.BlockSize
}

// PGFields name a PG as its sender's table has it: the table's epoch and the PG's interval in it.
type PGFields struct {
	Epoch    uint64
	PG       core.PGID
	Interval uint32
}

// PGReport is an activation or recovered report of a PG as its sender's table names it, with its
// pool's pg_count in that table, since a split renumbers the pool's PGs.
type PGReport struct {
	PGFields
	PGCount uint32
}

// Hello opens a client's connection with its session and incarnation.
type Hello struct {
	ID          core.RequestID
	Session     uint64
	Incarnation uint64
}

// Update is a chunk write or punch, from a client to the primary or, with the version it ordered, from the primary to a member, a member's punch carrying the edge blocks the primary merged; a purger's punch names its shard and Raft term, which its session and incarnation hold too, and no other update names either. A recovery write (KindRecover) covers the whole chunk at the version, 0 for an absent chunk, it brings the member to, and carries a recovery buffer, or none when it only ends the chunk's listing; Source is the disk its image was read from, 0 when it needed none.
type Update struct {
	Kind        Kind
	ID          core.RequestID
	PG          PGFields
	Session     uint64
	Incarnation uint64
	Chunk       core.ChunkID
	Off         uint32
	Len         uint32
	Snapshot    uint64
	Shard       uint64
	Term        uint64
	Version     uint64
	HasExpect   bool
	Expect      uint64
	// Granted marks a client's flush of buffered data under a space grant, which write_limit admits.
	Granted bool
	Source  uint32
	// Oldest is at or below each request ID the client's session still has outstanding in the chunk's
	// PG as its pool was made, so in every PG the chunk's split from and their other halves. A client's request
	// ID is the update's ID, kept across resends; a member's update, whose ID is the send's, carries
	// it as Request.
	Oldest  uint64
	Request uint64
	// Floor is the session-table version a client's write or punch names: its primary orders it only
	// once its store holds that version or a newer one.
	Floor uint64
}

// Read asks for a chunk's committed bytes, or for version At when HasAt; with Recover (KindRecoverRead), a primary asks a member for the whole chunk's live image as a recovery buffer.
type Read struct {
	ID      core.RequestID
	PG      PGFields
	Chunk   core.ChunkID
	Off     uint32
	Len     uint32
	HasAt   bool
	At      uint64
	Recover bool
	// Floor is the session-table version a client's read names, as its writes do: its primary
	// serves it only once its store holds that version or a newer one.
	Floor uint64
}

// Response answers an Update or a Read; a refusal names the refuser's table epoch and the PG's interval in it.
type Response struct {
	Kind     Kind
	ID       core.RequestID
	Status   Status
	Version  uint64
	Epoch    uint64
	Interval uint32
	Fill     uint64
}

// LeaseRequest asks a grantor for a loop-pair lease, reporting the holder's table epoch.
type LeaseRequest struct {
	ID    core.RequestID
	Epoch uint64
}

// Grant answers a LeaseRequest: StatusOK with the support epoch and the grantor's run ID and CLOCK_MONOTONIC_RAW reading, or StatusRefused with the grantor's table epoch.
type Grant struct {
	ID      core.RequestID
	Status  Status
	Epoch   uint64
	Support uint64
	Run     uint64
	Raw     core.Tick
}

// Heartbeat between a loop pair carries the sender's table epoch and, as a grantor, its run ID and CLOCK_MONOTONIC_RAW reading.
type Heartbeat struct {
	ID    core.RequestID
	Epoch uint64
	Run   uint64
	Raw   core.Tick
}

// Latency is a member disk's acknowledgment latency as its primary saw it.
type Latency struct {
	Disk    uint32
	Latency core.Tick
}

// DiskState is what a node reports of one of its disks; Pools holds at most MaxDiskPools pools, by pool, each with live blocks.
type DiskState struct {
	Log    uint64
	Fill   uint64
	Oldest core.Tick
	Failed bool
	// Full is set while the disk's store is Full.
	Full  bool
	Pools []PoolLive
}

// RequestWindow is how far past the oldest outstanding request ID it names a client write or punch may name its own: a session's resend entries for a chunk then fill under a sixtieth of a recovery frame.
const RequestWindow = 4096

// MaxDiskPools is the most pools a disk heartbeat reports live blocks of.
const MaxDiskPools = 256

// MaxReportUnfound is the most unfound chunks a primary names in a report of a PG; an operator's give-up records those named, and another gives up the rest.
const MaxReportUnfound = 64

// LeadState is what a primary reports of a PG it leads: its pool's pg_count, since a split renumbers the pool's PGs, its interval, whether it leads it active and, when active, how many chunks its last peering left unfound, the first MaxReportUnfound of them in ascending order, and the copies its members still lack, which recovery counts down, with Short's bit p set for the member at place p of the interval's members while it lacks any. While its peering has not decided, Lost is the disks that answered it as lost, in ascending order (Peering.Lost).
type LeadState struct {
	PG       core.PGID
	PGCount  uint32
	Interval uint32
	Active   bool
	Unfound  uint32
	Lacking  uint32
	Short    uint8
	Chunks   []core.ChunkID
	Lost     []uint32
}

// Report is a node's heartbeat to the authority: the PGs whose primary activated, the PGs whose activated primary has recovered every member but a leaving one, member latencies, its disks and the PGs it leads.
type Report struct {
	ID          core.RequestID
	Activations []PGReport
	Recovered   []PGReport
	Latencies   []Latency
	Disks       []DiskState
	Leads       []LeadState
}

// MemberTimeout reports a member disk that kept a primary waiting past member_timeout.
type MemberTimeout struct {
	ID   core.RequestID
	PG   PGFields
	Disk uint32
}

// Probe asks a disk's owner loop how the disk is.
type Probe struct {
	ID   core.RequestID
	Disk uint32
}

// ProbeReply answers a Probe from memory.
type ProbeReply struct {
	ID     core.RequestID
	Log    uint64
	Oldest core.Tick
	Failed bool
}

// ChunkVersion is a chunk and one of its versions.
type ChunkVersion struct {
	Chunk   core.ChunkID
	Version uint64
}

// ChunkPeer is a chunk as a member reports it to peering: the newest version it holds whole, the newest it logged a record of, and, when Listed, the kept version its missing list names. Full says the member's log is full, so a member down for that alone can still serve the chunk's recovery read. Doubt is the newest version whose record its replay dropped as a torn tail with a bad chunk block, which may have been acknowledged and rotted since, 0 for none. Empty says the version it holds whole has no block, so a copy of it takes no room.
type ChunkPeer struct {
	Chunk  core.ChunkID
	Whole  uint64
	Logged uint64
	Listed bool
	Kept   uint64
	Full   bool
	Doubt  uint64
	Empty  bool
}

// Peering asks member disk Disk to adopt the interval in PG (KindPeer); the member answers, naming its disk, with the newest interval whose decision it persisted for the PG, 0 for none, each chunk of the PG it logged or lists, in Images each version a chunk's copy is an image of, and in Run the run of its store that says so, never 0 (KindPeerReply). The primary then hands it its missing list, each chunk's kept version, in Images the chunks its copy is the kept version's image of, and in Run that of the reply it made them from (KindPersist), which a KindPersistAck answers once durable with the interval in Decided, or refuses with Decided 0 and the member's own PG fields, as a member does whose store runs anew.
type Peering struct {
	Kind    Kind
	ID      core.RequestID
	PG      PGFields
	Disk    uint32
	Decided uint32
	Run     uint64
	Lost    bool
	Chunks  []ChunkPeer
	Missing []ChunkVersion
	Images  []ChunkVersion
}

// ErrFrameTooLong reports a frame over core.MaxMsgData, which no link carries.
var ErrFrameTooLong = errors.New("chunkstore: frame too long to send")

// Attach puts a frame and its data buffer on m: inline up to MaxInlineMsg bytes, and a longer frame, which has no data, alone in a pool buffer zero-padded to whole blocks.
func Attach(pool core.BufPool, m *core.Msg, frame []byte, data core.IOBuf) error {
	if len(frame) <= core.MaxInlineMsg {
		m.Len, m.Buf = uint16(copy(m.Body[:], frame)), data
		return nil
	}
	if data != core.NoBuf {
		panic("chunkstore: a frame over MaxInlineMsg bytes with a data buffer")
	}
	if len(frame) > core.MaxMsgData {
		pool.TooLong(len(frame))
		return ErrFrameTooLong
	}
	buf, err := pool.AllocZeroed(len(frame))
	if err != nil {
		return err
	}
	copy(pool.Bytes(buf), frame)
	m.Len, m.Buf = 0, buf
	return nil
}

// Frame returns the frame m carries and the length of its data buffer.
func Frame(pool core.BufPool, m *core.Msg) (frame []byte, data int) {
	switch {
	case m.Buf == core.NoBuf:
		return m.Inline(), 0
	case m.Len == 0:
		return pool.Bytes(m.Buf), 0
	}
	return m.Inline(), len(pool.Bytes(m.Buf))
}

// MsgType is m's type in a daemon's trace: a Raft group's message, or a chunkstore message by its kind.
func MsgType(pool core.BufPool, m *core.Msg) uint64 {
	if m.Group() {
		return uint64(trace.MsgGroup)
	}
	f, _ := Frame(pool, m)
	k, _ := Peek(f)
	return uint64(trace.MsgChunk) + uint64(k)
}

// Peek returns a frame's kind.
func Peek(b []byte) (Kind, error) {
	if len(b) == 0 {
		return 0, ErrMalformed
	}
	if b[0] != WireVersion {
		return 0, ErrWireVersion
	}
	if len(b) < headSize || b[1] == 0 || Kind(b[1]) >= kindEnd {
		return 0, ErrMalformed
	}
	return Kind(b[1]), nil
}

func appendHead(dst []byte, k Kind, id core.RequestID) []byte {
	return le.AppendUint64(append(dst, WireVersion, byte(k)), uint64(id))
}

func appendPG(dst []byte, p *PGFields) []byte {
	dst = le.AppendUint64(dst, p.Epoch)
	dst = le.AppendUint32(dst, uint32(p.PG.Pool))
	dst = le.AppendUint32(dst, p.PG.Index)
	return le.AppendUint32(dst, p.Interval)
}

func appendReported(dst []byte, p *PGReport) []byte {
	return le.AppendUint32(appendPG(dst, &p.PGFields), p.PGCount)
}

// peerListed, peerFull and peerEmpty are a ChunkPeer's flags, in the byte that carried Listed alone.
const (
	peerListed = 1 << iota
	peerFull
	peerEmpty
)

// diskFailed and diskFull are a DiskState's flags, in the byte that carried Failed alone.
const (
	diskFailed = 1 << iota
	diskFull
)

func diskFlags(d DiskState) byte {
	var f byte
	if d.Failed {
		f |= diskFailed
	}
	if d.Full {
		f |= diskFull
	}
	return f
}

func appendBool(dst []byte, v bool) []byte {
	if v {
		return append(dst, 1)
	}
	return append(dst, 0)
}

// AppendHello appends h's frame.
func AppendHello(dst []byte, h *Hello) []byte {
	dst = appendHead(dst, KindHello, h.ID)
	return le.AppendUint64(le.AppendUint64(dst, h.Session), h.Incarnation)
}

// DecodeHello decodes a hello frame.
func DecodeHello(b []byte, data int, h *Hello) error {
	r, err := open(b, data, KindHello)
	h.ID = r.id
	h.Session, h.Incarnation = r.u64(), r.u64()
	return r.done(err)
}

// The flags byte of an update: its expect_ver is present, and it is a flush under a space grant.
const (
	expectFlag  = 0x01
	grantedFlag = 0x02
)

// AppendUpdate appends u's frame; a write's data travels as the message's buffer.
func AppendUpdate(dst []byte, u *Update) []byte {
	dst = appendPG(appendHead(dst, u.Kind, u.ID), &u.PG)
	dst = le.AppendUint64(le.AppendUint64(dst, u.Session), u.Incarnation)
	dst = u.Chunk.AppendTo(dst)
	dst = le.AppendUint32(le.AppendUint32(dst, u.Off), u.Len)
	dst = le.AppendUint64(le.AppendUint64(le.AppendUint64(dst, u.Snapshot), u.Shard), u.Term)
	dst = le.AppendUint64(dst, u.Version)
	dst = le.AppendUint64(append(dst, flagIf(u.HasExpect, expectFlag)|flagIf(u.Granted, grantedFlag)), u.Expect)
	switch u.Kind {
	case KindRecover:
		dst = le.AppendUint32(dst, u.Source)
	case KindReplicaWrite, KindReplicaPunch:
		dst = le.AppendUint64(le.AppendUint64(dst, u.Request), u.Oldest)
	default:
		dst = le.AppendUint64(le.AppendUint64(dst, u.Oldest), u.Floor)
	}
	return dst
}

// DecodeUpdate decodes a write or punch frame whose data buffer holds data bytes: a write's are the blocks its range touches.
func DecodeUpdate(b []byte, data int, u *Update) error {
	r, err := open(b, 0, KindWrite, KindReplicaWrite, KindPunch, KindReplicaPunch, KindRecover)
	u.Kind, u.ID = r.kind, r.id
	u.PG = r.pg()
	u.Session, u.Incarnation = r.u64(), r.u64()
	u.Chunk = r.chunk()
	u.Off, u.Len = r.u32(), r.u32()
	u.Snapshot, u.Shard, u.Term, u.Version = r.u64(), r.u64(), r.u64(), r.u64()
	flags := r.u8()
	u.HasExpect, u.Granted, u.Expect = flags&expectFlag != 0, flags&grantedFlag != 0, r.u64()
	u.Source, u.Request, u.Oldest, u.Floor = 0, 0, 0, 0
	switch r.kind {
	case KindRecover:
		u.Source = r.u32()
	case KindReplicaWrite, KindReplicaPunch:
		u.Request, u.Oldest = r.u64(), r.u64()
	default:
		u.Oldest, u.Floor = r.u64(), r.u64()
	}
	if flags&^(expectFlag|grantedFlag) != 0 || !validVersion(u.Expect) || !u.HasExpect && u.Expect != 0 || u.Granted && u.Kind != KindWrite ||
		(u.Oldest > uint64(u.ID) || uint64(u.ID)-u.Oldest > RequestWindow) && (u.Kind == KindWrite || u.Kind == KindPunch) || u.Oldest > u.Request && (u.Kind == KindReplicaWrite || u.Kind == KindReplicaPunch) {
		r.bad = true
	}
	replica := u.Kind == KindReplicaWrite || u.Kind == KindReplicaPunch || u.Kind == KindRecover
	write := u.Kind == KindWrite || u.Kind == KindReplicaWrite
	want := 0
	switch {
	case !validRange(u.Off, u.Len):
	case write:
		want = dataBytes(u.Off, u.Len)
	case u.Kind == KindReplicaPunch:
		want = edgeBytes(u.Off, u.Len)
	case u.Kind == KindRecover:
		want = data
		if u.Off != 0 || u.Len != core.ChunkSize || data%core.BlockSize != 0 || u.Shard != 0 || u.Term != 0 || u.HasExpect {
			r.bad = true
		}
	}
	if !validRange(u.Off, u.Len) || data != want || !validVersion(u.Version) || replica != (u.Version != 0) && u.Kind != KindRecover ||
		!replica && u.Session == 0 || write && (u.Shard != 0 || u.Term != 0) {
		r.bad = true
	}
	if shard, term := uint64(0), uint64(0); u.Kind == KindPunch {
		if u.Session >= purgerSessions {
			shard, term = u.Session&^purgerSessions, u.Incarnation
		}
		r.bad = r.bad || u.Shard != shard || u.Term != term
	}
	return r.done(err)
}

// AppendRead appends rd's frame.
func AppendRead(dst []byte, rd *Read) []byte {
	k := KindRead
	if rd.Recover {
		k = KindRecoverRead
	}
	dst = appendPG(appendHead(dst, k, rd.ID), &rd.PG)
	dst = rd.Chunk.AppendTo(dst)
	dst = le.AppendUint32(le.AppendUint32(dst, rd.Off), rd.Len)
	dst = le.AppendUint64(appendBool(dst, rd.HasAt), rd.At)
	if !rd.Recover {
		dst = le.AppendUint64(dst, rd.Floor)
	}
	return dst
}

// DecodeRead decodes a read frame.
func DecodeRead(b []byte, data int, rd *Read) error {
	r, err := open(b, data, KindRead, KindRecoverRead)
	rd.ID, rd.Recover = r.id, r.kind == KindRecoverRead
	rd.PG = r.pg()
	rd.Chunk = r.chunk()
	rd.Off, rd.Len = r.u32(), r.u32()
	rd.HasAt, rd.At = r.optional()
	rd.Floor = 0
	if !rd.Recover {
		rd.Floor = r.u64()
	}
	if !validRange(rd.Off, rd.Len) || rd.Recover && (rd.Off != 0 || rd.Len != core.ChunkSize) {
		r.bad = true
	}
	return r.done(err)
}

// AppendResponse appends rp's frame; a read reply's blocks travel as the message's buffer, laid out as a write's, or a recovery buffer for a recovery read.
func AppendResponse(dst []byte, rp *Response) []byte {
	dst = append(appendHead(dst, rp.Kind, rp.ID), byte(rp.Status))
	dst = le.AppendUint64(le.AppendUint64(dst, rp.Version), rp.Epoch)
	return le.AppendUint64(le.AppendUint32(dst, rp.Interval), rp.Fill)
}

// DecodeResponse decodes an acknowledgment, reply or read reply frame whose data buffer holds data bytes.
func DecodeResponse(b []byte, data int, rp *Response) error {
	r, err := open(b, 0, KindAck, KindReply, KindReadReply)
	rp.Kind, rp.ID = r.kind, r.id
	rp.Status = Status(r.u8())
	rp.Version, rp.Epoch = r.u64(), r.u64()
	rp.Interval, rp.Fill = r.u32(), r.u64()
	dataOK := data == 0
	if rp.Kind == KindReadReply && rp.Status == StatusOK {
		dataOK = data > 0 && data%core.BlockSize == 0
	}
	if !replyTakes(rp.Kind, rp.Status) || !validVersion(rp.Version) || (rp.Status == StatusRefused || rp.Status == StatusUntaken) && rp.Interval == 0 ||
		!dataOK {
		r.bad = true
	}
	return r.done(err)
}

// AppendLeaseRequest appends lr's frame.
func AppendLeaseRequest(dst []byte, lr *LeaseRequest) []byte {
	return le.AppendUint64(appendHead(dst, KindLeaseRequest, lr.ID), lr.Epoch)
}

// DecodeLeaseRequest decodes a lease request frame.
func DecodeLeaseRequest(b []byte, data int, lr *LeaseRequest) error {
	r, err := open(b, data, KindLeaseRequest)
	lr.ID = r.id
	lr.Epoch = r.u64()
	return r.done(err)
}

// AppendGrant appends g's frame.
func AppendGrant(dst []byte, g *Grant) []byte {
	dst = le.AppendUint64(append(appendHead(dst, KindGrant, g.ID), byte(g.Status)), g.Epoch)
	return le.AppendUint64(le.AppendUint64(le.AppendUint64(dst, g.Support), g.Run), uint64(g.Raw))
}

// DecodeGrant decodes a grant frame.
func DecodeGrant(b []byte, data int, g *Grant) error {
	r, err := open(b, data, KindGrant)
	g.ID = r.id
	g.Status, g.Epoch = Status(r.u8()), r.u64()
	g.Support, g.Run, g.Raw = r.u64(), r.u64(), core.Tick(r.u64())
	if g.Status != StatusOK && g.Status != StatusRefused {
		r.bad = true
	}
	return r.done(err)
}

// AppendHeartbeat appends h's frame.
func AppendHeartbeat(dst []byte, h *Heartbeat) []byte {
	dst = le.AppendUint64(le.AppendUint64(appendHead(dst, KindHeartbeat, h.ID), h.Epoch), h.Run)
	return le.AppendUint64(dst, uint64(h.Raw))
}

// DecodeHeartbeat decodes a loop-pair heartbeat frame.
func DecodeHeartbeat(b []byte, data int, h *Heartbeat) error {
	r, err := open(b, data, KindHeartbeat)
	h.ID = r.id
	h.Epoch, h.Run, h.Raw = r.u64(), r.u64(), core.Tick(r.u64())
	return r.done(err)
}

const (
	pgFieldsSize  = 20
	pgReportSize  = pgFieldsSize + 4
	latencySize   = 12
	diskStateSize = 29
	poolLiveSize  = 12
	leadStateSize = 34
	chunkVerSize  = core.ChunkIDSize + 8
	chunkPeerSize = core.ChunkIDSize + 8 + 8 + 1 + 8 + 8
)

// AppendReport appends rp's frame.
func AppendReport(dst []byte, rp *Report) []byte {
	dst = le.AppendUint32(appendHead(dst, KindReport, rp.ID), uint32(len(rp.Activations)))
	for i := range rp.Activations {
		dst = appendReported(dst, &rp.Activations[i])
	}
	dst = le.AppendUint32(dst, uint32(len(rp.Recovered)))
	for i := range rp.Recovered {
		dst = appendReported(dst, &rp.Recovered[i])
	}
	dst = le.AppendUint32(dst, uint32(len(rp.Latencies)))
	for _, l := range rp.Latencies {
		dst = le.AppendUint64(le.AppendUint32(dst, l.Disk), uint64(l.Latency))
	}
	dst = le.AppendUint32(dst, uint32(len(rp.Disks)))
	for _, d := range rp.Disks {
		dst = le.AppendUint64(le.AppendUint64(le.AppendUint64(dst, d.Log), d.Fill), uint64(d.Oldest))
		dst = le.AppendUint32(append(dst, diskFlags(d)), uint32(len(d.Pools)))
		for _, p := range d.Pools {
			dst = le.AppendUint64(le.AppendUint32(dst, uint32(p.Pool)), p.Live)
		}
	}
	dst = le.AppendUint32(dst, uint32(len(rp.Leads)))
	for _, l := range rp.Leads {
		dst = le.AppendUint32(le.AppendUint32(le.AppendUint32(le.AppendUint32(dst, uint32(l.PG.Pool)), l.PG.Index), l.PGCount), l.Interval)
		dst = le.AppendUint32(append(le.AppendUint32(le.AppendUint32(appendBool(dst, l.Active), l.Unfound), l.Lacking), l.Short), uint32(len(l.Chunks)))
		for _, c := range l.Chunks {
			dst = c.AppendTo(dst)
		}
		dst = le.AppendUint32(dst, uint32(len(l.Lost)))
		for _, d := range l.Lost {
			dst = le.AppendUint32(dst, d)
		}
	}
	return dst
}

// DecodeReport decodes a report frame into rp, reusing its slices.
func DecodeReport(b []byte, data int, rp *Report) error {
	r, err := open(b, data, KindReport)
	rp.ID = r.id
	rp.Activations = rp.Activations[:0]
	for n := r.count(pgReportSize); n > 0; n-- {
		rp.Activations = append(rp.Activations, r.reported())
	}
	rp.Recovered = rp.Recovered[:0]
	for n := r.count(pgReportSize); n > 0; n-- {
		rp.Recovered = append(rp.Recovered, r.reported())
	}
	rp.Latencies = rp.Latencies[:0]
	for n := r.count(latencySize); n > 0; n-- {
		rp.Latencies = append(rp.Latencies, Latency{Disk: r.u32(), Latency: core.Tick(r.u64())})
	}
	rp.Disks = rp.Disks[:0]
	for n := r.count(diskStateSize); n > 0; n-- {
		var pools []PoolLive
		if len(rp.Disks) < cap(rp.Disks) {
			pools = rp.Disks[:len(rp.Disks)+1][len(rp.Disks)].Pools[:0]
		}
		d := DiskState{Log: r.u64(), Fill: r.u64(), Oldest: core.Tick(r.u64())}
		if f := r.u8(); f > diskFull|diskFailed {
			r.bad = true
		} else {
			d.Failed, d.Full = f&diskFailed != 0, f&diskFull != 0
		}
		d.Pools = r.pools(pools)
		rp.Disks = append(rp.Disks, d)
	}
	rp.Leads = rp.Leads[:0]
	for n := r.count(leadStateSize); n > 0; n-- {
		var chunks []core.ChunkID
		if len(rp.Leads) < cap(rp.Leads) {
			chunks = rp.Leads[:len(rp.Leads)+1][len(rp.Leads)].Chunks[:0]
		}
		l := LeadState{PG: core.PGID{Pool: core.PoolID(r.u32()), Index: r.u32()}, PGCount: r.u32(), Interval: r.u32(), Active: r.bool(), Unfound: r.u32(), Lacking: r.u32(), Short: r.u8(), Chunks: chunks}
		cs := r.count(core.ChunkIDSize)
		if core.CheckPGCount(l.PGCount) != nil || l.PG.Index >= l.PGCount || l.Interval == 0 || !l.Active && (l.Unfound != 0 || l.Lacking != 0) || (l.Lacking == 0) != (l.Short == 0) || cs != min(int(l.Unfound), MaxReportUnfound) {
			r.bad = true
		}
		for j := range cs {
			if r.bad {
				break
			}
			c := r.chunk()
			if j > 0 && compareChunk(c, l.Chunks[j-1]) <= 0 {
				r.bad = true
			}
			l.Chunks = append(l.Chunks, c)
		}
		for n := r.count(4); n > 0; n-- {
			l.Lost = append(l.Lost, r.u32())
		}
		if l.Active && len(l.Lost) > 0 || !slices.IsSorted(l.Lost) {
			r.bad = true
		}
		rp.Leads = append(rp.Leads, l)
	}
	return r.done(err)
}

// AppendMemberTimeout appends mt's frame.
func AppendMemberTimeout(dst []byte, mt *MemberTimeout) []byte {
	return le.AppendUint32(appendPG(appendHead(dst, KindMemberTimeout, mt.ID), &mt.PG), mt.Disk)
}

// DecodeMemberTimeout decodes a member_timeout report frame.
func DecodeMemberTimeout(b []byte, data int, mt *MemberTimeout) error {
	r, err := open(b, data, KindMemberTimeout)
	mt.ID = r.id
	mt.PG, mt.Disk = r.pg(), r.u32()
	return r.done(err)
}

// AppendProbe appends p's frame.
func AppendProbe(dst []byte, p *Probe) []byte {
	return le.AppendUint32(appendHead(dst, KindProbe, p.ID), p.Disk)
}

// DecodeProbe decodes a probe frame.
func DecodeProbe(b []byte, data int, p *Probe) error {
	r, err := open(b, data, KindProbe)
	p.ID, p.Disk = r.id, r.u32()
	return r.done(err)
}

// AppendProbeReply appends p's frame.
func AppendProbeReply(dst []byte, p *ProbeReply) []byte {
	dst = appendHead(dst, KindProbeReply, p.ID)
	return appendBool(le.AppendUint64(le.AppendUint64(dst, p.Log), uint64(p.Oldest)), p.Failed)
}

// DecodeProbeReply decodes a probe reply frame.
func DecodeProbeReply(b []byte, data int, p *ProbeReply) error {
	r, err := open(b, data, KindProbeReply)
	p.ID = r.id
	p.Log, p.Oldest, p.Failed = r.u64(), core.Tick(r.u64()), r.bool()
	return r.done(err)
}

// AppendPeering appends p's frame.
func AppendPeering(dst []byte, p *Peering) []byte {
	dst = le.AppendUint32(le.AppendUint32(appendPG(appendHead(dst, p.Kind, p.ID), &p.PG), p.Disk), p.Decided)
	if p.Kind == KindPeerReply || p.Kind == KindPersist {
		dst = le.AppendUint64(dst, p.Run)
	}
	dst = le.AppendUint32(appendBool(dst, p.Lost), uint32(len(p.Chunks)))
	for _, c := range p.Chunks {
		dst = le.AppendUint64(le.AppendUint64(c.Chunk.AppendTo(dst), c.Whole), c.Logged)
		f := byte(0)
		if c.Listed {
			f |= peerListed
		}
		if c.Full {
			f |= peerFull
		}
		if c.Empty {
			f |= peerEmpty
		}
		dst = le.AppendUint64(le.AppendUint64(append(dst, f), c.Kept), c.Doubt)
	}
	return appendChunkVersions(appendChunkVersions(dst, p.Missing), p.Images)
}

func appendChunkVersions(dst []byte, cvs []ChunkVersion) []byte {
	dst = le.AppendUint32(dst, uint32(len(cvs)))
	for _, cv := range cvs {
		dst = le.AppendUint64(cv.Chunk.AppendTo(dst), cv.Version)
	}
	return dst
}

// DecodePeering decodes a peering frame into p, reusing its slices: a request carries nothing more, a reply no missing list, a list to persist nothing but it, its images and its run, and an acknowledgment only the interval it persisted.
func DecodePeering(b []byte, data int, p *Peering) error {
	r, err := open(b, data, KindPeer, KindPeerReply, KindPersist, KindPersistAck)
	p.Kind, p.ID = r.kind, r.id
	p.PG = r.pg()
	p.Disk, p.Decided, p.Run = r.u32(), r.u32(), 0
	if p.Kind == KindPeerReply || p.Kind == KindPersist {
		p.Run = r.u64()
		r.bad = r.bad || p.Run == 0
	}
	p.Lost = r.bool()
	p.Chunks = p.Chunks[:0]
	for n := r.count(chunkPeerSize); n > 0; n-- {
		c := ChunkPeer{Chunk: r.chunk(), Whole: r.u64(), Logged: r.u64()}
		f := r.u8()
		c.Listed, c.Full, c.Empty, c.Kept, c.Doubt = f&peerListed != 0, f&peerFull != 0, f&peerEmpty != 0, r.u64(), r.u64()
		if f > peerListed|peerFull|peerEmpty || !validVersion(c.Kept) || !c.Listed && c.Kept != 0 || !validVersion(c.Whole) || !validVersion(c.Logged) || !validVersion(c.Doubt) {
			r.bad = true
		}
		p.Chunks = append(p.Chunks, c)
	}
	p.Missing = r.chunkVersions(p.Missing[:0])
	p.Images = r.chunkVersions(p.Images[:0])
	if p.Disk == 0 || p.Kind != KindPeerReply && (len(p.Chunks) > 0 || p.Lost) || p.Kind != KindPersist && len(p.Missing) > 0 ||
		p.Kind != KindPeerReply && p.Kind != KindPersist && len(p.Images) > 0 ||
		p.Decided != 0 && p.Kind != KindPeerReply && p.Kind != KindPersistAck {
		r.bad = true
	}
	return r.done(err)
}

func (r *reader) chunkVersions(cvs []ChunkVersion) []ChunkVersion {
	for n := r.count(chunkVerSize); n > 0; n-- {
		cv := ChunkVersion{Chunk: r.chunk(), Version: r.u64()}
		if !validVersion(cv.Version) {
			r.bad = true
		}
		cvs = append(cvs, cv)
	}
	return cvs
}

type reader struct {
	b    []byte
	n    int
	kind Kind
	id   core.RequestID
	bad  bool
}

var zeroField [core.ChunkIDSize]byte

// open checks a frame's head against the kinds the caller decodes; data is the length of a data buffer that none of them may have.
func open(b []byte, data int, kinds ...Kind) (reader, error) {
	r := reader{b: b, n: len(b)}
	k, err := Peek(b)
	if err != nil {
		r.bad = true
		return r, err
	}
	r.take(2)
	r.kind, r.id = k, core.RequestID(r.u64())
	r.bad = data != 0
	for _, want := range kinds {
		if k == want {
			return r, nil
		}
	}
	r.bad = true
	return r, nil
}

func (r *reader) take(n int) []byte {
	if r.bad || len(r.b) < n {
		r.bad = true
		return zeroField[:n]
	}
	p := r.b[:n]
	r.b = r.b[n:]
	return p
}

func (r *reader) u8() uint8   { return r.take(1)[0] }
func (r *reader) u32() uint32 { return le.Uint32(r.take(4)) }
func (r *reader) u64() uint64 { return le.Uint64(r.take(8)) }

// pools reads a disk's live blocks by pool into dst: at most MaxDiskPools, ascending, none reserved or empty.
func (r *reader) pools(dst []PoolLive) []PoolLive {
	n := r.count(poolLiveSize)
	if n > MaxDiskPools {
		r.bad = true
		return dst
	}
	for ; n > 0; n-- {
		p := PoolLive{Pool: core.PoolID(r.u32()), Live: r.u64()}
		if Reserved(p.Pool) || p.Live == 0 || len(dst) > 0 && p.Pool <= dst[len(dst)-1].Pool {
			r.bad = true
			return dst
		}
		dst = append(dst, p)
	}
	return dst
}

func (r *reader) bool() bool {
	v := r.u8()
	if v > 1 {
		r.bad = true
	}
	return v == 1
}

func (r *reader) chunk() core.ChunkID {
	return core.ChunkIDFromBytes([core.ChunkIDSize]byte(r.take(core.ChunkIDSize)))
}

func (r *reader) reported() PGReport {
	p := PGReport{PGFields: r.pg(), PGCount: r.u32()}
	if core.CheckPGCount(p.PGCount) != nil || p.PG.Index >= p.PGCount {
		r.bad = true
	}
	return p
}

func (r *reader) pg() PGFields {
	p := PGFields{Epoch: r.u64(), PG: core.PGID{Pool: core.PoolID(r.u32()), Index: r.u32()}, Interval: r.u32()}
	if p.Interval == 0 {
		r.bad = true
	}
	return p
}

// optional reads a flag byte and the version it makes present; an absent version must be zero.
func (r *reader) optional() (bool, uint64) {
	has, v := r.bool(), r.u64()
	if !validVersion(v) || !has && v != 0 {
		r.bad = true
	}
	return has, v
}

// count reads a list's length and checks that the frame holds that many entries of size bytes.
func (r *reader) count(size int) int {
	n := r.u32()
	if r.bad || uint64(n)*uint64(size) > uint64(len(r.b)) {
		r.bad = true
		return 0
	}
	return int(n)
}

// done ends a decode: an inline frame must end here, and a longer one, which travels in a pool buffer, be zero to the end of its last block.
func (r *reader) done(err error) error {
	if err != nil {
		return err
	}
	used := r.n - len(r.b)
	end := used
	if used > core.MaxInlineMsg {
		end = (used + core.BlockSize - 1) / core.BlockSize * core.BlockSize
	}
	if r.bad || r.n != end || !allZero(r.b) {
		return ErrMalformed
	}
	return nil
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func statusOf(err error) Status {
	switch {
	case err == nil:
		return StatusOK
	case errors.Is(err, disklog.ErrNoSpace):
		return StatusNoSpace
	case errors.Is(err, ErrVersion):
		return StatusMismatch
	case errors.Is(err, ErrDeleted):
		return StatusDeleted
	}
	return StatusRefused
}
