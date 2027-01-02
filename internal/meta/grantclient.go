package meta

import (
	"cmp"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// GrantClient is a client daemon's side of its node's space grants ("Space grants" in
// docs/design/file-frontend.md): what it may buffer in each pool, what it asks and reports on each
// session heartbeat, and the answers it takes.
type GrantClient struct {
	pools []clientGrant
	// session is the session of the last heartbeat.
	session uint64
	// answered is the request of the last answer taken, and from its issuer.
	answered uint64
	from     Issuer
	plant    grantClientPlants
}

// clientGrant is one pool's grant as the daemon holds it, in blocks: the grant, what it holds
// buffered, its cumulative count of blocks flushed, that count at the send of the heartbeat whose
// answer set the grant, from which the reuse budget counts, and at each heartbeat sent since; early
// once it sent a heartbeat at half the budget; refused once Buffer refused a write since the last
// heartbeat, and short while the last answer gave less than its heartbeat asked for; and its writes in the current second from at and in
// the one before.
type clientGrant struct {
	pool                     core.PoolID
	grant, buffered, flushed uint64
	since                    uint64
	sent                     []sentFlushed
	early, refused, short    bool
	at                       core.Tick
	cur, prev                uint64
}

type sentFlushed struct{ req, flushed, ask uint64 }

// grantClientPlants are the daemon-side grant bugs a test plants: a grant reused for the whole
// session lease rather than a budget, the window counted from the answer's arrival rather than its
// heartbeat's send, flushes reported since the last heartbeat rather than cumulatively, and a grant
// below what the daemon holds buffered raised to it and reused.
type grantClientPlants struct {
	wholeLease, fromReply, sinceBeat, floorReused bool
}

// PlantWholeLease plants a grant reused for the whole session lease: Buffer drops its budget
// clause. For the runs of other packages.
func (g *GrantClient) PlantWholeLease() { g.plant.wholeLease = true }

// MaxUnanswered is the most heartbeats a pool keeps the flush count of unanswered; an answer to an older one is taken for no grant.
const MaxUnanswered = 32

// grantSecond is the window a daemon's write rate is counted over.
const grantSecond = core.Tick(1_000_000)

func (g *GrantClient) of(p core.PoolID) *clientGrant {
	i, ok := slices.BinarySearchFunc(g.pools, p, func(c clientGrant, p core.PoolID) int { return cmp.Compare(c.pool, p) })
	if !ok {
		g.pools = slices.Insert(g.pools, i, clientGrant{pool: p})
	}
	return &g.pools[i]
}

// Buffer counts a write of n blocks to pool p at now and reports whether it may be buffered: within
// the grant with what is buffered, and within (1 + k) grants of flushes and buffered blocks since the
// window began. One that may not is written through.
func (g *GrantClient) Buffer(p core.PoolID, n uint64, now core.Tick) bool {
	c := g.of(p)
	c.count(n, now)
	if c.buffered+n > c.grant || !g.plant.wholeLease && c.flushed-c.since+c.buffered+n > (1+ReuseBudget)*c.grant {
		c.refused = true
		return false
	}
	c.buffered += n
	return true
}

// Adopt counts n blocks of pool p buffered under a grant of the daemon's predecessor, whose buffers outlived it:
// called before the first heartbeat, which then reports them, so that the leader leaves room for their
// flushes. They need no grant of this daemon's, and it buffers nothing more until one covers them too.
func (g *GrantClient) Adopt(p core.PoolID, n uint64) { g.of(p).buffered += n }

// Wrote counts a write of n blocks to pool p at now that was written through without asking
// Buffer, for the next heartbeat's ask.
func (g *GrantClient) Wrote(p core.PoolID, n uint64, now core.Tick) { g.of(p).count(n, now) }

// count counts n blocks written at now in the current second.
func (c *clientGrant) count(n uint64, now core.Tick) {
	if now >= c.at+grantSecond {
		c.prev = c.cur
		if now >= c.at+2*grantSecond {
			c.prev = 0
		}
		c.cur, c.at = 0, now
	}
	c.cur += n
}

// Flushed takes n buffered blocks of pool p flushed, or dropped by a flush that failed.
func (g *GrantClient) Flushed(p core.PoolID, n uint64) {
	c := g.of(p)
	c.buffered -= min(n, c.buffered)
	c.flushed += n
}

// Due reports whether a heartbeat is due at once: in a pool, the flushes since the window began
// reached half the budget, or Buffer refused a write, and no heartbeat went since. A refusal makes
// none due while the last answer fell short of its ask: a full pool is asked only once a heartbeat.
func (g *GrantClient) Due() bool {
	return slices.ContainsFunc(g.pools, func(c clientGrant) bool { return g.due(&c) })
}

func (g *GrantClient) due(c *clientGrant) bool {
	return c.refused && !c.short || !c.early && c.grant > 0 && c.flushed-c.since >= c.grant
}

// Beat appends to b, a heartbeat SessionClient.Beat filled, each pool's ask, buffered blocks, held
// grant and cumulative flush count, and the issuer of the grants held. A new session holds no grant.
func (g *GrantClient) Beat(b *SessionBeat) {
	b.Issuer = g.from
	for i := range g.pools {
		c := &g.pools[i]
		if b.Session != g.session {
			c.grant, c.since, c.sent, c.short = 0, c.flushed, c.sent[:0], false
		}
		c.early, c.refused = c.early || g.due(c), false
		flushed := c.flushed
		if g.plant.sinceBeat && len(c.sent) > 0 {
			flushed -= c.sent[len(c.sent)-1].flushed
		}
		if len(c.sent) == MaxUnanswered {
			c.sent = c.sent[:copy(c.sent, c.sent[1:])]
		}
		ask := min(WritebackBuffer, c.buffered+max(c.cur, c.prev))
		c.sent = append(c.sent, sentFlushed{b.Request, c.flushed, ask})
		b.Pools = append(b.Pools, PoolBeat{Pool: c.pool, Ask: ask, Buffered: c.buffered, Held: c.grant, Flushed: flushed})
	}
	g.session = b.Session
}

// Issuer is the leader lease the daemon last heard from.
func (g *GrantClient) Issuer() Issuer { return g.from }

// Answer takes the answer a to a heartbeat, if its request is newer than the last answer taken and
// its issuer not older than the one held: each pool's grant, its reuse budget counted from the
// heartbeat's send, and none in a pool that no longer keeps that heartbeat. A fence ends every grant. It reports whether it took a.
func (g *GrantClient) Answer(a *SessionAnswer) bool {
	if a.Request <= g.answered || cmp.Or(cmp.Compare(a.Issuer.Term, g.from.Term), cmp.Compare(a.Issuer.Start, g.from.Start)) < 0 {
		return false
	}
	g.answered, g.from = a.Request, a.Issuer
	for i := range g.pools {
		c := &g.pools[i]
		c.grant, c.early = 0, false
		j := slices.IndexFunc(c.sent, func(s sentFlushed) bool { return s.req == a.Request })
		if j < 0 {
			continue
		}
		ask := c.sent[j].ask
		c.since = c.sent[j].flushed
		if g.plant.fromReply {
			c.since = c.flushed
		}
		c.sent = c.sent[:copy(c.sent, c.sent[j+1:])]
		if a.Status == SessionFenced {
			continue
		}
		if k := slices.IndexFunc(a.Grants, func(pg PoolGrant) bool { return pg.Pool == c.pool }); k >= 0 {
			c.grant = a.Grants[k].Grant
		}
		c.short = c.grant < ask
		if g.plant.floorReused {
			c.grant = max(c.grant, c.buffered)
		}
	}
	return true
}

// Granted is pool p's grant held, what is buffered under it and the count of blocks flushed, in
// blocks. A pool only asked about stays one the heartbeats do not name.
func (g *GrantClient) Granted(p core.PoolID) (grant, buffered, flushed uint64) {
	for i := range g.pools {
		if c := &g.pools[i]; c.pool == p {
			return c.grant, c.buffered, c.flushed
		}
	}
	return 0, 0, 0
}

// Held appends each pool's grant as the daemon holds it to dst: the grant, what is buffered under
// it and the blocks flushed since the heartbeat whose answer gave it, which its reuse budget counts.
func (g *GrantClient) Held(dst []HeldGrant) []HeldGrant {
	for _, c := range g.pools {
		dst = append(dst, HeldGrant{Pool: c.pool, Grant: c.grant, Buffered: c.buffered, Flushed: c.flushed - c.since})
	}
	return dst
}

// HeldGrant is one pool's grant as GrantClient.Held gives it, in blocks.
type HeldGrant struct {
	Pool                     core.PoolID
	Grant, Buffered, Flushed uint64
}
