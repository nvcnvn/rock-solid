package chunkstore

import (
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

func v41(n uint32) uint64 { return MakeVersion(41, n) }
func v40(n uint32) uint64 { return MakeVersion(40, n) }

// keepEntry is the PG of the keep rule's table: last activated 41, peering in 43, disks 1 to 3
// (A, B, C) up in 41, 42 and 43 unless down names a disk down in an interval.
func keepEntry(down map[uint32][]uint32) *PGEntry {
	ms := func(i uint32) []Member {
		var out []Member
		for d := uint32(1); d <= 4; d++ {
			if d == 4 && i < 43 {
				continue
			}
			m := Member{Disk: d}
			if slices.Contains(down[i], d) {
				m.Mark = MarkDown
			}
			out = append(out, m)
		}
		return out
	}
	return &PGEntry{Members: ms(43), Interval: 43, Activated: 41, Past: []PastInterval{{Interval: 41, Members: ms(41)}, {Interval: 42, Members: ms(42)}}}
}

// recordedEntry is keepEntry with 42 recorded active too.
func recordedEntry(down map[uint32][]uint32) *PGEntry {
	e := keepEntry(down)
	e.Activated, e.Past = 42, e.Past[1:]
	return e
}

// The keep rule's cases, one chunk: the version kept, whether it is unfound,
// and each up member's missing list.
func TestTheKeepRule(t *testing.T) {
	ch := core.ChunkID{Volume: 1, Inode: 2}
	holds := func(v uint64) []ChunkPeer { return []ChunkPeer{{Chunk: ch, Whole: v, Logged: v}} }
	lists := func(whole, kept uint64) []ChunkPeer {
		return []ChunkPeer{{Chunk: ch, Whole: whole, Logged: whole, Listed: true, Kept: kept}}
	}
	full := func(whole, logged, kept uint64) []ChunkPeer {
		return []ChunkPeer{{Chunk: ch, Whole: whole, Logged: logged, Listed: kept != 0, Kept: kept, Full: true}}
	}
	for _, tc := range []struct {
		name    string
		down    map[uint32][]uint32
		replies []peerReply
		kept    uint64
		unfound bool
		listed  []uint32
	}{
		{"C lacks 41.8", nil, []peerReply{{disk: 2, decided: 41, chunks: holds(v41(8))}, {disk: 3, decided: 41, chunks: holds(v41(7))}}, v41(7), false, []uint32{2}},
		{"C down for all of 41", map[uint32][]uint32{41: {3}}, []peerReply{{disk: 2, decided: 41, chunks: holds(v41(8))}, {disk: 3}}, v41(8), false, []uint32{3}},
		{"B and C hold 41.8", nil, []peerReply{{disk: 2, decided: 41, chunks: holds(v41(8))}, {disk: 3, decided: 41, chunks: holds(v41(8))}}, v41(8), false, nil},
		{"C lists 41.8 from 42", nil, []peerReply{{disk: 2, decided: 41, chunks: holds(v41(8))}, {disk: 3, decided: 42, chunks: lists(v41(7), v41(8))}}, v41(8), false, []uint32{3}},
		{"a suffix", nil, []peerReply{{disk: 2, decided: 41, chunks: holds(v41(9))}, {disk: 3, decided: 41, chunks: holds(v41(8))}}, v41(8), false, []uint32{2}},
		{"A lacks 41.8", nil, []peerReply{{disk: 1, decided: 41, chunks: holds(v41(7))}, {disk: 2, decided: 41, chunks: holds(v41(8))}, {disk: 3, decided: 41, chunks: holds(v41(8))}}, v41(7), false, []uint32{2, 3}},
		{"unfound", nil, []peerReply{{disk: 2, decided: 41, chunks: lists(MakeVersion(39, 3), MakeVersion(39, 4))}, {disk: 3, decided: 41, chunks: lists(0, MakeVersion(39, 4))}}, MakeVersion(39, 4), true, []uint32{2, 3}},
		{"42's decision, report lost", map[uint32][]uint32{41: {3}, 42: {1}}, []peerReply{{disk: 2, decided: 42, chunks: lists(v41(8), v41(7))}, {disk: 3, decided: 42, chunks: holds(v41(7))}}, v41(7), false, []uint32{2}},
		{"42 kept 41.8", map[uint32][]uint32{41: {3}, 42: {1}}, []peerReply{{disk: 1, decided: 41, chunks: holds(v41(7))}, {disk: 3, decided: 42, chunks: lists(0, v41(8))}}, v41(8), true, []uint32{1, 3}},
		{"D new in 43", nil, []peerReply{{disk: 2, decided: 41, chunks: holds(v41(8))}, {disk: 3, decided: 41, chunks: holds(v41(7))}, {disk: 4}}, v41(7), false, []uint32{2, 4}},
		{"C holds 41.8 in doubt", nil, []peerReply{{disk: 2, decided: 41, chunks: holds(v41(8))}, {disk: 3, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Doubt: v41(8)}}}}, v41(8), false, []uint32{3}},
		{"C holds 41.8 in doubt, B and A hold only 41.9, no image of it: 41.9 rests on it, and they serve it", nil, []peerReply{{disk: 1, decided: 41, chunks: holds(v41(9))}, {disk: 2, decided: 41, chunks: holds(v41(9))}, {disk: 3, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Doubt: v41(8)}}}}, v41(9), false, []uint32{3}},
		{"C holds 41.8 in doubt, A 41.9 and B 41.10: the oldest above", nil, []peerReply{{disk: 1, decided: 41, chunks: holds(v41(9))}, {disk: 2, decided: 41, chunks: holds(v41(10))}, {disk: 3, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Doubt: v41(8)}}}}, v41(9), false, []uint32{2, 3}},
		{"42 kept 41.8, B holds the 41.9 it dropped: LS fixed 41.8", map[uint32][]uint32{41: {3}, 42: {1}}, []peerReply{{disk: 1, decided: 41, chunks: holds(v41(7))}, {disk: 2, decided: 41, chunks: holds(v41(9))}, {disk: 3, decided: 42, chunks: lists(0, v41(8))}}, v41(8), true, []uint32{1, 2, 3}},
		{"A holds 41.8 in doubt, B 41.9, C down in 43 its image", map[uint32][]uint32{43: {3}}, []peerReply{{disk: 1, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Doubt: v41(8)}}}, {disk: 2, decided: 41, chunks: holds(v41(9)), images: []ChunkVersion{{Chunk: ch, Version: v41(9)}}}, {disk: 3, decided: 41, chunks: holds(v41(9)), images: []ChunkVersion{{Chunk: ch, Version: v41(8)}, {Chunk: ch, Version: v41(9)}}}}, v41(9), false, []uint32{1}},
		{"C down in 43 alone holds 41.8, B up holds 41.9 over it: 41.9, and A gets it", map[uint32][]uint32{41: {1}, 43: {3}}, []peerReply{{disk: 1, decided: 40, chunks: holds(v40(1))}, {disk: 2, decided: 41, chunks: holds(v41(9))}, {disk: 3, decided: 41, chunks: holds(v41(8))}}, v41(9), false, []uint32{1}},
		{"C down in 43 alone holds 41.8, B up holds 41.9 and A 41.10: the oldest above", map[uint32][]uint32{43: {3}}, []peerReply{{disk: 1, decided: 41, chunks: holds(v41(10))}, {disk: 2, decided: 41, chunks: holds(v41(9))}, {disk: 3, decided: 41, chunks: holds(v41(8))}}, v41(9), false, []uint32{1}},
		{"C down in 43 alone holds 41.8, 41.9 is held off 43 alone: 41.8 waits for C", map[uint32][]uint32{41: {1}, 43: {2, 3}}, []peerReply{{disk: 1, decided: 40, chunks: holds(v40(1))}, {disk: 2, decided: 41, chunks: holds(v41(9))}, {disk: 3, decided: 41, chunks: holds(v41(8))}}, v41(8), true, []uint32{1}},
		{"C down in 43 alone holds 41.8, B up has 41.9 in part over 41.7, and proves 41.8 unsaid", map[uint32][]uint32{41: {1}, 43: {3}}, []peerReply{{disk: 1, decided: 40, chunks: holds(v40(1))}, {disk: 2, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(9)}}}, {disk: 3, decided: 41, chunks: holds(v41(8))}}, v41(7), false, []uint32{1}},
		{"C down in 43 alone holds 41.8, B up holds 41.9 and lists the chunk: 41.8 waits for C", map[uint32][]uint32{41: {1}, 43: {3}}, []peerReply{{disk: 1, decided: 40, chunks: holds(v40(1))}, {disk: 2, decided: 41, chunks: lists(v41(9), v41(8))}, {disk: 3, decided: 41, chunks: holds(v41(8))}}, v41(8), true, []uint32{1, 2}},
		{"C down in 43 alone holds 41.8, B up has the 41.9 over it unmapped, its image", map[uint32][]uint32{41: {1}, 43: {3}}, []peerReply{{disk: 1, decided: 40, chunks: holds(v40(1))}, {disk: 2, decided: 41, chunks: holds(v41(9)), images: []ChunkVersion{{Chunk: ch, Version: v41(8)}, {Chunk: ch, Version: v41(9)}}}, {disk: 3, decided: 41, chunks: holds(v41(8))}}, v41(8), false, []uint32{1}},
		{"C down in 43 alone holds 41.8, A holds 41.9 and part of 41.10, B 41.10 whole, D is new: 41.9, which A serves", map[uint32][]uint32{43: {3}}, []peerReply{{disk: 1, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(9), Logged: v41(10)}}}, {disk: 2, decided: 41, chunks: holds(v41(10))}, {disk: 3, decided: 41, chunks: holds(v41(8))}, {disk: 4}}, v41(9), false, []uint32{2, 4}},
		{"A holds 41.8 in doubt, C down in 43 alone holds 41.9 over it: 41.9 waits for C", map[uint32][]uint32{41: {2}, 43: {3}}, []peerReply{{disk: 1, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Doubt: v41(8)}}}, {disk: 2, decided: 40}, {disk: 3, decided: 41, chunks: holds(v41(9))}}, v41(9), true, []uint32{1, 2}},
		{"A holds 41.8 in doubt, C down in 43 alone holds 41.9 over it: a disk past a lost record that holds 41.8 is no word for it", map[uint32][]uint32{41: {2}, 43: {3}}, []peerReply{{disk: 1, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Doubt: v41(8)}}}, {disk: 2, decided: 40}, {disk: 3, decided: 41, chunks: holds(v41(9))}, {disk: 5, lost: true, chunks: holds(v41(8))}}, v41(9), true, []uint32{1, 2}},
		{"C down in 43 alone holds 41.8, B, its record of 42's decision gone, 42.1, which A lacks: 41.8 waits for C", map[uint32][]uint32{41: {1}, 43: {3}}, []peerReply{{disk: 1, decided: 40, chunks: holds(v40(1))}, {disk: 2, decided: 41, chunks: holds(MakeVersion(42, 1))}, {disk: 3, decided: 41, chunks: holds(v41(8))}}, v41(8), true, []uint32{1, 2}},
		{"C down in 43 holds 41.8, A past a lost record too, B 41.9, D is new: A serves 41.8", map[uint32][]uint32{43: {3}}, []peerReply{{disk: 1, lost: true, chunks: holds(v41(8))}, {disk: 2, decided: 41, chunks: holds(v41(9))}, {disk: 3, decided: 41, chunks: holds(v41(8))}, {disk: 4}}, v41(8), false, []uint32{2, 4}},
		{"C down in 43 holds 41.8, A holds and lists it, B holds 41.9: 41.9", map[uint32][]uint32{43: {3}}, []peerReply{{disk: 1, decided: 41, chunks: lists(v41(8), v41(8))}, {disk: 2, decided: 41, chunks: holds(v41(9))}, {disk: 3, decided: 41, chunks: holds(v41(8))}}, v41(9), false, []uint32{1}},
		{"C down in 43 alone holds 41.8, B past a lost record 41.9: 41.8 waits for C", map[uint32][]uint32{41: {1}, 43: {3}}, []peerReply{{disk: 1, decided: 40, chunks: holds(v40(1))}, {disk: 2, lost: true, chunks: holds(v41(9))}, {disk: 3, decided: 41, chunks: holds(v41(8))}}, v41(8), true, []uint32{1, 2}},
		{"A holds 41.8 in doubt, C down in 43 holds 41.9, B up 41.10: 41.10 is served", map[uint32][]uint32{43: {3}}, []peerReply{{disk: 1, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Doubt: v41(8)}}}, {disk: 2, decided: 41, chunks: holds(v41(10))}, {disk: 3, decided: 41, chunks: holds(v41(9))}}, v41(10), false, []uint32{1}},
		{"42 kept 41.8, C down in 43 alone holds it, B up the 41.9 it dropped: LS fixed 41.8", map[uint32][]uint32{42: {2, 3}, 43: {3}}, []peerReply{{disk: 1, decided: 42, chunks: lists(0, v41(8))}, {disk: 2, decided: 41, chunks: holds(v41(9))}, {disk: 3, decided: 41, chunks: holds(v41(8))}}, v41(8), true, []uint32{1, 2}},
		{"B holds 41.8 in doubt, C, its record of 42's decision gone, 42.1, which B lacks: 41.8 is unfound, not 42.1", map[uint32][]uint32{41: {1}}, []peerReply{{disk: 1, decided: 40, chunks: holds(v40(1))}, {disk: 2, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Doubt: v41(8)}}}, {disk: 3, decided: 41, chunks: holds(MakeVersion(42, 1))}}, v41(8), true, []uint32{1, 2, 3}},
		{"B holds 41.8 in doubt, C answers lost, A, down in 43, never logged it", map[uint32][]uint32{43: {1}}, []peerReply{{disk: 1, decided: 41, chunks: holds(v41(7))}, {disk: 2, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Doubt: v41(8)}}}, {disk: 3, lost: true}}, v41(7), false, []uint32{3}},
		{"41.8 in doubt on B and C, A down in 41", map[uint32][]uint32{41: {1}}, []peerReply{{disk: 2, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Doubt: v41(8)}}}, {disk: 3, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Doubt: v41(8)}}}}, v41(7), false, nil},
		{"41.8 in doubt on B and C, A not reached", nil, []peerReply{{disk: 2, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Doubt: v41(8)}}}, {disk: 3, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Doubt: v41(8)}}}}, v41(8), true, []uint32{2, 3}},
		{"C holds 41.8 in part", nil, []peerReply{{disk: 2, decided: 41, chunks: holds(v41(8))}, {disk: 3, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(8)}}}}, v41(8), false, []uint32{3}},
		{"A holds 41.1 in part, 41.2 held only off 43", map[uint32][]uint32{41: {3}, 42: {3}, 43: {2, 4}}, []peerReply{{disk: 1, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: MakeVersion(40, 7), Logged: v41(1)}}}, {disk: 2, decided: 41, chunks: holds(v41(2))}, {disk: 3, decided: 40, chunks: holds(MakeVersion(40, 7))}}, MakeVersion(40, 7), false, nil},
		{"A lists, 41.2 held only off 43", map[uint32][]uint32{41: {3}, 42: {3}, 43: {2, 4}}, []peerReply{{disk: 1, decided: 41, chunks: lists(MakeVersion(40, 5), MakeVersion(40, 7))}, {disk: 2, decided: 41, chunks: holds(v41(2))}, {disk: 3, decided: 40, chunks: holds(MakeVersion(40, 7))}}, MakeVersion(40, 7), false, []uint32{1}},
		{"A and B hold 41.2 and 41.1 in part, C clean off 41", map[uint32][]uint32{41: {3}, 42: {3}}, []peerReply{{disk: 1, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(1), Logged: v41(2)}}}, {disk: 2, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: MakeVersion(40, 7), Logged: v41(1)}}}, {disk: 3, decided: 40, chunks: holds(MakeVersion(40, 7))}}, MakeVersion(40, 7), false, []uint32{1}},
		{"42 kept 41.8, A full down in 43 holding it clean", map[uint32][]uint32{41: {3}, 42: {1}, 43: {1}}, []peerReply{{disk: 1, decided: 41, chunks: full(v41(8), v41(8), 0)}, {disk: 3, decided: 42, chunks: lists(0, v41(8))}}, v41(8), false, []uint32{3}},
		{"42 kept 41.8, A full down in 43 holding 41.7", map[uint32][]uint32{41: {3}, 42: {1}, 43: {1}}, []peerReply{{disk: 1, decided: 41, chunks: full(v41(7), v41(7), 0)}, {disk: 3, decided: 42, chunks: lists(0, v41(8))}}, v41(8), true, []uint32{3}},
		{"42 kept 41.8, A full down in 43 holding it under 41.9 in part", map[uint32][]uint32{41: {3}, 42: {1}, 43: {1}}, []peerReply{{disk: 1, decided: 41, chunks: full(v41(8), v41(9), 0)}, {disk: 3, decided: 42, chunks: lists(0, v41(8))}}, v41(8), true, []uint32{3}},
		{"42 kept 41.8, A down in 43 not full holding it clean", map[uint32][]uint32{41: {3}, 42: {1}, 43: {1}}, []peerReply{{disk: 1, decided: 41, chunks: holds(v41(8))}, {disk: 3, decided: 42, chunks: lists(0, v41(8))}}, v41(8), true, []uint32{3}},
		{"42 kept 41.8, A full down in 43 holding 41.7 under it in part", map[uint32][]uint32{41: {3}, 42: {1}, 43: {1}}, []peerReply{{disk: 1, decided: 41, chunks: full(v41(7), v41(8), 0)}, {disk: 3, decided: 42, chunks: lists(0, v41(8))}}, v41(8), true, []uint32{3}},
		{"42 kept 41.8, A down in 43 and E outside it full holding it clean", map[uint32][]uint32{41: {3}, 42: {1}, 43: {1}}, []peerReply{{disk: 1, decided: 41}, {disk: 5, decided: 41, chunks: full(v41(8), v41(8), 0)}, {disk: 3, decided: 42, chunks: lists(0, v41(8))}}, v41(8), true, []uint32{3}},
		{"42 kept 41.8, A full down in 43 holding it and listing it", map[uint32][]uint32{41: {3}, 42: {1}, 43: {1}}, []peerReply{{disk: 1, decided: 41, chunks: full(v41(8), v41(8), v41(8))}, {disk: 3, decided: 42, chunks: lists(0, v41(8))}}, v41(8), true, []uint32{3}},
		{"B lists 39.4, C full down in 43 lists it", map[uint32][]uint32{43: {3}}, []peerReply{{disk: 2, decided: 41, chunks: lists(MakeVersion(39, 3), MakeVersion(39, 4))}, {disk: 3, decided: 41, chunks: full(0, 0, MakeVersion(39, 4))}}, MakeVersion(39, 4), true, []uint32{2}},
		{"A holds 41.8 in part, alone up in 43", map[uint32][]uint32{43: {2, 3, 4}}, []peerReply{{disk: 1, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(8)}}}, {disk: 2, decided: 41, chunks: holds(v41(8))}, {disk: 3, decided: 41, chunks: holds(v41(8))}}, v41(7), false, nil},
	} {
		e := keepEntry(tc.down)
		if strings.HasPrefix(tc.name, "42 kept") {
			e = recordedEntry(tc.down)
		}
		for i := range tc.replies {
			r := &tc.replies[i]
			for _, c := range r.chunks {
				if !c.Listed && len(r.images) == 0 {
					r.images = []ChunkVersion{{Chunk: c.Chunk, Version: c.Whole}}
				}
			}
		}
		_, got := keep(e, tc.replies, nil, nil, replicaPlants{})
		if len(got) != 1 || got[0].kept != tc.kept || got[0].unfound != tc.unfound {
			t.Errorf("%s: decided %+v, want %#x unfound %v", tc.name, got, tc.kept, tc.unfound)
			continue
		}
		var listed []uint32
		for _, r := range tc.replies {
			if len(r.list) > 0 {
				if r.list[0] != (ChunkVersion{Chunk: ch, Version: tc.kept}) {
					t.Errorf("%s: disk %d lists %+v", tc.name, r.disk, r.list)
				}
				listed = append(listed, r.disk)
			}
		}
		if !slices.Equal(listed, tc.listed) {
			t.Errorf("%s: listed on %v, want %v", tc.name, listed, tc.listed)
		}
	}
}

// With keepBelowHeld the decision keeps 41.8, which C holds in doubt and A and B only under the 41.9 that rests on it,
// and lists every member: the chunk is unfound though A and B hold the acknowledged writes (#216).
func TestKeepBelowHeldLeavesTheChunkUnfound(t *testing.T) {
	ch := core.ChunkID{Volume: 1, Inode: 2}
	replies := []peerReply{
		{disk: 1, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(9), Logged: v41(9)}}},
		{disk: 2, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(9), Logged: v41(9)}}},
		{disk: 3, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Doubt: v41(8)}}},
	}
	if _, got := keep(keepEntry(nil), replies, nil, nil, replicaPlants{keepBelowHeld: true}); len(got) != 1 || got[0].kept != v41(8) || !got[0].unfound {
		t.Fatalf("decided %+v, want 41.8 unfound", got)
	}
}

// With downHolderKeeps the decision keeps 41.8, which C, down, alone holds whole, though B, up, holds 41.9 over it: the chunk is
// unfound for as long as C is down (#514).
func TestTheDownHolderKeepsAChunkFromTheDiskThatHoldsItsNewestWrite(t *testing.T) {
	ch := core.ChunkID{Volume: 1, Inode: 2}
	replies := []peerReply{
		{disk: 1, decided: 40, chunks: []ChunkPeer{{Chunk: ch, Whole: v40(1), Logged: v40(1)}}},
		{disk: 2, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(9), Logged: v41(9)}}},
		{disk: 3, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(8), Logged: v41(8)}}},
	}
	e := keepEntry(map[uint32][]uint32{41: {1}, 43: {3}})
	if _, got := keep(e, replies, nil, nil, replicaPlants{downHolderKeeps: true}); len(got) != 1 || got[0].kept != v41(8) || !got[0].unfound {
		t.Fatalf("decided %+v, want 41.8 unfound", got)
	}
}

// C, down, alone holds 41.8 whole, and B, up, 41.9 over it. B gives 41.9 no place where it does not name it as an image, as a
// disk with a punch of an ended purger or sweeper answers, nor where a disk that stood still through a restore is in doubt: 41.8
// waits for C. Where C holds 41.8 in doubt too, 41.9 is kept either way, or every member would be listed.
func TestAVersionThatMayRestOnAnEndedPunchTakesNoOthersPlace(t *testing.T) {
	ch := core.ChunkID{Volume: 1, Inode: 2}
	for _, o := range []struct {
		name          string
		image, rotted bool
		stood         stood
		decided       uint32
		want          uint64
	}{
		{"an image", true, false, 0, 41, v41(9)},
		{"no image", false, false, 0, 41, v41(8)},
		{"an image, by a disk in doubt", true, false, stoodDoubt, 41, v41(8)},
		{"an image, by a disk that forgot the decision of 41", true, false, 0, 40, v41(8)},
		{"no image, and nobody holds 41.8", false, true, 0, 41, v41(9)},
	} {
		replies := []peerReply{
			{disk: 1, decided: 40, chunks: []ChunkPeer{{Chunk: ch, Whole: v40(1), Logged: v40(1)}}},
			{disk: 2, decided: o.decided, stood: o.stood, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(9), Logged: v41(9)}}},
			{disk: 3, decided: 41, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(8), Logged: v41(8)}}},
		}
		if o.image {
			replies[1].images = []ChunkVersion{{Chunk: ch, Version: v41(9)}}
		}
		if o.rotted {
			replies[2].chunks[0] = ChunkPeer{Chunk: ch, Whole: v41(7), Logged: v41(7), Doubt: v41(8)}
		}
		if _, got := keep(keepEntry(map[uint32][]uint32{41: {1}, 43: {3}}), replies, nil, nil, replicaPlants{}); len(got) != 1 || got[0].kept != o.want {
			t.Errorf("%s: decided %+v, want %#x", o.name, got, o.want)
		}
	}
}

// A chunk kept at 0 lists only the member that logged a dropped version of it, a chunk a member
// never logged lists the member, and several chunks come out in chunk order.
func TestTheKeepRuleOverSeveralChunks(t *testing.T) {
	a, b := core.ChunkID{Volume: 1, Inode: 1}, core.ChunkID{Volume: 1, Inode: 2}
	replies := []peerReply{
		{disk: 1, decided: 41, chunks: []ChunkPeer{{Chunk: b, Whole: v41(3), Logged: v41(3)}, {Chunk: a, Whole: MakeVersion(43, 1), Logged: MakeVersion(43, 1)}}},
		{disk: 2, decided: 41, chunks: []ChunkPeer{{Chunk: b, Whole: v41(3), Logged: v41(3)}}},
		{disk: 3, decided: 41},
	}
	e := keepEntry(map[uint32][]uint32{41: {3}})
	e.Interval, e.Members = 44, e.Members[:3]
	e.Past = append(e.Past, PastInterval{Interval: 43, Members: e.Members})
	_, got := keep(e, replies, nil, nil, replicaPlants{})
	if want := []keptChunk{{chunk: a}, {chunk: b, kept: v41(3)}}; !slices.Equal(got, want) {
		t.Fatalf("decided %+v, want %+v", got, want)
	}
	if !slices.Equal(replies[0].list, []ChunkVersion{{Chunk: a}}) || len(replies[1].list) != 0 || !slices.Equal(replies[2].list, []ChunkVersion{{Chunk: b, Version: v41(3)}}) {
		t.Fatalf("lists %+v, %+v, %+v", replies[0].list, replies[1].list, replies[2].list)
	}
}

// The keep rule's cases with a reply answering lost, one per place a lost reply must not count.
func TestTheKeepRuleWithALostReply(t *testing.T) {
	ch := core.ChunkID{Volume: 1, Inode: 2}
	holds := func(v uint64) []ChunkPeer { return []ChunkPeer{{Chunk: ch, Whole: v, Logged: v}} }
	doubt := func(whole, d uint64) []ChunkPeer {
		return []ChunkPeer{{Chunk: ch, Whole: whole, Logged: whole, Doubt: d}}
	}
	for _, tc := range []struct {
		name    string
		down    map[uint32][]uint32
		replies []peerReply
		kept    uint64
		unfound bool
		listed  []uint32
	}{
		// C persisted 42's list, not activated, then lost its record of 41.8: its decided raises no LS.
		{"C lost, decided 42", nil, []peerReply{{disk: 1, decided: 41, chunks: holds(v41(8))}, {disk: 2, decided: 41, chunks: holds(v41(8))}, {disk: 3, decided: 42, lost: true, chunks: holds(v41(7))}}, v41(8), false, []uint32{3}},
		// C, down in 41, answers lost holding 41.8 whole: no source for the 41.8 A and B hold in doubt.
		{"41.8 in doubt on A and B, C lost holds it, down in 41", map[uint32][]uint32{41: {3}}, []peerReply{{disk: 1, decided: 41, chunks: doubt(v41(7), v41(8))}, {disk: 2, decided: 41, chunks: doubt(v41(7), v41(8))}, {disk: 3, decided: 41, lost: true, chunks: holds(v41(8))}}, v41(7), false, []uint32{3}},
		// C lost and lacking 41.8, up in 43: no veto of what A and B hold.
		{"C lost lacks 41.8", nil, []peerReply{{disk: 1, decided: 41, chunks: holds(v41(8))}, {disk: 2, decided: 41, chunks: holds(v41(8))}, {disk: 3, decided: 41, lost: true, chunks: holds(v41(7))}}, v41(8), false, []uint32{3}},
		// C lost, decided 41, lists 41.8: its list sets no base for LS.
		{"C lost lists 41.8", nil, []peerReply{{disk: 1, decided: 41, chunks: holds(v41(7))}, {disk: 2, decided: 41, chunks: holds(v41(7))}, {disk: 3, decided: 41, lost: true, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(7), Logged: v41(7), Listed: true, Kept: v41(8)}}}}, v41(7), false, []uint32{3}},
		// A and B hold 41.8 in doubt, C lost holds 41.9: no later version rests on 41.8 for a lost reply.
		{"41.8 in doubt on A and B, C lost holds 41.9", nil, []peerReply{{disk: 1, decided: 41, chunks: doubt(v41(7), v41(8))}, {disk: 2, decided: 41, chunks: doubt(v41(7), v41(8))}, {disk: 3, decided: 41, lost: true, chunks: holds(v41(9))}}, v41(8), true, []uint32{1, 2, 3}},
		// A and B hold 41.8 in doubt, C lost: C may hold it whole, as a member not reached, so 41.8 is kept, unfound.
		{"41.8 in doubt on A and B, C lost", nil, []peerReply{{disk: 1, decided: 41, chunks: doubt(v41(7), v41(8))}, {disk: 2, decided: 41, chunks: doubt(v41(7), v41(8))}, {disk: 3, decided: 41, lost: true, chunks: holds(v41(7))}}, v41(8), true, []uint32{1, 2, 3}},
		// A, down in 43, lacks 41.8 that B holds; C lost lacks it too: every up member of 43 but the lost C holds it.
		{"A down in 43 and C lost lack 41.8", map[uint32][]uint32{43: {1}}, []peerReply{{disk: 1, decided: 41, chunks: holds(v41(7))}, {disk: 2, decided: 41, chunks: holds(v41(8))}, {disk: 3, decided: 41, lost: true, chunks: holds(v41(7))}}, v41(8), false, []uint32{3}},
		// C lost, down in 43 for a full log, holds 41.8 clean: it is no source of the 41.8 A and B hold in doubt.
		{"C lost down full holds 41.8", map[uint32][]uint32{43: {3}}, []peerReply{{disk: 1, decided: 41, chunks: doubt(v41(7), v41(8))}, {disk: 2, decided: 41, chunks: doubt(v41(7), v41(8))}, {disk: 3, decided: 41, lost: true, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(8), Logged: v41(8), Full: true}}}}, v41(8), true, []uint32{1, 2}},
	} {
		_, got := keep(keepEntry(tc.down), tc.replies, nil, nil, replicaPlants{})
		if len(got) != 1 || got[0].kept != tc.kept || got[0].unfound != tc.unfound {
			t.Errorf("%s: decided %+v, want %#x unfound %v", tc.name, got, tc.kept, tc.unfound)
			continue
		}
		var listed []uint32
		for _, r := range tc.replies {
			if len(r.list) > 0 {
				listed = append(listed, r.disk)
			}
		}
		if !slices.Equal(listed, tc.listed) {
			t.Errorf("%s: listed on %v, want %v", tc.name, listed, tc.listed)
		}
	}
}
