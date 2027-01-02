package meta

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/testenv"
)

// nodeWireCodec is a node-wire kind's sample message and its decode, then encode again, false for
// a message that does not decode.
type nodeWireCodec struct {
	seed   func(pool core.BufPool, m *core.Msg)
	recode func(pool core.BufPool, m *core.Msg) (core.Msg, bool)
}

// recodeCodec is the codec of a message with no token whose sample is seed.
func recodeCodec[T any](seed T, enc func(core.BufPool, uint64, *T, *core.Msg) error, dec func(core.BufPool, *core.Msg) (T, error)) nodeWireCodec {
	return nodeWireCodec{func(pool core.BufPool, m *core.Msg) { _ = enc(pool, 1, &seed, m) }, func(pool core.BufPool, m *core.Msg) (core.Msg, bool) {
		var again core.Msg
		g, _, _, _ := Peek(m)
		v, err := dec(pool, m)
		if err != nil {
			return again, false
		}
		if err := enc(pool, g, &v, &again); err != nil {
			panic(err)
		}
		return again, true
	}}
}

func seedDelta() chunkstore.Delta {
	t := seedTable()
	return chunkstore.MakeDelta(&chunkstore.Table{Epoch: 200}, &t)
}

func encodeHolds(pool core.BufPool, g, round uint64, m *core.Msg) error {
	return encodeBody(pool, g, KindHolds, 0, binary.AppendUvarint(nil, round), m)
}

// canonicalKinds are bodies a node compares by CRC, so their decoders refuse bytes past their fields.
var canonicalKinds = map[string]bool{"TableMsg": true, "DeltaMsg": true}

// nodeWire holds every node-wire kind with a body, named as its fuzz test; a session or table
// fetch, a session start and a deletion notice have none, and their hosts never read one.
// testdata/nodewire_golden.txt freezes the first release's bodies of their samples.
var nodeWire = map[string]nodeWireCodec{
	"NodeReport": nodeWireCodec{func(pool core.BufPool, m *core.Msg) {
		nr := NodeReport{Node: 300, Release: 4, Meta: true, Epoch: 1000, Sessions: 4000,
			Opened: []OpenedDisk{{Device: 0xdead01, Log: 1<<40 + 5, Blocks: 1<<30 + 7, Reserve: 129, Class: "ssd", Loop: 131}},
			Failed: []uint64{0xbeef02}, Halts: []HaltReport{{Group: 5000, ID: 6000, Index: 7000, Cause: HaltCompare, Age: 8000}},
			Replicas: []ReplicaReport{{Group: 9000, ID: 10000, ConfIndex: 11000, Joint: true, Removed: true, Voters: []uint64{12000, 13000}}},
			Unacked:  []chunkstore.DeletingVolume{{Pool: 140, Volume: 15000}}, Deleting: []chunkstore.DeletingVolume{{Pool: 160, Volume: 17000}, {Pool: 180, Volume: 19000}},
			Swept: []SweptVolume{{Disk: 200, Pool: 210, Volume: 22000, Round: 23000}}, Fenced: []uint32{2400}, Deleted: []uint32{2500}, Unread: true, Formatting: 260, Pending: []PendingDrive{{Device: 0xfeed03, Held: "/dev/b, held"}, {Device: 270}}, Addr: netip.MustParseAddrPort("10.0.0.7:7100")}
		_ = EncodeNodeReport(pool, 1, &nr, m)
	}, func(pool core.BufPool, m *core.Msg) (core.Msg, bool) {
		var nr NodeReport
		var again core.Msg
		g, _, _, _ := Peek(m)
		if DecodeNodeReport(pool, m, &nr) != nil {
			return again, false
		}
		if err := EncodeNodeReport(pool, g, &nr, &again); err != nil {
			panic(err)
		}
		return again, true
	}},
	"Sessions": nodeWireCodec{func(pool core.BufPool, m *core.Msg) {
		_ = EncodeSessions(pool, 1, 1<<36+4, &chunkstore.SessionTable{Version: 300, Acked: 290, Next: 9000, Live: []uint64{3000, 5000}, Nodes: []uint32{140, 150}, Incs: []uint64{1 << 40, 1 << 41},
			Deleting: []chunkstore.DeletingVolume{{Pool: 160, Volume: 170, Since: 200, Round: 250, Next: 8000, Acked: true, Swept: true}, {Pool: 180, Volume: 190, Since: 210, Round: 260, Next: 8500}}, Purgers: 700}, m)
	}, func(pool core.BufPool, m *core.Msg) (core.Msg, bool) {
		var st chunkstore.SessionTable
		var again core.Msg
		g, _, tok, _ := Peek(m)
		if DecodeSessions(pool, m, &st) != nil {
			return again, false
		}
		if err := EncodeSessions(pool, g, tok, &st, &again); err != nil {
			panic(err)
		}
		return again, true
	}},
	"TableMsg": recodeCodec(seedTable(), EncodeTable, DecodeTable),
	"DeltaMsg": recodeCodec(seedDelta(), EncodeDelta, DecodeDelta),
	"Leader": recodeCodec(leaderMsg{core.NodeID{Node: 1<<20 + 3, Loop: 133}, true, netip.MustParseAddrPort("[fd00::3]:7000")},
		func(pool core.BufPool, g uint64, l *leaderMsg, m *core.Msg) error {
			return EncodeLeader(pool, g, l.at, l.known, l.addr, m)
		},
		func(pool core.BufPool, m *core.Msg) (leaderMsg, error) {
			at, known, addr, err := DecodeLeader(pool, m)
			return leaderMsg{at, known, addr}, err
		}),
	"Started": nodeWireCodec{func(pool core.BufPool, m *core.Msg) { _ = EncodeStarted(pool, 1, 1<<36+4, 1<<33+9, m) }, func(pool core.BufPool, m *core.Msg) (core.Msg, bool) {
		var again core.Msg
		g, _, tok, _ := Peek(m)
		id, err := DecodeStarted(pool, m)
		if err != nil {
			return again, false
		}
		if err := EncodeStarted(pool, g, tok, id, &again); err != nil {
			panic(err)
		}
		return again, true
	}},
	"Disks": recodeCodec(Membership{Disks: []DiskAddr{{Disk: 130, Log: 1<<40 + 1, At: core.NodeID{Node: 2000, Loop: 140}, Blocks: 1 << 30, Reserve: 150, Live: 160, Filled: true},
		{Disk: 170, Log: 1 << 41, At: core.NodeID{Node: 3000, Loop: 180}, Blocks: 1 << 31, Reserve: 190}},
		Epoch: 4000, Grants: []PoolGrant{{Pool: 210, Grant: 1 << 35, WriteLimit: 90, Available: 1 << 36, Unheard: 1 << 34}, {Pool: 220, Grant: 5000, WriteLimit: 80, Available: 6000}}, MapV: 7000,
		Plans: []Group{{ID: 8000, Start: []byte{0x42}, LastID: 9200, Boot: 9150, Voters: []Replica{{ID: 9100, Node: 2100, Disk: 135}}}}, Acked: 9900, Format: 3,
		Addrs: []NodeAddr{{2000, netip.MustParseAddrPort("10.0.0.7:7100")}, {3000, netip.AddrPort{}}}, Voters: []NodeAddr{{4000, netip.MustParseAddrPort("[fd00::3]:7000")}}},
		func(pool core.BufPool, g uint64, m *Membership, msg *core.Msg) error {
			return EncodeDisks(pool, g, m, msg)
		},
		func(pool core.BufPool, msg *core.Msg) (Membership, error) {
			var m Membership
			return m, DecodeDisks(pool, msg, &m)
		}),
	"Asks": recodeCodec([]chunkstore.PGFields{{Epoch: 300, PG: core.PGID{Pool: 140, Index: 150}, Interval: 160}, {Epoch: 310, PG: core.PGID{Pool: 170, Index: 180}, Interval: 190}},
		func(pool core.BufPool, g uint64, fs *[]chunkstore.PGFields, m *core.Msg) error {
			return EncodeAsks(pool, g, *fs, m)
		},
		func(pool core.BufPool, m *core.Msg) ([]chunkstore.PGFields, error) { return DecodeAsks(pool, m, nil) }),
	"Delete": recodeCodec([]ReplicaRef{{Group: 300, ID: 400}, {Group: 1 << 40, ID: 500}},
		func(pool core.BufPool, g uint64, rs *[]ReplicaRef, m *core.Msg) error {
			return EncodeDelete(pool, g, *rs, m)
		},
		func(pool core.BufPool, m *core.Msg) ([]ReplicaRef, error) { return DecodeDelete(pool, m, nil) }),
	"SessionBeat": nodeWireCodec{func(pool core.BufPool, m *core.Msg) {
		b := SessionBeat{Session: 300, Incarnation: 1 << 40, Request: 1<<32 | 5, Sent: 700, Answered: 1<<32 | 4, Arrived: 600, Issuer: Issuer{Term: 200, Start: 900}, Leaving: true,
			Pools: []PoolBeat{{Pool: 140, Ask: 150, Buffered: 160, Held: 170, Flushed: 180}}}
		_ = EncodeSessionBeat(pool, 1, &b, m)
	}, func(pool core.BufPool, m *core.Msg) (core.Msg, bool) {
		var b SessionBeat
		var again core.Msg
		g, _, _, _ := Peek(m)
		if DecodeSessionBeat(pool, m, &b) != nil {
			return again, false
		}
		if err := EncodeSessionBeat(pool, g, &b, &again); err != nil {
			panic(err)
		}
		return again, true
	}},
	"Renewed": nodeWireCodec{func(pool core.BufPool, m *core.Msg) {
		a := SessionAnswer{Request: 1<<32 | 5, Incarnation: 1 << 40, Raw: 800, Status: SessionRenewed, Issuer: Issuer{Term: 200, Start: 900}, Grants: []PoolGrant{{Pool: 140, Grant: 1 << 35}}}
		_ = EncodeRenewed(pool, 1, 1<<34, &a, m)
	}, func(pool core.BufPool, m *core.Msg) (core.Msg, bool) {
		var a SessionAnswer
		var again core.Msg
		g, _, _, _ := Peek(m)
		run, err := DecodeRenewed(pool, m, &a)
		if err != nil {
			return again, false
		}
		if err := EncodeRenewed(pool, g, run, &a, &again); err != nil {
			panic(err)
		}
		return again, true
	}},
	"Evict": recodeCodec([]uint64{300, 1 << 40},
		func(pool core.BufPool, g uint64, ids *[]uint64, m *core.Msg) error {
			return EncodeEvict(pool, g, *ids, m)
		},
		func(pool core.BufPool, m *core.Msg) ([]uint64, error) { return DecodeEvict(pool, m, nil) }),
	"VoterAsk": nodeWireCodec{func(pool core.BufPool, m *core.Msg) {
		_ = encodeVoterAsk(pool, 1, 1<<33+77, 300, m)
	}, func(pool core.BufPool, m *core.Msg) (core.Msg, bool) {
		var again core.Msg
		g, _, _, _ := Peek(m)
		log, round, err := decodeVoterAsk(pool, m)
		if err != nil {
			return again, false
		}
		if err := encodeVoterAsk(pool, g, log, round, &again); err != nil {
			panic(err)
		}
		return again, true
	}},
	"VoterAnswer": nodeWireCodec{func(pool core.BufPool, m *core.Msg) {
		_ = encodeVoterAnswer(pool, 1, &voterAnswer{logged: true, heard: []uint32{200, 300}, index: 1 << 40, members: []uint32{400, 500, 600}, round: 700,
			voterSets: voterSets{fenced: []uint32{800}, deleted: []uint32{900, 1000}}}, m)
	}, func(pool core.BufPool, m *core.Msg) (core.Msg, bool) {
		var again core.Msg
		var a voterAnswer
		g, _, _, _ := Peek(m)
		if decodeVoterAnswer(pool, m, &a) != nil {
			return again, false
		}
		if err := encodeVoterAnswer(pool, g, &a, &again); err != nil {
			panic(err)
		}
		return again, true
	}},
	"Holds": nodeWireCodec{func(pool core.BufPool, m *core.Msg) {
		_ = encodeHolds(pool, 1, 300, m)
	}, func(pool core.BufPool, m *core.Msg) (core.Msg, bool) {
		var again core.Msg
		g, _, _, _ := Peek(m)
		round, err := decodeHolds(pool, m)
		if err != nil {
			return again, false
		}
		if err := encodeHolds(pool, g, round, &again); err != nil {
			panic(err)
		}
		return again, true
	}},
}

// newerField is what a later release might append: a number, then a list of one item.
var newerField = []byte{0x80, 0x01, 1, 7}

// TestNodeWireIgnoresAFieldALaterReleaseAppends: each kind with a later release's field appended
// decodes to what it holds without it, as a node of this release reads a newer leader's answer;
// a placement table or delta, which nodes compare by CRC, refuses it.
func TestNodeWireIgnoresAFieldALaterReleaseAppends(t *testing.T) {
	for name, c := range nodeWire {
		pool := sim.NewPool(1<<20, 0)
		body, m := seedBody(t, pool, c)
		var newer core.Msg
		if err := encodeBody(pool, m.group, m.kind, m.token, append(bytes.Clone(body), newerField...), &newer); err != nil {
			t.Fatal(err)
		}
		again, ok := c.recode(pool, &newer)
		if canonicalKinds[name] {
			if ok {
				t.Errorf("%s: decodes with bytes past its fields", name)
			}
			continue
		}
		if got, _ := msgBody(pool, m.kind, &again); !ok || !bytes.Equal(got, body) {
			t.Errorf("%s: with a newer field decodes %v to\n%x\nwant\n%x", name, ok, got, body)
		}
	}
}

// TestNodeWireReadsTheFirstReleasesMessages: each kind's first-release body, frozen in
// testdata/nodewire_golden.txt, decodes to the fields it holds, and this release's encoding of the
// same sample starts with it, so a field is only ever appended, never changed in place.
func TestNodeWireReadsTheFirstReleasesMessages(t *testing.T) {
	bodies := map[string][]byte{}
	for name, c := range nodeWire {
		bodies[name], _ = seedBody(t, sim.NewPool(1<<20, 0), c)
	}
	golden := testenv.Frozen(t, "testdata/nodewire_golden.txt", bodies)
	for name, c := range nodeWire {
		pool := sim.NewPool(1<<20, 0)
		body, m := seedBody(t, pool, c)
		old, ok := golden[name]
		if !ok {
			t.Errorf("%s: missing from testdata/nodewire_golden.txt (-frozen.update adds it)", name)
			continue
		}
		if !bytes.HasPrefix(body, old) {
			t.Errorf("%s: encodes\n%x\nwhich does not start with the first release's\n%x", name, body, old)
		}
		var msg core.Msg
		if err := encodeBody(pool, m.group, m.kind, m.token, old, &msg); err != nil {
			t.Fatal(err)
		}
		again, ok := c.recode(pool, &msg)
		if got, _ := msgBody(pool, m.kind, &again); !ok || !bytes.HasPrefix(got, old) {
			t.Errorf("%s: the first release's body decodes %v and encodes again as\n%x\nnot starting with\n%x", name, ok, got, old)
		}
	}
	if len(golden) != len(nodeWire) {
		t.Errorf("testdata/nodewire_golden.txt has %d kinds, nodeWire %d", len(golden), len(nodeWire))
	}
}

// TestANodeReportCutBeforeItsVolumeListsIsRefused: every field of the first release's report is
// required (testdata/nodewire_golden.txt), so a report cut before its volume lists is refused rather
// than read as a node holding no unacknowledged volume, which acknowledges every deletion round.
func TestANodeReportCutBeforeItsVolumeListsIsRefused(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	full := NodeReport{Node: 2, Release: 1, Sessions: 3, Halts: []HaltReport{{Group: 1, ID: 2, Index: 4, Cause: HaltCompare, Age: 5}},
		Unacked: []chunkstore.DeletingVolume{{Pool: 1, Volume: 4}}}
	bare := full
	bare.Unacked = nil
	cut := appendNodeReport(nil, &full)[:len(appendNodeReport(nil, &bare))-6]
	var m core.Msg
	if err := encodeBody(pool, 1, KindNodeReport, 0, cut, &m); err != nil {
		t.Fatal(err)
	}
	var nr NodeReport
	if err := DecodeNodeReport(pool, &m, &nr); err == nil {
		t.Errorf("a report cut before its volume lists decodes, unacked %v (sent %v)", nr.Unacked, full.Unacked)
	}
}

// A heartbeat that ends before its goodbye flag, as builds before the goodbye send it, decodes whole
// and is not leaving: the leader of an upgraded control plane renews daemons not upgraded yet.
func TestAHeartbeatOfABuildBeforeTheGoodbyeIsNotLeaving(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	body, m := seedBody(t, pool, nodeWire["SessionBeat"])
	var msg core.Msg
	if err := encodeBody(pool, m.group, m.kind, m.token, body[:len(body)-1], &msg); err != nil {
		t.Fatal(err)
	}
	var b SessionBeat
	if err := DecodeSessionBeat(pool, &msg, &b); err != nil || b.Leaving || b.Session != 300 || len(b.Pools) != 1 || b.Pools[0].Flushed != 180 {
		t.Fatalf("decodes to %+v, %v", b, err)
	}
}

// A membership answer as releases before the unheard part of the grants send it decodes whole, its
// grants all known, so a primary refuses for space as those do; and one that gives the part of a pool
// it does not list, or ends the list with a pool that has none, is no message of ours.
func TestAMembershipOfAReleaseBeforeTheUnheardGrantsHasNone(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	sent := Membership{Grants: []PoolGrant{{Pool: 1, Grant: 9, WriteLimit: 80, Available: 11, Unheard: 4}}, Maint: []uint32{2}}
	var m core.Msg
	if err := EncodeDisks(pool, 1, &sent, &m); err != nil {
		t.Fatal(err)
	}
	b, err := msgBody(pool, KindDisks, &m)
	if err != nil {
		t.Fatal(err)
	}
	old := bytes.Clone(b[:len(b)-4])
	for _, c := range []struct {
		name string
		tail []byte
		ok   bool
	}{{"an older release's", nil, true}, {"two pools' parts for one", []byte{2, 4, 4}, false}, {"a last part of 0", []byte{1, 0}, false}, {"a part cut short", []byte{1}, false}} {
		var msg core.Msg
		if err := encodeBody(pool, 1, KindDisks, 0, append(bytes.Clone(old), c.tail...), &msg); err != nil {
			t.Fatal(err)
		}
		var got Membership
		err := DecodeDisks(pool, &msg, &got)
		if (err == nil) != c.ok || c.ok && (len(got.Grants) != 1 || got.Grants[0] != PoolGrant{Pool: 1, Grant: 9, WriteLimit: 80, Available: 11}) {
			t.Errorf("%s: decodes to %+v, %v", c.name, got.Grants, err)
		}
	}
}

type msgHeader struct {
	group, token uint64
	kind         byte
}

// seedBody is the body of c's sample and its header.
func seedBody(t *testing.T, pool core.BufPool, c nodeWireCodec) ([]byte, msgHeader) {
	t.Helper()
	var m core.Msg
	c.seed(pool, &m)
	g, k, tok, ok := Peek(&m)
	body, err := msgBody(pool, k, &m)
	if !ok || err != nil {
		t.Fatalf("sample does not frame: %v", err)
	}
	return bytes.Clone(body), msgHeader{g, tok, k}
}
