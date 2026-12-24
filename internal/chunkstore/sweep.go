package chunkstore

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/bits"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// SweepInFlight is how many punches a Sweeper keeps without a final answer, and SweepScan how many
// chunk keys its Next reads at most, so a pass over a large index spreads over many calls.
// SweepRetry is the least time between two passes when the first left a chunk, and sweepRest how many
// times as long as that pass took the next one waits, as each reads the whole index again, up to
// SweepRestMax: most of a pass longer than that waited for its punches.
const (
	SweepInFlight = 16
	SweepScan     = 1024
	SweepRetry    = core.Tick(10_000_000)
	SweepRestMax  = 30 * SweepRetry
	sweepRest     = 4
)

// ErrPunchLeft is a Puncher's answer to a punch it does not send now: its Sweeper leaves the chunk to a later pass.
var ErrPunchLeft = errors.New("chunkstore: a punch left for later")

// Puncher takes a Sweeper's punches: a Client, or a host that has one send them.
type Puncher interface {
	Punch(ctx *core.Context, token uint64, f File, off, n uint64, out *ClientOutput) error
}

// Sweeper sweeps one disk's chunk index for a deleted volume's chunks in every PG the disk is a
// member of, whatever its mark, since a member marked down may hold a chunk's newest copy. It
// punches each through the PG's primary, so the punch is ordered above every version and recovery
// cannot bring the chunk back. The disk is swept once a pass finds no chunk, every punch before it
// answered. Its pass reads the index in key order, so a block that lands behind it during the pass
// is not found by that pass: only a recovery copy can, the owner starting the sweep once the store
// acknowledges the round, and the copy's source punches it through the PG's primary on this disk
// too. A pass that found chunks only in PGs that mark the disk down or in maintenance waits
// for a newer table before the next starts: the up members answer its punches at once, but the
// disk's own copies go only once it is marked up again and recovery reaches them. A pass goes on
// past a chunk whose punch its owner gave up (Left), and the next starts after a rest (SweepRetry),
// or once Again is called.
type Sweeper struct {
	f    File
	pg   uint32
	todo []core.ChunkID
	// at is the chunk key the pass reads PG pg from next, empty at its start, taken under pgs PGs;
	// scan is how many chunk keys a call reads at most, and more is set once a call stopped there.
	at    []byte
	pgs   uint32
	scan  int
	more  bool
	found bool
	// upFound is set once the pass found a chunk in a PG that marks the disk up, and epoch is the
	// table epoch the pass started under. wait is the table epoch the next pass must exceed, 0 for
	// none: the start epoch of a pass that found chunks only where the disk is not marked up, since
	// a table that came during the pass may already mark it up.
	upFound     bool
	epoch, wait uint64
	// left is how many chunks the pass left and lastLeft how many the one before did; began is when the
	// pass started, rest when the next may, and again that Again was called during it.
	left, lastLeft int
	began, rest    core.Tick
	again          bool
	passes         uint64
	round          uint64
	sent           int
	token          uint64
	plant          sweepPlants
}

// sweepPlants are bugs the volume sweep run plants.
type sweepPlants struct {
	// sweptOnSend reports the disk swept at the end of a pass that sent its punches.
	sweptOnSend bool
	// upMembersOnly scans only the PGs whose entry marks the disk up.
	upMembersOnly bool
	// leftIsGone takes a chunk it left for one that is gone.
	leftIsGone bool
}

// NewSweeper makes a Sweeper of volume v of the pool, whose punches take the tokens above tokens.
func NewSweeper(pool core.PoolID, v core.VolumeID, tokens uint64) *Sweeper {
	return &Sweeper{f: File{Pool: pool, Volume: v}, token: tokens, scan: SweepScan}
}

// More reports whether the last Next stopped at SweepScan chunk keys with the pass unfinished, so
// its owner calls again at once rather than after an idle wait.
func (s *Sweeper) More() bool { return s.more }

// Round is the round of the volume's sweeps, as the table the store holds lists it, that the
// latest pass started in.
func (s *Sweeper) Round() uint64 { return s.round }

// Next reads the disk's index on from where the pass stopped, at most SweepScan chunk keys, and
// hands cl the punches of the chunks it found, keeping up to SweepInFlight without a final answer,
// and reports whether the disk is swept. It reads nothing while the store replays or the table
// lacks the pool. A false answer with nothing sent and More false waits for an answer, or for its
// owner to call again after an idle wait.
func (s *Sweeper) Next(ctx *core.Context, r *Replica, cl Puncher, out *ClientOutput) (swept bool, err error) {
	budget := s.scan
	s.more = false
	for s.sent < SweepInFlight {
		if len(s.todo) == 0 {
			p := r.table.pool(s.f.Pool)
			if p == nil || !r.st.Serving() {
				return false, nil
			}
			if s.pg == 0 && len(s.at) == 0 {
				if r.table.Epoch <= s.wait || ctx.Now < s.rest {
					return false, nil
				}
				s.epoch, s.began, s.again = r.table.Epoch, ctx.Now, false
				s.passes++
				if d := r.st.fence.deleting(s.f.Pool, s.f.Volume); d != nil {
					s.round = d.Round
				}
			}
			if n := uint32(len(p.PGs)); s.pg < n {
				if budget <= 0 {
					s.more = true
					return false, nil
				}
				if n != s.pgs {
					s.at, s.pgs = s.at[:0], n
				}
				if i := slices.IndexFunc(p.PGs[s.pg].Members, func(m Member) bool { return m.Disk == r.cfg.Disk }); i >= 0 && (p.PGs[s.pg].Members[i].Mark == MarkUp || !s.plant.upMembersOnly) {
					s.todo, s.at = r.st.Index().VolumeChunks(s.todo, s.f.Pool, s.f.Volume, s.pg, n, s.at, &budget)
					s.found = s.found || len(s.todo) > 0
					s.upFound = s.upFound || len(s.todo) > 0 && p.PGs[s.pg].Members[i].Mark == MarkUp
				} else {
					s.at = s.at[:0]
				}
				if len(s.at) == 0 {
					s.pg++
				}
				continue
			}
			if s.sent > 0 && !s.plant.sweptOnSend {
				return false, nil
			}
			if !s.found || s.plant.sweptOnSend || s.left > 0 && s.plant.leftIsGone {
				return true, nil
			}
			s.wait = 0
			if !s.upFound {
				s.wait = s.epoch
			}
			if s.left > 0 && !s.again {
				s.rest = ctx.Now + min(max(SweepRetry, sweepRest*(ctx.Now-s.began)), SweepRestMax)
			}
			s.lastLeft, s.left = s.left, 0
			s.pg, s.found, s.upFound = 0, false, false
			return false, nil
		}
		c := s.todo[0]
		f := s.f
		f.Inode = c.Inode
		s.token++
		if err := cl.Punch(ctx, s.token, f, uint64(c.Index)*core.ChunkSize, core.ChunkSize, out); err == nil {
			s.sent++
		} else if errors.Is(err, ErrPunchLeft) {
			s.left++
		} else {
			return false, err
		}
		s.todo = s.todo[1:]
	}
	return false, nil
}

// Answered takes the final answer to one of its punches.
func (s *Sweeper) Answered() { s.sent-- }

// Left takes back one of its punches, which its owner gave up or whose chunk can't be freed yet: the pass
// goes on, and as it found the chunk, only a later one that does not can report the disk swept.
func (s *Sweeper) Left() {
	s.sent--
	s.left++
}

// Again has the next pass start without a rest, as chunks the last ones left may be freed now.
func (s *Sweeper) Again() { s.rest, s.again = 0, true }

// Passes is how many passes began.
func (s *Sweeper) Passes() uint64 { return s.passes }

// Waiting is how many chunks the running pass left, or the one before if more.
func (s *Sweeper) Waiting() int { return max(s.left, s.lastLeft) }

// VolumeChunks appends to dst, in key order, each chunk of volume v in PG pg of the pool's pgs PGs
// whose live map holds a block on the disk, seeking past each chunk's maps. It starts at chunk key
// at, the PG's first when at is empty, and reads at most *budget chunk keys, taking each from it;
// it returns the chunk key to start at next, in at's storage, empty once the PG is read to its end.
func (x *Index) VolumeChunks(dst []core.ChunkID, pool core.PoolID, v core.VolumeID, pg, pgs uint32, at []byte, budget *int) ([]core.ChunkID, []byte) {
	shift := 64 - bits.TrailingZeros32(pgs)
	x.lo = binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(x.lo[:0], uint32(pool)), uint64(pg)<<shift)
	if bytes.Compare(at, x.lo) > 0 {
		x.lo = append(x.lo[:0], at...)
	}
	at = at[:0]
	x.tree.Iter(&x.it)
	for ok := x.it.SeekGE(x.lo); ok; {
		k := x.it.Key()
		if len(k) < chunkKeySize || core.PoolID(binary.BigEndian.Uint32(k)) != pool || binary.BigEndian.Uint64(k[4:])>>shift != uint64(pg) {
			break
		}
		if *budget <= 0 {
			return dst, append(at, k[:chunkKeySize]...)
		}
		*budget--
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
	return dst, at
}
