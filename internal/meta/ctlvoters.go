package meta

import (
	"fmt"
	"slices"
)

// voterSets is what the control-plane group committed of its own voters, by node: those fenced,
// whose lost log a voter holding a log recorded and that asked it after (FenceCommitted in
// models/voters), and those deleted, whose node confirmed the delete. Each is sorted.
type voterSets struct {
	fenced, deleted []uint32
}

func voterSetsKey() []byte { return ctlKey(CtlVoters, nil) }

// A voter-sets record: the fenced nodes, then the deleted ones, each a count and the nodes,
// uvarints.
func appendVoterSets(dst []byte, s *voterSets) []byte {
	return appendNodes(appendNodes(dst, s.fenced), s.deleted)
}

func decodeVoterSets(v []byte) (voterSets, error) {
	d := decoder{b: v}
	s := voterSets{fenced: d.nodes(nil), deleted: d.nodes(nil)}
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

// Deleted appends the control-plane voters the committed state holds deleted.
func (c *Control) Deleted(dst []uint32) []uint32 { return append(dst, c.voterSets.deleted...) }

// voterOps appends the write of the voter sets with the staged fences and deletions to a Txn
// giving n.
func (c *Control) voterOps(ops []Op, n *ctlState) []Op {
	n.voterSets = c.voterSets
	if len(c.stagedFence) == 0 && len(c.stagedDeleted) == 0 {
		return ops
	}
	n.voterSets.fenced = slices.Clone(c.voterSets.fenced)
	for _, f := range c.stagedFence {
		n.voterSets.fenced = insertNode(n.voterSets.fenced, f)
	}
	n.voterSets.deleted = slices.Clone(c.voterSets.deleted)
	for _, d := range c.stagedDeleted {
		n.voterSets.deleted = insertNode(n.voterSets.deleted, d)
	}
	return append(ops, Put(voterSetsKey(), appendVoterSets(nil, &n.voterSets)))
}

// settleFences drops the staged fences and deletions the committed state holds.
func (c *Control) settleFences() {
	settled := func(s []uint32) func(uint32) bool {
		return func(n uint32) bool {
			_, ok := slices.BinarySearch(s, n)
			return ok
		}
	}
	c.stagedFence = slices.DeleteFunc(c.stagedFence, settled(c.voterSets.fenced))
	c.stagedDeleted = slices.DeleteFunc(c.stagedDeleted, settled(c.voterSets.deleted))
}

// appliedVoters is the voter sets of the group's applied state, none if it holds no record; one
// that does not decode, which only a bug writes, is an error, on which the host halts.
func (h *CtlHost) appliedVoters() (voterSets, error) {
	k := voterSetsKey()
	if err := h.shard.State().Scan(k, append(k, 0), 1, &h.scan); err != nil || len(h.scan.KVs) == 0 {
		return voterSets{}, err
	}
	s, err := decodeVoterSets(h.scan.KVs[0].Value)
	if err != nil {
		return voterSets{}, fmt.Errorf("meta: the applied ctl/voters: %w", err)
	}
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
