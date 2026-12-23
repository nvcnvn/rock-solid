package fsclient

import "github.com/nvcnvn/rock-solid/internal/core"

// succeeds reports whether the node's session table shows the mount's predecessor gone, if it has
// one. From then on the mount names that table, or the one its node holds as it starts with none, so
// nothing lands late of a session its node knew gone.
func (g *Mount) succeeds() bool {
	prev := g.history.Previous
	if prev == 0 && g.session != g.resumed {
		prev = g.resumed
	}
	t := g.tab
	switch {
	case g.entered != 0 || g.plant.succeedsUnseen:
		return true
	case t == nil:
		return prev == 0 && g.session != g.resumed
	case prev == 0 && g.session == g.resumed && !t.Older(g.session, g.resumedInc-1):
		return false
	case prev != 0 && !t.Fenced(prev) && prev < g.session:
		return false
	}
	g.entered = t.Version
	return true
}

// txnFloor is the session table's version the mount's Txns and Reads name.
func (g *Mount) txnFloor() uint64 { return max(g.floor, g.entered) }

// start is the incarnation this mount runs session under: a fence starts a new session, whose
// first is 1.
func (g *Mount) start(session uint64) uint64 {
	if session == g.resumed {
		return g.resumedInc
	}
	return 1
}

// SessionHistory is when a mount took its session, the session before it, 0 for none, and when
// the mount learned an owner fenced that one, 0 if it never did, as when it resumed it.
type SessionHistory struct {
	Took     core.Tick
	Previous uint64
	Fenced   core.Tick
}

// lose marks the mount's session fenced at now: it holds no lease again.
func (g *Mount) lose(now core.Tick) {
	g.fenced, g.dead, g.until, g.deadAt = g.session, g.session, 0, now
}

// History is the mount's session history.
func (g *Mount) History() SessionHistory { return g.history }

// Fenced is the session an owner refused as fenced since the last call, 0 if none: the node starts
// a new one.
func (g *Mount) Fenced() uint64 {
	s := g.fenced
	g.fenced = 0
	return s
}
