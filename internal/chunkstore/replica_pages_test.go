package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

func chunkPeers(vs ...uint64) []ChunkPeer {
	var cs []ChunkPeer
	for i, v := range vs {
		if v != 0 {
			cs = append(cs, ChunkPeer{Chunk: core.ChunkID{Volume: 1, Inode: core.InodeID(i) + 1}, Whole: v, Logged: v})
		}
	}
	return cs
}

// A primary counts a member by its whole answer as it was at one moment: pages from before and after its restart, or a
// change without one, or of an earlier peering, are not put together, and a member that stops answering counts with none.
// Without its rule, each case counts an answer no member gave.
func TestAMembersAnswerIsWholeAndOfOneMoment(t *testing.T) {
	const run, id, interval = 7, 5, 3
	page := func(p Peering) Peering {
		p.Kind, p.Disk, p.PG = KindPeerReply, 2, PGFields{Epoch: 1, PG: pg0, Interval: max(p.PG.Interval, interval)}
		p.ID, p.Run = max(p.ID, id), max(p.Run, run)
		return p
	}
	one := chunkPeers(1)[0].Chunk
	old := page(Peering{Page: 1, After: one, Last: true, Chunks: chunkPeers(0, 1)})
	old.ID, old.PG.Interval = id-1, interval-1
	before := page(Peering{Page: 1, After: one, Last: true, Chunks: chunkPeers(0, 1)})
	before.ID = id - 1
	first := page(Peering{Chunks: chunkPeers(1)})
	for _, tc := range []struct {
		name  string
		pages []Peering
		want  []ChunkPeer
		plant func(*replicaPlants)
	}{
		{"restarted between pages", []Peering{first, page(Peering{Page: 1, After: one, Run: run + 1, Last: true, Chunks: chunkPeers(0, 2)})}, nil, func(p *replicaPlants) { p.mixAnswers = true }},
		{"changed between pages", []Peering{first, page(Peering{Page: 1, After: one, Answer: 1, Last: true, Chunks: chunkPeers(0, 2)})}, nil, func(p *replicaPlants) { p.mixAnswers = true }},
		{"page of the peering before", []Peering{first, old}, nil, func(p *replicaPlants) { p.pageOfAnyPeering = true }},
		{"page of a peering before it in the interval", []Peering{first, before}, nil, func(p *replicaPlants) { p.pageOfAnyPeering = true }},
		{"silent after a page", []Peering{first}, nil, func(p *replicaPlants) { p.halfAnswers = true }},
		{"a page twice", []Peering{first, first, page(Peering{Page: 1, After: one, Last: true, Chunks: chunkPeers(0, 2)})}, chunkPeers(1, 2), nil},
		{"page behind another chunk", []Peering{first, page(Peering{Page: 1, After: chunkPeers(0, 1)[0].Chunk, Last: true, Chunks: chunkPeers(0, 0, 1)})}, nil, func(p *replicaPlants) { p.pageAnywhere = true }},
		{"started again after a restart", []Peering{first, page(Peering{Page: 1, After: one, Run: run + 1, Last: true, Chunks: chunkPeers(0, 2)}),
			page(Peering{Run: run + 1, Chunks: chunkPeers(3)}), page(Peering{Page: 1, After: one, Run: run + 1, Last: true, Chunks: chunkPeers(0, 2)})}, chunkPeers(3, 2), nil},
	} {
		answer := func(plant func(*replicaPlants)) []ChunkPeer {
			tbl := rtable(1, 2)
			tbl.Pools[0].PGs[0].Interval = interval
			r := &Replica{table: tbl, leads: []lead{{pg: pg0, interval: interval, peer: &peering{id: id, gathers: []gather{{disk: 2}}}}}}
			if plant != nil {
				plant(&r.plant)
			}
			var out ReplicaOutput
			for _, p := range tc.pages {
				r.takePage(&core.Context{}, 2, &p, &out)
			}
			for _, rp := range r.leads[0].peer.replies {
				return rp.chunks
			}
			return nil
		}
		if got := answer(nil); !slices.Equal(got, tc.want) {
			t.Errorf("%s: counted as %+v, want %+v", tc.name, got, tc.want)
		}
		if tc.plant != nil && answer(tc.plant) == nil {
			t.Errorf("%s: without its rule nothing is counted either", tc.name)
		}
	}
}

// A member persists a missing list only whole and of one decision: a part of another decision, or behind one that never came, has it ask
// for the list from its start.
func TestAMemberPersistsAListWholeAndOfOneDecision(t *testing.T) {
	peer := core.NodeID{Node: 1, Loop: 1}
	part := func(id core.RequestID, page uint32, last bool, inode core.InodeID) *Peering {
		return &Peering{Kind: KindPersist, ID: id, PG: PGFields{Epoch: 1, PG: pg0, Interval: 3}, Disk: 2, Run: 7, Page: page, Last: last,
			Missing: []ChunkVersion{{Chunk: core.ChunkID{Volume: 1, Inode: inode}, Version: 1}}}
	}
	for _, tc := range []struct {
		name  string
		parts []*Peering
		want  []core.InodeID
		asks  uint32
		plant func(*replicaPlants)
		last  core.NodeID // sends the last part, in peer's place
	}{
		{"in order", []*Peering{part(1, 0, false, 1), part(1, 1, true, 2)}, []core.InodeID{1, 2}, 1, nil, peer},
		{"a part twice", []*Peering{part(1, 0, false, 1), part(1, 1, false, 2), part(1, 1, false, 2), part(1, 2, true, 3)}, []core.InodeID{1, 2, 3}, 2, nil, peer},
		{"the first part alone", []*Peering{part(1, 0, false, 1)}, nil, 1, func(p *replicaPlants) { p.firstPartLogs = true }, peer},
		{"two decisions", []*Peering{part(1, 0, false, 1), part(2, 1, true, 9)}, nil, 0, func(p *replicaPlants) { p.mixLists = true }, peer},
		{"two senders", []*Peering{part(1, 0, false, 1), part(1, 1, true, 9)}, nil, 0, func(p *replicaPlants) { p.mixLists = true }, core.NodeID{Node: 3, Loop: 1}},
		{"after a lost part", []*Peering{part(1, 1, true, 2)}, nil, 0, nil, peer},
	} {
		list := func(plant func(*replicaPlants)) (got []core.InodeID, asks uint32) {
			r := &Replica{cfg: ReplicaConfig{Disk: 2}}
			if plant != nil {
				plant(&r.plant)
			}
			var out ReplicaOutput
			for i, p := range tc.parts {
				from := peer
				if i == len(tc.parts)-1 {
					from = tc.last
				}
				missing, _, whole := r.takePart(&core.Context{}, from, p, &out)
				if whole {
					for _, cv := range missing {
						got = append(got, cv.Chunk.Inode)
					}
				}
			}
			var ack Peering
			if n := len(out.Actions); n > 0 {
				m := &out.Actions[n-1].Msg
				if err := DecodePeering(m.Inline(), 0, &ack); err != nil || !ack.More {
					t.Fatalf("%s: answered %+v: %v", tc.name, ack, err)
				}
			}
			return got, ack.Page
		}
		if got, asks := list(nil); !slices.Equal(got, tc.want) || asks != tc.asks {
			t.Errorf("%s: persisted %v and asked for part %d last, want %v and %d", tc.name, got, asks, tc.want, tc.asks)
		}
		if tc.plant != nil {
			if got, _ := list(tc.plant); got == nil {
				t.Errorf("%s: without its rule nothing is persisted either", tc.name)
			}
		}
	}
}

// A disk its PG left drops versions it held gated, which its answer named: the answer's number says that it changed.
func TestAnAnswerThatChangedWithoutARestartIsNumberedAnew(t *testing.T) {
	t.Parallel()
	for _, silent := range []bool{false, true} {
		l := newLeftRun(t, 1, func(p *replicaPlants) { p.silentAnswer = silent })
		r := l.c.reps[l.n]
		run, was := r.run, r.pager.answerNo
		l.tick(10_000_000)
		st, held, _ := l.gated()
		if l.c.reps[l.n] != r || r.run != run || held != 0 || len(st.Unsettled(nil)) != 0 {
			t.Fatalf("the left member kept Z gated, or started again")
		}
		if changed := r.pager.answerNo != was; changed == silent {
			t.Errorf("silentAnswer %v: the answer's number went from %d to %d", silent, was, r.pager.answerNo)
		}
	}
}

// A loop asks each disk for at most a window of pages, whatever another disk leaves unanswered, and for every PG's first page before a
// large PG's later ones.
func TestAPrimaryAsksForFirstPagesFirstWithinEachDisksWindow(t *testing.T) {
	tbl := rtable(4, 2)
	r := &Replica{table: tbl, cfg: ReplicaConfig{Disk: 1}, pager: pager{peerSizes: peerSizes{page: 1, part: 1, window: 2, pgs: 4}}}
	r.SetAddr(2, ReplicaLoop(1))
	r.SetAddr(3, ReplicaLoop(2))
	for i := range uint32(4) {
		gs := []gather{{disk: 2}, {disk: 3}}
		if i == 0 {
			gs[0].page, gs[0].chunks = 1, chunkPeers(1)
			gs[1].page, gs[1].chunks, gs[1].out = 1, chunkPeers(1), true
		}
		r.leads = append(r.leads, lead{pg: core.PGID{Pool: testPool, Index: i}, interval: 1, peer: &peering{id: core.RequestID(i + 1), gathers: gs}})
	}
	asked := func(now core.Tick) (got [][3]uint32) {
		var out ReplicaOutput
		r.pager.due = true
		r.peerSend(&core.Context{Now: now}, &out)
		for i := range out.Actions {
			var p Peering
			if out.Actions[i].Kind != core.ActNetSend {
				continue
			}
			if err := DecodePeering(out.Actions[i].Msg.Inline(), 0, &p); err != nil {
				t.Fatal(err)
			}
			got = append(got, [3]uint32{p.Disk, p.PG.PG.Index, p.Page})
		}
		return got
	}
	if got := asked(0); !slices.Equal(got, [][3]uint32{{2, 1, 0}, {3, 1, 0}, {2, 2, 0}}) {
		t.Fatalf("asked for (disk, PG, page) %v", got)
	}
	if got := asked(0); len(got) != 0 {
		t.Fatalf("asked past the window for %v", got)
	}
	r.leads[1].peer.gathers[0].out, r.leads[1].peer.gathers[0].page = false, 1
	r.leads[1].peer.gathers[1].page = 1
	r.leads[2].peer.gathers = r.leads[2].peer.gathers[1:]
	if got := asked(0); !slices.Equal(got, [][3]uint32{{2, 3, 0}, {2, 0, 1}}) {
		t.Fatalf("then asked for %v", got)
	}
	r.leads[1].peer.gathers[0].out = false
	r.leads[1].peer.gathers[1].since = 1
	if got := asked(RetryAfter - 1); len(got) != 0 {
		t.Fatalf("asked again before a page's time was up for %v", got)
	}
	if got := asked(RetryAfter); !slices.Equal(got, [][3]uint32{{3, 2, 0}, {2, 1, 1}, {2, 0, 1}}) {
		t.Fatalf("after two pages went unanswered, asked for %v", got)
	}
}

// A loop asks for later pages of few PGs at once, since it holds what they said until each is decided: of none whose decision still
// waits for an up member's first page, and past one that waits only for a member gone silent.
func TestAPrimaryGathersFewPGsPastTheirFirstPagesAtOnce(t *testing.T) {
	tbl := rtable(5, 2)
	r := &Replica{table: tbl, cfg: ReplicaConfig{Disk: 1}, pager: pager{peerSizes: peerSizes{page: 1, part: 1, window: 16, pgs: 2}}}
	r.SetAddr(2, ReplicaLoop(1))
	for i := range uint32(5) {
		tbl.Pools[0].PGs[i].Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}
		gs := []gather{{disk: 2, page: 1, chunks: chunkPeers(1)}}
		if i == 0 {
			gs = append(gs, gather{disk: 3})
		}
		r.leads = append(r.leads, lead{pg: core.PGID{Pool: testPool, Index: i}, interval: 1, peer: &peering{id: core.RequestID(i + 1), gathers: gs}})
	}
	asked := func(now core.Tick) (pgs []uint32) {
		var out ReplicaOutput
		r.pager.due = true
		r.peerSend(&core.Context{Now: now}, &out)
		for i := range out.Actions {
			var p Peering
			if out.Actions[i].Kind != core.ActNetSend {
				continue
			}
			if err := DecodePeering(out.Actions[i].Msg.Inline(), 0, &p); err != nil {
				t.Fatal(err)
			}
			pgs = append(pgs, p.PG.PG.Index)
		}
		return pgs
	}
	if got := asked(1); !slices.Equal(got, []uint32{1, 2}) {
		t.Fatalf("asked for later pages of PGs %v, want 1 and 2", got)
	}
	r.leads[2].peer.gathers = nil
	if got := asked(2); !slices.Equal(got, []uint32{3}) {
		t.Fatalf("with PG 2's answers whole, asked for later pages of PGs %v, want 3", got)
	}
	if got := asked(RetryAfter + 1); !slices.Equal(got, []uint32{4, 1}) {
		t.Fatalf("with PG 1's page unanswered, asked for later pages of PGs %v, want 4 and then 1", got)
	}
}
