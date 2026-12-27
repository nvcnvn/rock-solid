package meta

import (
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// nodeWait is until when a voter that started, or lost touch with most of its nodes, sizes no pool, as a live node may not have told it of its
// drives since. After a loss live nodes are back seconds apart, as each connection tries again after pauses that grow with the loss.
type nodeWait struct {
	until core.Tick
	// since is when the nodes the voter lost last spoke, 0 once they are back, and known how many it heard before that.
	since core.Tick
	known int
	// touched is how long in all the voter heard its nodes since it began to wait, however often the wait started again.
	touched core.Tick
	// first is since of the loss the wait began with: a node back from neither of two losses in a row is as late as after one long one.
	first core.Tick
}

// lost starts the wait again: for as long as the nodes were silent, two reports' time at least and what a live node may take at most.
func (w *nodeWait) lost(now core.Tick) {
	w.until = max(w.until, now+min(max(now-min(w.since, now), heardWithin), doubtFor))
}

// over reports whether the voter waits no more, which it does once it heard its nodes for DoubtMost in all: nodes that come and go for ever hold
// back no pool for ever.
func (w *nodeWait) over(now core.Tick) bool {
	return now >= w.until || w.touched >= chunkstore.DoubtMost
}

// look judges, each time hearing does, whether the voter hears its nodes, which it does not as it starts: near of the all that spoke within NodeDownAfter spoke lately. Half of
// them silent for longer leave all, so since stays until one is back.
func (w *nodeWait) look(was, now lease.Time, near, all int) {
	first, stood := was.Boot == 0, was.Boot != 0 && !lately(now.Boot, was.Boot)
	if first || stood || near == 0 || 2*near < all {
		if w.since == 0 {
			w.since = now.Boot
			if stood {
				w.since = was.Boot
			} else if w.known > 0 {
				w.since -= heardWithin
			}
			if w.first == 0 || w.since >= w.until {
				w.first = w.since
			}
			w.since = w.first
		}
		w.lost(now.Boot)
		return
	}
	if w.since == 0 || all >= w.known {
		w.since, w.known = 0, all
	}
	if now.Boot >= w.until {
		w.touched = 0
	} else {
		w.touched += min(now.Boot-was.Boot, now.Raw-was.Raw)
	}
}

// back notes a node heard for the first time or after NodeDownAfter of silence, the first of those the voter lost.
func (w *nodeWait) back(now core.Tick) {
	if w.since != 0 {
		w.lost(now)
		w.since = 0
	}
}

// deaf reports whether no node spoke to this voter lately.
func (h *CtlHost) deaf(now core.Tick) bool {
	return !slices.ContainsFunc(h.nodes, func(n heardNode) bool { return lately(now, n.heard) })
}

// yetToSpeak says why a pool waits for nodes nothing names, and what to do before the command is run again, "" when it does not.
func (h *CtlHost) yetToSpeak() (why, do string) {
	now := h.ctl.now
	switch {
	case h.deaf(now):
		return "the leader hears no storage node, and those that run may have new drives", "start the nodes or mend their network to the leader, then "
	case !h.wait.over(now):
		return fmt.Sprintf("the leader started or lost touch with the nodes and waits %d s more for each to speak, as one may have new drives", (h.wait.until-now+999_999)/1_000_000), ""
	}
	return "", ""
}
