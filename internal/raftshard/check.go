package raftshard

import (
	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Check is a replica's hash of its state machine as of a check marker's index.
type Check struct {
	ID, Index, Hash uint64
}

// compare is a replica's part in the replica comparison: its own check, the marker index whose
// checks it asks its peers for while it leads, and the checks they reported to it.
type compare struct {
	own     Check
	want    uint64
	reports []Check
	version uint64
}

// CheckVersion counts the checks this replica took, its own and its peers', so a caller judges again only once it rises.
func (s *Shard) CheckVersion() uint64 { return s.cmp.version }

// SetCheck records this replica's hash of its state as of the marker at index, which it reports
// to its leader when asked.
func (s *Shard) SetCheck(index, hash uint64) {
	s.cmp.own = Check{ID: s.cfg.ID, Index: index, Hash: hash}
	s.cmp.version++
}

// Check is this replica's last check, its Index 0 while it took none since it started.
func (s *Shard) Check() Check { return s.cmp.own }

// Want has this replica, while it leads, ask each peer once a heartbeat for its check at index
// until the peer reports one.
func (s *Shard) Want(index uint64) { s.cmp.want = index }

// Checks appends to dst every check at index this replica holds: its own and those its peers
// reported to it as leader.
func (s *Shard) Checks(dst []Check, index uint64) []Check {
	if s.cmp.own.Index == index {
		dst = append(dst, s.cmp.own)
	}
	for _, c := range s.cmp.reports {
		if c.Index == index {
			dst = append(dst, c)
		}
	}
	return dst
}

// askChecks has a leader ask each peer whose check at the wanted index it lacks.
func (s *Shard) askChecks(term uint64, out *Output) {
	if s.cmp.want == 0 || s.halted {
		return
	}
	for _, p := range s.cfg.Peers {
		if p.ID != s.cfg.ID && !s.reported(p.ID, s.cmp.want) {
			s.sendFortify(&fortify{kind: kindCheck, from: s.cfg.ID, to: p.ID, term: term, run: s.cmp.want}, p.Node, out)
		}
	}
}

func (s *Shard) reported(id, index uint64) bool {
	for _, c := range s.cmp.reports {
		if c.ID == id {
			return c.Index == index
		}
	}
	return false
}

// checkAsked answers the leader of this replica's term with its check at the index asked, once
// it has one.
func (s *Shard) checkAsked(f *fortify, node core.NodeID, out *Output) {
	st := s.rn.BasicStatus()
	if f.term == st.Term && f.from == st.Lead && f.run != 0 && s.cmp.own.Index == f.run {
		s.sendFortify(&fortify{kind: kindChecked, from: s.cfg.ID, to: f.from, term: f.term, run: f.run, support: s.cmp.own.Hash}, node, out)
	}
}

// checkAnswered records a peer's check reported to this leader in its term.
func (s *Shard) checkAnswered(f *fortify) {
	if st := s.rn.BasicStatus(); st.RaftState != raft.StateLeader || f.term != st.Term {
		return
	}
	c := Check{ID: f.from, Index: f.run, Hash: f.support}
	s.cmp.version++
	for i := range s.cmp.reports {
		if s.cmp.reports[i].ID == c.ID {
			s.cmp.reports[i] = c
			return
		}
	}
	s.cmp.reports = append(s.cmp.reports, c)
}
