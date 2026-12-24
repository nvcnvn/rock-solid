package meta

import (
	"cmp"
	"encoding/binary"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

const (
	// PurgeRetry is how long a purger waits before it tries an entry it left again, unless PurgeAgain has it
	// try sooner.
	PurgeRetry = core.Tick(10_000_000)
	// purgeLeft bounds the left entries a purger remembers: one past it is tried again on every pass.
	purgeLeft = 4096
	// purgeUnread bounds the entries a purger remembers that do not decode.
	purgeUnread = 256
)

// leftKey names a purge entry in its group.
type leftKey struct {
	volume uint32
	inode  uint64
}

func entryAt(key []byte) leftKey {
	return leftKey{decodePurgeKey(key).volume, binary.BigEndian.Uint64(key[len(key)-8:])}
}

func (a leftKey) compare(b leftKey) int {
	return cmp.Or(cmp.Compare(a.volume, b.volume), cmp.Compare(a.inode, b.inode))
}

// LeftWhy is why a purger left a punch's entry on the list: its placement group did not answer in time, or does
// not serve; no disk that is up holds the chunk's newest copy; or it refused the punch, as with no space.
type LeftWhy uint8

const (
	LeftSilent LeftWhy = iota
	LeftUnfound
	LeftRefused
)

// leftPurge is an entry a purger left on the list, models/purge's PurgeSkip: the first of its chunks whose
// punch was not answered OK in time, that punch's place among the entry's, and why; since when the entry waits so, when the purger
// tries it again, and when it last read it.
type leftPurge struct {
	at              leftKey
	pool            core.PoolID
	chunk           uint32
	step            uint64
	why             LeftWhy
	since, due, saw core.Tick
}

func searchLeft(left []leftPurge, at leftKey) (int, bool) {
	return slices.BinarySearchFunc(left, at, func(l leftPurge, at leftKey) int { return l.at.compare(at) })
}

func (p *purger) leftAt(at leftKey) (int, bool) { return searchLeft(p.left, at) }

// dropLeft returns left without the entry at, if it holds it.
func dropLeft(left []leftPurge, at leftKey) []leftPurge {
	if i, ok := searchLeft(left, at); ok {
		return slices.Delete(left, i, i+1)
	}
	return left
}

func (p *purger) inFlight(token uint64) int {
	return slices.IndexFunc(p.flight, func(f purgeFlight) bool { return f.token == token })
}

// waits reports whether p left the entry at and is not to try it yet.
func (p *purger) waits(now core.Tick, at leftKey) bool {
	i, ok := p.leftAt(at)
	if ok {
		p.left[i].saw = now
	}
	return ok && now < p.left[i].due
}

// leave takes the entry p is at out of its run and remembers it.
func (p *purger) leave(now core.Tick, remember int) {
	l := p.why
	l.at, l.pool = entryAt(p.run[p.at].key), p.pool
	l.since, l.due, l.saw = now, now+PurgeRetry, now
	if p.answered {
		l.due = 0
	}
	if i, ok := p.leftAt(l.at); ok {
		l.since = p.left[i].since
		p.left[i] = l
	} else if len(p.left) < remember {
		p.left = slices.Insert(p.left, i, l)
	}
	p.run = slices.Delete(p.run, p.at, p.at+1)
	if p.at < len(p.run) {
		p.run[p.at].apart = true
	}
	p.step, p.leaving = 0, false
}

// cannotRead remembers at, an entry that does not decode, which stays on the list, and what it frees is not known.
// It is no longer the one p may have left for a chunk.
func (p *purger) cannotRead(now core.Tick, at leftKey) {
	p.left = dropLeft(p.left, at)
	if i, ok := searchLeft(p.unread, at); ok {
		p.unread[i].saw = now
	} else if len(p.unread) < purgeUnread {
		p.unread = slices.Insert(p.unread, i, leftPurge{at: at, since: now, saw: now})
	}
}

// forget drops the left and unread entries that a whole pass, and PurgeRetry before it, did not read: they are gone from
// the list by another way than a purge, as with their volume.
func (p *purger) forget() {
	gone := func(l leftPurge) bool { return l.saw+PurgeRetry < p.passAt }
	p.left, p.unread = slices.DeleteFunc(p.left, gone), slices.DeleteFunc(p.unread, gone)
}

// PunchLeft tells the purger that its host gave up the punch sent under token, and will not send it again, for
// why. The purger leaves the punch's entry on the
// list and goes on with the others.
func (sv *Server) PunchLeft(token uint64, why LeftWhy) {
	for i := range sv.purgers {
		p := &sv.purgers[i]
		j := p.inFlight(token)
		if j < 0 {
			continue
		}
		step := p.flight[j].step
		if !p.leaving || step < p.why.step {
			p.why = leftPurge{step: step, chunk: uint32(p.run[p.at].work.Chunk(step)), why: why}
		}
		p.leaving, p.answered = true, p.leaving && p.answered
		p.flight = slices.Delete(p.flight, j, j+1)
		return
	}
}

// PurgeAgain has group's purger try the entries it left, or is about to leave, now: a placement group that did not
// answer does, or a new placement table came.
func (sv *Server) PurgeAgain(group uint64) {
	for i := range sv.purgers {
		if p := &sv.purgers[i]; p.group == group && (len(p.left) > 0 || p.leaving) {
			p.answered = p.leaving
			for j := range p.left {
				p.left[j].due = 0
			}
			sv.wake(group)
		}
	}
}

// PurgeLeft is a file whose purge waits for one of its chunks, why, for how long, and how many files wait so.
type PurgeLeft struct {
	Volume, Chunk uint32
	Inode         uint64
	Pool          core.PoolID
	Why           LeftWhy
	For           core.Tick
	Files         int
}

// OldestLeft is the file whose purge the purger of group left waiting the longest for a chunk; false when it left none.
func (sv *Server) OldestLeft(ctx *core.Context, group uint64) (PurgeLeft, bool) {
	return sv.oldest(ctx, group, func(p *purger) []leftPurge { return p.left })
}

// OldestUnread is the file whose purge entry the purger of group has found the longest that it cannot read.
func (sv *Server) OldestUnread(ctx *core.Context, group uint64) (PurgeLeft, bool) {
	return sv.oldest(ctx, group, func(p *purger) []leftPurge { return p.unread })
}

func (sv *Server) oldest(ctx *core.Context, group uint64, list func(*purger) []leftPurge) (p PurgeLeft, ok bool) {
	i := slices.IndexFunc(sv.purgers, func(p purger) bool { return p.group == group })
	if i < 0 {
		return p, false
	}
	left := list(&sv.purgers[i])
	if len(left) == 0 {
		return p, false
	}
	old := slices.MinFunc(left, func(a, b leftPurge) int { return cmp.Compare(a.since, b.since) })
	return PurgeLeft{Volume: old.at.volume, Inode: old.at.inode, Chunk: old.chunk, Pool: old.pool, Why: old.why,
		For: ctx.Now - min(old.since, ctx.Now), Files: len(left)}, true
}
