package ops

import (
	"fmt"
	"slices"
)

// StopV1 is the schema of `rock-solid node safe-to-stop -o json`.
const StopV1 = "rock-solid.io/safe-to-stop/v1"

// Stop is whether a node may stop: no when it holds a chunk's last clean copy, when stopping it
// leaves a metadata group, the control-plane group included, without a majority of up voters, when
// it is a control-plane voter that can read the control record while another cannot, or
// when a fact either needs was not read, each such reason given; Majority reports that one of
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
				if x.up && x.node != node {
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
