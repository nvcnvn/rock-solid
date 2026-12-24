package chunkstore

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lsm"
)

// deletingVolume1 is a session table at version v listing testPool's volume 1 as being deleted,
// its round starting at round.
func deletingVolume1(v, round uint64) SessionTable {
	return SessionTable{Version: v, Next: 10, Deleting: []DeletingVolume{{Pool: testPool, Volume: 1, Since: 1, Round: round, Next: 10}}}
}

// A store holding a table that lists volume 1 refuses its writes when it orders them, before any
// base read of its own, one queued behind a base read before the listing came and a member's
// replicated one included, and still orders its punches; another volume's writes go on.
func TestAListedVolumesWriteIsRefusedAndItsPunchOrdered(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		plant                  plants
		primary, member, punch bool
	}{
		{name: "fixed", primary: true, member: true, punch: true},
		{name: "neg-write-after-deleting", plant: plants{writeAfterDeleting: true}, punch: true},
		{name: "neg-stray-landed", plant: plants{strayLanded: true}, primary: true, punch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, testConfig())
			h.s.plant = tc.plant
			other := core.ChunkID{Volume: 2, Inode: 7, Index: 3}
			h.sync(h.write(chunkC, 0, []byte{1}, 0))
			first := h.write(chunkC, core.BlockSize, make([]byte, core.BlockSize), 0)
			queued := h.write(chunkC, 6, []byte{3}, 0)
			h.s.SetSessions(deletingVolume1(1, 1))
			h.settle()
			h.ok(first)
			mark := len(h.acts)
			later := h.write(chunkC, 0, []byte{5}, 0)
			h.settle()
			if n := h.actions(mark, core.ActDiskRead); (n == 0) != tc.primary {
				t.Errorf("a write of volume 1 after the listing read %d blocks", n)
			}
			member := h.memberWrite(core.ChunkID{Volume: 1, Inode: 8}, 0, 1, MakeVersion(5, 1), 4)
			punch := h.punch(chunkC, 0, core.ChunkSize, 0)
			others := h.write(other, 0, []byte{6}, 0)
			h.settle()
			h.ok(others)
			for _, w := range []struct {
				what    string
				id      uint64
				refused bool
			}{
				{"a write queued before the listing", queued, tc.primary},
				{"a write after it", later, tc.primary},
				{"a member's replicated write", member, tc.member},
			} {
				if err := h.reply(w.id).Err; errors.Is(err, ErrDeleted) != w.refused {
					t.Errorf("%s of volume 1 answered %v", w.what, err)
				}
			}
			if err := h.reply(punch).Err; err != nil {
				t.Errorf("a punch of volume 1 answered %v", err)
			}
		})
	}
}

// A store acknowledges a table's round of volume 1 only once a write of it ordered before is
// answered, and a new round only once a recovery copy taken before is durable; a table that starts
// no new round it acknowledges at once, and volume 3, listed beside volume 1 with nothing in flight,
// is not held back by volume 1's write.
func TestAListingIsAcknowledgedOnceTheWritesAndCopiesBeforeItAreAnswered(t *testing.T) {
	for _, tc := range []struct {
		name         string
		plant        plants
		write, copy_ bool
	}{
		{name: "fixed", write: true, copy_: true},
		{name: "neg-ack-before-answered", plant: plants{ackBeforeAnswered: true}},
		{name: "neg-copy-landed", plant: plants{copyLanded: true}, write: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, testConfig())
			h.s.plant = tc.plant
			h.s.SetSessions(SessionTable{Version: 1, Next: 10})
			if h.s.Acknowledges(testPool, 1) {
				t.Fatal("a store acknowledges a volume its table does not list")
			}
			w := h.write(chunkC, 0, []byte{1}, 0)
			both := deletingVolume1(2, 2)
			both.Deleting = append(both.Deleting, DeletingVolume{Pool: testPool, Volume: 3, Since: 2, Round: 2, Next: 10})
			h.s.SetSessions(both)
			if h.s.Acknowledges(testPool, 1) == tc.write {
				t.Error("with a write of volume 1 in flight the store acknowledges its listing")
			}
			if !h.s.Acknowledges(testPool, 3) {
				t.Error("a write of volume 1 in flight holds back volume 3's listing")
			}
			h.sync(w)
			if !h.s.Acknowledges(testPool, 1) {
				t.Fatal("with the write answered the store does not acknowledge the listing")
			}
			h.s.SetSessions(SessionTable{Version: 3, Next: 10, Deleting: deletingVolume1(2, 2).Deleting})
			if !h.s.Acknowledges(testPool, 1) {
				t.Fatal("a table that starts no new round is not acknowledged")
			}
			c := h.recoverWrite(Request{Pool: testPool, Chunk: core.ChunkID{Volume: 1, Inode: 9}, HasVer: true, Ver: MakeVersion(4, 1), Interval: 5, Buf: recoveryBuf(h, map[uint16]byte{0: 1})})
			h.s.SetSessions(deletingVolume1(4, 4))
			if h.s.Acknowledges(testPool, 1) == tc.copy_ {
				t.Error("with a recovery copy of volume 1 in flight the store acknowledges a new round")
			}
			h.sync(c)
			if !h.s.Acknowledges(testPool, 1) {
				t.Fatal("with the copy durable the store does not acknowledge the new round")
			}
		})
	}
}

// A disk sweeps volume 1 once the table it holds has the volume's round acknowledged and its own
// store acknowledges that round too, never while a write of the volume it took before is in flight,
// and not once the table marks the volume swept.
func TestASweepStartsOnceTheTableAndTheDisksOwnStoreAcknowledgeTheRound(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plant plants
		own   bool
		wrong string
	}{
		{name: "fixed", own: true, wrong: "a disk sweeps with a write of the volume it took before the round in flight"},
		{name: "neg-pass-before-own-ack", plant: plants{passBeforeOwnAck: true}, wrong: "the planted disk waits for its own store to acknowledge the round"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, testConfig())
			h.s.plant = tc.plant
			w := h.write(chunkC, 0, []byte{1}, 0)
			h.s.SetSessions(deletingVolume1(2, 2))
			if _, ok := h.s.Sweeps(testPool, 1); ok {
				t.Fatal("a disk sweeps a round the table does not have acknowledged")
			}
			acked := deletingVolume1(3, 2)
			acked.Deleting[0].Acked = true
			h.s.SetSessions(acked)
			if _, ok := h.s.Sweeps(testPool, 1); ok == tc.own {
				t.Error(tc.wrong)
			}
			h.sync(w)
			if round, ok := h.s.Sweeps(testPool, 1); !ok || round != 2 {
				t.Fatalf("with the write answered the disk sweeps %v, round %d", ok, round)
			}
			if _, ok := h.s.Sweeps(testPool, 3); ok {
				t.Error("a disk sweeps a volume the table does not list")
			}
			swept := deletingVolume1(4, 2)
			swept.Deleting[0].Acked, swept.Deleting[0].Swept = true, true
			h.s.SetSessions(swept)
			if _, ok := h.s.Sweeps(testPool, 1); ok {
				t.Error("a disk sweeps a volume the table marks swept")
			}
		})
	}
}

// Regression (#172, seed 23432 of TestNoChunkOfADeletedVolumeOutlivesItsSweep): a member persists its PG's decision of
// interval 1, logs a write of volume 1 in that interval, and restarts. The table listing the volume reaches the store while it replays, and replay hands
// the write back gated, to be mapped if the PG's next decision keeps it. The store acknowledges the listing neither while
// it replays nor while the write is gated, since a sweep it lets start would pass the chunk before the write lands; it
// does once the decision maps the write.
func TestAListingThatReachesAReplayIsAcknowledgedOnceItsGatedWritesSettle(t *testing.T) {
	h := newRecoveryHarness(t)
	ch := core.ChunkID{Volume: 1, Inode: 7, Index: 5}
	v := MakeVersion(1, 46)
	h.sync(h.persist(0, 1, 1, nil))
	h.sync(h.memberWrite(ch, 0, 1, v, 1))
	h.replaying = func() {
		h.s.SetSessions(deletingVolume1(2, 2))
		if h.s.Acknowledges(testPool, 1) {
			t.Error("the store acknowledges the listing while it replays")
		}
	}
	restart(h)
	h.replaying = nil
	if x, _ := h.s.Index().Chunk(testPool, ch); x.Version >= v {
		t.Fatalf("the restarted store maps %#x: the shape needs %#x gated", x.Version, v)
	}
	if h.s.Acknowledges(testPool, 1) {
		t.Error("the store acknowledges the listing with a write of the volume gated")
	}
	h.settleChunk(ch, v)
	if x, _ := h.s.Index().Chunk(testPool, ch); x.Version != v {
		t.Fatalf("the decision keeping %#x leaves the store at %#x", v, x.Version)
	}
	if !h.s.Acknowledges(testPool, 1) {
		t.Error("with the write mapped the store does not acknowledge the listing")
	}
}

// Review (#172, rebuild path): the listing reaches a serving store, which takes its round's ack point, and the store's
// index check then fails, so it drains and replays its log in place (indexBroken), keeping its table and ack points.
// Replay hands the volume's write back gated, numbered past the ack point: the store must not acknowledge the round
// while the write is gated.
func TestAListingBeforeARebuildIsAcknowledgedOnceItsGatedWritesSettle(t *testing.T) {
	for _, askFirst := range []bool{false, true} {
		h := newRecoveryHarness(t)
		ch := core.ChunkID{Volume: 1, Inode: 7, Index: 5}
		v := MakeVersion(1, 46)
		h.sync(h.persist(0, 1, 1, nil))
		h.sync(h.memberWrite(ch, 0, 1, v, 1))
		h.s.SetSessions(deletingVolume1(2, 2))
		if askFirst {
			h.s.Acknowledges(testPool, 1)
		}
		h.s.indexBroken(&h.ctx, lsm.ErrCheck, &h.out)
		h.s.pump(&h.ctx, &h.out)
		h.take()
		h.settle()
		if !h.s.Serving() {
			t.Fatalf("askFirst %v: the rebuilt store does not serve: %v", askFirst, h.s.Err())
		}
		if x, _ := h.s.Index().Chunk(testPool, ch); x.Version >= v {
			t.Fatalf("askFirst %v: the rebuilt store maps %#x: the shape needs %#x gated", askFirst, x.Version, v)
		}
		if h.s.Acknowledges(testPool, 1) {
			t.Errorf("askFirst %v: the rebuilt store acknowledges the listing with a write of the volume gated", askFirst)
		}
		h.settleChunk(ch, v)
		if !h.s.Acknowledges(testPool, 1) {
			t.Errorf("askFirst %v: with the write mapped the store does not acknowledge the listing", askFirst)
		}
	}
}

// The purger of a shard group that a metadata restore dropped may punch on, its machine having stood still: a
// store refuses its punches once its table names the restore's groups, and before it holds any table, as it
// may have missed the restore, and orders those of the groups the table names. The copy a member gets of a
// punch ordered before it takes. A table that names no group, an older control plane's, ends no purger.
func TestAPurgersPunchIsOrderedOnlyFromAGroupNoRestoreDropped(t *testing.T) {
	for _, planted := range []bool{false, true} {
		h := newHarness(t, testConfig())
		h.s.plant.purgesDropped = planted
		h.sync(h.write(chunkC, 0, []byte{1}, 0))
		punch := func(group, version uint64) error {
			id := h.change(chunkC)
			h.send(id, change{c: chunkC, n: core.BlockSize})
			h.s.Punch(&h.ctx, Request{Pool: testPool, ID: id, Chunk: chunkC, Len: core.BlockSize, Session: PurgerSession(group), Incarnation: 1, Version: version}, &h.out)
			h.take()
			h.settle()
			return h.reply(id).Err
		}
		for _, c := range []struct {
			when     string
			table    SessionTable
			old, new bool
		}{
			{"before any table", SessionTable{}, true, true},
			{"under a table that names no group", SessionTable{Version: 1, Next: 1}, false, false},
			{"before the restore", SessionTable{Version: 2, Next: 1, Purgers: 2}, false, false},
			{"after the restore", SessionTable{Version: 3, Next: 1, Purgers: 4}, true, false},
		} {
			h.s.SetSessions(c.table)
			for _, p := range []struct {
				group  uint64
				refuse bool
			}{{3, c.old}, {4, c.new}, {5, c.new}} {
				if err := punch(p.group, 0); errors.Is(err, ErrFenced) != (p.refuse && !planted) || err != nil && !errors.Is(err, ErrFenced) {
					t.Errorf("planted %v: %s the punch of group %d's purger answered %v", planted, c.when, p.group, err)
				}
			}
		}
		if err := punch(3, MakeVersion(9, 1)); err != nil {
			t.Errorf("planted %v: a member's copy of a dropped group's punch answered %v", planted, err)
		}
	}
}

// A disk's sweeper that has yet to hear that a metadata restore brought volume 1 back punches it on:
// a store orders the punch while its table lists the volume, and refuses it once a newer table does
// not, or before it holds any table; a purger's punch it orders whatever a table lists, and the copy
// a member gets of a punch ordered before it takes too.
func TestASweepersPunchIsOrderedOnlyWhileTheVolumeIsListed(t *testing.T) {
	for _, planted := range []bool{false, true} {
		h := newHarness(t, testConfig())
		h.s.plant.sweepsUnlisted = planted
		h.sync(h.write(chunkC, 0, []byte{1}, 0))
		punch := func(session, version uint64) error {
			id := h.change(chunkC)
			h.send(id, change{c: chunkC, n: core.BlockSize})
			h.s.Punch(&h.ctx, Request{Pool: testPool, ID: id, Chunk: chunkC, Len: core.BlockSize, Session: session, Incarnation: 1, Version: version}, &h.out)
			h.take()
			h.settle()
			return h.reply(id).Err
		}
		refused := func(when string, want bool) {
			t.Helper()
			if err := punch(SweeperSession(3), 0); errors.Is(err, ErrFenced) != (want && !planted) {
				t.Errorf("planted %v: %s a sweeper's punch answered %v", planted, when, err)
			}
			if err := punch(PurgerSession(20), 0); (err != nil) != (h.s.Sessions().Next == 0) {
				t.Errorf("planted %v: %s a purger's punch answered %v", planted, when, err)
			}
		}
		refused("before any table", true)
		h.s.SetSessions(deletingVolume1(1, 1))
		refused("while the table lists the volume", false)
		h.s.SetSessions(SessionTable{Version: 2, Next: 10})
		refused("once a restore ended the deletion", true)
		if err := punch(SweeperSession(3), MakeVersion(9, 1)); err != nil {
			t.Errorf("planted %v: a member's copy of a sweeper's punch answered %v", planted, err)
		}
	}
}
