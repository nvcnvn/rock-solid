package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// diskInfo is what a replica knows of a disk: its size and log reserve, its live blocks as it last reported them, and when it last acknowledged a write with them on both clocks, and, as a member of PGs this disk leads, its acknowledgment latencies since the last heartbeat and when it was last reported for a wait past member_timeout.
type diskInfo struct {
	blocks   uint64
	reserve  uint64
	live     uint64
	ackedAt  core.Tick
	ackedRaw core.Tick
	// copied is the live blocks the disk summed afresh for the last recovery write it acknowledged, at copiedAt.
	copied   uint64
	copiedAt core.Tick
	lat      core.LatHist
	waited   core.Tick
	// noSpace is when the disk last refused a recovery write for want of room, 0 for never, and
	// noSpaceOf the blocks its image held.
	noSpace   core.Tick
	noSpaceOf int
}

func (r *Replica) disk(d uint32) *diskInfo {
	if int(d) >= len(r.disks) {
		r.disks = append(r.disks, make([]diskInfo, int(d)+1-len(r.disks))...)
	}
	return &r.disks[d]
}

// noRoom is the disks in targets, by place in e's members, that would not still hold their log
// reserve plus (1 + k) × the grants outstanding on their pools free after one more chunk, counting
// the copies in flight to each at a chunk each and its live blocks as last reported, which a member
// sums afresh for each recovery write it acknowledges: copying stops short of the room the grants
// promised, whatever the leader saw when it granted them. A disk whose size the replica has not
// learned has no room until it does, and one that refused a recovery write for room has none while
// roomRefused says so. A chunk with no block, whose copy only frees room, is not counted, and one a client write waits on is copied regardless, since stopping it would
// hold that write.
func (r *Replica) noRoom(ctx *core.Context, e *PGEntry, targets uint8) uint8 {
	no := r.roomRefused(ctx, e, targets, core.BlocksPerChunk)
	for s, m := range e.Members {
		d := r.disk(m.Disk)
		if s >= maxMembers || targets&(1<<s) == 0 {
			continue
		}
		if d.blocks == 0 {
			no |= 1 << s
			continue
		}
		live := r.copyFill(ctx, m.Disk)
		if live+d.reserve+(r.copyingTo(m.Disk, true)+1)*core.BlocksPerChunk+(1+ReuseBudget)*r.grantsOn(m.Disk) > d.blocks {
			no |= 1 << s
		}
	}
	return no
}

// roomRefused is the disks in targets, by place in e's members, that within fillHeld refused for
// want of room a recovery write of n blocks or fewer: one a client write waited on, which noRoom's
// count does not stop, or one it let through, not knowing what other primaries copy there. The
// refusal ends the interval, so copying again at once would take a new interval at every round
// trip. The retry timer has them looked at again.
func (r *Replica) roomRefused(ctx *core.Context, e *PGEntry, targets uint8, n int) uint8 {
	var no uint8
	for s, m := range e.Members {
		if d := r.disk(m.Disk); s < maxMembers && targets&(1<<s) != 0 && d.noSpace != 0 && ctx.Now-min(d.noSpace, ctx.Now) < fillHeld && n >= d.noSpaceOf {
			no |= 1 << s
		}
	}
	r.waits = r.waits || no != 0
	return no
}

// noteNoSpace notes that disk refused the recovery write of store request req for want of room.
func (r *Replica) noteNoSpace(ctx *core.Context, disk uint32, req uint64) {
	if k := slices.IndexFunc(r.recs, func(rc recovery) bool { return rc.req == req }); k >= 0 {
		d := r.disk(disk)
		d.noSpace, d.noSpaceOf = max(ctx.Now, 1), r.recs[k].blocks
	}
}

// copyFill is the live blocks recovery counts disk at: this disk's summed now, a member's as it last
// reported them but no lower than the fresh sum of its last recovery acknowledgment within fillEvery,
// since a client write's acknowledgment after it can carry a sum up to fillEvery old.
func (r *Replica) copyFill(ctx *core.Context, disk uint32) uint64 {
	if disk == r.cfg.Disk {
		return r.freshFill(ctx)
	}
	d := r.disk(disk)
	if d.copiedAt != 0 && ctx.Now-d.copiedAt < fillEvery {
		return max(d.live, d.copied)
	}
	return d.live
}

// roomFreed lets the leads a target without room stopped look for copies again.
func (r *Replica) roomFreed() {
	for i := range r.leads {
		r.leads[i].roomless, r.leads[i].full, r.leads[i].dry = false, 0, false
	}
}

// refuseHeldOn refuses the client writes lead i holds on chunk c, whose clients send them again: never
// NoSpace, which is final, as one may be a flush of data its writer was told is safe.
func (r *Replica) refuseHeldOn(ctx *core.Context, i int, c core.ChunkID, out *ReplicaOutput) {
	l := &r.leads[i]
	l.held = slices.DeleteFunc(l.held, func(h heldMsg) bool {
		frame, data := Frame(ctx.Pool, &h.msg)
		var u Update
		if DecodeUpdate(frame, data, &u) != nil || u.Chunk != c {
			return false
		}
		r.refuseHeld(ctx, h, out)
		return true
	})
}
