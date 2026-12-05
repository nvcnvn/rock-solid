package meta

import (
	"encoding/binary"
	"fmt"
	"math"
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
