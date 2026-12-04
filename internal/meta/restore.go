package meta

import (
	"errors"
	"fmt"
)

// ErrNodesReport refuses a restore while a node still reports: a replica of a group the restore
// drops runs on until its node stops, and its purger would free chunks the restored metadata names.
var ErrNodesReport = errors.New("meta: nodes still report to the control plane; stop every storage node and client first")

// RestoreGroups stages the shard map with each data group replaced by a new, empty one over the same
// range, under an ID past every group's, with no voters, so placement boots it as the first data
// group; it returns the highest ID the map held. It refuses with ErrNodesReport while a node was
// heard within NodeDownAfter, as of the last begin.
func (c *Control) RestoreGroups() (uint64, error) {
	if len(c.nodes) > 0 {
		return 0, fmt.Errorf("%w: %d heard within node_down_after", ErrNodesReport, len(c.nodes))
	}
	if len(c.smap.Groups) < 2 {
		return 0, errors.New("meta: the shard map has no data group to restore")
	}
	var top uint64
	for _, g := range c.smap.Groups {
		top = max(top, g.ID)
	}
	m := ShardMap{Groups: []Group{c.smap.Groups[0]}}
	for i, g := range c.smap.Groups[1:] {
		m.Groups = append(m.Groups, Group{ID: top + 1 + uint64(i), Start: g.Start})
	}
	return top, c.SetShardMap(&m)
}

// restored reports whether the committed map holds only data groups past top, which a restore
// that returned top committed.
func (c *Control) restored(top uint64) bool {
	for _, g := range c.smap.Groups[1:] {
		if g.ID <= top {
			return false
		}
	}
	return true
}
