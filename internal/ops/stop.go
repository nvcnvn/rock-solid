package ops

import (
	"fmt"
	"slices"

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

// Unanswered is a node that has given this collector no answer since Since, on the collector's clock.
type Unanswered struct {
	Node  uint32
	Since core.Tick
}

// unheard reports whether node, one of Input.Unanswered, may have stopped: the control-plane leader read did not hear from it
// since it stopped answering this collector.
func (v *view) unheard(st *Status, node uint32) bool {
	i := slices.IndexFunc(v.in.Unanswered, func(u Unanswered) bool { return u.Node == node })
	if i < 0 {
		return false
	}
	since := v.in.Unanswered[i].Since
	r := slices.IndexFunc(v.in.Reads, func(r Read) bool { return r.Facts != nil && r.Facts.Leader != nil && r.Facts.Leader == v.leader })
	if r < 0 {
		return true
	}
	f, waited := v.in.Reads[r].Facts, int64(v.in.Reads[r].Sent)-int64(since)
	// A slewed clock counts an age up to a quarter short.
	heard := func(age core.Tick) bool { return int64(age+age/4+f.AgeUs) < waited }
	for _, d := range v.leader.Disks {
		if !d.NotHeard && v.diskNode(d.Disk) == node && heard(d.HeardAgeUs) {
			return false
		}
	}
	// A voter with no disk sends no heartbeat, but its support of the leader lapses within a failover.
	if waited < Failover.Microseconds() {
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
