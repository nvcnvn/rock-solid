package meta

import (
	"fmt"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// maxBatchBytes is max_group_commit_bytes, the most Txns one log entry carries.
const maxBatchBytes = 1 << 20

// A log entry is a format byte, then its body: entryFormat's is Txns' encodings back to back,
// markerFormat's and verdictFormat's the replica comparison's (compare.go).
const (
	entryFormat = iota + 1
	markerFormat
	verdictFormat
)

// Config is a shard replica's settings.
type Config struct {
	// Raft is the replica's Raft settings, whose SnapshotData, Apply and CheckSnapshot the shard sets.
	Raft raftshard.Config
	// Tree is the settings of the state's LSM tree, with MaxPiece at least 4 KiB.
	Tree lsm.Config
	// State is the state a checkpoint's runs restored, which the shard takes, or nil for an empty one.
	State *State
	// CheckEvery is consistency_interval, ConsistencyInterval if 0.
	CheckEvery core.Tick
	// CheckBudget is the hash budget the replicas on the shard's loop share, its own if nil.
	CheckBudget *CheckBudget
	// Release is the format level this build brings, 0 for a test's that takes part in none: a replica
	// decodes the entry formats up to it, and a control-plane host stops once its group commits a higher one.
	Release uint32
	// Restored is whether a metadata restore made the group, which serves nobody until its load ends.
	Restored bool
}

// Answer is the outcome of the Txn proposed under Token.
type Answer struct {
	Token  uint64
	Result Result
	// Err is raft.ErrProposalDropped for a Txn that may or may not have applied, ErrMalformed, or ErrForgotten.
	Err error
}

// Output is what one call into a shard hands its driver: the Raft replica's output and the answers to Txns this replica proposed.
type Output struct {
	Raft    raftshard.Output
	Answers []Answer
}

// Reset empties the output for reuse, keeping each answer's buffers.
func (o *Output) Reset() {
	o.Raft.Reset()
	o.Answers = o.Answers[:0]
}

// Shard is one replica of a MetaStore shard: its Raft replica and its state machine.
type Shard struct {
	raft  *raftshard.Shard
	log   *raftshard.Storage
	state *State
	id    uint64
	group uint64
	trace tracer
	// out is the output of the call in progress, which answers go to.
	out *Output
	// batch holds the Txns gathered for the next entry, and queued their tokens.
	batch  []byte
	queued []uint64
	// waits are the proposed entries not yet applied, in log order, and sent their Txns' tokens from head.
	waits []proposal
	sent  []uint64
	head  int
	free  [][]byte
	txn   Txn
	res   Result
	// halted is the index of the committed entry the replica stopped applying at, one it could not decode, a verdict that halted it or the first it did not apply when it halted on a lost log, or 0; newest is the newest entry format it decodes.
	halted   uint64
	haltedBy HaltCause
	newest   byte
	// format is the format level the replica's node learned, 0 before it learned one; writeUngated is a test's plant.
	format       uint32
	writeUngated bool
	cmp          checker
	leads        [leaderChangesKept]LeaderChange
	// closed is a group a restore made and has not loaded whole, and loadAt when this replica last took a Txn of the load, or started.
	closed bool
	loadAt core.Tick
}

// leaderChangesKept is how many leader changes a replica keeps for its facts.
const leaderChangesKept = 4

// LeaderChange is a leader the replica learned of: its term, its replica ID and when on ctx.Now.
type LeaderChange struct {
	Term, Leader uint64
	At           core.Tick
}

// proposal is an entry this replica proposed as leader: its term, its Txn count, and its buffer,
// which Raft holds until the entry applies or a later term's does.
type proposal struct {
	term uint64
	n    int
	buf  []byte
}

// NewShard starts a replica from its Raft storage and cfg's State, or an empty state at the
// storage's base; a restored snapshot a replay made the base replaces either. The replica hands
// over again the entries after the base, and the state skips those it applied.
func NewShard(cfg Config) (*Shard, error) {
	base := cfg.Raft.Storage.Base().Index
	st := cfg.State
	if st == nil {
		var err error
		if st, err = NewState(cfg.Tree, base); err != nil {
			return nil, err
		}
	}
	if data := cfg.Raft.Storage.TakeBaseData(); data != nil {
		if err := st.Restore(base, data); err != nil {
			st.Close()
			return nil, err
		}
	}
	s := &Shard{state: st, log: cfg.Raft.Storage, id: cfg.Raft.ID, group: cfg.Raft.Group}
	s.newest = newestFormat(cfg.Release)
	s.cmp.every = cfg.CheckEvery
	if s.cmp.every == 0 {
		s.cmp.every = ConsistencyInterval
	}
	if s.cmp.budget = cfg.CheckBudget; s.cmp.budget == nil {
		s.cmp.budget = &CheckBudget{}
	}
	s.cmp.jitter = checkJitter(cfg.Raft.Seed, s.cmp.every)
	s.cmp.held, _ = s.log.LastIndex()
	s.cmp.heldTerm, _ = s.log.Term(s.cmp.held)
	cfg.Raft.SnapshotData, cfg.Raft.Apply, cfg.Raft.CheckSnapshot = s.snapshotData, s.apply, CheckSnapshot
	var err error
	if s.raft, err = raftshard.New(cfg.Raft); err != nil {
		st.Close()
		return nil, err
	}
	s.haltIfNamed()
	s.closed = cfg.Restored && s.state.unloaded()
	return s, nil
}

// Close gives the state's page slabs back; the shard may not be used after.
func (s *Shard) Close() { s.state.Close() }

// Raft is the replica, for calls that hand no entries over: Start, OnEvent, Durable and ReadIndex go through the shard.
func (s *Shard) Raft() *raftshard.Shard { return s.raft }

// State is the replica's state machine.
func (s *Shard) State() *State { return s.state }

// Start starts the replica's clock, as raftshard.Shard.Start.
func (s *Shard) Start(ctx *core.Context, out *Output) {
	s.out, s.loadAt = out, ctx.Now
	s.raft.Start(ctx, &out.Raft)
}

// OnEvent hands the replica an event, as raftshard.Shard.OnEvent.
func (s *Shard) OnEvent(ctx *core.Context, ev *core.Event, out *Output) {
	s.out = out
	s.state.expireViews(ctx.Now)
	s.raft.OnEvent(ctx, ev, &out.Raft)
	s.after(ctx)
}

// ReadIndex asks for a read's commit index, as raftshard.Shard.ReadIndex.
func (s *Shard) ReadIndex(ctx *core.Context, rctx []byte, out *Output) {
	s.out = out
	s.raft.ReadIndex(ctx, rctx, &out.Raft)
	s.after(ctx)
}

// Durable reports the round in flight durable, as raftshard.Shard.Durable, after proposing the Txns gathered during it.
func (s *Shard) Durable(ctx *core.Context, round uint64, out *Output) {
	s.out = out
	// The Txns that arrived during the round go out as one entry, which the next round carries.
	if len(s.queued) > 0 {
		s.propose(ctx)
	}
	s.raft.Durable(ctx, round, &out.Raft)
	s.after(ctx)
}

// Txn proposes t, which an Answer under token settles, or refuses it with ErrServerToken for a
// token with ServerToken set, Check's error, ErrReplayTagged, a NotLeader off the leader, halted
// or not, and for all but a load's Txns in a closed group, or ErrHalted at a halted leader.
func (s *Shard) Txn(ctx *core.Context, t *Txn, token uint64, out *Output) error {
	if token&ServerToken != 0 {
		return ErrServerToken
	}
	return s.submit(ctx, t, token, out)
}

func (s *Shard) submit(ctx *core.Context, t *Txn, token uint64, out *Output) error {
	// A Txn is proposed at once when no round is in flight, or else gathered with the others
	// arriving during the round into one entry, which the round's Durable proposes. Txns gathered
	// while none is go out with it, refused or not.
	err := s.gather(ctx, t, token, out)
	if len(s.batch) > 0 && !s.raft.Flushing() {
		s.propose(ctx)
	}
	if err == nil {
		s.after(ctx)
	}
	return err
}

// gather adds t to the entry the next proposal sends, under token.
func (s *Shard) gather(ctx *core.Context, t *Txn, token uint64, out *Output) error {
	s.out = out
	n, err := t.Check()
	if err != nil {
		return err
	}
	if t.Replay != nil && writesReplayTagged(t) {
		return ErrReplayTagged
	}
	if s.raft.Leader() != s.id {
		return s.notLeader()
	}
	if s.halted != 0 {
		return ErrHalted
	}
	if s.closed {
		if !loads(t) {
			return s.notLeader()
		}
		s.loadAt = ctx.Now
	}
	if len(s.batch)+n > maxBatchBytes {
		s.propose(ctx)
	}
	if len(s.batch) == 0 {
		s.batch = append(s.takeBuf(), s.txnFormat())
	}
	s.batch = appendTxn(s.batch, t)
	s.queued = append(s.queued, token)
	return nil
}

// serving reports whether the replica leads its group and has not halted, and no restore has yet to load the group.
func (s *Shard) serving() bool { return s.raft.Leader() == s.id && s.halted == 0 && !s.closed }

// Restoring reports whether a restore made the group and has not loaded it whole, and how long
// ago this replica last took a Txn of the load, or started.
func (s *Shard) Restoring(now core.Tick) (bool, core.Tick) {
	return s.closed, now - min(s.loadAt, now)
}

// notLeader is the replica's refusal of what only a leader serves: its term and the leader it
// heard in it, or none when it heard none or leads itself.
func (s *Shard) notLeader() NotLeader {
	nl := NotLeader{Group: s.group, Term: s.raft.Term()}
	if lead := s.raft.Leader(); lead != s.id && lead != 0 {
		if node, ok := s.raft.Node(lead); ok {
			nl.Leader, nl.Node = lead, node.Node
		}
	}
	return nl
}

// after notes a leader or term the replica newly learned of, takes a Raft replica's halt on a lost log as the replica's, at the first entry it did not
// apply, runs the replica comparison, then answers every Txn waiting or gathered dropped once the
// replica left its group or halted, as it applies nothing more.
func (s *Shard) after(ctx *core.Context) {
	if lead, term := s.raft.Leader(), s.raft.Term(); lead != 0 && (lead != s.leads[0].Leader || term != s.leads[0].Term) {
		copy(s.leads[1:], s.leads[:])
		s.leads[0] = LeaderChange{Term: term, Leader: lead, At: ctx.Now}
	}
	if s.halted == 0 && s.raft.Halted() {
		s.halted, s.haltedBy = s.state.applied+1, HaltLostLog
	}
	if s.compare(ctx); s.out.Raft.Removed || s.halted != 0 {
		s.drop(s.out)
	}
}

// drop answers every Txn waiting or gathered dropped, in out.
func (s *Shard) drop(out *Output) {
	s.out = out
	for len(s.waits) > 0 {
		s.settle(0, raft.ErrProposalDropped)
	}
	for _, token := range s.queued {
		s.answer(token).Err = raft.ErrProposalDropped
	}
	s.batch, s.queued = nil, s.queued[:0]
}

// Applied is the index the state machine applied through and the configuration there, which the
// log compacts to once a flush of the memtable that applied it is durable. The Raft replica's
// applied index runs past a halt, so a halted replica's is its log's base: it compacts no further.
func (s *Shard) Applied() (uint64, raftpb.ConfState) {
	if s.halted != 0 {
		b := s.log.Base()
		return b.Index, b.ConfState
	}
	return s.raft.Applied()
}

// Report is the replica as its node's heartbeat reports it, its voters dst's.
func (s *Shard) Report(dst []uint64) ReplicaReport {
	_, cs := s.raft.Applied()
	removed, _ := s.raft.Removed()
	return ReplicaReport{Group: s.group, ID: s.id, ConfIndex: s.raft.ConfIndex(), Joint: len(cs.VotersOutgoing) != 0, Removed: removed,
		Voters: append(dst[:0], cs.Voters...)}
}

// Deleting appends to dst, while the replica leads its group, the pool and ID of each volume record
// in its state that says deleting, which its node's heartbeat names for the control plane to list.
func (s *Shard) Deleting(dst []chunkstore.DeletingVolume) []chunkstore.DeletingVolume {
	if !s.serving() {
		return dst
	}
	var r ScanResult
	start := []byte{SpaceVolume}
	for {
		if s.state.Scan(start, []byte{SpaceVolume + 1}, 256, &r) != nil {
			return dst
		}
		for _, kv := range r.KVs {
			var k Key
			if DecodeKey(kv.Key, &k) != nil || k.Tag != VolumeRecord || k.Volume == 0 {
				continue
			}
			if v, err := DecodeVolume(kv.Value); err == nil && v.Deleting {
				dst = append(dst, chunkstore.DeletingVolume{Pool: v.Pool, Volume: core.VolumeID(k.Volume)})
			}
		}
		if !r.More {
			return dst
		}
		start = after(r.KVs[len(r.KVs)-1].Key)
	}
}

// Name is the replica's group and replica ID.
func (s *Shard) Name() (group, id uint64) { return s.group, s.id }

// Halted is the index of the committed entry the replica stopped applying at, one it could not decode, a verdict that halted it or the first it did not apply when it halted on a lost log, or 0.
func (s *Shard) Halted() uint64 { return s.halted }

// LeaderChanges are the last leaders the replica learned of since it started, newest first, zero past the oldest.
func (s *Shard) LeaderChanges() [leaderChangesKept]LeaderChange { return s.leads }

// HaltCause is why the replica halted, 0 while it runs.
func (s *Shard) HaltCause() HaltCause { return s.haltedBy }

// snapshotData is the state at index, or nil from a halted replica, whose state stopped before it, or one whose state is past it, as its log is applied again after a restart; a follower refuses a snapshot without data.
func (s *Shard) snapshotData(index uint64) []byte {
	if s.halted != 0 || s.state.applied > index {
		return nil
	}
	return s.state.SnapshotData(index)
}

// Scan reads [start, end) from the replica's applied state, as State.Scan; whether a replica may serve it is its caller's to decide.
func (s *Shard) Scan(start, end []byte, limit int, r *ScanResult) error {
	if s.halted != 0 {
		return ErrHalted
	}
	return s.state.Scan(start, end, limit, r)
}

func (s *Shard) propose(ctx *core.Context) {
	term := s.raft.Term()
	if err := s.raft.Propose(ctx, s.batch, &s.out.Raft); err != nil {
		for _, token := range s.queued {
			s.answer(token).Err = err
		}
		s.free = append(s.free, s.batch[:0])
	} else {
		s.waits = append(s.waits, proposal{term: term, n: len(s.queued), buf: s.batch})
		s.sent = append(s.sent, s.queued...)
	}
	s.batch, s.queued = nil, s.queued[:0]
}

func (s *Shard) takeBuf() []byte {
	if n := len(s.free); n > 0 {
		b := s.free[n-1]
		s.free = s.free[:n-1]
		return b
	}
	return make([]byte, 0, 4<<10)
}

// apply restores a snapshot and applies committed entries as the Raft replica hands them over; a halted replica takes neither.
func (s *Shard) apply(snap raftpb.Snapshot, ents []raftpb.Entry) {
	s.applyAll(snap, ents)
	s.closed = s.closed && s.state.unloaded()
}

func (s *Shard) applyAll(snap raftpb.Snapshot, ents []raftpb.Entry) {
	if s.halted != 0 && !s.cmp.plant.applyPastHalt {
		return
	}
	if !raft.IsEmptySnap(snap) {
		// A replica on the round driver restored the snapshot before telling Raft its round durable.
		if snap.Metadata.Index != s.state.applied {
			if err := s.state.Restore(snap.Metadata.Index, snap.Data); err != nil {
				panic(fmt.Sprintf("meta: a snapshot that passed CheckSnapshot does not restore: %v", err))
			}
		}
		for len(s.waits) > 0 {
			s.settle(0, raft.ErrProposalDropped)
		}
		if !s.cmp.plant.runOnInstall {
			if s.haltIfNamed(); s.halted != 0 {
				return
			}
		}
	}
	for i := range ents {
		if s.applyEntry(&ents[i]); s.halted != 0 && !s.cmp.plant.applyPastHalt {
			return
		}
	}
}

// applyEntry applies e's Txns, answering those this replica proposed, or halts at e if it does
// not decode whole: skipping it would leave this replica's state apart from those that applied it.
func (s *Shard) applyEntry(e *raftpb.Entry) {
	if e.Index <= s.state.applied {
		return
	}
	// A proposal of an earlier term than e's still waiting never committed, since a log's terms only rise.
	for len(s.waits) > 0 && s.waits[0].term < e.Term {
		s.settle(0, raft.ErrProposalDropped)
	}
	if e.Type != raftpb.EntryNormal || len(e.Data) == 0 {
		s.state.applied = e.Index
		return
	}
	if !s.decodes(e.Data) {
		s.stopCheck()
		s.halted, s.haltedBy = e.Index, HaltDecode
		s.haltRaft()
		return
	}
	switch e.Data[0] {
	case markerFormat:
		s.state.applied = e.Index
		s.mark(e.Index, e.Term)
		return
	case verdictFormat:
		if s.verdict(e.Index, e.Data); s.halted == 0 {
			s.state.applied = e.Index
		}
		return
	}
	s.state.applied = e.Index
	mine := len(s.waits) > 0 && s.waits[0].term == e.Term
	n := 0
	for b := e.Data[1:]; len(b) > 0; n++ {
		b, _ = decodeTxn(b, &s.txn)
		if !mine {
			_ = s.state.Apply(&s.txn, &s.res)
			s.traceTxn(e.Index, n, e.Term)
			continue
		}
		a := s.answer(s.sent[s.head])
		s.head++
		a.Err = s.state.Apply(&s.txn, &a.Result)
		s.traceTxn(e.Index, n, e.Term)
	}
	if mine {
		s.settle(n, ErrMalformed)
	}
}

// decodes reports whether every Txn of an entry's data decodes in a format this replica knows.
func (s *Shard) decodes(data []byte) bool {
	switch {
	case data[0] < entryFormat || data[0] > s.newest:
		return false
	case data[0] == markerFormat:
		return len(data) == 1
	case data[0] == verdictFormat:
		return (len(data)-1)%8 == 0
	}
	var err error
	for b := data[1:]; len(b) > 0 && err == nil; {
		b, err = decodeTxn(b, &s.txn)
	}
	return err == nil
}

// settle answers the oldest proposal's Txns from the done-th on with err, and frees its buffer.
func (s *Shard) settle(done int, err error) {
	p := s.waits[0]
	for range p.n - done {
		s.answer(s.sent[s.head]).Err = err
		s.head++
	}
	s.free = append(s.free, p.buf[:0])
	s.waits = append(s.waits[:0], s.waits[1:]...)
	if s.head == len(s.sent) {
		s.sent, s.head = s.sent[:0], 0
	}
}

// answer is a fresh answer for token in the call's output, reusing an earlier one's buffers.
func (s *Shard) answer(token uint64) *Answer {
	o := s.out
	if n := len(o.Answers); n < cap(o.Answers) {
		o.Answers = o.Answers[:n+1]
	} else {
		o.Answers = append(o.Answers, Answer{})
	}
	a := &o.Answers[len(o.Answers)-1]
	a.Token, a.Err = token, nil
	a.Result.FailedCheck, a.Result.Actual, a.Result.Updated = -1, nil, a.Result.Updated[:0]
	return a
}
