package node

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// twoVoters is a run whose filesystem group commits a volume while two of its disks vote and node 6, down
// since before the group was placed, holds none of it, and the voter that does not lead. In some seeds the group is placed, or led, on
// node 6 before it goes down, so it takes the first that is not.
func twoVoters(t *testing.T) (*purgeRun, *storeRep) {
	var r *purgeRun
	var other *storeRep
	seeds.Find(t, 0, 20, "a group of two voters, node 6 not one", func(seed uint64) bool {
		r = newPurgeRun(t, seed, purgePlants{})
		other = r.twoVoters(t)
		return other != nil
	})
	return r, other
}

func (r *purgeRun) twoVoters(t *testing.T) *storeRep {
	if err := r.setup(); err != nil {
		t.Fatal(err)
	}
	r.s.CrashFor(r.ns[2].id, 40*Interval)
	if err := r.commit("the volume", 1, hasRoot, func(fs *meta.FS, _ *meta.RoundShard) error {
		return fs.CreateVolume(&meta.Volume{Pool: runPool}, nil, 0, &meta.Attr{Mode: meta.ModeDir | 0o755, Nlink: 2})
	}); err != nil {
		t.Fatal(err)
	}
	if !r.until(20*Interval, func() bool { return r.voters() == 2 }) {
		return nil
	}
	lead, _ := r.leader()
	if lead.sr.id == r.ns[2].id {
		return nil
	}
	other := r.ns[1-(lead.sr.id-firstStore)]
	a := r.replica(other)
	if a == nil {
		return nil
	}
	if _, conf := a.Shard().Raft().Applied(); !slices.Contains(conf.Voters, a.Shard().Raft().Status().ID) {
		return nil
	}
	return other
}

// replica is the replica of the filesystem group on sr's disks, nil with none.
func (r *purgeRun) replica(sr *storeRep) *meta.RoundShard {
	for _, dm := range sr.dms {
		if d := dm.dl.D; d != nil {
			if a := d.Meta(r.group); a != nil && a.Shard() != nil {
				return a
			}
		}
	}
	return nil
}

func hasRoot(a *meta.RoundShard) bool { _, ok := attrOf(a, 1, meta.RootInode); return ok }

// voters is how many voters the filesystem group's leader applied, 0 with no leader.
func (r *purgeRun) voters() int {
	_, a := r.leader()
	if a == nil {
		return 0
	}
	_, conf := a.Shard().Raft().Applied()
	return len(conf.Voters)
}

// A group that still has two voters goes on once the one that crashed is back, and takes its third.
func TestAGroupOfTwoVotersGoesOnAfterOneRestarts(t *testing.T) {
	r, other := twoVoters(t)
	r.s.CrashFor(other.id, 5*Interval)
	if !r.until(5*Interval, func() bool { return r.voters() == 0 }) {
		t.Fatal("the group kept a leader on one of its two voters")
	}
	if err := r.commit("a file's create", 1, func(a *meta.RoundShard) bool { _, ok := attrOf(a, 1, fileIno(0)); return ok }, func(fs *meta.FS, _ *meta.RoundShard) error {
		return fs.Create(meta.RootInode, meta.RootInode, fileName(0), fileIno(0), &meta.Attr{Mode: meta.ModeFile | 0o644, Nlink: 1}, nil, 1)
	}); err != nil {
		t.Fatal(err)
	}
	if !r.until(120*Interval, r.hadThreeVoters) {
		t.Fatalf("the group has %d voters once every node is back", r.voters())
	}
	if err := r.inv.Check(); err != nil {
		t.Fatal(err)
	}
}

// A disk wiped while it is one of a group's two voters takes the majority with it. The group waits for
// an operator: nobody leads it, though the wiped disk is back as a new one and the third node is up,
// as the disk may have been the only other to hold an answered change. The voter left keeps them all.
func TestAGroupThatLostOneOfTwoVotersForGoodElectsNobody(t *testing.T) {
	for _, leader := range []bool{false, true} {
		r, gone := twoVoters(t)
		left := r.ns[1-(gone.id-firstStore)]
		if leader {
			gone, left = left, gone
		}
		r.s.CrashFor(gone.id, Interval)
		for k, dm := range gone.dms {
			if d := dm.dl.D; d != nil && d.log != 0 {
				r.wiped = append(r.wiped, chunkstore.RecordedDisk{Node: gone.id, Device: d.cfg.Device, Log: d.log})
			}
			r.s.Node(gone.id).Disk(k).Wipe()
		}
		r.until(lapseFor, func() bool { return false })
		var by uint32
		if r.until(90*Interval, func() bool {
			dm, _ := r.leader()
			if dm != nil {
				by = dm.sr.id
			}
			return dm != nil
		}) {
			t.Fatalf("the leader's disk wiped %v: node %d leads the group on one of its two voters", leader, by)
		}
		if err := r.rejoined(); err != nil {
			t.Fatalf("the leader's disk wiped %v: %v", leader, err)
		}
		if a := r.replica(left); a == nil || !hasRoot(a) {
			t.Fatalf("the leader's disk wiped %v: the voter left does not hold the volume that was answered", leader)
		}
		if err := r.inv.Check(); err != nil {
			t.Fatal(err)
		}
	}
}

// lapseFor is past the end of a lease that a voter granted before it went.
const lapseFor = core.Tick(2 * 4_000_000)
