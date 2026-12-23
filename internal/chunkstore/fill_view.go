package chunkstore

import (
	"fmt"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// Why admission last refused a write, as FillView reports it.
const (
	RefusedLimit = "write_limit"
	RefusedRoom  = "no room"
)

// FillView is what filled the store's log and what its cleaner and admission did about it: the
// blocks its used segments hold; the first victim of the cleaner's last pass and when it began, 0
// for none since the store opened; while no pass runs, room is short and no segment is a
// candidate, the reason that keeps the most segments from the cleaner, with their count; the index
// with the lowest replay point in the newest checkpoint, and that point; why admission last
// refused a write, past write_limit or failed for want of room, and when, "" for never; and the
// checkpoints that failed since the store opened, and when the last did.
type FillView struct {
	UsedBlocks       uint64
	Victim           uint32
	VictimAt         core.Tick
	NoVictim         string
	NoVictimSegments int
	FloorIndex       string
	FloorIndexLSN    uint64
	Refused          string
	RefusedAt        core.Tick
	Checkpoints      FailedCheckpoints
}

// FailedCheckpoints counts the checkpoints that failed since the store opened, the last at At, but for
// those a rebuild of the index cut short as it closed the log.
type FailedCheckpoints struct {
	Count uint64
	At    core.Tick
}

// FillView is the store's FillView, zero before its log opens.
func (s *Store) FillView() FillView {
	if s.log == nil {
		return FillView{}
	}
	sp := s.log.Space()
	v := FillView{UsedBlocks: uint64(s.sb.Geometry.SegmentCount-1-sp.Free) * uint64(s.sb.SegmentBlocks),
		Victim: s.cl.victim, VictimAt: s.cl.victimAt, Refused: s.cl.refused, RefusedAt: s.cl.refusedAt, Checkpoints: s.cpFailed}
	if len(s.cl.passes) == 0 && s.roomShort() {
		v.NoVictim, v.NoVictimSegments = s.noVictim()
	}
	k := -1
	for i, ix := range s.idx {
		if k < 0 || ix.ReplayLSN < s.idx[k].ReplayLSN {
			k = i
		}
	}
	if k >= 0 {
		ix := s.idx[k]
		v.FloorIndexLSN = ix.ReplayLSN
		if f := &s.cl.floorOf; s.cl.floorName == "" || f.Owner != ix.Owner || f.Replica != ix.Replica {
			*f = disklog.CheckpointIndex{Owner: ix.Owner, Replica: ix.Replica}
			switch {
			case ix.Replica.Group != 0:
				s.cl.floorName = fmt.Sprintf("replica %d of group %d", ix.Replica.ID, ix.Replica.Group)
			case ix.Owner == indexOwnerID:
				s.cl.floorName = "the chunk index"
			default:
				s.cl.floorName = fmt.Sprintf("the shard of owner %d", ix.Owner)
			}
		}
		v.FloorIndex = s.cl.floorName
	}
	return v
}

// noVictim is the reason that keeps the most segments from the cleaner, with their count, "" when
// a segment is a candidate.
func (s *Store) noVictim() (string, int) {
	var whys []string
	var counts []int
	for _, sv := range s.CleanerView(nil) {
		if sv.Why == whyCandidate {
			return "", 0
		}
		i := 0
		for i < len(whys) && whys[i] != sv.Why {
			i++
		}
		if i == len(whys) {
			whys, counts = append(whys, sv.Why), append(counts, 0)
		}
		counts[i]++
	}
	best := -1
	for i := range whys {
		if best < 0 || counts[i] > counts[best] {
			best = i
		}
	}
	if best < 0 {
		return "", 0
	}
	return whys[best], counts[best]
}

// refuseFull refuses a write past write_limit, freeing its buffer.
func (r *Replica) refuseFull(ctx *core.Context, b core.IOBuf) {
	freeBuf(ctx, b)
	r.st.cl.refused, r.st.cl.refusedAt = RefusedLimit, ctx.Now
}

// LimitBlocks is ⌊the disk's blocks × the strictest write_limit of a pool with a member on it⌋, 0
// while it holds none.
func (r *Replica) LimitBlocks() uint64 {
	d := r.disk(r.cfg.Disk)
	var limit uint64
	for _, sl := range r.slots {
		if sl.disk != r.cfg.Disk || sl.n == 0 {
			continue
		}
		l := d.blocks * uint64(r.pool(sl.pool).pool.limitPercent(d.blocks)) / 100
		if limit == 0 || l < limit {
			limit = l
		}
	}
	return limit
}
