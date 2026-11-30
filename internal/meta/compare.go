package meta

import (
	"encoding/binary"
	"hash"
	"hash/fnv"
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
	// 0 until the next call with a clock.
	every, at core.Tick
	// index is the marker of the last check; the state hashes it while hashing.
	index   uint64
	hashing bool
	stepped core.Tick
	// named are the replicas the group's verdicts halted, and all whether one halted every one.
	named []uint64
	all   bool
	// sent are the replicas this leader proposed halting in term, sentAll whether it proposed
	// halting every one; checks and tally are scratch.
	term    uint64
	sent    []uint64
	sentAll bool
	// done is whether every voter reported its check at index to this leader and each that differs is named.
	done   bool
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
// majority can form (HaltGroup), and one that halts each replica whose hash differs from its own
// (MajorityNotOwn).
type comparePlants struct {
	hashNow, majorityOfReports, noMinorityHalt, noGroupHalt, ownHash bool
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

// checkStep hashes the next keys of the check in progress, at most MaxScanBytes of keys and
// values but at least one key, as a Scan reads, and reports its hash once it hashed every key.
func (s *State) checkStep() (uint64, bool) {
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
		if n > 0 && n+len(k)+len(v) > MaxScanBytes {
			c.from = append(c.from[:0], k...)
			return 0, false
		}
		n += len(k) + len(v)
		c.sum.Write(binary.AppendUvarint(c.lens[:0], uint64(len(k))))
		c.sum.Write(k)
		c.sum.Write(binary.AppendUvarint(c.lens[:0], uint64(len(v))))
		c.sum.Write(v)
	}
	s.endCheck()
	return c.sum.Sum64(), true
}

// mark starts this replica's check of its state as of the marker at index.
func (s *Shard) mark(index uint64) {
	c := &s.cmp
	c.index, c.hashing, c.at, c.done = index, true, 0, false
	s.state.beginCheck(c.plant.hashNow)
	s.raft.Want(index)
}

// verdict applies a verdict entry at index: the replicas it names halt, this one among them, or
// every replica when it names none.
func (s *Shard) verdict(index uint64, data []byte) {
	c := &s.cmp
	ids := data[1:]
	c.all = c.all || len(ids) == 0
	me := len(ids) == 0
	for ; len(ids) > 0; ids = ids[8:] {
		id := binary.BigEndian.Uint64(ids)
		c.named = append(c.named, id)
		me = me || id == s.id
	}
	if me {
		s.stopCheck()
		s.halted = index
		s.raft.Halt()
	}
}

func (s *Shard) stopCheck() {
	s.cmp.hashing = false
	s.state.endCheck()
}

// compare runs this replica's part in the comparison once a loop pass: a step of its check, and
// while it leads, a marker every consistency_interval and the verdicts the checks call for.
func (s *Shard) compare(ctx *core.Context) {
	c := &s.cmp
	if s.halted != 0 {
		s.stopCheck()
		return
	}
	if c.at == 0 {
		c.at = ctx.Now
	}
	if c.stepped == ctx.Now {
		return
	}
	c.stepped = ctx.Now
	if c.hashing {
		if sum, done := s.state.checkStep(); done {
			c.hashing = false
			s.raft.SetCheck(c.index, sum)
		}
	}
	if s.raft.Leader() != s.id {
		return
	}
	if ctx.Now-c.at >= c.every && s.raft.Propose(ctx, markerEntry, &s.out.Raft) == nil {
		c.at = ctx.Now
	}
	if term := s.raft.Term(); c.term != term {
		c.term, c.sent, c.sentAll, c.done = term, c.sent[:0], false, false
	}
	if c.index != 0 && !c.all && !c.sentAll && !c.done {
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
		if !reported(c.checks, id) && !slices.Contains(c.named, id) {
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
		c.sentAll = s.raft.Propose(ctx, []byte{verdictFormat}, &s.out.Raft) == nil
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
		if ch.Hash == base || slices.Contains(c.named, ch.ID) {
			continue
		}
		if left = true; !slices.Contains(c.sent, ch.ID) {
			if data == nil {
				data = []byte{verdictFormat}
			}
			data = binary.BigEndian.AppendUint64(data, ch.ID)
		}
	}
	if data != nil && s.raft.Propose(ctx, data, &s.out.Raft) == nil {
		for ids := data[1:]; len(ids) > 0; ids = ids[8:] {
			c.sent = append(c.sent, binary.BigEndian.Uint64(ids))
		}
	}
	return left
}
