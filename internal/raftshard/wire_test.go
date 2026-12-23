package raftshard

import (
	"bytes"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/testenv"
)

// FuzzDecode feeds arbitrary bytes as a message, inline or with a buffer: decoding never panics,
// never accepts a type no peer sends, and a message it accepts, Raft or fortification, encodes and
// decodes back to itself.
func FuzzDecode(f *testing.F) {
	pool := sim.NewPool(1<<20, 0)
	for _, m := range []raftpb.Message{
		{Type: raftpb.MsgHeartbeat, To: 2, From: 1, Term: 3, Commit: 7},
		{Type: raftpb.MsgApp, To: 2, From: 1, Term: 3, Index: 6, LogTerm: 3, Commit: 6, Entries: []raftpb.Entry{{Term: 3, Index: 7, Data: bytes.Repeat([]byte{9}, 400)}}},
	} {
		var msg core.Msg
		encode(pool, testGroup, &m, &msg)
		var body []byte
		if msg.Buf != core.NoBuf {
			body = bytes.Clone(pool.Bytes(msg.Buf)[:m.Size()])
			pool.Free(msg.Buf)
		}
		f.Add(bytes.Clone(msg.Inline()), body, msg.Buf != core.NoBuf)
	}
	for _, fo := range []fortify{{kind: kindFortify, from: 1, to: 2, term: 3}, {kind: kindFortified, from: 2, to: 1, term: 3, run: 9, support: 4}, {kind: kindMember, from: 3, to: 1}, {kind: kindRemoved, from: 1, to: 3, term: 40}, {kind: kindAsk, from: 2, to: 3}, {kind: kindGone, from: 3, to: 2}} {
		var msg core.Msg
		encodeFortify(testGroup, &fo, &msg)
		f.Add(bytes.Clone(msg.Inline()), []byte(nil), false)
	}
	f.Fuzz(func(t *testing.T, inline, body []byte, buffered bool) {
		var msg core.Msg
		if err := msg.SetInline(inline); err != nil {
			return
		}
		if buffered {
			b, err := pool.Alloc(len(body) + 1)
			if err != nil {
				t.Fatal(err)
			}
			copy(pool.Bytes(b), body)
			msg.Buf = b
			defer pool.Free(b)
		}
		var m raftpb.Message
		var fo fortify
		group, kind, err := decode(pool, &msg, &m, &fo)
		if err != nil {
			return
		}
		var again core.Msg
		if kind != kindRaft {
			encodeFortify(group, &fo, &again)
		} else if !encode(pool, group, &m, &again) {
			t.Fatal("no buffer")
		}
		if again.Buf != core.NoBuf {
			defer pool.Free(again.Buf)
		}
		var back raftpb.Message
		var fb fortify
		g, k, err := decode(pool, &again, &back, &fb)
		if err != nil || g != group || k != kind || fb != fo || !bytes.Equal(mustMarshal(&back), mustMarshal(&m)) {
			t.Fatalf("%+v %+v re-encodes to group %d kind %d, %+v %+v, err %v", m, fo, g, k, back, fb, err)
		}
	})
}

func BenchmarkEncode(b *testing.B) {
	pool := sim.NewPool(1<<20, 0)
	for _, size := range []int{128, 4096} {
		m := raftpb.Message{Type: raftpb.MsgApp, To: 2, From: 1, Term: 3, Index: 6, LogTerm: 3, Commit: 6,
			Entries: []raftpb.Entry{{Term: 3, Index: 7, Data: make([]byte, size)}}}
		b.Run(map[int]string{128: "inline", 4096: "buffer"}[size], func(b *testing.B) {
			b.ReportAllocs()
			var msg core.Msg
			for b.Loop() {
				encode(pool, testGroup, &m, &msg)
				if msg.Buf != core.NoBuf {
					pool.Free(msg.Buf)
				}
			}
		})
	}
}

// TestAppendsIsAMsgAppOnly reports a Raft append as one, inline or in a buffer, and no other
// message: not a heartbeat, a snapshot or a fortification message.
func TestAppendsIsAMsgAppOnly(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	for _, c := range []struct {
		m    raftpb.Message
		want bool
	}{
		{raftpb.Message{Type: raftpb.MsgApp, To: 2, From: 1, Term: 3, Index: 6, LogTerm: 3}, true},
		{raftpb.Message{Type: raftpb.MsgApp, To: 2, From: 1, Term: 3, Index: 6, LogTerm: 3, Entries: []raftpb.Entry{{Term: 3, Index: 7, Data: bytes.Repeat([]byte{9}, 400)}}}, true},
		{raftpb.Message{Type: raftpb.MsgHeartbeat, To: 2, From: 1, Term: 3, Commit: 7}, false},
		{raftpb.Message{Type: raftpb.MsgSnap, To: 2, From: 1, Term: 3, Snapshot: &raftpb.Snapshot{Metadata: raftpb.SnapshotMetadata{Index: 9, Term: 3}}}, false},
	} {
		var msg core.Msg
		encode(pool, testGroup, &c.m, &msg)
		if got := Appends(pool, &msg); got != c.want {
			t.Errorf("Appends(%v) = %v", c.m.Type, got)
		}
		if msg.Buf != core.NoBuf {
			pool.Free(msg.Buf)
		}
	}
	var msg core.Msg
	encodeFortify(testGroup, &fortify{kind: kindFortify, from: 1, to: 2, term: 3}, &msg)
	if Appends(pool, &msg) {
		t.Error("a fortification message is an append")
	}
}

// TestTheGroupWireKeepsTheFirstReleasesFrames: a frame of each of this package's kinds, and of a Raft message, is the
// one testdata/wire_golden.txt froze. A raftpb.Message's own fields are etcd's to keep.
func TestTheGroupWireKeepsTheFirstReleasesFrames(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	frames := map[string][]byte{}
	var msg core.Msg
	encode(pool, testGroup, &raftpb.Message{Type: raftpb.MsgHeartbeat, To: 2, From: 1, Term: 3, Commit: 7}, &msg)
	frames["raft_heartbeat"] = bytes.Clone(msg.Inline())
	for kind, name := range map[byte]string{kindFortify: "fortify", kindFortified: "fortified", kindMember: "member", kindRemoved: "removed", kindAsk: "ask", kindGone: "gone", kindCheck: "check", kindChecked: "checked"} {
		encodeFortify(testGroup, &fortify{kind: kind, from: 1, to: 2, term: 3, run: 1 << 40, support: 5}, &msg)
		frames[name] = bytes.Clone(msg.Inline())
	}
	frozen := testenv.Frozen(t, "testdata/wire_golden.txt", frames)
	for name, got := range frames {
		if !bytes.Equal(got, frozen[name]) {
			t.Errorf("%s: encodes\n%x\nthe first release's is\n%x", name, got, frozen[name])
		}
	}
	if len(frozen) != len(frames) {
		t.Errorf("testdata/wire_golden.txt has %d frames, the test %d", len(frozen), len(frames))
	}
}
