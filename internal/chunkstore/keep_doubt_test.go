package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A stood still through a metadata restore and answers with 41.8 whole, which may be a punch the restore ended or an acknowledged write. B's word
// that it never logged 41.8 proves that nobody was answered, whatever B lists or lacks besides. That B logged it over a chunk it lists or holds in part
// proves nothing, and a write B's log took part in stays, as after any other peering.
func TestTheKeepRuleOverAVersionInDoubtAfterARestore(t *testing.T) {
	t.Parallel()
	ch := core.ChunkID{Volume: 1, Inode: 2}
	v40 := func(n uint32) uint64 { return MakeVersion(40, n) }
	for _, tc := range []struct {
		name        string
		b           ChunkPeer
		kept, plain uint64
	}{
		{"B never logged it", ChunkPeer{Whole: v41(7), Logged: v41(7)}, v41(7), v41(7)},
		{"B never logged it, its chunk listed", ChunkPeer{Whole: v40(6), Logged: v40(6), Listed: true, Kept: v40(7)}, v40(7), v41(8)},
		{"B never logged it, and holds part of the one before", ChunkPeer{Whole: v41(6), Logged: v41(7)}, v41(6), v41(8)},
		{"B logged it over a chunk it lists", ChunkPeer{Whole: v40(6), Logged: v41(8), Listed: true, Kept: v40(7)}, v41(8), v41(8)},
		{"B logged it, and holds it in part", ChunkPeer{Whole: v41(7), Logged: v41(8)}, v41(8), v41(8)},
		{"B holds it", ChunkPeer{Whole: v41(8), Logged: v41(8)}, v41(8), v41(8)},
	} {
		tc.b.Chunk = ch
		for _, s := range []struct {
			name     string
			a, older stood
			want     uint64
		}{{"nobody stood still", 0, 0, tc.plain}, {"A did", stoodDoubt, 0, tc.kept}, {"a disk that decided 40 last did", 0, stoodDoubt, tc.plain}} {
			replies := []peerReply{{disk: 1, decided: 41, stood: s.a, chunks: []ChunkPeer{{Chunk: ch, Whole: v41(8), Logged: v41(8)}}}, {disk: 2, decided: 41, chunks: []ChunkPeer{tc.b}}, {disk: 3, decided: 40, stood: s.older}}
			e := &PGEntry{Interval: 42, Activated: 41, Members: []Member{{Disk: 1}, {Disk: 2}}, Past: []PastInterval{{Interval: 41, MinLive: 1, Members: []Member{{Disk: 1}, {Disk: 2}}}}}
			if _, got := keep(e, replies, nil, nil, replicaPlants{}); len(got) != 1 || got[0].kept != s.want {
				t.Errorf("%s, %s: decided %+v, want %#x", tc.name, s.name, got, s.want)
			}
		}
	}
}

// Peering waits for the silent up members of the newest interval that a disk whose word counts decided, and only while each up member of it that
// answered holds a punch the restore ended. One that lacks it, was stopped for the restore or led and dropped it settles that; a disk answering lost, or down in it, does not.
func TestPeeringWaitsOnlyForMembersOfTheIntervalInDoubt(t *testing.T) {
	t.Parallel()
	of := func(marks ...Mark) []Member {
		ms := make([]Member, len(marks))
		for i := range marks {
			ms[i] = Member{Disk: uint32(i + 1), Mark: marks[i]}
		}
		return ms
	}
	says := func(disk, decided uint32, s stood) peerReply {
		return peerReply{disk: disk, decided: decided, stood: s}
	}
	lost := peerReply{disk: 4, decided: 42, lost: true, saidLost: true}
	up, down := of(MarkUp, MarkUp, MarkUp), of(MarkUp, MarkUp, MarkDown)
	for _, tc := range []struct {
		name    string
		in41    []Member
		replies []peerReply
		want    []uint32
	}{
		{"a member of it is silent", up, []peerReply{says(1, 41, stoodDoubt), says(2, 41, stoodDoubt)}, []uint32{3}},
		{"a member holds no such punch, or was stopped", up, []peerReply{says(1, 41, stoodDoubt), says(2, 41, 0)}, nil},
		{"one that was down in it says nothing", down, []peerReply{says(1, 41, stoodDoubt), says(3, 41, 0)}, []uint32{2}},
		{"only one that was down in it stood still", down, []peerReply{says(3, 41, stoodDoubt)}, nil},
		{"a member of it answers lost", up, []peerReply{says(1, 41, stoodDoubt), {disk: 2, decided: 41, lost: true, saidLost: true}}, []uint32{3}},
		{"two are", up, []peerReply{says(1, 41, stoodDoubt)}, []uint32{2, 3}},
		{"the silent one was down in it", down, []peerReply{says(1, 41, stoodDoubt), says(2, 41, stoodDoubt)}, nil},
		{"nobody stood still", up, []peerReply{says(1, 41, 0), says(2, 41, 0)}, nil},
		{"its primary dropped what it ordered", up, []peerReply{says(1, 41, stoodLed), says(2, 41, stoodDoubt)}, nil},
		{"the primary of an older one did", up, []peerReply{says(1, 41, stoodDoubt), says(2, 40, stoodLed)}, []uint32{3}},
		{"the doubt is of an older one", up, []peerReply{says(1, 41, 0), says(2, 40, stoodDoubt)}, nil},
		{"a disk answering lost decided a newer one", up, []peerReply{says(1, 41, stoodDoubt), says(2, 41, stoodDoubt), lost}, []uint32{3}},
		{"peering does not reach it", up, []peerReply{says(1, 40, stoodDoubt)}, nil},
	} {
		e := &PGEntry{Interval: 43, Activated: 41, Members: down, Past: []PastInterval{{Interval: 40, MinLive: 1, Members: up}, {Interval: 41, MinLive: 1, Members: tc.in41}, {Interval: 42, MinLive: 1, Members: up}}}
		if got := new(Replica).held(e, tc.replies, nil); !slices.Equal(got, tc.want) {
			t.Errorf("%s: peering waits for %v, want %v", tc.name, got, tc.want)
		}
	}
}

// While an interval is in doubt, the disks that cannot say what the group keeps are those answering lost and that interval's members, each once and in
// ascending order: a give-up counts no other disk that answered as one that is silent. Out of doubt they are those answering lost.
func TestOnlyMembersOfTheIntervalInDoubtCannotSayWhatIsKept(t *testing.T) {
	t.Parallel()
	of := func(ds ...uint32) (ms []Member) {
		for _, d := range ds {
			ms = append(ms, Member{Disk: d})
		}
		return ms
	}
	for _, tc := range []struct {
		name  string
		first stood
		want  []uint32
	}{{"in doubt", stoodDoubt, []uint32{1, 2}}, {"settled", stoodLed, []uint32{2}}} {
		e := PGEntry{Interval: 43, Activated: 41, Members: of(1, 2, 4), Past: []PastInterval{{Interval: 41, MinLive: 1, Members: of(1, 2, 3)}, {Interval: 42, MinLive: 1, Members: of(4)}}}
		lost := peerReply{disk: 2, decided: 41, lost: true, saidLost: true}
		r := &Replica{table: Table{Pools: []PoolTable{{ID: pg0.Pool, PGs: []PGEntry{e}}}}}
		r.leads = []lead{{pg: pg0, interval: 43, peer: &peering{replies: []peerReply{lost, {disk: 4, decided: 40}, {disk: 1, decided: 41, stood: tc.first}}}}}
		if got := r.speechless(&r.leads[0]); !slices.Equal(got, tc.want) {
			t.Errorf("%s: disks %v cannot say, want %v", tc.name, got, tc.want)
		}
		if r.leads[0].peer.decided = true; len(r.PeeringHeld(pg0, 43)) != 0 {
			t.Errorf("%s: a peering that decided waits for %v", tc.name, r.PeeringHeld(pg0, 43))
		}
	}
}
