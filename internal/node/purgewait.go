package node

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

const (
	// PurgePatience is how long a purger waits for the answer to a punch before it leaves the file's entry, or a sweep the chunk,
	// for later. It doubles for a placement group each time, up to purgePatienceMax, so one that is only slow
	// is waited for in the end.
	PurgePatience    = core.Tick(1_000_000)
	purgePatienceMax = 32 * PurgePatience
	// purgeRest is how many times as long as a purger waited in vain for a placement group it tries no silent
	// one again, so groups that answer reads and no punch take a fifth of its time at most, however many.
	purgeRest = 4
	// purgeCalm is how long a placement group is not late before one that answers within PurgePatience is
	// waited for no longer than that again: a file whose own chunk is slow is tried again sooner.
	purgeCalm = 2 * meta.PurgeRetry
	// purgeTurns bounds the entries one call has a purger leave, so a list of them does not stall the loop.
	purgeTurns = 64
)

// sentPunch is a punch a purger or sweeper client has in flight, since at.
type sentPunch struct {
	token uint64
	pg    core.PGID
	file  chunkstore.File
	index uint32
	at    core.Tick
}

// silentPG is a placement group that did not answer a punch in time: patience is how long its next one is
// waited for, and since is when it was last late or tried again. While silent, every punch to it is left at
// once: until its turn to be tried comes, which it has not while probing, as a read of it is not answered. A
// read probes it, as a punch left in flight would keep the client's oldest request behind punches given up
// later, whose late copies a primary then takes for new.
type silentPG struct {
	pg              core.PGID
	patience, since core.Tick
	silent, probing bool
}

func (p *sentPunch) chunk() core.ChunkID {
	return core.ChunkID{Volume: p.file.Volume, Inode: p.file.Inode, Index: p.index}
}

func chunkOf(p *meta.PurgePunch) core.ChunkID {
	return core.ChunkID{Volume: core.VolumeID(p.Volume), Inode: core.InodeID(p.Inode), Index: p.Index}
}

// punchWaits is what a client whose punches free chunks remembers of their waits: sent holds the punches it
// has in flight, and silent the placement groups that did not answer one in time, of which none is tried again
// until next but on a new table; trial is the last one tried.
type punchWaits struct {
	sent   []sentPunch
	silent []silentPG
	trial  core.PGID
	next   core.Tick
}

func (w *punchWaits) silence(pg core.PGID) int {
	return slices.IndexFunc(w.silent, func(s silentPG) bool { return s.pg == pg })
}

func (w *punchWaits) isSilent(pg core.PGID) bool {
	i := w.silence(pg)
	return i >= 0 && w.silent[i].silent
}

// leaveLate gives up the punches cl sent before before that are not answered in time, hands each to left, and probes their
// placement groups. It reports whether those left earlier are due another try, as a silent group is tried again.
func (w *punchWaits) leaveLate(ctx *core.Context, before core.Tick, cl *chunkstore.Client, plants *purgePlants, out *chunkstore.ClientOutput, left func(*sentPunch)) (again bool) {
	for i := 0; i < len(w.sent) && !plants.waitsAlways; {
		p := w.sent[i]
		j, patience := w.silence(p.pg), PurgePatience
		if j >= 0 {
			patience = w.silent[j].patience
			if w.silent[j].silent {
				patience = 0
			}
		}
		if ctx.Now-p.at < patience || p.at >= before {
			i++
			continue
		}
		w.sent = slices.Delete(w.sent, i, i+1)
		if !plants.keepLeft {
			cl.DropPunch(p.token)
		}
		left(&p)
		if patience == 0 {
			continue
		}
		if j < 0 {
			j = len(w.silent)
			w.silent = append(w.silent, silentPG{pg: p.pg})
		}
		s := &w.silent[j]
		*s = silentPG{pg: p.pg, patience: min(2*patience, purgePatienceMax), since: ctx.Now, silent: true}
		w.next = max(w.next, ctx.Now+purgeRest*patience)
		if plants.samePatience {
			s.patience = patience
		}
		s.probing = cl.Read(ctx, probeToken(p.pg), p.file, uint64(p.index)*core.ChunkSize, core.BlockSize, out) == nil
	}
	return ctx.Now >= w.next && w.try(ctx.Now)
}

// done takes the answer to the punch of token, whatever it says, and returns the punch, false for one it does not hold.
func (w *punchWaits) done(now core.Tick, token uint64, plants *purgePlants) (p sentPunch, ok bool) {
	j := slices.IndexFunc(w.sent, func(p sentPunch) bool { return p.token == token })
	if j < 0 {
		return p, false
	}
	p = w.sent[j]
	if !plants.keepPatience {
		w.answered(now, &p)
	}
	w.sent = slices.Delete(w.sent, j, j+1)
	return p, true
}

// try ends the silence of the placement group that serves reads and is waited for the shortest, the one silent
// for longest among equals, and reports whether there is one. The next waits until this one answers a punch, or
// for as long as it would rest the purger if it does not.
func (w *punchWaits) try(now core.Tick) bool {
	var s *silentPG
	for i := range w.silent {
		if t := &w.silent[i]; t.silent && !t.probing && (s == nil || t.patience < s.patience || t.patience == s.patience && t.since < s.since) {
			s = t
		}
	}
	if s == nil {
		return false
	}
	s.silent, s.since = false, now
	w.trial, w.next = s.pg, now+(1+purgeRest)*s.patience
	return true
}

// answered takes the answer to p, whatever it says: its placement group takes punches.
func (w *punchWaits) answered(now core.Tick, p *sentPunch) {
	i := w.silence(p.pg)
	if i < 0 || w.silent[i].silent {
		return
	}
	if w.trial == p.pg {
		w.trial, w.next = core.PGID{}, now
	}
	if s := &w.silent[i]; now-p.at > PurgePatience {
		s.since = now
	} else if now-s.since > purgeCalm {
		w.silent = slices.Delete(w.silent, i, i+1)
	}
}

// probeToken names pg's probe, apart from every punch, whose token has meta.ServerToken set.
func probeToken(pg core.PGID) uint64 { return uint64(pg.Pool)<<32 | uint64(pg.Index) }

// probed takes the answer to a probe, whatever it says: its placement group serves reads.
func (w *punchWaits) probed(token uint64) {
	for i := range w.silent {
		if s := &w.silent[i]; probeToken(s.pg) == token {
			s.probing = false
		}
	}
}

// newTable has every silent group that serves reads tried at once: the table may name it another primary.
func (w *punchWaits) newTable(now core.Tick) {
	for i := range w.silent {
		if s := &w.silent[i]; s.silent && !s.probing {
			s.silent, s.since = false, now
		}
	}
	w.next = now
}
