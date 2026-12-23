package meta

import (
	"encoding/binary"
	"fmt"
	"math"
	"slices"
)

// laterFormat is the entry format of the release after this one's, level 2, which holds Txns as entryFormat
// does: no build writes it yet, and only tests run a replica of that release.
const laterFormat = verdictFormat + 1

// newestFormat is the newest entry format a build of release decodes.
func newestFormat(release uint32) byte {
	if release > 1 {
		return laterFormat
	}
	return verdictFormat
}

// SetFormat gives the replica the cluster's format level as its node learned it.
func (s *Shard) SetFormat(level uint32) { s.format = max(s.format, level) }

// txnFormat is the format the replica writes an entry of Txns in: the newest it decodes that the level it
// learned allows, as a voter still on the release before, or rolled back to it, would halt at a newer one.
func (s *Shard) txnFormat() byte {
	if s.newest >= laterFormat && (s.format > 1 || s.writeUngated) {
		return laterFormat
	}
	return entryFormat
}

// PlantWriteUngated plants a replica that writes its release's formats whatever the level, for the runs of other packages.
func (s *Shard) PlantWriteUngated() { s.writeUngated = true }

// LastFormat is the format of the newest entry in the replica's log, 0 for none, for the runs of other packages.
func (s *Shard) LastFormat() byte {
	last, _ := s.log.LastIndex()
	if es, err := s.log.Entries(last, last+1, 1<<20); err == nil && len(es) > 0 && len(es[0].Data) > 0 {
		return es[0].Data[0]
	}
	return 0
}

// refuses gives the replica the format level its group committed, and stops the host for good when that is above
// its release, as it could not read what that level allows, and reports whether it did.
func (h *CtlHost) refuses(level uint32, out *CtlHostOutput) bool {
	h.shard.SetFormat(level)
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
