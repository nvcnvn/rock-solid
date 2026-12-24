package ops

import (
	"slices"
	"strings"
	"testing"
)

// status names one item for each deleted volume, of the disk that waits longest, and none for a chunk left under a minute.
func TestStatusNamesTheChunkADeletedVolumeWaitsFor(t *testing.T) {
	cl := newCluster(1)
	pg := &PGName{Pool: 1, PG: 7}
	cl.node(1).Disks[0].SweepLeft = &SweepLeft{Volume: 3, Inode: 0x2a, Chunk: 4, PG: pg, ForUs: 90_000_000, Chunks: 7}
	cl.node(2).Disks[0].SweepLeft = &SweepLeft{Volume: 3, Inode: 0x2b, Chunk: 5, PG: pg, ForUs: 80_000_000, Unfound: true, Chunks: 1}
	cl.node(3).Disks[0].SweepLeft = &SweepLeft{Volume: 4, Inode: 0x2c, Chunk: 6, PG: pg, ForUs: 59_000_000, Chunks: 1}
	st := cl.status()
	text := st.Text()
	want := "deleted volume 3: disk 1 (node-1) can't free chunk 4 of inode 0x2a, for 1m30s: PG 1.7 does not serve; bring its disks back (rock-solid explain pg 1.7); 7 chunks on that disk wait so; the rest of the volume is freed meanwhile"
	if !strings.Contains(text, want) || strings.Count(text, "sweep_stalled") != 1 {
		t.Errorf("status lacks one item\n%s\nin\n%s", want, text)
	}
	if i := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "sweep_stalled" }); i < 0 || st.Now[i].Explain != "rock-solid explain pg 1.7" {
		t.Errorf("the item does not point at the placement group: %+v", st.Now)
	}
}
