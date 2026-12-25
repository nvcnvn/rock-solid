package node

import (
	"errors"
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// removedMeta is a removed MetaStore replica: its group, replica ID and owner key, and whether
// the store has taken its removal, which waits for its rounds in flight (loop.ReplyRemoved).
type removedMeta struct {
	group, id uint64
	owner     uint32
	slot      int
	reported  bool
}

// ErrTwoOfAGroup stops a restart whose disk holds two MetaStore replicas of one group.
var ErrTwoOfAGroup = errors.New("node: the disk holds two MetaStore replicas of one group")

// restore hosts the replica the manifest a restart loaded names, before the replay, under the
// blob bound of the log the disk holds, which a volume grown since its format keeps.
func (d *Device) restore(owner uint32, rep disklog.Replica, maxBlob uint64) error {
	if _, hosted := d.groups[rep.Group]; hosted {
		return fmt.Errorf("%w: replica %d of group %d", ErrTwoOfAGroup, rep.ID, rep.Group)
	}
	var cfg meta.RoundConfig
	if i := slices.IndexFunc(d.cfg.Metas, func(c meta.RoundConfig) bool { return c.Shard.Raft.Group == rep.Group }); i >= 0 {
		cfg = d.cfg.Metas[i]
	} else {
		cfg = MetaSettings(d.cfg.Meta, &meta.Group{ID: rep.Group}, nil)
		d.unmapped = append(d.unmapped, rep)
	}
	cfg.Owner, cfg.Shard.Raft.ID, cfg.Open, cfg.MaxBlob = owner, rep.ID, true, maxBlob
	d.host(cfg)
	return nil
}

// ErrHosted refuses a MetaStore replica of a group the device hosts one of, or removed one of
// whose removal its store has yet to take, or whose owner key its store may not give a new shard
// yet.
var ErrHosted = errors.New("node: the device hosts the group, or its owner key is not reusable")

// ErrNotServing refuses a MetaStore replica on a device whose store does not serve.
var ErrNotServing = errors.New("node: the device's store does not serve")

// AddMeta hosts a new MetaStore replica, which writes its group's boot state as its first round.
func (d *Device) AddMeta(cfg meta.RoundConfig) error {
	if d.phase != opened {
		return ErrNotServing
	}
	group := cfg.Shard.Raft.Group
	_, hosted := d.groups[group]
	d.forget()
	if hosted || slices.ContainsFunc(d.removed, func(r removedMeta) bool { return r.group == group && !r.reported }) || !d.st.Reusable(cfg.Owner) {
		return ErrHosted
	}
	cfg.Open, cfg.MaxBlob = false, d.st.Log().MaxBlobBytes()
	d.host(cfg)
	return nil
}

// Meta is the device's MetaStore replica of group, or nil.
func (d *Device) Meta(group uint64) *meta.RoundShard {
	if i, ok := d.groups[group]; ok {
		return d.metas[i]
	}
	return nil
}

// ErrNoReplica refuses to remove a MetaStore replica of a group the device hosts none of.
var ErrNoReplica = errors.New("node: the device hosts no replica of the group")

// RemoveMeta takes the device's replica of group off its loop and deletes it, answering every Txn
// it holds dropped. The disk's next manifest leaves it out.
func (d *Device) RemoveMeta(ctx *core.Context, group uint64, out *DeviceOutput) error {
	if d.phase != opened {
		return ErrNotServing
	}
	i, ok := d.groups[group]
	if !ok {
		return ErrNoReplica
	}
	a := d.metas[i]
	delete(d.groups, group)
	d.removed = append(d.removed, removedMeta{group: group, id: a.ReplicaID(), owner: a.Owner(), slot: i})
	out.Actions = a.Remove(ctx, out.Actions)
	return nil
}

// Removing is the number of replicas the device removed that a restart may still restore.
func (d *Device) Removing() int {
	d.forget()
	return len(d.removed)
}

// forget drops the removals a restart would restore no more: the store took each one, and the
// manifest a restart loads leaves its replica out. An ask about one is answered Gone then, as
// about a replica the device never held.
func (d *Device) forget() {
	d.removed = slices.DeleteFunc(d.removed, func(r removedMeta) bool { return r.reported && d.st.LeftOut(r.owner) })
}

// leftOut reports whether a restart would restore replica id of group no more, if the device
// removed it.
func (d *Device) leftOut(group, id uint64) bool {
	d.forget()
	return !slices.ContainsFunc(d.removed, func(r removedMeta) bool { return r.group == group && r.id == id })
}

// host puts the replica cfg describes on the device's loop and makes it known to the store, in
// one call. A replica its storage's boot configuration does not name, one its group added after its
// first plan, joins with empty storage.
func (d *Device) host(cfg meta.RoundConfig) {
	if !slices.Contains(cfg.Shard.Raft.Storage.Base().ConfState.Voters, cfg.Shard.Raft.ID) {
		cfg.Shard.Raft.Storage = raftshard.NewStorage()
	}
	i := slices.Index(d.metas, nil)
	if i < 0 {
		i = len(d.metas)
		d.metas = append(d.metas, nil)
	}
	cfg.Shard.Raft.Timer, cfg.Answered = MetaTimer+core.TimerID(i), d.sv.Reply
	if d.cfg.Meta.Shard.Raft.Holder != nil {
		cfg.Shard.Raft.Holder, cfg.Shard.Raft.Grantor = d.cfg.Meta.Shard.Raft.Holder, d.cfg.Meta.Shard.Raft.Grantor
	}
	a := meta.NewRoundShard(d.cfg.Host, d.cfg.Rounds, cfg)
	d.st.AddRemote(cfg.Owner, int(d.cfg.Loop), uint32(a.ID()), disklog.Replica{Group: cfg.Shard.Raft.Group, ID: cfg.Shard.Raft.ID})
	d.metas[i] = a
	d.groups[cfg.Shard.Raft.Group] = i
}

// dropMetas takes the replicas the device restored off the loop when its store does not serve:
// they wrote nothing, and no store knows them.
func (d *Device) dropMetas() {
	for _, a := range d.metas {
		d.cfg.Host.RemoveShard(a.ID())
		a.Close()
	}
	d.metas = d.metas[:0]
	clear(d.groups)
}

// closed reports whether the replica in slot i is unmapped.
func (d *Device) closed(i int) bool {
	return slices.ContainsFunc(d.unmapped, func(r disklog.Replica) bool {
		j, ok := d.groups[r.Group]
		return ok && j == i
	})
}
