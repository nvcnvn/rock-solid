package meta

import (
	"encoding/binary"
	"fmt"
	"math"
	"slices"
)

// refuses stops the host for good when its group committed a format level above its release, as
// it could not read what that level allows, and reports whether it did.
func (h *CtlHost) refuses(level uint32, out *CtlHostOutput) bool {
	if h.release == 0 || level <= h.release || h.plant.oldLeads {
		return false
	}
	h.fail(fmt.Errorf("%w: the cluster's format level is %d, this release's %d", ErrOldRelease, level, h.release), out)
	return true
}

// committedFormat is the format level the replica applied, 0 for none or one that does not decode,
// which the leader's Control refuses.
func (h *CtlHost) committedFormat() uint32 {
	k := ctlKey(CtlFormat, nil)
	if h.shard.State().Scan(k, append(k, 0), 1, &h.scan) != nil || len(h.scan.KVs) == 0 {
		return 0
	}
	f, n := binary.Uvarint(h.scan.KVs[0].Value)
	if n <= 0 || f > math.MaxUint32 {
		return 0
	}
	return uint32(f)
}

// votersBelow reports whether a control-plane voter heard from, or named by the configuration a
// heard voter applied, has not reported a release at or above level: committing it would stop
// that voter, and a majority of them the group.
func (c *Control) votersBelow(level uint32) bool {
	if c.plant.finalizeSkipsVoters {
		return false
	}
	at := func(id uint64) bool {
		return slices.ContainsFunc(c.voters, func(v nodeState) bool {
			return v.release >= level && slices.ContainsFunc(v.reps, func(r ReplicaReport) bool { return r.ID == id })
		})
	}
	for _, v := range c.voters {
		if v.release < level {
			return true
		}
		for _, r := range v.reps {
			if slices.ContainsFunc(r.Voters, func(id uint64) bool { return !at(id) }) {
				return true
			}
		}
	}
	return false
}
