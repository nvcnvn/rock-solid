package meta

import (
	"bytes"
	"encoding/hex"
	"go/ast"
	"go/parser"
	"go/token"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	collector "github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// MoveAfter is a failover's budget, which the operator tools read from ops, which cannot import meta.
func TestMoveAfterIsAFailoversBudget(t *testing.T) {
	if time.Duration(MoveAfter)*time.Microsecond != collector.Failover {
		t.Fatalf("MoveAfter %d µs, a failover %v", MoveAfter, collector.Failover)
	}
}

func TestNodeMessagesCrossTheWireWhole(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	var many []uint64
	for i := range 100 {
		many = append(many, uint64(i)*1000+1)
	}
	for _, nr := range []NodeReport{
		{Node: 3},
		{Node: 1 << 31, Release: 2, Meta: true, MetaOnly: true, Epoch: 9, Sessions: 4,
			Opened: []OpenedDisk{{Device: 0xdead, Log: 1 << 63, Blocks: 1 << 30, Reserve: 64, Class: "nvme", Loop: 1 << 31}, {Device: 2, Log: 3}},
			Failed: many,
			Halts:  []HaltReport{{Group: 1, ID: 2, Index: 3, Cause: HaltDecode, Age: 4}, {Group: 1, ID: 3, Index: 5, Cause: HaltCompare, Age: 6}},
			Replicas: []ReplicaReport{{Group: 2, ID: 4, ConfIndex: 1 << 40, Joint: true, Voters: []uint64{1, 2, 4}},
				{Group: 1 << 63, ID: 3, Removed: true}, {Group: 2, ID: 5, Joint: true, Removed: true, Voters: many}},
			Unacked: []chunkstore.DeletingVolume{{Pool: 7, Volume: 9}}, Deleting: []chunkstore.DeletingVolume{{Pool: 1, Volume: 1 << 31}, {Pool: 1 << 31, Volume: 2}},
			Swept: []SweptVolume{{Disk: 1 << 31, Pool: 7, Volume: 9, Round: 1 << 40}, {Disk: 2, Pool: 1, Volume: 1 << 31, Round: 3}}},
	} {
		var m core.Msg
		if err := EncodeNodeReport(pool, 1, &nr, &m); err != nil {
			t.Fatal(err)
		}
		got := NodeReport{Replicas: []ReplicaReport{{Voters: []uint64{9}}}}
		if g, k, _, _ := Peek(&m); g != 1 || k != KindNodeReport {
			t.Fatalf("report framed as group %d kind %#x", g, k)
		}
		if err := DecodeNodeReport(pool, &m, &got); err != nil || !bytes.Equal(appendNodeReport(nil, &got), appendNodeReport(nil, &nr)) || !slices.Equal(got.Swept, nr.Swept) {
			t.Fatalf("decoded %v: %+v, sent %+v", err, got, nr)
		}
		if m.Buf != core.NoBuf {
			pool.Free(m.Buf)
		}
	}
	deleting := []chunkstore.DeletingVolume{{Pool: 1, Volume: 2, Since: 1, Round: 3, Next: 9, Acked: true, Swept: true}, {Pool: 1 << 31, Volume: 1, Since: 2, Round: 2, Next: 4, Acked: true}, {Pool: 1 << 31, Volume: 3, Since: 3, Round: 3, Next: 9}}
	for _, st := range []chunkstore.SessionTable{{}, {Version: 3, Acked: 2, Next: 9, Live: []uint64{1, 5, 8}, Nodes: []uint32{4, 1 << 31, 0}, Incs: []uint64{1, 1 << 40, 3}, Deleting: deleting, Purgers: 1 << 40}, {Version: 1, Next: many[99] + 1, Live: many}} {
		var m core.Msg
		if err := EncodeSessions(pool, 1, 7, &st, &m); err != nil {
			t.Fatal(err)
		}
		got := chunkstore.SessionTable{Live: []uint64{42}}
		if _, _, tok, _ := Peek(&m); tok != 7 {
			t.Fatalf("token %d", tok)
		}
		if err := DecodeSessions(pool, &m, &got); err != nil || got.Version != st.Version || got.Acked != st.Acked || got.Next != st.Next || !slices.Equal(got.Live, st.Live) ||
			st.Nodes != nil && !slices.Equal(got.Nodes, st.Nodes) || len(got.Nodes) != len(got.Live) || st.Incs != nil && !slices.Equal(got.Incs, st.Incs) ||
			!slices.Equal(got.Deleting, st.Deleting) || got.Purgers != st.Purgers {
			t.Fatalf("decoded %v: %+v, sent %+v", err, got, st)
		}
		if m.Buf != core.NoBuf {
			pool.Free(m.Buf)
		}
	}
	if pool.Live() != 0 {
		t.Fatalf("%d buffers left", pool.Live())
	}
}

// A halt of a cause a later release added decodes, a halt all the same, so the node's disks stay
// heard and placement replaces the replica.
func TestAHaltOfAnUnknownCauseDecodesAsUnknown(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	var m core.Msg
	in := NodeReport{Node: 1, Halts: []HaltReport{{Group: 1, ID: 2, Index: 3, Cause: HaltLostLog + 1}}, Replicas: []ReplicaReport{{Group: 1, ID: 3}}}
	if err := EncodeNodeReport(pool, 1, &in, &m); err != nil {
		t.Fatal(err)
	}
	var nr NodeReport
	if err := DecodeNodeReport(pool, &m, &nr); err != nil || !slices.Equal(nr.Halts, in.Halts) || nr.Halts[0].Cause.String() != "unknown" {
		t.Fatalf("decoded %+v, %v", nr.Halts, err)
	}
}

func TestASessionTableWhoseLiveIDsDoNotRiseBelowNextIsMalformed(t *testing.T) {
	pool := sim.NewPool(1<<16, 0)
	for _, live := range [][]uint64{{0}, {3, 3}, {4, 2}, {9}} {
		var m core.Msg
		st := chunkstore.SessionTable{Version: 1, Next: 9, Live: live}
		_ = EncodeSessions(pool, 1, 0, &st, &m)
		if err := DecodeSessions(pool, &m, &st); err != ErrMalformed {
			t.Errorf("live %v decodes: %v", live, err)
		}
	}
	var m core.Msg
	st := chunkstore.SessionTable{Version: 1, Acked: 2, Next: 9}
	_ = EncodeSessions(pool, 1, 0, &st, &m)
	if err := DecodeSessions(pool, &m, &st); err != ErrMalformed {
		t.Errorf("a table acknowledged past its version decodes: %v", err)
	}
	for _, del := range [][]chunkstore.DeletingVolume{
		{{Pool: 1, Volume: 2, Since: 1, Round: 1}, {Pool: 1, Volume: 2, Since: 1, Round: 1}},
		{{Pool: 2, Volume: 1, Since: 1, Round: 1}, {Pool: 1, Volume: 2, Since: 1, Round: 1}},
		{{Pool: 1, Volume: 2, Round: 1}},
		{{Pool: 1, Volume: 2, Since: 2, Round: 1}},
		{{Pool: 1, Volume: 2, Since: 1, Round: 4}},
		{{Pool: 1, Volume: 2, Since: 1, Round: 1, Next: 10}},
	} {
		var m core.Msg
		st := chunkstore.SessionTable{Version: 3, Next: 9, Deleting: del}
		_ = EncodeSessions(pool, 1, 0, &st, &m)
		if err := DecodeSessions(pool, &m, &st); err != ErrMalformed {
			t.Errorf("volumes being deleted %+v decode: %v", del, err)
		}
	}
}

// Group 257's ID begins with the bytes 1, 1, which a chunkstore frame of version 1 and kind 1
// would also begin with, before the protocol byte.
func TestAGroupMessageIsNeverAChunkstoreFrame(t *testing.T) {
	pool := sim.NewPool(1<<16, 0)
	var msgs [3]core.Msg
	_ = EncodeTxn(pool, 257, 1, &Txn{Ops: []Op{Put(attr(1, 2, 1), b("v"))}}, &msgs[0])
	_ = EncodeNodeReport(pool, 257, &NodeReport{Node: 1}, &msgs[1])
	_ = EncodeSessions(pool, 257, 0, &chunkstore.SessionTable{Version: 1, Next: 1}, &msgs[2])
	for i := range msgs {
		frame, _ := chunkstore.Frame(pool, &msgs[i])
		if _, err := chunkstore.Peek(frame); err != chunkstore.ErrWireVersion || !msgs[i].Group() {
			t.Errorf("message %d of group 257 peeks as a chunkstore frame: %v, group %v", i, err, msgs[i].Group())
		}
	}
	var m core.Msg
	if err := chunkstore.Attach(pool, &m, chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1}), core.NoBuf); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := Peek(&m); ok || m.Group() {
		t.Error("a chunkstore frame peeks as a group message")
	}
}

// fuzzNodeWire fuzzes a node-wire decoder, which reads the fields it knows and ignores the bytes
// after them: a message it decodes encodes again as a prefix of its body, or as its body followed by
// the zeros of the fields an older sender's message ends before.
func fuzzNodeWire(f *testing.F, seed func(pool core.BufPool, m *core.Msg), decode func(pool core.BufPool, m *core.Msg) (core.Msg, bool)) {
	fuzzRecoded(f, seed, decode, false)
}

// fuzzExactWire fuzzes a decoder that refuses bytes past its fields: a message it decodes encodes
// again as the same bytes.
func fuzzExactWire(f *testing.F, seed func(pool core.BufPool, m *core.Msg), decode func(pool core.BufPool, m *core.Msg) (core.Msg, bool)) {
	fuzzRecoded(f, seed, decode, true)
}

// appendedFields is, per node-wire kind, how many one-byte fields came after the first release: a
// message an older sender cut before them encodes again with that many zeros appended, and no
// more, as every first-release field stays required.
var appendedFields = map[byte]int{KindDisks: 4, KindNodeReport: 4, KindSessions: 1, KindLeader: 1}

func fuzzRecoded(f *testing.F, seed func(pool core.BufPool, m *core.Msg), decode func(pool core.BufPool, m *core.Msg) (core.Msg, bool), exact bool) {
	addWire(f, seed)
	f.Fuzz(func(t *testing.T, inline, body []byte) {
		pool := sim.NewPool(1<<20, 0)
		m, ok := wireMsg(pool, inline, body)
		if !ok {
			return
		}
		if again, ok := decode(pool, &m); ok {
			g, k, tok, _ := Peek(&m)
			g2, k2, tok2, _ := Peek(&again)
			out, errOut := msgBody(pool, k, &again)
			in, errIn := msgBody(pool, k, &m)
			same := bytes.Equal(wireBytes(pool, &again), wireBytes(pool, &m))
			if !exact {
				same = errOut == nil && errIn == nil && g == g2 && k == k2 && tok == tok2 && (bytes.HasPrefix(in, out) || bytes.HasPrefix(out, in) && len(out)-len(in) <= appendedFields[k] && !slices.ContainsFunc(out[len(in):], func(b byte) bool { return b != 0 }))
			}
			if !same {
				t.Fatalf("decoded and encoded again:\n%x\nwas\n%x", wireBytes(pool, &again), wireBytes(pool, &m))
			}
			if again.Buf != core.NoBuf {
				pool.Free(again.Buf)
			}
		}
		if m.Buf != core.NoBuf {
			pool.Free(m.Buf)
		}
	})
}

// addWire adds the message seed encodes to f's corpus.
func addWire(f *testing.F, seed func(pool core.BufPool, m *core.Msg)) {
	pool := sim.NewPool(1<<20, 0)
	var m core.Msg
	seed(pool, &m)
	all := wireBytes(pool, &m)
	f.Add(all[:m.Len], all[m.Len:])
}

func FuzzDecodeNodeReport(f *testing.F) {
	fuzzNodeWire(f, nodeWire["NodeReport"].seed, nodeWire["NodeReport"].recode)
}

func FuzzDecodeSessions(f *testing.F) {
	fuzzNodeWire(f, nodeWire["Sessions"].seed, nodeWire["Sessions"].recode)
}

func TestPlacementAndLeaderMessagesCrossTheWireWhole(t *testing.T) {
	r, _ := poolRun(t)
	tbl := r.ctl.Table()
	pool := sim.NewPool(1<<20, 0)
	var m core.Msg
	if err := EncodeTable(pool, 1, tbl, &m); err != nil {
		t.Fatal(err)
	}
	got, err := DecodeTable(pool, &m)
	if err != nil || !bytes.Equal(chunkstore.AppendTable(nil, &got), chunkstore.AppendTable(nil, tbl)) || len(tbl.Pools) == 0 {
		t.Fatalf("decoded %v: %+v, sent %+v", err, got, tbl)
	}
	free(&core.Context{Pool: pool}, &m)
	d := chunkstore.MakeDelta(&chunkstore.Table{}, tbl)
	if err := EncodeDelta(pool, 1, &d, &m); err != nil {
		t.Fatal(err)
	}
	gd, err := DecodeDelta(pool, &m)
	if err != nil || !bytes.Equal(chunkstore.AppendDelta(nil, &gd), chunkstore.AppendDelta(nil, &d)) {
		t.Fatalf("decoded %v: %+v, sent %+v", err, gd, d)
	}
	free(&core.Context{Pool: pool}, &m)
	for _, known := range []bool{false, true} {
		at := netip.MustParseAddrPort("10.0.0.4:7000")
		if err := EncodeLeader(pool, 1, core.NodeID{Node: 1 << 31, Loop: 7}, known, at, &m); err != nil {
			t.Fatal(err)
		}
		l, k, a, err := DecodeLeader(pool, &m)
		if err != nil || k != known || known && (l != core.NodeID{Node: 1 << 31, Loop: 7} || a != at) {
			t.Fatalf("decoded %v: %v %v %v", err, l, k, a)
		}
	}
	if pool.Live() != 0 {
		t.Fatalf("%d buffers left", pool.Live())
	}
}

// seedTable is a table with a pool of two PGs, one with a past interval, so a fuzzer's seed reaches
// the body decoder.
func seedTable() chunkstore.Table {
	ms := []chunkstore.Member{{Disk: 11}, {Disk: 12, Leaving: true}}
	return chunkstore.Table{Epoch: 300, Pools: []chunkstore.PoolTable{{ID: 7, Replicas: 3, MinLive: 2, PGs: []chunkstore.PGEntry{
		{Members: ms, Interval: 9, Activated: 2, Past: []chunkstore.PastInterval{{Interval: 5, MinLive: 1, Members: ms[:1]}}},
		{Members: ms[:1], Interval: 4, Activated: 3, Pinned: true, Recovered: true},
	}}}}
}

func FuzzDecodeTableMsg(f *testing.F) {
	fuzzExactWire(f, nodeWire["TableMsg"].seed, nodeWire["TableMsg"].recode)
}

func FuzzDecodeDeltaMsg(f *testing.F) {
	fuzzExactWire(f, nodeWire["DeltaMsg"].seed, nodeWire["DeltaMsg"].recode)
}

type leaderMsg struct {
	at    core.NodeID
	known bool
	addr  netip.AddrPort
}

func FuzzDecodeLeader(f *testing.F) {
	fuzzNodeWire(f, nodeWire["Leader"].seed, nodeWire["Leader"].recode)
}

func TestSessionStartAndDiskMessagesCrossTheWireWhole(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	var m core.Msg
	if err := EncodeSessionStart(pool, 1, 77, &m); err != nil {
		t.Fatal(err)
	}
	if g, k, tok, _ := Peek(&m); g != 1 || k != KindSessionStart || tok != 77 {
		t.Fatalf("start framed as group %d kind %#x token %d", g, k, tok)
	}
	if err := EncodeStarted(pool, 1, 77, 1<<40, &m); err != nil {
		t.Fatal(err)
	}
	if id, err := DecodeStarted(pool, &m); err != nil || id != 1<<40 {
		t.Fatalf("started decoded %v: %d", err, id)
	}
	var ds []DiskAddr
	for i := range 300 {
		ds = append(ds, DiskAddr{Disk: uint32(i)*7 + 1, Log: uint64(i) << 40, At: core.NodeID{Node: uint32(i), Loop: 1 << 31},
			Blocks: uint64(i) << 30, Reserve: uint64(i), Live: uint64(i%2) * uint64(i), Filled: i%2 == 1})
	}
	gs := []PoolGrant{{Pool: 0, Grant: 5, Unheard: 5}, {Pool: 7, Grant: 6}, {Pool: 1 << 31, Grant: 1 << 62, WriteLimit: 100, Available: 1 << 60, Unheard: 1 << 61}, {Pool: 1<<31 + 1}}
	plans := []Group{{ID: 1, LastID: 3, Boot: 3, Voters: []Replica{{ID: 1, Node: 1}, {ID: 2, Node: 2}, {ID: 3, Node: 3}}},
		{ID: 9, Start: []byte("k"), LastID: 5, Boot: 1, Voters: []Replica{{ID: 4, Node: 7, Disk: 1 << 31}, {ID: 5, Node: 8, Disk: 2}}}}
	for _, sent := range []Membership{{}, {Disks: ds[:1]}, {Disks: ds, Epoch: 1 << 50, Grants: gs, MapV: 1 << 40, Plans: plans, Acked: 1 << 45, Format: 1 << 31, Maint: []uint32{2, 1 << 31},
		Addrs: []NodeAddr{{2, netip.MustParseAddrPort("10.0.0.2:7100")}, {3, netip.AddrPort{}}}, Voters: []NodeAddr{{1 << 31, netip.MustParseAddrPort("[fe80::1%eth0]:7000")}}}} {
		if err := EncodeDisks(pool, 1, &sent, &m); err != nil {
			t.Fatal(err)
		}
		got := Membership{Disks: []DiskAddr{{Disk: 9}}, Grants: []PoolGrant{{Pool: 9}}, Plans: []Group{{ID: 9}}}
		err := DecodeDisks(pool, &m, &got)
		if err != nil || !slices.Equal(got.Disks, sent.Disks) || !slices.Equal(got.Grants, sent.Grants) || got.MapV != sent.MapV || got.Acked != sent.Acked || !slices.Equal(got.Maint, sent.Maint) || !slices.Equal(got.Addrs, sent.Addrs) || !slices.Equal(got.Voters, sent.Voters) ||
			!slices.EqualFunc(got.Plans, sent.Plans, func(a, b Group) bool { return bytes.Equal(appendGroup(nil, &a), appendGroup(nil, &b)) && a.ID == b.ID }) {
			t.Fatalf("decoded %v: %d disks, %d pools and %d plans, sent %d, %d and %d", err, len(got.Disks), len(got.Grants), len(got.Plans), len(sent.Disks), len(sent.Grants), len(sent.Plans))
		}
		free(&core.Context{Pool: pool}, &m)
	}
	golden := Membership{Disks: []DiskAddr{{Disk: 1, Log: 2, At: core.NodeID{Node: 3, Loop: 4}, Blocks: 300, Reserve: 6, Live: 7, Filled: true}, {Disk: 2, Log: 8}},
		Epoch: 5, Grants: []PoolGrant{{Pool: 1, Grant: 9, WriteLimit: 80, Available: 11, Unheard: 4}}, Acked: 3, Format: 5, Maint: []uint32{2, 5}}
	if err := EncodeDisks(pool, 1, &golden, &m); err != nil {
		t.Fatal(err)
	}
	if b, _ := msgBody(pool, KindDisks, &m); hex.EncodeToString(b) != "0201020304ac0206080208000000000005010109500b0000030502020501040000" {
		t.Errorf("membership body %x", b)
	}
	free(&core.Context{Pool: pool}, &m)
	for _, bad := range []Membership{{Disks: []DiskAddr{{Disk: 0}}}, {Disks: []DiskAddr{{Disk: 3}, {Disk: 3}}}, {Disks: []DiskAddr{{Disk: 4}, {Disk: 2}}},
		{Grants: []PoolGrant{{Pool: 2}, {Pool: 2}}}, {Grants: []PoolGrant{{Pool: 3}, {Pool: 1}}}, {Grants: []PoolGrant{{Pool: 1, WriteLimit: 101}}},
		{Plans: []Group{{ID: 2, LastID: 1, Boot: 2}}}, {Plans: []Group{{ID: 2, LastID: 1, Voters: []Replica{{ID: 2}}}}}, {Maint: []uint32{5, 5}}, {Maint: []uint32{5, 2}},
		{Addrs: []NodeAddr{{Node: 3}, {Node: 3}}}, {Voters: []NodeAddr{{Node: 3}, {Node: 2}}}} {
		_ = EncodeDisks(pool, 1, &bad, &m)
		if err := DecodeDisks(pool, &m, &Membership{}); err != ErrMalformed {
			t.Errorf("membership %+v decode: %v", bad, err)
		}
	}
	if pool.Live() != 0 {
		t.Fatalf("%d buffers left", pool.Live())
	}
}

func FuzzDecodeStarted(f *testing.F) {
	fuzzNodeWire(f, nodeWire["Started"].seed, nodeWire["Started"].recode)
}

func FuzzDecodeDisks(f *testing.F) {
	fuzzNodeWire(f, nodeWire["Disks"].seed, nodeWire["Disks"].recode)
}

func TestAsksCrossTheWireWhole(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	var m core.Msg
	var fs []chunkstore.PGFields
	for i := range 200 {
		fs = append(fs, chunkstore.PGFields{Epoch: uint64(i) << 40, PG: core.PGID{Pool: core.PoolID(i), Index: 1 << 31}, Interval: uint32(i) + 1})
	}
	for _, sent := range [][]chunkstore.PGFields{nil, fs[:1], fs} {
		if err := EncodeAsks(pool, 1, sent, &m); err != nil {
			t.Fatal(err)
		}
		got, err := DecodeAsks(pool, &m, fs[:1:1])
		if err != nil || !slices.Equal(got, sent) && len(sent) > 0 || len(got) != len(sent) {
			t.Fatalf("decoded %v: %d asks, sent %d", err, len(got), len(sent))
		}
		free(&core.Context{Pool: pool}, &m)
	}
	if err := encodeBody(pool, 1, KindAsks, 0, []byte{1, 0, 0x80, 0x80, 0x80, 0x80, 0x10, 0, 1}, &m); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeAsks(pool, &m, nil); err != ErrMalformed {
		t.Fatalf("a pool over 32 bits decodes: %v", err)
	}
	if pool.Live() != 0 {
		t.Fatalf("%d buffers left", pool.Live())
	}
}

func FuzzDecodeAsks(f *testing.F) {
	fuzzNodeWire(f, nodeWire["Asks"].seed, nodeWire["Asks"].recode)
}

func TestDeletesCrossTheWireWhole(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	var m core.Msg
	var rs []ReplicaRef
	for i := range 200 {
		rs = append(rs, ReplicaRef{Group: uint64(i) << 50, ID: uint64(i) + 1})
	}
	for _, sent := range [][]ReplicaRef{nil, rs[:1], rs} {
		if err := EncodeDelete(pool, 1, sent, &m); err != nil {
			t.Fatal(err)
		}
		got, err := DecodeDelete(pool, &m, rs[:1:1])
		if err != nil || len(got) != len(sent) || len(sent) > 0 && !slices.Equal(got, sent) {
			t.Fatalf("decoded %v: %v, sent %v", err, got, sent)
		}
		free(&core.Context{Pool: pool}, &m)
	}
	if err := encodeBody(pool, 1, KindDelete, 0, []byte{2, 1, 1}, &m); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeDelete(pool, &m, nil); err != ErrMalformed {
		t.Fatalf("a delete one replica short decodes: %v", err)
	}
	free(&core.Context{Pool: pool}, &m)
	if pool.Live() != 0 {
		t.Fatalf("%d buffers left", pool.Live())
	}
}

func FuzzDecodeDelete(f *testing.F) {
	fuzzNodeWire(f, nodeWire["Delete"].seed, nodeWire["Delete"].recode)
}

// Every message kind the package declares, a constant named Kind*, has a byte of its own: two
// kinds on one byte would have a host take one message for the other.
func TestEveryMessageKindIsDistinct(t *testing.T) {
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[uint64]string{}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok || g.Tok != token.CONST {
				continue
			}
			for _, sp := range g.Specs {
				v := sp.(*ast.ValueSpec)
				for i, name := range v.Names {
					if !strings.HasPrefix(name.Name, "Kind") || i >= len(v.Values) {
						continue
					}
					lit, ok := v.Values[i].(*ast.BasicLit)
					if !ok {
						t.Fatalf("%s is not a literal", name.Name)
					}
					b, err := strconv.ParseUint(lit.Value, 0, 8)
					if err != nil {
						t.Fatal(err)
					}
					if was, ok := seen[b]; ok {
						t.Fatalf("%s and %s are both %#x", was, name.Name, b)
					}
					seen[b] = name.Name
				}
			}
		}
	}
	if len(seen) < 16 {
		t.Fatalf("found %d kinds: %v", len(seen), seen)
	}
}

func FuzzDecodeSessionBeat(f *testing.F) {
	fuzzNodeWire(f, nodeWire["SessionBeat"].seed, nodeWire["SessionBeat"].recode)
}

func FuzzDecodeRenewed(f *testing.F) {
	fuzzNodeWire(f, nodeWire["Renewed"].seed, nodeWire["Renewed"].recode)
}

func FuzzDecodeEvict(f *testing.F) {
	fuzzNodeWire(f, nodeWire["Evict"].seed, nodeWire["Evict"].recode)
}
