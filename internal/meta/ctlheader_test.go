package meta

import (
	"errors"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// votedInto starts a group whose voter 1 votes for voter 2 in term after term until a vote's round opens a
// segment of its log, the last one granted: seg, opened by the vote of term. ask has a voter ask for voter 1's
// vote in a term, and granted is whom voter 1 voted for in each.
func votedInto(t *testing.T) (r *hostRun, ask func(from, term uint64), granted map[uint64]uint64, term uint64, seg uint32) {
	t.Helper()
	r = newHostGroup(t, 3)
	r.down[1], r.down[2] = true, true
	granted = map[uint64]uint64{}
	r.pass = func(w *hostWork) bool {
		var m raftpb.Message
		if w.from == 0 && w.a.Msg.Body[0] == core.ProtoGroup && m.Unmarshal(w.a.Msg.Body[10:w.a.Msg.Len]) == nil && m.Type == raftpb.MsgVoteResp && !m.Reject {
			granted[m.Term] = m.To
		}
		return true
	}
	ask = func(from, term uint64) {
		r.recvAt(0, voterNode(from), groupMsg(t, from, raftpb.Message{Type: raftpb.MsgVote, From: from, To: 1, Term: term, Index: 1 << 20, LogTerm: term - 1}))
	}
	ask(2, 8)
	ask(3, 9)
	seq := r.hs[0].Log().NextOpenSeq()
	term = 10
	for ; r.hs[0].Log().NextOpenSeq() == seq; term++ {
		if term > 2000 {
			t.Fatalf("no vote opened a segment: term %d, granted %d, LSN %d", r.hs[0].Shard().Raft().Term(), len(granted), r.hs[0].Log().DurableLSN())
		}
		ask(2, term)
	}
	term--
	if granted[term] != 2 {
		t.Fatalf("the vote of term %d, which opened a segment, went to %d", term, granted[term])
	}
	for s := uint32(1); s < r.geo.SegmentCount; s++ {
		if h, err := disklog.DecodeSegmentHeader(r.disks[0].Read(r.geo.LBA(s, 0), 1)); err == nil && h.Seq == seq {
			seg = s
		}
	}
	if seg == 0 {
		t.Fatal("found no segment the vote opened")
	}
	return r, ask, granted, term, seg
}

// A control-plane voter's log holds no chunk slot, so a first block that does not decode there is
// never the chunk data a power cut leaves: it is a header that landed and was damaged. The vote in the
// record behind it was acknowledged, and a voter that opens without it votes twice in one term.
func TestAVoterWhoseLastSegmentHeaderIsGoneNeverVotesTwice(t *testing.T) {
	r, ask, granted, term, seg := votedInto(t)
	garbage := make([]byte, core.BlockSize)
	for i := range garbage {
		garbage[i] = byte(1 + (i*37+11)%255)
	}
	r.disks[0].Put(r.geo.LBA(seg, 0), garbage)
	r.failing = true
	r.restart(0)
	if r.hs[0].Err() != nil {
		return
	}
	ask(3, term)
	ask(3, term)
	if granted[term] == 3 {
		t.Fatalf("in term %d the voter voted for 2, and after its restart for 3", term)
	}
	t.Fatalf("the voter runs on at term %d without its vote of term %d", r.hs[0].Shard().Raft().Term(), term)
}

// The header in front of the voter's last round turned to zeros, which a power cut that kept the header from
// landing leaves too: the voter starts without the vote the round holds, and says so, at a restart before its
// log goes on as well.
func TestAVoterReportsARoundDroppedUnderNoHeader(t *testing.T) {
	r, _, _, _, seg := votedInto(t)
	r.disks[0].Put(r.geo.LBA(seg, 0), make([]byte, core.BlockSize))
	r.failing = true
	for range 2 {
		r.out.Errs = nil
		r.restart(0)
		if err := r.hs[0].Err(); err != nil || len(r.out.Errs) != 1 || !errors.Is(r.out.Errs[0], errHeaderless) {
			t.Fatalf("the voter started with %v, reporting %v; want the dropped round reported", err, r.out.Errs)
		}
	}
}
