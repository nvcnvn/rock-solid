package raftshard

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
	"go.etcd.io/raft/v3/raftpb"
)

// A replica restarts on its base at index 10, term 2, and replays the rounds after it: an older
// round 5..12 of term 1, then a later leader's rounds 7..8 and 9..10 of term 2 that replace the old
// tail below the base. The replica keeps no entry after its base. It must retain no entry payload
// bytes and so is not full, whatever its share.
func TestAReplicaReplayedOnItsBaseRetainsNoEntryReplacedBelowIt(t *testing.T) {
	st := NewStorage()
	if err := st.ApplySnapshot(raftpb.Snapshot{Metadata: raftpb.SnapshotMetadata{Index: 10, Term: 2}}); err != nil {
		t.Fatal(err)
	}
	replay(t, st, &Round{Entries: ents(1, 5, 8, 10)}, 1<<20)
	replay(t, st, &Round{Entries: ents(2, 7, 2, 10)}, 1<<20)
	replay(t, st, &Round{Entries: ents(2, 9, 2, 10)}, 1<<20)
	if last, _ := st.LastIndex(); last == st.Base().Index {
		rs := NewRounds(3, st, 1<<20)
		rs.SetShare(1)
		if got := rs.Retained(); got != 0 {
			t.Fatalf("the replica holds no entry after base %d, yet retains %d payload bytes and is full %v", st.Base().Index, got, rs.Full())
		}
		if rs.Full() {
			t.Fatal("a replica with no retained entry is full")
		}
	}
}

// A shard on the round driver has two lost records, at LSN 70 reported before LSN 50, as the
// disk's outranked records come in no order. The replay must treat the shard as past its earliest
// lost record: mail it none of its blobs from LSN 50 on, halt it naming 50, and have every
// checkpoint name it before 50 so the next restart finds that loss again.
func TestAShardOnTheRoundDriverHaltsBeforeTheEarliestLostRecordOfIt(t *testing.T) {
	h := NewHost(nil)
	h.AddRemote(9, 1, 4, disklog.Replica{})
	h.Loaded(&disklog.Manifest{Indexes: []disklog.ManifestIndex{{Owner: 9, ReplayLSN: 10}}})
	if !h.Lose(9, 70) || !h.Lose(9, 50) {
		t.Fatal("a shard on the round driver cannot halt")
	}
	ev := disklog.Event{
		Kind:     disklog.Replayed,
		LSN:      60,
		Entries:  []disklog.Entry{{Kind: disklog.EntryBlob, BlobKind: disklog.BlobRaftState, Owner: 9, Length: 2}},
		Payloads: []uint64{0},
		Data:     []byte{1, 0},
	}
	if err := h.Replayed(&ev); err != nil {
		t.Fatal(err)
	}
	h.Recovered(nil)
	var mailed []uint64
	var lost uint64
	for _, m := range h.Mail(nil) {
		switch m.Kind {
		case MailReplayed:
			mailed = append(mailed, m.Ref.LSN)
		case MailRecovered:
			lost = m.Base
		}
	}
	if len(mailed) != 0 {
		t.Fatalf("mailed the blob at LSN %v past the lost record at 50, so the shard's storage is not a whole prefix of its log", mailed)
	}
	if lost != 50 {
		t.Fatalf("the replay ends halted on lost record %d, want the earliest lost record 50", lost)
	}
	h.RemoteReplay(9, 90)
	if ix := h.RemoteIndexes(nil, 100)[0]; ix.ReplayLSN != 49 {
		t.Fatalf("the checkpoint names the halted shard with replay LSN %d, want 49 before the earliest lost record, or a restart could skip it", ix.ReplayLSN)
	}
}
