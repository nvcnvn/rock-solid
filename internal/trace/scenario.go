package trace

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
)

// Fault kinds a Scenario holds.
const (
	FaultRestart = "restart"
	FaultResume  = "resume"
	FaultCut     = "cut"
)

// Fault is a fault a node's recorder lines show: at, in µs from the scenario's first fault, a node
// restarted, stalled, for dur µs if its recorder measured it, or lost its connection to peer.
type Fault struct {
	At   int64  `json:"at_us"`
	Kind string `json:"kind"`
	Node uint32 `json:"node"`
	Peer uint32 `json:"peer,omitempty"`
	Dur  int64  `json:"dur_us,omitempty"`
}

// Scenario is the nodes and the fault schedule of an incident, read from its nodes' recorder lines,
// for the simulator to run again.
type Scenario struct {
	Nodes  []uint32 `json:"nodes"`
	Faults []Fault  `json:"faults"`
	// wall is each fault's wall-clock time in µs until Finish makes it relative.
	wall []int64
}

// cutGap is how long a pair's PeerLosts must pause for the next to be a new cut: past the TCP
// driver's longest backoff, 1 s, at which a down peer's dials fail, and the second a daemon's kept
// ring keeps one a node within.
const cutGap = 3_000_000

// errNoClock reports a recorder's record with no clock line before it to place it.
var errNoClock = errors.New("a record before any clock line")

// Add reads node's recorder lines, oldest first, into s: a clock line naming a run other than the
// one before it is a restart, one that counts a stall a resume from a stall that long, a Resumed a
// resume, and a PeerLost a cut from the peer's node, unless the pair's last PeerLost came within
// cutGap: a down peer's failing dials are one cut. Each is placed on the wall clock by the clock
// line before it, a stall at its start. A line that does not parse leaves s as it was.
func (s *Scenario) Add(node uint32, text []byte) (err error) {
	nodes, faults := slices.Clone(s.Nodes), len(s.Faults)
	defer func() {
		if err != nil {
			s.Nodes, s.Faults, s.wall = nodes, s.Faults[:faults], s.wall[:faults]
		}
	}()
	if !slices.Contains(s.Nodes, node) {
		s.Nodes = append(s.Nodes, node)
		slices.Sort(s.Nodes)
	}
	var clock *Record
	var run uint64
	cuts := map[uint32]int64{}
	for line := 1; len(text) > 0; line++ {
		l, rest, ok := cut(text, '\n')
		if !ok {
			return fmt.Errorf("node %d line %d: no newline", node, line)
		}
		text = rest
		r, err := Parse(l)
		if err != nil {
			return fmt.Errorf("node %d line %d: %w", node, line, err)
		}
		if r.Name == OutClock {
			if run != 0 && r.Fields[3] != run {
				s.add(int64(r.Fields[2]), Fault{Kind: FaultRestart, Node: node})
			}
			if d := int64(r.Fields[4]); d > 0 {
				s.add(int64(r.Fields[2])-d, Fault{Kind: FaultResume, Node: node, Dur: d})
			}
			run, clock = r.Fields[3], &r
			continue
		}
		if r.Name != EvResumed && r.Name != EvPeerLost {
			continue
		}
		if clock == nil {
			return fmt.Errorf("node %d line %d: %w", node, line, errNoClock)
		}
		wall := int64(clock.Fields[2]) + int64(r.Tick) - int64(clock.Fields[0])
		switch peer := PeerID(r.Fields[0]).Node; {
		case r.Name == EvResumed:
			s.add(wall, Fault{Kind: FaultResume, Node: node})
		case peer != node:
			if last, ok := cuts[peer]; !ok || wall-last >= cutGap {
				s.add(wall, Fault{Kind: FaultCut, Node: node, Peer: peer})
			}
			cuts[peer] = wall
		}
	}
	return nil
}

func (s *Scenario) add(wall int64, f Fault) {
	s.Faults, s.wall = append(s.Faults, f), append(s.wall, wall)
}

// Finish orders the faults by time, from 0 at the first.
func (s *Scenario) Finish() {
	idx := make([]int, len(s.Faults))
	for i := range idx {
		idx[i] = i
	}
	slices.SortStableFunc(idx, func(a, b int) int { return cmp.Compare(s.wall[a], s.wall[b]) })
	fs := make([]Fault, len(idx))
	for i, j := range idx {
		fs[i] = s.Faults[j]
		fs[i].At = s.wall[j] - s.wall[idx[0]]
	}
	s.Faults, s.wall = fs, nil
}
