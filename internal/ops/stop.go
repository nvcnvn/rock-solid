package ops

import (
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// StopV1 is the schema of `rock-solid node safe-to-stop -o json`.
const StopV1 = "rock-solid.io/safe-to-stop/v1"

// Stop is whether a node may stop: no when it holds a chunk's last clean copy, when stopping it
// leaves a metadata group, the control-plane group included, without a majority of up voters, when
// it is a control-plane voter that can read the control record while another cannot, or
// when another node that should be up did not answer or a fact either needs was not read, each such reason given; Majority reports that one of
// them is a group's majority, which maintenance -force never passes.
type Stop struct {
	Schema   string   `json:"schema" name:"no"`
	Node     uint32   `json:"node"`
	Safe     bool     `json:"safe"`
	Reasons  []string `json:"reasons" name:"no"`
	Majority bool     `json:"majority"`
}

// SafeToStop answers whether node may stop, from the facts st was assessed from.
func (st *Status) SafeToStop(node uint32) Stop {
	s := Stop{Schema: StopV1, Node: node, Reasons: []string{}}
	no := func(format string, a ...any) { s.Reasons = append(s.Reasons, fmt.Sprintf(format, a...)) }
	switch {
	case st.State == NotEnoughRead:
		no("not enough was read to trust the cluster map: no control-plane voter answered and the nodes read hold fewer than half its disks")
	case st.Map.From == "none":
		no("no cluster map was read")
	case !slices.ContainsFunc(st.Nodes, func(n NodeStatus) bool { return n.Node == node }):
		no("%s is no node of the cluster: no node read names it", NodeName(node))
	case st.Map.From == "table":
		no("no control-plane voter was read that can read the control record, so the metadata groups' voters are unknown")
	}
	for _, id := range st.Silent() {
		if id != node {
			no("%s did not answer, so it may be down too: ask again in a few seconds; if it still does not, bring it back first or, if it runs, ask from a machine that reaches its admin port", NodeName(id))
		}
	}
	for _, p := range st.PGs {
		if !slices.ContainsFunc(p.Members, func(m PGMember) bool { return m.Node == node && m.Mark == "up" }) {
			continue
		}
		switch {
		case !p.Known:
			no("PG %d.%d: its copies are unknown, its primary and the leader unread or the PG %s", p.Pool, p.PG, p.State)
		case !slices.ContainsFunc(p.Members, func(m PGMember) bool { return m.Node != node && m.Mark == "up" && !m.Short && !m.Rebuilding }):
			no("PG %d.%d: %s holds its last clean copy", p.Pool, p.PG, NodeName(node))
		}
	}
	for _, g := range st.Groups {
		if g.unread && slices.Contains(g.reads, node) {
			no("%s: %s can read the control record and another voter cannot; mend that voter first, as its voter_cannot_read line in status says", groupName(g), NodeName(node))
		}
		for _, half := range g.seats {
			if !slices.ContainsFunc(half, func(x seat) bool { return x.node == node }) {
				continue
			}
			up := 0
			for _, x := range half {
				if x.up && x.node != node && !slices.ContainsFunc(st.Nodes, func(n NodeStatus) bool { return n.Node == x.node && n.Mark == "maintenance" }) {
					up++
				}
			}
			if 2*up <= len(half) {
				s.Majority = true
				no("%s: stopping %s leaves %d of %d voters up, no majority", groupName(g), NodeName(node), up, len(half))
			}
		}
	}
	s.Safe = len(s.Reasons) == 0
	return s
}

// Silent is each control-plane voter and each node the cluster map has up that did not answer this read. One that stopped
// reads up until the leader misses its heartbeats, up to node_down_after later, so its mark alone says nothing yet.
func (st *Status) Silent() []uint32 {
	var ids []uint32
	for _, n := range st.Nodes {
		if !n.Read && n.Node != 0 && (n.Mark == "up" || n.Mark == "disk down" || st.CtlVoter(n.Node)) {
			ids = append(ids, n.Node)
		}
	}
	return ids
}

// CtlVoter reports whether node is a voter of the control-plane group.
func (st *Status) CtlVoter(node uint32) bool {
	return slices.ContainsFunc(st.Groups, func(g GroupStatus) bool {
		return g.Control && slices.ContainsFunc(g.Voters, func(v Voter) bool { return v.Node == node })
	})
}

// Unanswered is a node that gives this collector no answer, and Clock the clock of the control-plane leader on node Leader as it
// was as the first read since ended; Leader is 0 until one was.
type Unanswered struct {
	Node, Leader uint32
	Clock        core.Tick
}

// StillUnanswered is the Unanswered of nodes, which gave no answer in reads, after last, the read before's.
func StillUnanswered(last []Unanswered, nodes []uint32, reads []Read) []Unanswered {
	f := newView(&Input{Reads: reads}).leaderRead()
	// A node asked after the leader, once another address timed out say, may have stopped since the leader answered.
	var sent, got core.Tick
	for _, r := range reads {
		if got = max(got, r.Got); r.Facts == f {
			sent = r.Sent
		}
	}
	var us []Unanswered
	for _, node := range nodes {
		u := Unanswered{Node: node}
		if i := slices.IndexFunc(last, func(u Unanswered) bool { return u.Node == node }); i >= 0 {
			u = last[i]
		}
		if f != nil && (u.Leader != f.Node.ID || f.Node.BootUs < u.Clock) {
			u.Leader, u.Clock = f.Node.ID, f.Node.BootUs+got-sent
		}
		us = append(us, u)
	}
	return us
}

// leaderRead is the answer v.leader came in, nil for none.
func (v *view) leaderRead() *Facts {
	i := slices.IndexFunc(v.read, func(f *Facts) bool { return f.Leader != nil && f.Leader == v.leader })
	if i < 0 {
		return nil
	}
	return v.read[i]
}

// onItsWay is how long after a node stopped the leader may still take a heartbeat it sent.
const onItsWay = core.Tick(1_000_000)

// unheard reports whether node, one of Input.Unanswered, may have stopped: the control-plane leader read did not hear from it
// since it stopped answering this collector. Both are times on the leader's own clock: with its machine paused that clock
// stands still, and every age it reports is short by the pause.
func (v *view) unheard(st *Status, node uint32) bool {
	i := slices.IndexFunc(v.in.Unanswered, func(u Unanswered) bool { return u.Node == node })
	if i < 0 {
		return false
	}
	u, f := v.in.Unanswered[i], v.leaderRead()
	if f == nil || f.Node.ID != u.Leader {
		return true
	}
	for _, d := range v.leader.Disks {
		if !d.NotHeard && v.diskNode(d.Disk) == node && f.Node.BootUs > u.Clock+onItsWay+d.HeardAgeUs {
			return false
		}
	}
	// A voter with no disk sends no heartbeat, but its support of the leader lapses sooner than this.
	if f.Node.BootUs < u.Clock+chunkstore.NodeDownAfter {
		return true
	}
	for _, g := range st.Groups {
		for _, half := range g.seats {
			if g.Control && slices.ContainsFunc(half, func(x seat) bool { return x.node == node && x.up }) {
				return false
			}
		}
	}
	return true
}

// OnlySilent reports whether nothing but nodes that may have just stopped keeps st from Healthy.
func (st *Status) OnlySilent() bool {
	return st.State != Healthy && !slices.ContainsFunc(st.Now, func(it Item) bool { return it.State != Healthy && it.Rule != "node_silent" })
}
