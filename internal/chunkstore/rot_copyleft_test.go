package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// copyLeft counts a whole copy on any disk up in an interval from the write's to the peering's, whichever later version it
// holds, but one the run made bad there; lostBefore reads every overtaken peering, not only the newest.
func TestWhatCountsAsACopyLeftOfAWrite(t *testing.T) {
	ch, other := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
	ver := func(iv, n uint64) uint64 { return iv<<32 | n }
	v := ver(2, 1)
	up := func(ds ...uint32) (ms []Member) {
		for _, d := range ds {
			ms = append(ms, Member{Disk: d})
		}
		return ms
	}
	view := func() peerView {
		return peerView{e: PGEntry{Interval: 5, Members: up(1, 2), Past: []PastInterval{{Interval: 2, Members: up(1, 2)},
			{Interval: 3, Members: up(1, 2, 3)}, {Interval: 4, Members: append(up(1, 2), Member{Disk: 4, Mark: MarkDown})}}},
			held: map[uint32][]ChunkVersion{1: {}, 2: {}, 3: {}}}
	}
	for _, tc := range []struct {
		name string
		held []ChunkVersion
		bad  []rotRegion
		left bool
	}{
		{"none", nil, nil, false},
		{"on a disk of an interval between", []ChunkVersion{{ch, v}}, nil, true},
		{"under a later version there", []ChunkVersion{{ch, ver(3, 1)}}, nil, true},
		{"made bad there", []ChunkVersion{{ch, v}}, []rotRegion{{disk: 3, chunk: ch, version: v}}, false},
		{"with another version made bad there", []ChunkVersion{{ch, v}}, []rotRegion{{disk: 3, chunk: ch, version: ver(3, 1)}}, true},
		{"with another chunk made bad there", []ChunkVersion{{ch, v}}, []rotRegion{{disk: 3, chunk: other, version: v}}, true},
		{"with another disk made bad", []ChunkVersion{{ch, v}}, []rotRegion{{disk: 1, chunk: ch, version: v}}, true},
	} {
		p := view()
		p.held[3] = tc.held
		if got := p.copyLeft(ch, v, 5, tc.bad); got != tc.left {
			t.Errorf("%s: a copy left %v, want %v", tc.name, got, tc.left)
		}
	}

	bad := []rotRegion{{disk: 1, chunk: ch, version: v}, {disk: 2, chunk: ch, version: v}}
	doubt := func(at uint64) (rs []peerReply) {
		for d := uint32(1); d <= 2; d++ {
			rs = append(rs, peerReply{disk: d, chunks: []ChunkPeer{{Chunk: ch, Doubt: at}}})
		}
		return rs
	}
	first, second := view(), view()
	first.e.Interval, first.e.Members, first.e.Past = 3, up(1, 2, 3), first.e.Past[:1]
	second.e.Interval, second.e.Members, second.e.Past = 4, second.e.Past[2].Members, second.e.Past[:2]
	first.replies, second.replies = doubt(v), doubt(0)
	rr := &rotRun{regions: bad, ordered: map[ChunkVersion]core.Tick{{ch, v}: 1}, peers: map[uint32]peerView{3: first, 4: second}}
	if !rr.lostBefore(ch, v, 5) {
		t.Error("a loss the first of two overtaken peerings found is not read")
	}
}
