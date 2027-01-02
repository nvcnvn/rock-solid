package meta

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/testenv"
)

// tokenCodec is the codec of a message whose sample seed goes under token 4.
func tokenCodec[T any](seed T, enc func(pool core.BufPool, group, token uint64, v *T, m *core.Msg) error, dec func(core.BufPool, *core.Msg, *T) error) nodeWireCodec {
	return nodeWireCodec{func(pool core.BufPool, m *core.Msg) {
		if err := enc(pool, 1, 4, &seed, m); err != nil {
			panic(err)
		}
	}, func(pool core.BufPool, m *core.Msg) (core.Msg, bool) {
		var again core.Msg
		var v T
		if dec(pool, m, &v) != nil {
			return again, false
		}
		g, _, token, _ := Peek(m)
		if err := enc(pool, g, token, &v, &again); err != nil {
			panic(err)
		}
		return again, true
	}}
}

func adminCodec(a Admin) nodeWireCodec {
	a.Audit = AuditInfo{At: 1700, Command: "c", Args: "a b", Operator: "op"}
	return tokenCodec(a, EncodeAdmin, func(pool core.BufPool, m *core.Msg, a *Admin) (err error) { *a, err = DecodeAdmin(pool, m); return })
}

func adminAnswerCodec(a AdminAnswer) nodeWireCodec {
	return tokenCodec(a, EncodeAdminAnswer, func(pool core.BufPool, m *core.Msg, a *AdminAnswer) (err error) {
		*a, err = DecodeAdminAnswer(pool, m)
		return
	})
}

func txnCodec(t Txn) nodeWireCodec   { return tokenCodec(t, EncodeTxn, DecodeTxn) }
func readCodec(r Read) nodeWireCodec { return tokenCodec(r, EncodeRead, DecodeRead) }
func answerCodec(a Answer) nodeWireCodec {
	return tokenCodec(a, func(pool core.BufPool, group, token uint64, a *Answer, m *core.Msg) error {
		a.Token = token
		return EncodeAnswer(pool, group, a, m)
	}, DecodeAnswer)
}

func readAnswerCodec(a ReadAnswer) nodeWireCodec {
	return tokenCodec(a, func(pool core.BufPool, group, token uint64, a *ReadAnswer, m *core.Msg) error {
		a.Token = token
		return EncodeReadAnswer(pool, group, a, m)
	}, DecodeReadAnswer)
}

func exportAnswerCodec(a ExportAnswer) nodeWireCodec {
	return tokenCodec(a, func(pool core.BufPool, group, token uint64, a *ExportAnswer, m *core.Msg) error {
		a.Token = token
		return EncodeExportAnswer(pool, group, a, m)
	}, DecodeExportAnswer)
}

// exactWire holds a sample of every message, and of every form of one, whose decoder refuses bytes past its fields, and
// of the admin answer, whose decoder ignores them;
// testdata/exactwire_golden.txt freezes each one's kind byte and body.
var exactWire = func() map[string]nodeWireCodec {
	k, end, v := []byte{SpaceFS, 1}, []byte{SpaceFS, 2}, []byte("val")
	notLeader := NotLeader{Group: 1, Leader: 5, Node: 6, Term: 7}
	replay := Key{Space: SpaceFS, Volume: 1, Inode: 2 << SeqBits, Tag: SlotReplay, Session: 3, Mount: 4, ID: 9}
	w := map[string]nodeWireCodec{
		"txn": txnCodec(ops(Put(k, v), Delete(k), DeleteRange(k, end), Check(k, v, false), Check(k, v, true), CheckAbsent(k, false), CheckAbsent(k, true),
			CheckEmpty(k, end, false), CheckEmpty(k, end, true), CheckField(k, 8, 300), Update(k, 8, Set, 300), Update(k, 16, Add, 1), Update(k, 24, Bump, 70_000))),
		"txn_mount":                txnCodec(Txn{Ops: []Op{Put(k, v)}, From: Sender{Mount: true, Session: 9, Inc: 12, Floor: 300}}),
		"txn_opens":                txnCodec(Txn{Ops: []Op{Put(k, v)}, From: Sender{Mount: true, Session: 9, Inc: 12, Floor: 300, Opens: Opens{Mount: 3, Volume: 1, Inode: 70_000}}}),
		"txn_replay":               txnCodec(Txn{Ops: []Op{Put(k, v)}, Replay: mustKey(&replay), Oldest: 8}),
		"answer":                   answerCodec(Answer{Result: Result{FailedCheck: -1, Updated: []uint64{300, 7}}}),
		"answer_check":             answerCodec(Answer{Result: Result{FailedCheck: 2, Actual: v}}),
		"answer_replayed":          answerCodec(Answer{Result: Result{FailedCheck: -1, Replayed: true}}),
		"answer_opened":            answerCodec(Answer{Result: Result{FailedCheck: -1, Updated: []uint64{7}, Opened: v}}),
		"answer_not_leader":        answerCodec(Answer{Err: notLeader}),
		"read":                     readCodec(Read{Start: k, End: end, Limit: 300}),
		"read_floor":               readCodec(Read{Start: k, End: end, Limit: 300, Floor: 300}),
		"read_to_the_end":          readCodec(Read{Start: k, Limit: 1}),
		"read_answer":              readAnswerCodec(ReadAnswer{KVs: []KV{{Key: k, Value: v}, {Key: end, Value: []byte{}}}, More: true}),
		"read_answer_not_leader":   readAnswerCodec(ReadAnswer{Err: notLeader}),
		"export":                   tokenCodec(ExportRead{View: 300, Start: k}, EncodeExportRead, DecodeExportRead),
		"export_answer":            exportAnswerCodec(ExportAnswer{Index: 300, KVs: []KV{{Key: k, Value: v}}, More: true}),
		"export_answer_gone":       exportAnswerCodec(ExportAnswer{Gone: true}),
		"export_answer_not_leader": exportAnswerCodec(ExportAnswer{Err: notLeader}),
		"reclaim": tokenCodec(uint64(9), func(pool core.BufPool, group, token uint64, term *uint64, m *core.Msg) error {
			return EncodeReclaim(pool, group, token, *term, m)
		}, func(pool core.BufPool, m *core.Msg, term *uint64) (err error) {
			_, _, *term, err = DecodeReclaim(pool, m)
			return
		}),
		"drain": tokenCodec(DrainAsk{Term: 9, ID: 4, Volume: 3, Inode: 11, Ctime: 6, Cuts: true}, EncodeDrain, func(pool core.BufPool, m *core.Msg, a *DrainAsk) (err error) {
			_, _, *a, err = DecodeDrain(pool, m)
			return
		}),
		"admin_lost":           adminCodec(Admin{Op: AdminLost, Disk: 300}),
		"admin_remove":         adminCodec(Admin{Op: AdminRemove, Disk: 300}),
		"admin_pool":           adminCodec(Admin{Op: AdminPool, Pool: 1, Spec: chunkstore.PoolSpec{Replicas: new(3), MinLive: new(2), Overcommit: new(true), WriteLimit: new(uint8(90)), DiskClass: "ssd", FailureDomain: "host"}}),
		"admin_pool_ec":        adminCodec(Admin{Op: AdminPool, Pool: 2, Spec: chunkstore.PoolSpec{Data: new(4), Parity: new(2), EncodeOnWrite: new(false), MaxPerDomain: new(1), PGCount: new(uint32(64)), FlickerLimit: new(uint8(5)), FlickerWindow: new(uint32(600)), Sealed: "ec", Locality: "zone"}}),
		"admin_failed":         adminCodec(Admin{Op: AdminFailed}),
		"admin_give_up":        adminCodec(Admin{Op: AdminGiveUp, Pool: 1, PG: 7, Interval: 300}),
		"admin_pg":             adminCodec(Admin{Op: AdminPG, Pool: 1, PG: 7}),
		"admin_drain":          adminCodec(Admin{Op: AdminDrain, Disk: 4}),
		"admin_undrain":        adminCodec(Admin{Op: AdminUndrain, Disk: 5}),
		"admin_undrain_dry":    adminCodec(Admin{Op: AdminUndrain, Disk: 5, DryRun: true}),
		"admin_edit":           adminCodec(Admin{Op: AdminEdit, Pool: 1, PG: 7, Pin: true, Disks: []uint32{3, 1, 200}}),
		"admin_membership":     adminCodec(Admin{Op: AdminMembership}),
		"admin_restore":        adminCodec(Admin{Op: AdminRestore}),
		"admin_restore_above":  adminCodec(Admin{Op: AdminRestore, Above: 300}),
		"admin_maintenance":    adminCodec(Admin{Op: AdminMaintenance, Node: 3, For: 60_000_000, Force: true}),
		"admin_refill":         adminCodec(Admin{Op: AdminRefill, Node: 3, End: true}),
		"admin_hold":           adminCodec(Admin{Op: AdminHold, Node: 3, For: 60_000_000, DryRun: true}),
		"admin_out":            adminCodec(Admin{Op: AdminOutOfService, Node: 3}),
		"admin_exported":       adminCodec(Admin{Op: AdminExported, Export: ExportRecord{At: 1700, Every: 86400, Verified: true}}),
		"admin_finalize":       adminCodec(Admin{Op: AdminFinalize, Level: 2}),
		"admin_replace":        adminCodec(Admin{Op: AdminReplaceVoter, Node: 3, Voter: Replica{ID: 5, Node: 5}, Addr: "10.0.0.5:7000"}),
		"admin_voter_addr":     adminCodec(Admin{Op: AdminVoterAddr, Node: 5, Addr: "10.0.0.15:7000"}),
		"admin_answer":         adminAnswerCodec(AdminAnswer{Refused: "no", Failed: []FailedDevice{{Node: 2, Device: 1 << 40}}}),
		"admin_answer_give_up": adminAnswerCodec(AdminAnswer{GiveUp: chunkstore.GiveUp{Interval: 9, All: true, Drop: true, Chunks: []core.ChunkID{{Volume: 1, Inode: 2, Index: 3}}}, Unfound: 70}),
		"admin_answer_hear":    adminAnswerCodec(AdminAnswer{GiveUp: chunkstore.GiveUp{Interval: 9, All: true, Hear: []uint32{4, 7}}}),
		"admin_answer_preview": adminAnswerCodec(AdminAnswer{Preview: &chunkstore.Delta{Epoch: 2, Pools: []chunkstore.DeltaPool{{ID: 1, Replicas: 2, MinLive: 1, PGCount: 2}}}}),
		"admin_answer_did":     adminAnswerCodec(AdminAnswer{Did: "disk 4: done"}),
	}
	for reg, name := range map[byte]string{RegOpen: "open", RegRelease: "release", RegReopen: "reopen", RegReclaimed: "reclaimed"} {
		w["read_"+name] = readCodec(Read{Start: k, Limit: 1, Reg: reg, Session: 9, Mount: 3, Inc: 12, Term: 11})
	}
	w["read_drained"] = readCodec(Read{Start: k, Limit: 1, Reg: RegDrained, Session: 9, Mount: 3, Inc: 12, Term: 11, Drain: 4, Mark: 300})
	w["read_draining"] = readCodec(Read{Start: k, Limit: 1, Reg: RegDraining, Session: 9, Mount: 3, Inc: 12, Term: 11, Drain: 4, Chunk: 5})
	return w
}()

// TestTheExactWiresRefuseATrailingByte: each of exactWire's samples decodes, and with a byte past its fields does not
// (Across releases in docs/design/wire-messages.md).
func TestTheExactWiresRefuseATrailingByte(t *testing.T) {
	for name, c := range exactWire {
		pool := sim.NewPool(1<<20, 0)
		body, h := seedBody(t, pool, c)
		if h.kind == KindAdminAnswer {
			continue
		}
		var m, longer core.Msg
		if err := encodeBody(pool, h.group, h.kind, h.token, body, &m); err != nil {
			t.Fatal(err)
		}
		if err := encodeBody(pool, h.group, h.kind, h.token, append(bytes.Clone(body), 0), &longer); err != nil {
			t.Fatal(err)
		}
		if _, ok := c.recode(pool, &m); !ok {
			t.Errorf("%s: its sample does not decode", name)
		}
		if _, ok := c.recode(pool, &longer); ok {
			t.Errorf("%s: decodes with a byte past its fields", name)
		}
	}
}

// TestTheAdminAnswerIgnoresAFieldALaterReleaseAppends: an answer of a later release's leader, a field after those this
// one knows, decodes to what it holds without it, as a command that took effect must not read as failed. One with no
// give-up, preview or Did has them empty before the new field.
func TestTheAdminAnswerIgnoresAFieldALaterReleaseAppends(t *testing.T) {
	for name, c := range exactWire {
		pool := sim.NewPool(1<<20, 0)
		body, h := seedBody(t, pool, c)
		if h.kind != KindAdminAnswer {
			continue
		}
		later := append(bytes.Clone(body), newerField...)
		if name == "admin_answer" {
			later = append(append(bytes.Clone(body), 0, 0, 0), newerField...)
		}
		var m core.Msg
		if err := encodeBody(pool, h.group, h.kind, h.token, later, &m); err != nil {
			t.Fatal(err)
		}
		again, ok := c.recode(pool, &m)
		if got, _ := msgBody(pool, h.kind, &again); !ok || !bytes.Equal(got, body) {
			t.Errorf("%s: with a later release's field decodes %v to\n%x\nwant\n%x", name, ok, got, body)
		}
	}
}

// TestTheExactWiresKeepTheFirstReleasesBodies: this release encodes each of exactWire's samples as the first one did
// (testdata/exactwire_golden.txt), and decodes the first one's body to the same message.
func TestTheExactWiresKeepTheFirstReleasesBodies(t *testing.T) {
	bodies := map[string][]byte{}
	for name, c := range exactWire {
		body, h := seedBody(t, sim.NewPool(1<<20, 0), c)
		bodies[name] = append([]byte{h.kind}, body...)
	}
	frozen := testenv.Frozen(t, "testdata/exactwire_golden.txt", bodies)
	for name, c := range exactWire {
		old, ok := frozen[name]
		if !ok || !bytes.Equal(bodies[name], old) {
			t.Errorf("%s: encodes\n%x\nthe first release's is\n%x", name, bodies[name], old)
			continue
		}
		pool := sim.NewPool(1<<20, 0)
		var m core.Msg
		if err := encodeBody(pool, 1, old[0], 4, old[1:], &m); err != nil {
			t.Fatal(err)
		}
		again, ok := c.recode(pool, &m)
		if got, _ := msgBody(pool, old[0], &again); !ok || !bytes.Equal(got, old[1:]) {
			t.Errorf("%s: the first release's body decodes %v and encodes again as\n%x\nwas\n%x", name, ok, got, old[1:])
		}
	}
	if len(frozen) != len(exactWire) {
		t.Errorf("testdata/exactwire_golden.txt has %d messages, exactWire %d", len(frozen), len(exactWire))
	}
}
