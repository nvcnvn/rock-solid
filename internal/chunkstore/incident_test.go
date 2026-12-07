package chunkstore

import (
	"cmp"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// schedule is a scenario's faults on the fault run's three nodes, the scenario's first three, in
// order: each taken once the run's time since begin passes its time, and applied unless its node
// is down; applied counts those, outside those of a node or peer the run lacks, down the rest.
type schedule struct {
	faults                 []trace.Fault
	nodes                  []uint32
	start                  core.Tick
	next                   int
	applied, outside, down int
}

func (s *schedule) pending() bool { return s != nil && s.next < len(s.faults) }

func (s *schedule) begin(now core.Tick) {
	if s != nil {
		s.start = now
	}
}

// apply applies the faults due: a restart crashes its node, which restarts, a resume stalls it for
// its length or a second, and a cut partitions it from its peer for up to 30 ms.
func (s *schedule) apply(f *faultRun) {
	for s.pending() && f.c.s.Time()-s.start >= core.Tick(s.faults[s.next].At) {
		ft := s.faults[s.next]
		s.next++
		n, peer := slices.Index(s.nodes, ft.Node), slices.Index(s.nodes, ft.Peer)
		switch {
		case n < 0 || ft.Kind == trace.FaultCut && (peer < 0 || peer == n):
			s.outside++
		case !f.c.s.Node(uint32(n)).Up() || ft.Kind == trace.FaultRestart && f.rotted(n):
			s.down++
		case ft.Kind == trace.FaultRestart:
			f.crash(n)
			s.applied++
		case ft.Kind == trace.FaultResume:
			f.c.s.Pause(uint32(n), clock.PauseCounted, core.Tick(cmp.Or(ft.Dur, 1_000_000)), false)
			s.applied++
		case ft.Kind == trace.FaultCut:
			f.cut(n, peer, 30_000)
			s.applied++
		}
	}
}

// incident is three nodes' recorder lines from an incident: node 3 restarts, node 4 resumes,
// loses its connections to node 3's loops twice within a second and later stalls for 3 s, node 5
// loses node 4, again as its dial retries fail, and the control-plane voter, node 1, which the run
// has no node for.
var incident = map[uint32]string{
	3: `1000 65535 output pass=0 Clock boot=1000 raw=990 wall=1764410000000000 run=7 stalled=0
2001000 1 event pass=40 PeerLost peer=4.1
2000000 65535 output pass=0 Clock boot=2000000 raw=1999990 wall=1764410003000000 run=8 stalled=0
`,
	4: `5000 65535 output pass=0 Clock boot=5000 raw=4990 wall=1764410000500000 run=9 stalled=0
905000 0 event pass=12 Resumed
1005000 1 event pass=30 PeerLost peer=3.1
1005100 2 event pass=31 PeerLost peer=3.2
1805000 1 event pass=50 PeerLost peer=3.1
5805000 65535 output pass=0 Clock boot=5805000 raw=5804990 wall=1764410006300000 run=9 stalled=3000000
`,
	5: `0 65535 output pass=0 Clock boot=0 raw=0 wall=1764410001000000 run=11 stalled=0
2000000 1 event pass=90 PeerLost peer=4.1
2100000 0 event pass=91 PeerLost peer=1
3500000 1 event pass=95 PeerLost peer=4.1
`,
}

// A bundle's recorder lines rebuild as the fault schedule they show, which the fault run's seeds
// then run under its invariants, every fault of the run's nodes applied; a bundle's may fall on a
// node the run has down, as a lost peer's retries do after its restart. With ROCK_SOLID_SCENARIO naming a file of
// `rock-solid debug replay`, the run takes that scenario instead.
func TestReplayBuildsScenario(t *testing.T) {
	t.Parallel()
	var sc trace.Scenario
	path := os.Getenv("ROCK_SOLID_SCENARIO")
	if path != "" {
		b, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(b, &sc)
		}
		if err != nil {
			t.Fatal(err)
		}
	} else {
		for _, n := range []uint32{3, 4, 5} {
			if err := sc.Add(n, []byte(incident[n])); err != nil {
				t.Fatal(err)
			}
		}
		sc.Finish()
		want := []trace.Fault{
			{At: 0, Kind: trace.FaultResume, Node: 4},
			{At: 100_000, Kind: trace.FaultCut, Node: 4, Peer: 3},
			{At: 600_000, Kind: trace.FaultCut, Node: 3, Peer: 4},
			{At: 1_600_000, Kind: trace.FaultRestart, Node: 3},
			{At: 1_600_000, Kind: trace.FaultCut, Node: 5, Peer: 4},
			{At: 1_700_000, Kind: trace.FaultCut, Node: 5, Peer: 1},
			{At: 1_900_000, Kind: trace.FaultResume, Node: 4, Dur: 3_000_000},
		}
		if !reflect.DeepEqual(sc.Faults, want) || !slices.Equal(sc.Nodes, []uint32{3, 4, 5}) {
			t.Fatalf("scenario %+v, want faults %+v", sc, want)
		}
	}
	seeds.Run(t, 0, 4, func(seed uint64) {
		s := &schedule{faults: sc.Faults, nodes: sc.Nodes[:min(len(sc.Nodes), 3)]}
		if _, err := runFaultsWith(t, seed, 2, 24, nil, plainDisks, true, s, false); err != nil {
			t.Fatal(err)
		}
		if s.applied+s.outside+s.down != len(s.faults) || path == "" && s.down != 0 {
			t.Fatalf("seed %d applied %d of the scenario's %d faults, %d outside the run, %d on a node down", seed, s.applied, len(s.faults), s.outside, s.down)
		}
		t.Logf("seed %d applied %d of the scenario's %d faults, %d outside the run, %d on a node down", seed, s.applied, len(s.faults), s.outside, s.down)
	})
}
