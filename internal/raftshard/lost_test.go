package raftshard

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A shard on the round driver told of a lost record of it at LSN 50 is mailed its blob before
// the record but none after; the record and each blob after it, which is dead, keep its owner
// from a new shard while they can replay, as the shard never learns of them; its MailRecovered
// names the record, and every checkpoint names it with a replay LSN before the record, whatever it reports, so the next
// restart finds the record again. One whose replay starts past the record needs nothing of it, and
// a hosted shard, which cannot halt, fails its store.
func TestAShardOnTheRoundDriverPastALostRecordOfItHalts(t *testing.T) {
	h := NewHost(nil)
	h.AddRemote(9, 1, 4, disklog.Replica{})
	h.AddRemote(10, 1, 5, disklog.Replica{})
	h.Loaded(&disklog.Manifest{Indexes: []disklog.ManifestIndex{{Owner: 10, ReplayLSN: 60}}})
	h.Add(7, NewStorage())
	if !h.Lose(9, 50) || !h.Lose(10, 50) || h.Lose(7, 50) {
		t.Fatal("a shard on the round driver cannot halt, or a hosted one can")
	}
	if len(h.retired) != 1 || h.retired[0] != (retiredOwner{9, 50}) {
		t.Fatalf("retired %+v: the lost record's blob does not keep owner 9 from a new shard", h.retired)
	}
	for _, lsn := range []uint64{40, 70} {
		ev := disklog.Event{Kind: disklog.Replayed, LSN: lsn, Entries: []disklog.Entry{{Kind: disklog.EntryBlob, BlobKind: disklog.BlobRaftState, Owner: 9, Length: 2}}, Payloads: []uint64{0}, Data: []byte{1, 0}}
		if err := h.Replayed(&ev); err != nil {
			t.Fatal(err)
		}
	}
	h.Recovered(nil)
	var mailed []uint64
	lost := map[uint32]uint64{}
	for _, m := range h.Mail(nil) {
		switch m.Kind {
		case MailReplayed:
			mailed = append(mailed, m.Ref.LSN)
		case MailRecovered:
			lost[m.Shard] = m.Base
		}
	}
	if len(mailed) != 1 || mailed[0] != 40 || len(h.dead) != 1 || h.dead[0].LSN != 70 {
		t.Fatalf("mailed blobs at %v, dead %+v; want 40 mailed, 70 dead", mailed, h.dead)
	}
	if lost[4] != 50 || lost[5] != 0 {
		t.Fatalf("MailRecovered named lost records %v; want 50 for shard 4 alone", lost)
	}
	h.RemoteReplay(9, 90)
	for _, ix := range h.RemoteIndexes(nil, 100) {
		if want := map[uint32]uint64{9: 49, 10: 60}[ix.Owner]; ix.ReplayLSN != want {
			t.Fatalf("owner %d named with replay LSN %d, want %d", ix.Owner, ix.ReplayLSN, want)
		}
	}
	if len(h.retired) != 1 || h.retired[0] != (retiredOwner{9, 70}) {
		t.Fatalf("retired %+v: the blob at 70, which the shard never learns of, does not keep owner 9 from a new shard", h.retired)
	}
}
