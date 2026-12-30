package meta

import (
	"encoding/binary"
	"hash"
	"hash/fnv"
	"math/rand/v2"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// ConsistencyInterval is consistency_interval, how often a group's leader commits a check marker.
const ConsistencyInterval = core.Tick(3_600_000_000)

// A marker entry is its format byte alone; a verdict entry is its format byte, then the IDs of the
// replicas it halts, each 8 bytes big-endian, or none when it halts every replica.
var markerEntry = []byte{markerFormat}

// checker is a replica's part in the replica comparison (models/compare/compare.tla).
type checker struct {
	// every is consistency_interval, and at when this replica last applied a marker or started,
	// 0 until the next call with a clock, less jitter the first time.
	every, at, jitter core.Tick
	budget            *CheckBudget
	// index is the marker of the last check; the state hashes it while hashing.
	index   uint64
	hashing bool
	// due is whether a voter's node restarted, as on another release, and no marker past owed applied since, owed the last
	// index of this replica's log when it saw that, which every voter reaches before the marker, and asked the term this
	// leader proposed that marker in. A marker at or before owed may be one the voter's log held as it stopped.
	due         bool
	owed, asked uint64
	stepped     core.Tick
	// held and heldTerm are the last entry of the log this replica started with, less those a later leader replaced.
	held, heldTerm uint64
	// sent are the replicas this leader proposed halting in term, sentAll whether it proposed
	// halting every one; checks and tally are scratch.
	term    uint64
	sent    []uint64
	sentAll bool
	// done is whether every voter reported its check at index to this leader and each that differs
	// is named, judged the raftshard.CheckVersion the leader last judged with.
	done   bool
	judged uint64
	checks []raftshard.Check
	tally  []tally
	plant  comparePlants
}

// tally is how many voters reported hash.
type tally struct {
	hash uint64
	n    int
}

// comparePlants are bugs a test plants, each a rule of the comparison model left out: a check
// that hashes the tree as it is at each step rather than as of its marker (PointInTime), a
// majority counted among the reports rather than the voters (MajorityOfVoters), a leader that
// halts no replica apart from the majority (HaltMinority), one that halts no replica when no
// majority can form (HaltGroup), one that halts each replica whose hash differs from its own
// (MajorityNotOwn), and a replica that installs a snapshot past the verdict naming it and runs
// on (HaltOnInstall); one halted, by a verdict or an entry it cannot decode, that goes on
// taking entries and applying them (Apply's Live guard), which facts show to the auditor; and a
// replica that applies a marker and starts no check there (CheckAtMarker).
type comparePlants struct {
	hashNow, majorityOfReports, noMinorityHalt, noGroupHalt, ownHash, runOnInstall, applyPastHalt, skipMarker bool
}

// stateCheck is the state's hash of itself as of a marker, a step at a time.
type stateCheck struct {
	view *lsm.View
	it   lsm.Iter
	from []byte
	sum  hash.Hash64
	lens [binary.MaxVarintLen64]byte
	// live is the hashNow plant: steps read the tree as it is.
	live bool
}

// beginCheck starts hashing the state as it is now, ending any check in progress.
func (s *State) beginCheck(live bool) {
	c := &s.chk
	s.endCheck()
	if c.sum == nil {
		c.sum = fnv.New64a()
	}
	c.sum.Reset()
	c.from, c.live = append(c.from[:0], userStart...), live
	if !live {
		c.view = s.tree.View()
	}
}

// endCheck closes the view a check holds.
func (s *State) endCheck() {
	if s.chk.view != nil {
		s.chk.view.Close()
		s.chk.view = nil
	}
}

// CheckBudget is the bytes of keys and values the checks sharing it hash a loop pass, MaxScanBytes:
// the replicas on a loop share one, so a pass hashes no more however many check at once.
type CheckBudget struct {
	pass core.Tick
	left int
}

// step takes the next step of s's check within what the pass at now has left, and reports its
// hash once it hashed every key.
func (b *CheckBudget) step(now core.Tick, s *State) (uint64, bool) {
	if b.pass != now {
		b.pass, b.left = now, MaxScanBytes
	}
	if b.left <= 0 {
		return 0, false
	}
	sum, done, n := s.checkStep(b.left)
	b.left -= n
	return sum, done
}

// checkJitter is how much sooner than consistency_interval a replica started with seed marks
// first, so the groups of a node started together do not hash together.
func checkJitter(seed uint64, every core.Tick) core.Tick {
	return core.Tick(rand.New(rand.NewPCG(seed, 2)).Uint64N(uint64(every)))
}

// checkStep hashes the next keys of the check in progress, at most limit bytes of keys and
// values but at least one key, and reports the bytes it hashed and its hash once it hashed every key.
func (s *State) checkStep(limit int) (uint64, bool, int) {
	c := &s.chk
	if c.live {
		s.tree.Iter(&c.it)
	} else {
		c.view.Iter(&c.it)
	}
	c.it.SetUpperBound(nil)
	n := 0
	for ok := c.it.SeekGE(c.from); ok; ok = c.it.Next() {
		k, v := c.it.Key(), c.it.Value()
		if n > 0 && n+len(k)+len(v) > limit {
			c.from = append(c.from[:0], k...)
			return 0, false, n
		}
		n += len(k) + len(v)
		c.sum.Write(binary.AppendUvarint(c.lens[:0], uint64(len(k))))
		c.sum.Write(k)
		c.sum.Write(binary.AppendUvarint(c.lens[:0], uint64(len(v))))
		c.sum.Write(v)
	}
	s.endCheck()
	return c.sum.Sum64(), true, n
}

// mark starts this replica's check of its state as of the marker at index, an entry of term.
func (s *Shard) mark(index, term uint64) {
	c := &s.cmp
	if c.plant.skipMarker {
		return
	}
	c.index, c.hashing, c.at, c.done, c.due = index, true, 0, false, c.due && index <= c.owed
	if term > c.heldTerm {
		c.held = min(c.held, index-1)
	}
	s.state.beginCheck(c.plant.hashNow)
	s.raft.Want(index)
}

// verdict applies a verdict entry at index: the replicas it names halt, this one among them, or
// every replica when it names none.
func (s *Shard) verdict(index uint64, data []byte) {
	ids := data[1:]
	if len(ids) == 0 {
		s.haltCompare(index)
		return
	}
	for ; len(ids) > 0; ids = ids[8:] {
		s.state.haltByVerdict(binary.BigEndian.Uint64(ids), index)
	}
	s.haltIfNamed()
}

// haltIfNamed halts the replica once its state records a verdict naming it: one it applied, or
// one a snapshot or a restart's base carries past, which it never applies again.
func (s *Shard) haltIfNamed() {
	if at := s.state.haltedByVerdict(s.id); at != 0 {
		s.haltCompare(at)
	}
}

func (s *Shard) haltCompare(at uint64) {
	s.stopCheck()
	s.halted, s.haltedBy = at, HaltCompare
	s.haltRaft()
}

func (s *Shard) haltRaft() {
	if !s.cmp.plant.applyPastHalt {
		s.raft.Halt()
	}
}

// PlantApplyPastHalt plants a halt that leaves the Raft replica running and goes on applying, for the runs of other packages that read a replica's facts.
func (s *Shard) PlantApplyPastHalt() { s.cmp.plant.applyPastHalt = true }

func (s *Shard) stopCheck() {
	s.cmp.hashing = false
	s.state.endCheck()
}

// Replayed reports whether this replica's last check was at a marker the log it started with held,
// so its process applied nothing new before it.
func (s *Shard) Replayed() bool {
	k := s.raft.Check()
	return k.Index != 0 && k.Index <= s.cmp.held
}

// compare runs this replica's part in the comparison once a loop pass: a step of its check, and
// while it leads, a marker every consistency_interval and once a voter's node restarted, and the verdicts the checks call for.
func (s *Shard) compare(ctx *core.Context) {
	c := &s.cmp
	if s.halted != 0 {
		s.stopCheck()
		return
	}
	if c.at == 0 {
		c.at, c.jitter = ctx.Now-min(c.jitter, ctx.Now), 0
	}
	if c.stepped == ctx.Now {
		return
	}
	c.stepped = ctx.Now
	if s.raft.VoterRestarted() {
		c.due, c.owed, c.asked = true, s.raft.LastIndex(), 0
	}
	if c.hashing {
		if sum, done := c.budget.step(ctx.Now, s.state); done {
			c.hashing = false
			s.raft.SetCheck(c.index, sum)
		}
	}
	if s.raft.Leader() != s.id {
		return
	}
	term := s.raft.Term()
	// An earlier leader may have replaced the end of the log owed counts.
	c.owed = min(c.owed, s.raft.LastIndex())
	if (ctx.Now-c.at >= c.every || c.due && c.asked != term && s.raft.CaughtUp(ctx, c.owed)) && s.raft.Propose(ctx, markerEntry, &s.out.Raft) == nil {
		c.at, c.asked = ctx.Now, term
	}
	if c.term != term {
		c.term, c.sent, c.sentAll, c.done, c.judged = term, c.sent[:0], false, false, 0
	}
	if v := s.raft.CheckVersion(); c.index != 0 && !c.sentAll && !c.done && v != c.judged {
		c.judged = v
		s.judge(ctx)
	}
}

// judge has the leader compare the checks of its voters at its last marker: a verdict halts each
// voter whose hash differs from a majority's, or every voter once no hash can reach a majority.
// Once every voter reported and each that differs is named, the check is done.
func (s *Shard) judge(ctx *core.Context) {
	c := &s.cmp
	_, cs := s.raft.Applied()
	voters := cs.Voters
	c.checks, c.tally = s.raft.Checks(c.checks[:0], c.index), c.tally[:0]
	k := 0
	for _, ch := range c.checks {
		if slices.Contains(voters, ch.ID) {
			c.checks[k], k = ch, k+1
		}
	}
	if c.checks = c.checks[:k]; k == 0 {
		return
	}
	most := 0
	for _, ch := range c.checks {
		i := 0
		for i < len(c.tally) && c.tally[i].hash != ch.Hash {
			i++
		}
		if i == len(c.tally) {
			c.tally = append(c.tally, tally{hash: ch.Hash})
		}
		if c.tally[i].n++; c.tally[i].n > c.tally[most].n {
			most = i
		}
	}
	n, missing := len(voters), 0
	if c.plant.majorityOfReports {
		n = len(c.checks)
	}
	for _, id := range voters {
		if !reported(c.checks, id) && s.state.haltedByVerdict(id) == 0 {
			missing++
		}
	}
	switch {
	case 2*c.tally[most].n > n:
		base := c.tally[most].hash
		if c.plant.ownHash {
			if base, k = s.ownHash(); k < 0 {
				return
			}
		}
		if !c.plant.noMinorityHalt && !s.proposeVerdict(ctx, base) {
			c.done = len(c.checks) == len(voters)
		}
	case 2*(c.tally[most].n+missing) <= n && !c.plant.noGroupHalt:
		if c.sentAll = s.raft.Propose(ctx, []byte{verdictFormat}, &s.out.Raft) == nil; !c.sentAll {
			c.judged = 0
		}
	}
}

func reported(checks []raftshard.Check, id uint64) bool {
	for _, ch := range checks {
		if ch.ID == id {
			return true
		}
	}
	return false
}

// ownHash is the ownHash plant's base: the leader's own hash, and -1 while it has none.
func (s *Shard) ownHash() (uint64, int) {
	for _, ch := range s.cmp.checks {
		if ch.ID == s.id {
			return ch.Hash, 0
		}
	}
	return 0, -1
}

// proposeVerdict proposes a verdict halting each voter whose check differs from base and that no verdict
// named, unless it already did in its term, and reports whether one is left to name.
func (s *Shard) proposeVerdict(ctx *core.Context, base uint64) bool {
	c := &s.cmp
	var data []byte
	left := false
	for _, ch := range c.checks {
		if ch.Hash == base || s.state.haltedByVerdict(ch.ID) != 0 {
			continue
		}
		if left = true; !slices.Contains(c.sent, ch.ID) {
			if data == nil {
				data = []byte{verdictFormat}
			}
			data = binary.BigEndian.AppendUint64(data, ch.ID)
		}
	}
	if data == nil {
		return left
	}
	if s.raft.Propose(ctx, data, &s.out.Raft) != nil {
		c.judged = 0
		return left
	}
	for ids := data[1:]; len(ids) > 0; ids = ids[8:] {
		c.sent = append(c.sent, binary.BigEndian.Uint64(ids))
	}
	return left
}
