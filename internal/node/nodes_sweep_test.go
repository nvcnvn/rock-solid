package node

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// volumeRecord is volume vol's record in a's state.
func volumeRecord(a *meta.RoundShard, vol uint32) (meta.Volume, bool) {
	k, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceVolume, Volume: vol, Tag: meta.VolumeRecord})
	if err != nil {
		panic(err)
	}
	b, ok := get(a, k)
	if !ok {
		return meta.Volume{}, false
	}
	v, err := meta.DecodeVolume(b)
	return v, err == nil
}

// sweptEverywhere reports, for the purge run's volume 1, a disk running a replica whose node's
// heartbeat does not name the volume swept in the round its store's table lists, or a chunk of
// the volume a member of its PG holds a block of.
func (r *purgeRun) sweptEverywhere() error {
	disks := 0
	for _, sr := range r.ns {
		for _, dm := range sr.dms {
			d := dm.dl.D
			if d == nil || d.Store() == nil || d.Store().Index() == nil || d.Replica() == nil {
				continue
			}
			disks++
			i := slices.IndexFunc(d.Store().Sessions().Deleting, func(x chunkstore.DeletingVolume) bool { return x.Volume == 1 })
			if i < 0 {
				return fmt.Errorf("disk %d's table lists no volume 1", d.Replica().Disk())
			}
			want := meta.SweptVolume{Disk: d.Replica().Disk(), Pool: 1, Volume: 1, Round: d.Store().Sessions().Deleting[i].Round}
			if !slices.Contains(sr.nl.N.report.Swept, want) {
				return fmt.Errorf("node %d's heartbeat names %+v swept, not %+v", sr.id, sr.nl.N.report.Swept, want)
			}
			for f := range purgeFiles {
				for c := range uint32(fileChunks) {
					id := core.ChunkID{Volume: 1, Inode: core.InodeID(fileIno(f)), Index: c}
					if member(d.Replica(), 1, id) && len(d.Store().Index().Extents(nil, 1, id, 0)) != 0 {
						return fmt.Errorf("disk %d holds %v", d.Replica().Disk(), id)
					}
				}
			}
		}
	}
	if disks != 4 {
		return fmt.Errorf("%d of 4 disks run a replica", disks)
	}
	return nil
}

// A volume deleted on the purge run's cluster is swept by every disk of its pool, each one's
// node's heartbeat naming the volume swept in its current round, and no store keeps a block of it.
// The other disks are handed no table that marks the round acknowledged until node 4 punched
// again after a reboot, so chunks only its own pass punches are left: a primary orders its
// sweeper's first punch and the rest are lost, its session is evicted so the session table moves,
// and it is rebooted. It finishes its sweep under a new client whose incarnation is above the
// old one's, and no primary fences a punch. A seed whose schedule leaves node 4 primary of each
// chunk it holds sweeps through its own replica alone and shows nothing, so the test runs the first
// seed from 1 that sends one of node 4's punches over the network: which seeds do moves with every
// change to the cluster's schedule.
func TestEveryDiskSweepsADeletedVolumeAcrossARestart(t *testing.T) {
	for seed := uint64(1); !sweepsAcrossARestart(t, seed); seed++ {
		if seed == 20 {
			t.Fatal("no seed from 1 to 20 sent node 4's sweeper's punch to a primary over the network")
		}
	}
}

// sweepsAcrossARestart is TestEveryDiskSweepsADeletedVolumeAcrossARestart's run at seed, false
// when no primary answered node 4's sweeper over the network.
func sweepsAcrossARestart(t *testing.T, seed uint64) bool {
	r := newPurgeRun(t, seed, purgePlants{})
	if err := r.prepare(); err != nil {
		t.Fatal(err)
	}
	const crashed = uint32(firstStore)
	sweeps, fenced, answered, after := 0, 0, 0, 0
	restarted, let, incs := false, false, map[uint64]uint64{}
	isReply := func(a *core.Action) bool {
		k, err := chunkstore.Peek(a.Msg.Inline())
		return err == nil && k == chunkstore.KindReply
	}
	sweeper := func(a *core.Action, u *chunkstore.Update) bool {
		k, err := chunkstore.Peek(a.Msg.Inline())
		return err == nil && k == chunkstore.KindPunch && chunkstore.DecodeUpdate(a.Msg.Inline(), 0, u) == nil && u.Session == chunkstore.SweeperSession(uint32(u.Session))
	}
	type held struct {
		dm *devMachine
		h  Hand
	}
	var hands []held
	r.take = func(dm *devMachine, o *Output) {
		if dm.sr.id == crashed || after > 0 {
			return
		}
		o.Hands = slices.DeleteFunc(o.Hands, func(h Hand) bool {
			if h.Device != dm.dl.Cfg.Device || !slices.ContainsFunc(h.Table.Deleting, func(x chunkstore.DeletingVolume) bool { return x.Acked }) {
				return false
			}
			hands = slices.DeleteFunc(hands, func(x held) bool { return x.dm == dm })
			hands = append(hands, held{dm, h})
			return true
		})
	}
	r.hold = func(dm *devMachine, a *core.Action) bool {
		var u chunkstore.Update
		if dm.sr.id != crashed || restarted || !sweeper(a, &u) {
			return false
		}
		first := !let
		let = true
		return !first
	}
	r.sent = func(dm *devMachine, a *core.Action) {
		var u chunkstore.Update
		var rp chunkstore.Response
		switch {
		case sweeper(a, &u):
			sweeps++
			switch {
			case dm.sr.id != crashed:
			case restarted:
				after++
			default:
				incs[dm.dl.Cfg.Device] = max(incs[dm.dl.Cfg.Device], u.Incarnation)
			}
		case !isReply(a) || chunkstore.DecodeResponse(a.Msg.Inline(), 0, &rp) != nil:
		case rp.Status == chunkstore.StatusRefused && rp.Interval == 0:
			fenced++
		case rp.Status == chunkstore.StatusOK && a.Peer.Node == crashed && !restarted:
			if d := r.ns[0].dms[0].dl.D; d != nil && d.sw.cl != nil && rp.ID > d.sw.base && rp.ID <= d.sw.base+purgeIDs {
				answered++
			}
		}
	}
	if err := r.commit("volume 1's delete", 1, func(a *meta.RoundShard) bool { v, ok := volumeRecord(a, 1); return ok && v.Deleting }, func(fs *meta.FS, a *meta.RoundShard) error {
		v, _ := volumeRecord(a, 1)
		return fs.DeleteVolume(&v)
	}); err != nil {
		t.Fatal(err)
	}
	if !r.until(settleWithin, func() bool { return answered > 0 }) {
		if err := r.inv.Check(); err != nil || r.stopped() {
			t.Fatalf("seed %d: at %d the run stopped: %v", seed, r.s.Time(), err)
		}
		t.Logf("seed %d: at %d no primary answered node %d's sweeper over the network", seed, r.s.Time(), crashed)
		return false
	}
	st := r.ns[0].dms[0].dl.D.Store()
	v := st.Sessions().Version
	r.evict()
	if !r.until(settleWithin, func() bool { return st.Sessions().Version > v }) {
		t.Fatalf("at %d node %d's store holds session version %d since its session's eviction", r.s.Time(), crashed, v)
	}
	r.s.Reboot(crashed)
	restarted = true
	if !r.until(settleWithin, func() bool { return after > 0 }) {
		t.Fatalf("at %d node %d sent no sweeper punch over the network after its restart", r.s.Time(), crashed)
	}
	for _, x := range hands {
		x.dm.post(func(ctx *core.Context) { x.dm.dl.Take(ctx, &Output{Hands: []Hand{x.h}}) })
	}
	var err error
	if !r.until(settleWithin, func() bool { err = r.sweptEverywhere(); return err == nil }) {
		t.Fatalf("at %d, node %d rebooted mid-sweep: %v", r.s.Time(), crashed, err)
	}
	for _, dm := range r.ns[0].dms {
		if inc, ok := incs[dm.dl.Cfg.Device]; ok && dm.dl.D.sw.inc <= inc {
			t.Errorf("device %#x punched at incarnation %d before its restart and at %d after", dm.dl.Cfg.Device, inc, dm.dl.D.sw.inc)
		}
	}
	if fenced != 0 {
		t.Errorf("%d punches fenced", fenced)
	}
	if err := r.inv.Check(); err != nil {
		t.Fatal(err)
	}
	t.Logf("seed %d swept at %d, %d sweeper punches over the network, %d by node %d after its restart, %d tables held back", seed, r.s.Time(), sweeps, after, crashed, len(hands))
	return true
}
