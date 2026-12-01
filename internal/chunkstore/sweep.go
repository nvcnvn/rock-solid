package chunkstore

import (
	"bytes"
	"encoding/binary"
	"math/bits"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// SweepInFlight is how many punches a Sweeper keeps without a final answer.
const SweepInFlight = 16

// Sweeper sweeps one disk's chunk index for a deleted volume's chunks: pass after pass over the
// PGs of the volume's pool the table names the disk an up member of, it punches each chunk whose
// live map holds a block on the disk, through its owner's Client to the PG's primary, which orders
// the punch above every version of the chunk. A copy deleted on the disk alone would come back
// with the next recovery from a member not yet swept. A member marked down takes the punches'
// versions when recovery brings it back, or leaves the PG with its older copy, which the disk
// keeps as it keeps every left PG's chunks. The disk is swept once a pass finds no such
// chunk, every punch of the passes before it answered: a punch lost with its primary or its
// Client, or one the disk has not applied yet, leaves its chunk for the next pass. Its owner
// starts it once the volume's record says deleting, when no writer of the volume is left, and
// starts a new one after a crash; a crash loses only the passes it cut short.
type Sweeper struct {
	f     File
	pg    uint32
	todo  []core.ChunkID
	found bool
	sent  int
	token uint64
	plant sweepPlants
}

// sweepPlants are bugs the volume sweep run plants.
type sweepPlants struct {
	// sweptOnSend reports the disk swept at the end of a pass that sent its punches.
	sweptOnSend bool
}

// NewSweeper makes a Sweeper of volume v of the pool.
func NewSweeper(pool core.PoolID, v core.VolumeID) *Sweeper {
	return &Sweeper{f: File{Pool: pool, Volume: v}}
}

// Next scans the disk's next PGs and hands cl the punches of the chunks it found, keeping up to
// SweepInFlight without a final answer, and reports whether the disk is swept. It scans nothing
// while the store replays or the table lacks the pool. A false answer with nothing sent waits
// for an answer, or for its owner to call again after an idle wait.
func (s *Sweeper) Next(ctx *core.Context, r *Replica, cl *Client, out *ClientOutput) (swept bool, err error) {
	for s.sent < SweepInFlight {
		if len(s.todo) == 0 {
			p := r.table.pool(s.f.Pool)
			if p == nil || !r.st.Serving() {
				return false, nil
			}
			if n := uint32(len(p.PGs)); s.pg < n {
				if slices.ContainsFunc(p.PGs[s.pg].Members, func(m Member) bool { return m.Disk == r.cfg.Disk && m.Mark == MarkUp }) {
					s.todo = r.st.Index().VolumeChunks(s.todo, s.f.Pool, s.f.Volume, s.pg, n)
					s.found = s.found || len(s.todo) > 0
				}
				s.pg++
				continue
			}
			if s.sent > 0 && !s.plant.sweptOnSend {
				return false, nil
			}
			if !s.found || s.plant.sweptOnSend {
				return true, nil
			}
			s.pg, s.found = 0, false
			return false, nil
		}
		c := s.todo[0]
		f := s.f
		f.Inode = c.Inode
		s.token++
		if err := cl.Punch(ctx, s.token, f, uint64(c.Index)*core.ChunkSize, core.ChunkSize, out); err != nil {
			return false, err
		}
		s.todo = s.todo[1:]
		s.sent++
	}
	return false, nil
}

// Answered takes the final answer to one of its punches.
func (s *Sweeper) Answered() { s.sent-- }

// VolumeChunks appends to dst, in key order, each chunk of volume v in PG pg of the pool's pgs PGs
// whose live map holds a block on the disk, seeking past each chunk's maps.
func (x *Index) VolumeChunks(dst []core.ChunkID, pool core.PoolID, v core.VolumeID, pg, pgs uint32) []core.ChunkID {
	shift := 64 - bits.TrailingZeros32(pgs)
	x.lo = binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(x.lo[:0], uint32(pool)), uint64(pg)<<shift)
	x.tree.Iter(&x.it)
	for ok := x.it.SeekGE(x.lo); ok; {
		k := x.it.Key()
		if len(k) < chunkKeySize || core.PoolID(binary.BigEndian.Uint32(k)) != pool || binary.BigEndian.Uint64(k[4:])>>shift != uint64(pg) {
			break
		}
		x.hi = append(x.hi[:0], k[:chunkKeySize]...)
		if c := core.ChunkIDFromBytes([core.ChunkIDSize]byte(k[12:])); c.Volume == v {
			x.key = binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint64(append(x.key[:0], x.hi...), 0), 0)
			if x.it.SeekGE(x.key) && len(x.it.Key()) == KeySize && bytes.HasPrefix(x.it.Key(), x.key[:frozenKeySize]) {
				dst = append(dst, c)
			}
		}
		if !increment(x.hi) {
			break
		}
		ok = x.it.SeekGE(x.hi)
	}
	return dst
}
