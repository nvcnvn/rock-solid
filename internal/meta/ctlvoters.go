package meta

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// voterSets is what the control-plane group committed of its own voters, by node: those fenced,
// whose lost log a voter holding a log recorded and that asked it after (FenceCommitted in
// models/voters), and those deleted, whose node confirmed the delete. Each is sorted. addrs are the
// addresses, by node, of the voters a replacement added, which no voter's -voters need name, as
// given or as an operator corrected them since, a deleted voter's dropped. removed are the voters,
// by node, that reported their removal and are neither deleted nor fenced since: each awaits its
// deletion, however many failovers it is silent across.
type voterSets struct {
	fenced, deleted []uint32
	addrs           []voterAddr
	removed         []Replica
}

// voterAddr is a control-plane voter's address, host:port.
type voterAddr struct {
	node uint32
	addr string
}

func voterSetsKey() []byte { return ctlKey(CtlVoters, nil) }

// A voter-sets record: the fenced nodes, then the deleted ones, each a count and the nodes,
// uvarints, then, when there are any addresses or removed voters, the addresses' count and each node
// and address, then, when there are any, the removed voters' count and each node and replica ID.
func appendVoterSets(dst []byte, s *voterSets) []byte {
	dst = appendNodes(appendNodes(dst, s.fenced), s.deleted)
	if len(s.addrs) == 0 && len(s.removed) == 0 {
		return dst
	}
	dst = binary.AppendUvarint(dst, uint64(len(s.addrs)))
	for _, a := range s.addrs {
		dst = appendBytes(binary.AppendUvarint(dst, uint64(a.node)), []byte(a.addr))
	}
	if len(s.removed) == 0 {
		return dst
	}
	dst = binary.AppendUvarint(dst, uint64(len(s.removed)))
	for _, r := range s.removed {
		dst = binary.AppendUvarint(binary.AppendUvarint(dst, uint64(r.Node)), r.ID)
	}
	return dst
}

func decodeVoterSets(v []byte) (voterSets, error) {
	d := decoder{b: v}
	s := voterSets{fenced: d.nodes(nil), deleted: d.nodes(nil)}
	if len(d.b) != 0 {
		for n := d.count(); n > 0 && !d.bad; n-- {
			node := d.uvarint()
			a := voterAddr{node: uint32(node), addr: string(d.bytes())}
			d.bad = d.bad || node > math.MaxUint32 || a.addr == "" || len(s.addrs) > 0 && s.addrs[len(s.addrs)-1].node >= a.node
			s.addrs = append(s.addrs, a)
		}
		if len(d.b) != 0 {
			for n := d.count(); n > 0 && !d.bad; n-- {
				node := d.uvarint()
				r := Replica{Node: uint32(node), ID: d.uvarint()}
				d.bad = d.bad || node > math.MaxUint32 || len(s.removed) > 0 && s.removed[len(s.removed)-1].Node >= r.Node
				s.removed = append(s.removed, r)
			}
			d.bad = d.bad || len(s.removed) == 0
		}
		d.bad = d.bad || len(s.addrs) == 0 && len(s.removed) == 0
	}
	if d.bad || len(d.b) != 0 || !sortedUnique(s.fenced) || !sortedUnique(s.deleted) {
		return voterSets{}, ErrMalformed
	}
	return s, nil
}

func sortedUnique(s []uint32) bool {
	for i := 1; i < len(s); i++ {
		if s[i-1] >= s[i] {
			return false
		}
	}
	return true
}

func insertNode(s []uint32, n uint32) []uint32 {
	if i, ok := slices.BinarySearch(s, n); !ok {
		return slices.Insert(s, i, n)
	}
	return s
}

// Fenced appends the control-plane voters the committed state holds fenced.
func (c *Control) Fenced(dst []uint32) []uint32 { return append(dst, c.voterSets.fenced...) }

// fence stages, for the next Txn, a fence of each node in nodes the committed state does not
// hold fenced: a voter's report shows it recorded each, then answered its ask with no log.
func (c *Control) fence(nodes []uint32) {
	if c.plant.noFence {
		return
	}
	for _, n := range nodes {
		if _, ok := slices.BinarySearch(c.voterSets.fenced, n); !ok {
			c.stagedFence = insertNode(c.stagedFence, n)
		}
	}
}

// voterDeleted stages, for the next Txn, the deletion of the voter on node, whose deletion is
// durable.
func (c *Control) voterDeleted(node uint32) {
	if _, ok := slices.BinarySearch(c.voterSets.deleted, node); !ok {
		c.stagedDeleted = insertNode(c.stagedDeleted, node)
	}
}

// voterRemoved stages, for the next Txn, voter x's report of its removal, unless the committed
// state holds it already, deleted or fenced.
func (c *Control) voterRemoved(x Replica) {
	if c.awaitsDeletion(x.Node) || slices.Contains(c.voterSets.deleted, x.Node) || slices.Contains(c.voterSets.fenced, x.Node) {
		return
	}
	if i, ok := slices.BinarySearchFunc(c.stagedRemoved, x.Node, cmpRemoved); !ok {
		c.stagedRemoved = slices.Insert(c.stagedRemoved, i, x)
	}
}

func cmpRemoved(r Replica, node uint32) int { return cmp.Compare(r.Node, node) }

// awaitsDeletion reports whether the committed state holds that the voter on node reported its
// removal and is neither deleted nor fenced since.
func (c *Control) awaitsDeletion(node uint32) bool {
	_, ok := slices.BinarySearchFunc(c.voterSets.removed, node, cmpRemoved)
	return ok
}

// Deleted appends the control-plane voters the committed state holds deleted.
func (c *Control) Deleted(dst []uint32) []uint32 { return append(dst, c.voterSets.deleted...) }

// voterOps appends the write of the voter sets with the staged fences and deletions to a Txn
// giving n.
func (c *Control) voterOps(ops []Op, n *ctlState) []Op {
	n.voterSets = c.voterSets
	if len(c.stagedFence) == 0 && len(c.stagedDeleted) == 0 && c.stagedAddr == nil && len(c.stagedRemoved) == 0 {
		return ops
	}
	if a := c.stagedAddr; a != nil {
		i, found := slices.BinarySearchFunc(c.voterSets.addrs, a.node, cmpAddr)
		n.voterSets.addrs = slices.Clone(c.voterSets.addrs)
		if found {
			n.voterSets.addrs[i] = *a
		} else {
			n.voterSets.addrs = slices.Insert(n.voterSets.addrs, i, *a)
		}
	}
	n.voterSets.fenced = slices.Clone(c.voterSets.fenced)
	for _, f := range c.stagedFence {
		n.voterSets.fenced = insertNode(n.voterSets.fenced, f)
	}
	n.voterSets.deleted = slices.Clone(c.voterSets.deleted)
	for _, d := range c.stagedDeleted {
		n.voterSets.deleted = insertNode(n.voterSets.deleted, d)
	}
	n.voterSets.addrs = slices.DeleteFunc(slices.Clone(n.voterSets.addrs), func(a voterAddr) bool {
		_, deleted := slices.BinarySearch(n.voterSets.deleted, a.node)
		return deleted
	})
	n.voterSets.removed = slices.Clone(c.voterSets.removed)
	for _, x := range c.stagedRemoved {
		if i, ok := slices.BinarySearchFunc(n.voterSets.removed, x.Node, cmpRemoved); !ok {
			n.voterSets.removed = slices.Insert(n.voterSets.removed, i, x)
		}
	}
	n.voterSets.removed = slices.DeleteFunc(n.voterSets.removed, func(x Replica) bool {
		_, deleted := slices.BinarySearch(n.voterSets.deleted, x.Node)
		_, fenced := slices.BinarySearch(n.voterSets.fenced, x.Node)
		return deleted || fenced
	})
	return append(ops, Put(voterSetsKey(), appendVoterSets(nil, &n.voterSets)))
}

// settleFences drops the staged fences, deletions and removals the committed state holds.
func (c *Control) settleFences() {
	settled := func(s []uint32) func(uint32) bool {
		return func(n uint32) bool {
			_, ok := slices.BinarySearch(s, n)
			return ok
		}
	}
	c.stagedFence = slices.DeleteFunc(c.stagedFence, settled(c.voterSets.fenced))
	c.stagedDeleted = slices.DeleteFunc(c.stagedDeleted, settled(c.voterSets.deleted))
	c.stagedRemoved = slices.DeleteFunc(c.stagedRemoved, func(x Replica) bool {
		return c.awaitsDeletion(x.Node) || settled(c.voterSets.deleted)(x.Node) || settled(c.voterSets.fenced)(x.Node)
	})
	if a := c.stagedAddr; a != nil {
		if i, ok := slices.BinarySearchFunc(c.voterSets.addrs, a.node, cmpAddr); ok && c.voterSets.addrs[i] == *a {
			c.stagedAddr = nil
		}
	}
}

func cmpAddr(a voterAddr, node uint32) int { return cmp.Compare(a.node, node) }

// voterAddr is the committed address of the control-plane voter on node, as a replacement added it.
func (c *Control) voterAddr(node uint32) (string, bool) {
	if i, ok := slices.BinarySearchFunc(c.voterSets.addrs, node, cmpAddr); ok {
		return c.voterSets.addrs[i].addr, true
	}
	return "", false
}

// setVoterAddr stages addr, host:port, as the address of the voter on node of the control-plane
// group, group, in place of the one a replacement gave it, so a voter added at a wrong address, or
// moved since, is reached again: a swap stuck on its learner's address finishes, where otherwise
// every voter is restarted with -voters naming it. It needs no plan to complete, as the stuck swap
// is what it ends. The voter is one the group's plan names and that holds a committed address,
// since -voters, which the dialer takes first, names every other. It waits on no other change but
// a replacement or another address staged; an address the committed state holds already is taken,
// as a resend of one that committed.
func (c *Control) setVoterAddr(group uint64, node uint32, addr string) error {
	g, ok := c.group(group)
	if !ok {
		return errors.New("meta: the shard map holds no control-plane group yet")
	}
	if _, err := netip.ParseAddrPort(addr); err != nil {
		return fmt.Errorf("meta: the voter's address: %w", err)
	}
	held, has := c.voterAddr(node)
	switch {
	case has && held == addr && c.stagedAddr == nil:
		return nil
	case c.stagedCtl != nil || c.stagedAddr != nil:
		return errors.New("meta: a replacement or another address change is staged: retry once it commits")
	case !slices.ContainsFunc(g.Voters, func(v Replica) bool { return v.Node == node }):
		return fmt.Errorf("meta: node %d is not a voter of the control-plane group's plan", node)
	case !has:
		return fmt.Errorf("meta: node %d holds no address a replacement gave: its peers dial it at their -voters", node)
	}
	c.stagedAddr = &voterAddr{node: node, addr: addr}
	return nil
}

// VoterAddr is the address of the control-plane voter on node the group's applied state holds, as
// a replacement added it, the zero value for none.
func (h *CtlHost) VoterAddr(node uint32) netip.AddrPort {
	if h.shard == nil {
		return netip.AddrPort{}
	}
	s, _ := h.appliedVoters()
	if i, ok := slices.BinarySearchFunc(s.addrs, node, cmpAddr); ok {
		ap, _ := netip.ParseAddrPort(s.addrs[i].addr)
		return ap
	}
	return netip.AddrPort{}
}

// VoterAddrs appends the committed addresses of the control-plane voters a replacement added, by node.
func (c *Control) VoterAddrs(dst []NodeAddr) []NodeAddr {
	for _, a := range c.voterSets.addrs {
		ap, _ := netip.ParseAddrPort(a.addr)
		dst = append(dst, NodeAddr{a.node, ap})
	}
	return dst
}

// appliedVoters is the voter sets of the group's applied state, none if it holds no record. One that
// does not decode, as a newer build's or a damaged one, is part of a control record the voter cannot
// read: an error, with the sets as last read, on which the voter answers no deletion round.
func (h *CtlHost) appliedVoters() (voterSets, error) {
	k := voterSetsKey()
	if err := h.shard.State().Scan(k, append(k, 0), 1, &h.scan); err != nil {
		return h.voters, err
	}
	if len(h.scan.KVs) == 0 {
		h.voters = voterSets{}
		return h.voters, nil
	}
	s, err := decodeVoterSets(h.scan.KVs[0].Value)
	if err != nil {
		return h.voters, fmt.Errorf("meta: the applied ctl/voters: %w", err)
	}
	h.voters = s
	return s, nil
}

// fencedRecords appends the peers the host durably recorded acting on a message of, that then
// asked it with no log: the fences it reports to the Control. A record not yet durable is left out,
// as a crash before its write lands forgets it.
func (r *records) fencedRecords(dst []uint32) []uint32 {
	for _, p := range r.peers {
		if p.log == 0 && p.heard && p.durableIn(r) {
			dst = append(dst, p.node)
		}
	}
	return dst
}

// replaceVoter stages the control-plane group's entry with the fenced voter on node f swapped for
// x, and x's address, once the group is out of any plan, f is a voter of the applied configuration
// the group holds fenced, x's node and replica ID were never a voter's nor its node a storage
// node's, x's ID is its node's as each voter's is (a ctl voter's Raft ID is its node ID), and no
// removed voter awaits its deletion, unless fenced since: replacements go one at a time, so no two
// removed voters each wait on the other, and a fenced one holds no record to wait on. A replacement the committed state holds already is taken, as a resend of one
// that committed.
func (h *CtlHost) replaceVoter(f uint32, x Replica, addr string) error {
	c := h.ctl
	g, ok := c.group(h.group)
	if !ok {
		return errors.New("meta: the shard map holds no control-plane group yet")
	}
	if done, _ := c.replaced(h.group, f, x); done {
		if i, ok := slices.BinarySearchFunc(c.voterSets.addrs, x.Node, cmpAddr); ok && c.voterSets.addrs[i].addr == addr {
			return nil
		}
	}
	if c.stagedAddr != nil && c.stagedCtl == nil {
		return errors.New("meta: an address change is staged: retry once it commits")
	}
	_, cs := h.shard.Applied()
	if c.stagedMap != nil || c.stagedCtl != nil || len(cs.VotersOutgoing)+len(cs.Learners)+len(cs.LearnersNext) != 0 || len(g.Voters) != len(cs.Voters) ||
		slices.ContainsFunc(g.Voters, func(v Replica) bool { return !slices.Contains(cs.Voters, v.ID) }) {
		return errors.New("meta: the control-plane group's configuration is changing: wait for its plan to complete")
	}
	if _, err := netip.ParseAddrPort(addr); err != nil {
		return fmt.Errorf("meta: the new voter's address: %w", err)
	}
	i := slices.IndexFunc(g.Voters, func(v Replica) bool { return v.Node == f })
	switch {
	case i < 0:
		return fmt.Errorf("meta: node %d is not a voter of the control-plane group", f)
	case !slices.Contains(c.voterSets.fenced, f):
		return fmt.Errorf("meta: node %d is not fenced: start it again on an empty disk under its node ID, where it is refused and fenced", f)
	case x.ID <= g.LastID || slices.Contains(c.voterSets.fenced, x.Node) || slices.Contains(c.voterSets.deleted, x.Node) ||
		slices.ContainsFunc(g.Voters, func(v Replica) bool { return v.Node == x.Node }):
		return fmt.Errorf("meta: node %d, replica %d: the group had it, or an ID up to %d, as a voter: give the new voter a node ID never used", x.Node, x.ID, g.LastID)
	case slices.ContainsFunc(g.Voters, func(v Replica) bool { return v.ID-uint64(v.Node) != x.ID-uint64(x.Node) }):
		return fmt.Errorf("meta: replica %d: a control-plane voter's replica ID is its node ID, %d", x.ID, x.Node)
	case slices.ContainsFunc(c.nodes, func(n nodeState) bool { return n.id == x.Node }) || slices.ContainsFunc(c.disks, func(d DiskEntry) bool { return d.Node == x.Node }):
		return fmt.Errorf("meta: node %d is a storage node's: give the new voter a node ID no daemon has", x.Node)
	}
	for _, ns := range [...][]nodeState{c.voters, c.removed} {
		for _, v := range ns {
			if slices.ContainsFunc(v.reps, func(r ReplicaReport) bool { return r.Group == h.group && r.Removed }) &&
				!slices.Contains(c.voterSets.deleted, v.id) && !slices.Contains(c.voterSets.fenced, v.id) {
				return fmt.Errorf("meta: node %d, a removed voter, awaits its deletion: replace one voter at a time", v.id)
			}
		}
	}
	ng := *g
	ng.Voters = append(slices.Delete(slices.Clone(g.Voters), i, i+1), x)
	ng.LastID = x.ID
	if !ng.freshAfter(g, true) {
		return ErrReplicaIDs
	}
	c.stagedCtl, c.stagedAddr = &ng, &voterAddr{node: x.Node, addr: addr}
	return nil
}

// withStagedCtl is the committed shard map with the staged control-plane group's entry in place
// of its own, so whatever else commits before it, it changes no other group's; a staged entry no
// longer fresh after the committed one is dropped.
func (c *Control) withStagedCtl() *ShardMap {
	i := slices.IndexFunc(c.smap.Groups, func(g Group) bool { return g.ID == c.stagedCtl.ID })
	if i < 0 || !c.stagedCtl.freshAfter(&c.smap.Groups[i], true) {
		c.stagedCtl = nil
		return &c.smap
	}
	m := ShardMap{Groups: slices.Clone(c.smap.Groups)}
	m.Groups[i] = *c.stagedCtl
	return &m
}

// overCommitted is the staged map m with each group's entry that is no longer fresh after the
// committed one, because another change of that group committed since m was staged, put back to the
// committed entry, so a staged map never writes an older entry over a newer one.
func (c *Control) overCommitted(m *ShardMap) *ShardMap {
	var out *ShardMap
	for i := range m.Groups {
		old, ok := c.group(m.Groups[i].ID)
		if !ok || m.Groups[i].freshAfter(old, ok) {
			continue
		}
		if out == nil {
			out = &ShardMap{Groups: slices.Clone(m.Groups)}
		}
		out.Groups[i] = *old
	}
	if out == nil {
		return m
	}
	return out
}

// replaced reports whether the committed state holds x in place of the voter on node f; it waits
// while any replacement is staged.
func (c *Control) replaced(group uint64, f uint32, x Replica) (done, waits bool) {
	if c.stagedCtl != nil || c.stagedAddr != nil {
		return false, true
	}
	g, ok := c.group(group)
	return ok && slices.Contains(g.Voters, x) && !slices.ContainsFunc(g.Voters, func(v Replica) bool { return v.Node == f }), false
}

// EachVoterAddr calls fn with each control-plane voter's node and address the committed state
// holds, as a replacement added it.
func (c *Control) EachVoterAddr(fn func(node uint32, addr string)) {
	for _, a := range c.voterSets.addrs {
		fn(a.node, a.addr)
	}
}

// StagedReplacement is the control-plane group's voters, appended to dst, and the new voter's
// address, as a replacement the Control took stages them before they commit; ok is false while
// none is staged.
func (c *Control) StagedReplacement(dst []Replica) (_ []Replica, addr string, ok bool) {
	if c.stagedCtl == nil {
		return dst, "", false
	}
	if c.stagedAddr != nil {
		addr = c.stagedAddr.addr
	}
	return append(dst, c.stagedCtl.Voters...), addr, true
}

// EachRemovedVoter calls fn with each control-plane voter whose last report says a plan removed its
// replica, a report the Control keeps until the committed state holds the voter deleted, however
// long it is silent: its node and replica ID, when the report came (0 when this leader never heard
// it, the voter being one the committed record holds removed), and whether the leader tells it,
// or would once it reports again, to delete itself, its plan being complete.
func (c *Control) EachRemovedVoter(fn func(node uint32, id uint64, heard core.Tick, told bool)) {
	for _, ns := range [...][]nodeState{c.voters, c.removed} {
		for _, v := range ns {
			for j, r := range v.reps {
				if r.Removed {
					var one [1]ReplicaRef
					fn(v.id, r.ID, v.heard, len(c.deletes(v.reps[j:j+1], false, one[:0])) > 0)
				}
			}
		}
	}
}
