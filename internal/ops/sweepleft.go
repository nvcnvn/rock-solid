package ops

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// SweepLeft is the chunk of a deleted volume that its disk's sweep left longest: the chunk and its PG, for how
// long, why, as PurgeLeft has it, and how many chunks of the volume the disk's latest pass left.
type SweepLeft struct {
	Volume  uint32    `json:"volume"`
	Inode   uint64    `json:"inode"`
	Chunk   uint32    `json:"chunk"`
	PG      *PGName   `json:"pg,omitempty"`
	ForUs   core.Tick `json:"for_us"`
	Unfound bool      `json:"unfound"`
	Refused bool      `json:"refused"`
	Chunks  uint32    `json:"chunks"`
}

// sweepsLeft is an item for each deleted volume with a chunk some disk could not free for purgeStallAfter, which
// names the one that waits longest.
func (v *view) sweepsLeft() (items []Item) {
	type left struct {
		node, disk uint32
		*SweepLeft
	}
	var oldest []left
	for _, f := range v.read {
		for i := range f.Disks {
			l := left{f.Node.ID, f.Disks[i].Disk, f.Disks[i].SweepLeft}
			if l.SweepLeft == nil || us(l.ForUs) < purgeStallAfter {
				continue
			}
			if j := slices.IndexFunc(oldest, func(o left) bool { return o.Volume == l.Volume }); j < 0 {
				oldest = append(oldest, l)
			} else if l.ForUs > oldest[j].ForUs {
				oldest[j] = l
			}
		}
	}
	slices.SortFunc(oldest, func(a, b left) int { return cmp.Compare(a.Volume, b.Volume) })
	for _, l := range oldest {
		text := fmt.Sprintf("deleted volume %d: disk %d (%s) can't free chunk %d of inode %#x, for %s: %s", l.Volume, l.disk, NodeName(l.node), l.Chunk, l.Inode,
			us(l.ForUs).Round(time.Second), v.leftWhy(l.PG, l.Unfound, l.Refused, l.node))
		if l.Chunks > 1 {
			text += fmt.Sprintf("; %d chunks on that disk wait so", l.Chunks)
		}
		explain := explainNode(l.node)
		if l.PG != nil {
			explain = "rock-solid explain pg " + pgNames([]PGName{*l.PG})
		}
		items = append(items, item("sweep_stalled", text+"; the rest of the volume is freed meanwhile", explain))
	}
	return items
}
