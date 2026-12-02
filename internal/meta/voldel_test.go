package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
)

// A volume's deletion sets its record deleting and removes its fs/ range in one Txn, leaving
// other volumes' keys; built on a stale record it fails its check, answering the record, and
// resent on the deleting one it passes again. DropVolume takes only a deleting record, and once
// it removed it a deletion's check answers the volume absent.
func TestADeletedVolumesKeysGoWithItsRecordDeleting(t *testing.T) {
	h := &fsT{t: t, s: newTestState(t)}
	rec := Volume{Pool: 3, Size: 1 << 30, CaseIndex: true}
	for v := uint32(1); v <= 3; v++ {
		h.f = FS{Volume: v, Req: &Request{ID: uint64(v)}}
		h.ok(h.f.CreateVolume(&rec, nil, 0, &rootDir))
		h.f.Req = &Request{ID: 10 + uint64(v)}
		h.create(RootInode, "f", ino(0, 2), plain)
	}
	h.f = FS{Volume: 2}
	h.ok(h.f.DeleteVolume(&rec))
	deleting := rec
	deleting.Deleting = true
	r := h.do(h.f.ReadVolume())
	if got, err := DecodeVolume(r.Actual); err != nil || got != deleting {
		t.Fatalf("volume 2 reads %+v (%v), want %+v", got, err, deleting)
	}
	var sr ScanResult
	for v := uint32(1); v <= 3; v++ {
		k := mustKey(&Key{Space: SpaceFS, Volume: v, Inode: RootInode, Tag: InodeAttr})
		if err := h.s.Scan(k[:5], PrefixEnd(k[:5]), 100, &sr); err != nil {
			t.Fatal(err)
		}
		if n := len(sr.KVs); (n == 0) != (v == 2) {
			t.Fatalf("volume %d keeps %d fs/ keys after volume 2's deletion", v, n)
		}
	}
	r = h.do(h.f.DeleteVolume(&rec))
	if got, _ := DecodeVolume(r.Actual); r.FailedCheck != 0 || got != deleting {
		t.Fatalf("a deletion built on the live record got %+v", r)
	}
	h.ok(h.f.DeleteVolume(&deleting))
	if err := h.f.DropVolume(&rec); err != ErrBadKey {
		t.Fatalf("dropping a record not deleting: %v", err)
	}
	h.ok(h.f.DropVolume(&deleting))
	if r := h.do(h.f.DeleteVolume(&deleting)); r.FailedCheck != 0 || r.Actual != nil {
		t.Fatalf("a deletion after the drop got %+v, want the record absent", r)
	}
}

// hearDeleting has every node report, beside its disk, the deleting record of volume 5 of pool 1,
// as each shard leader of it would, the node acknowledging the table's version.
func (r *ctlRun) hearDeleting() {
	for n := range uint32(5) {
		r.heartbeat(&NodeReport{Node: n, Meta: true, Sessions: r.ctl.SessionTable().Version, Opened: []OpenedDisk{{Device: devOf(n), Log: logOf(n), Class: r.classOf(n)}},
			Deleting: []chunkstore.DeletingVolume{{Pool: 1, Volume: 5}}})
		r.beat(n, 0, false)
	}
}

// A deleting record that every node names on every heartbeat is listed once, in the version that
// first lists it, which starts its round and notes the next session ID, and its round is
// acknowledged in the next, once every node holds it; storage nodes and a new leader read the same.
func TestADeletingRecordIsListedOnce(t *testing.T) {
	r := newCtlRun(t)
	r.startSessions(2)
	v := r.ctl.SessionTable().Version
	want := []chunkstore.DeletingVolume{{Pool: 1, Volume: 5, Since: v + 1, Round: v + 1, Next: 3, Acked: true}}
	for range 3 {
		r.hearDeleting()
		r.hearDeleting()
		r.sessStep()
	}
	if s := r.ctl.SessionTable(); s.Version != v+2 || !slices.Equal(s.Deleting, want) {
		t.Fatalf("the table at %d lists %+v, want version %d listing %+v", s.Version, s.Deleting, v+2, want)
	}
	if st := r.ctl.SessionTable().Storage(); !slices.Equal(st.Deleting, want) {
		t.Fatalf("storage nodes hold %+v", st.Deleting)
	}
	if got := r.load(r.l).SessionTable().Deleting; !slices.Equal(got, want) {
		t.Fatalf("read back %+v", got)
	}
}

// A volume swept stays listed while a session older than its listing lives, which could still
// send a write the listing refuses, and leaves the table in a new version once none does.
func TestASweptVolumeIsKeptWhileAnOlderSessionLives(t *testing.T) {
	r := newCtlRun(t)
	cs := r.startSessions(2)
	r.hearDeleting()
	r.sessStep()
	r.ctl.sess.Deleting[0].Swept = true
	r.ctl.StartSession(0, 9)
	r.sessStep()
	for i := 0; !r.fenced(cs[0].id); i++ {
		if i == 30 {
			t.Fatal("session 1 never fenced")
		}
		r.tick(sec)
		r.renew(cs[1], r.now)
		r.hearAll()
		r.sessStep()
		if len(r.ctl.SessionTable().Deleting) != 1 {
			t.Fatalf("the swept volume left the table with session %d live", cs[1].id)
		}
	}
	for i := 0; len(r.ctl.SessionTable().Deleting) != 0; i++ {
		if i == 30 {
			t.Fatalf("the swept volume stays listed with no older session live: %+v", r.ctl.SessionTable())
		}
		r.tick(sec)
		r.hearAll()
		r.sessStep()
	}
	if got := r.load(r.l).SessionTable().Deleting; len(got) != 0 {
		t.Fatalf("read back %+v", got)
	}
}

// The leader of the group holding volume 2's record names it once the record says deleting, with
// its pool; a follower names nothing, nor does the leader a live volume.
func TestAShardLeaderNamesItsDeletingRecords(t *testing.T) {
	c := newGroup(t, 3, false)
	l := c.elect()
	rec := Volume{Pool: 3, Size: 1 << 30}
	var token uint64
	commit := func(f *FS, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		token++
		c.txn(l, f.Txn, token)
		c.settle()
		if a := c.answer(l, token); a.Err != nil || a.Result.FailedCheck >= 0 {
			t.Fatalf("Txn %d answered %+v", token, a)
		}
	}
	for v := uint32(1); v <= 2; v++ {
		f := &FS{Volume: v, Req: &Request{ID: uint64(v)}}
		commit(f, f.CreateVolume(&rec, nil, 0, &rootDir))
	}
	if got := c.n[l].s.Deleting(nil); len(got) != 0 {
		t.Fatalf("live volumes named %+v", got)
	}
	f := &FS{Volume: 2}
	commit(f, f.DeleteVolume(&rec))
	want := []chunkstore.DeletingVolume{{Pool: 3, Volume: 2}}
	if got := c.n[l].s.Deleting(nil); !slices.Equal(got, want) {
		t.Fatalf("the leader names %+v", got)
	}
	if got := c.n[(l+1)%3].s.Deleting(nil); len(got) != 0 {
		t.Fatalf("a follower names %+v", got)
	}
}

// hearHolding has every node report, beside its disk, that it holds the table's version, and with
// stuck that a store of it does not acknowledge volume 5 of pool 1, a write of it taken before its
// listing still unanswered.
func (r *ctlRun) hearHolding(stuck bool) {
	for n := range uint32(5) {
		nr := &NodeReport{Node: n, Meta: true, Sessions: r.ctl.SessionTable().Version, Opened: []OpenedDisk{{Device: devOf(n), Log: logOf(n), Class: r.classOf(n)}}}
		if stuck {
			nr.Unacked = []chunkstore.DeletingVolume{{Pool: 1, Volume: 5}}
		}
		r.heartbeat(nr)
		r.beat(n, 0, false)
	}
}

// A store that cannot answer a write of a listed volume, its PG unable to activate, holds back
// only that volume's acknowledgment: a session fenced meanwhile leaves the table once every node
// holds its fence, while the volume's round, though every node holds it, is acknowledged only once
// no node reports it unacknowledged; storage nodes and a new leader read the same.
func TestAFenceIsAcknowledgedWhileAListingIsHeldBack(t *testing.T) {
	r := newCtlRun(t)
	cs := r.startSessions(2)
	r.hearDeleting()
	r.sessStep()
	for i := 0; len(r.ctl.SessionTable().Sessions) != 1; i++ {
		if i == 60 {
			t.Fatalf("session %d never left the table: %+v", cs[0].id, r.ctl.SessionTable())
		}
		r.tick(sec)
		r.renew(cs[1], r.now)
		r.hearHolding(true)
		r.sessStep()
	}
	if s := r.ctl.SessionTable(); s.Deleting[0].Acked {
		t.Fatalf("volume 5's round acknowledged while a node reports it unacknowledged: %+v", s)
	}
	r.hearHolding(false)
	r.sessStep()
	s := r.ctl.SessionTable()
	if !s.Deleting[0].Acked {
		t.Fatalf("volume 5's round not acknowledged once every node does: %+v", s)
	}
	if st := s.Storage(); !st.Deleting[0].Acked || st.Version != s.Version {
		t.Fatalf("storage nodes hold %+v", st)
	}
	if got := r.load(r.l).SessionTable().Deleting; !slices.Equal(got, s.Deleting) {
		t.Fatalf("read back %+v", got)
	}
}
