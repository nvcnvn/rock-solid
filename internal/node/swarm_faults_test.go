package node

import (
	"fmt"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// The fault kinds a swarm run draws.
const (
	faultKill = iota
	faultMachine
	faultStore
	faultVoter
	faultLink
	faultPart
	faultRestart
	swarmFaults
)

var faultNames = [swarmFaults]string{"daemon killed", "machine dies", "storage node crashes", "voter crashes", "link lost", "voter cut off", "everything restarts"}

// fault is one fault of a plan: at at of the run's faults, or at the first moment a process of a
// mount's waits for a call after it, up to a second on. Its target is a mount of the first two kinds,
// node 5 or 6 for a storage node, a voter or, as 3, the leader, which one cut off loses the other two but no
// other node; a link's is a node of linkEnds and peer the other. A restart with power kills every node's daemon and machine, else only the daemons.
type fault struct {
	at           core.Tick
	kind         int
	target, peer int
	power        bool
	// down is how long the target is away, and after how long into the call an aimed fault comes.
	down  core.Tick
	aimed bool
	after core.Tick
}

// linkEnds are the nodes a lost link may lie between: the voters, the storage nodes and the client's.
var linkEnds = [...]uint32{1, 2, 3, 4, 5, 6, swarmClient}

func (f fault) String() string {
	s := fmt.Sprintf("%9.3f s: %s", float64(f.at)/1e6, faultNames[f.kind])
	switch f.kind {
	case faultKill, faultMachine:
		s += fmt.Sprintf(", mount %d", f.target)
	case faultStore:
		s += fmt.Sprintf(", node %d", f.target)
	case faultVoter, faultPart:
		if f.target == leaderTarget {
			s += ", the leader"
		} else {
			s += fmt.Sprintf(", node %d", f.target+firstVoter)
		}
	case faultLink:
		s += fmt.Sprintf(", nodes %d and %d", linkEnds[f.target], linkEnds[f.peer])
	case faultRestart:
		if f.power {
			s += " after a power loss"
		}
	}
	if f.kind != faultMachine && !f.power {
		s += fmt.Sprintf(", for %.3f s", float64(f.down)/1e6)
	}
	if f.aimed {
		s += fmt.Sprintf(", %d us into a call", f.after)
	}
	return s
}

const leaderTarget = 3

func drawFault(rng *core.Rand, kind int, at core.Tick) fault {
	f := fault{at: at, kind: kind, aimed: rng.Chance(3, 4), after: core.Tick(rng.Below(1500))}
	switch kind {
	case faultKill, faultMachine:
		f.target = int(rng.Below(swarmMounts))
		if f.down = core.Tick(rng.Range(100_000, uint64(longestShort))); rng.Chance(1, 2) {
			f.down = core.Tick(rng.Range(11_000_000, 25_000_000))
		}
	case faultStore:
		f.target, f.down = firstStore+1+int(rng.Below(2)), core.Tick(rng.Range(100_000, 12_000_000))
	case faultVoter:
		if f.target, f.down = leaderTarget, core.Tick(rng.Range(300_000, 5_000_000)); rng.Chance(1, 2) {
			f.target = int(rng.Below(3))
		}
	case faultPart:
		if f.target, f.down = leaderTarget, core.Tick(rng.Range(5_000_000, 30_000_000)); rng.Chance(1, 4) {
			f.target = int(rng.Below(3))
		}
	case faultLink:
		f.target = int(rng.Below(uint64(len(linkEnds))))
		f.peer = (f.target + 1 + int(rng.Below(uint64(len(linkEnds)-1)))) % len(linkEnds)
		f.down = core.Tick(rng.Range(500_000, 15_000_000))
	case faultRestart:
		f.down, f.power = core.Tick(rng.Range(100_000, uint64(longestShort))), rng.Chance(1, 2)
	}
	return f
}

// strike makes the plan's next fault once it is due.
func (w *swarmRun) strike() {
	now := w.s.Time()
	if w.next == len(w.draw.plan) || now < w.begun+w.draw.plan[w.next].at || now < w.dueAt {
		return
	}
	f := w.draw.plan[w.next]
	if w.dueAt == 0 && f.aimed && now < w.begun+f.at+1_000_000 {
		if w.calling(f) {
			w.dueAt = now + f.after
		}
		return
	}
	w.next, w.dueAt = w.next+1, 0
	if !w.hit(f) {
		return
	}
	w.fired[f.kind]++
	if w.lastK >= 0 && now < w.lastAt+pairWithin {
		w.pairs[w.lastK][f.kind]++
	}
	w.lastK, w.lastAt = f.kind, now
}

// calling reports whether a process waits for a call, one of the target's if f's is a mount.
func (w *swarmRun) calling(f fault) bool {
	for k, m := range w.mounts {
		if (f.kind > faultMachine || k == f.target) && w.s.Node(m.node).Up() && m.calling() {
			return true
		}
	}
	return false
}

// hit makes f, and reports whether it took effect: a node that is down already takes none.
func (w *swarmRun) hit(f fault) bool {
	switch f.kind {
	case faultKill:
		return w.down(w.mounts[f.target].node, f.down)
	case faultMachine:
		return w.reboot(w.mounts[f.target].node)
	case faultStore:
		return w.down(uint32(f.target), f.down)
	case faultVoter:
		v := w.voter(f)
		return v >= 0 && w.down(uint32(v)+firstVoter, f.down)
	case faultPart:
		v, cut := w.voter(f), false
		for i := range w.vs {
			if v >= 0 && i != v {
				cut = w.cutLink(uint32(v)+firstVoter, uint32(i)+firstVoter, f.down) || cut
			}
		}
		return cut
	case faultLink:
		return w.cutLink(linkEnds[f.target], linkEnds[f.peer], f.down)
	}
	hit := false
	for _, id := range linkEnds {
		if f.power {
			hit = w.reboot(id) || hit
		} else {
			hit = w.down(id, f.down) || hit
		}
	}
	return hit
}

// voter is the voter f is aimed at, -1 for a leader when there is none.
func (w *swarmRun) voter(f fault) int {
	if f.target == leaderTarget {
		return w.nodesRun.leader()
	}
	return f.target
}

// cutLink cuts the link of nodes a and b for d, or keeps one that is cut so for at least d, and reports whether it cut
// one between two nodes that run.
func (w *swarmRun) cutLink(a, b uint32, d core.Tick) bool {
	heal := w.s.Time() + d
	for i := range w.cuts {
		if c := &w.cuts[i]; c.a == a && c.b == b || c.a == b && c.b == a {
			c.healAt = max(c.healAt, heal)
			return false
		}
	}
	w.s.Partition(a, b, false)
	w.cuts = append(w.cuts, cut{a, b, heal})
	return w.s.Node(a).Up() && w.s.Node(b).Up()
}

// down kills node id's daemon for d, false if it is down.
func (w *swarmRun) down(id uint32, d core.Tick) bool {
	if !w.s.Node(id).Up() {
		return false
	}
	w.crash(id, d, w.s.Time()+d)
	return true
}

// reboot has node id's machine die, false if its daemon is down.
func (w *swarmRun) reboot(id uint32) bool {
	if !w.s.Node(id).Up() {
		return false
	}
	if id < firstStore {
		if v := w.vs[id-firstVoter]; v.h != nil {
			v.h.Close()
			v.h = nil
		}
	}
	for _, m := range w.mounts {
		if m.node == id {
			w.machineDied(m)
			m.held = false
		}
	}
	w.s.Reboot(id)
	return true
}
