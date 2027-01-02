package chunkstore

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// passRestarted is pass, checking first, once per boot, that a store serving again after a restart
// maps the run's chunks only to blocks that match their records' checksums.
func (f *faultRun) passRestarted(d int, acts []core.Action) {
	if st := f.c.reps[d].Store(); f.c.boots[d] > 1 && f.checked[d] != f.c.boots[d] && st.Serving() {
		f.checked[d] = f.c.boots[d]
		if err := f.mapsOwnCRCs(d); err != nil {
			f.fail(invReuse, err)
		}
	}
	f.pass(d, acts)
}

// mapsOwnCRCs is the first block of the run's chunks node n's index maps whose bytes, a rotted bit
// put back, fail the checksum its record's header stores, or whose header is no longer there or names another block: a
// segment or chunk slot freed and reused while replay would map it again.
func (f *faultRun) mapsOwnCRCs(n int) error {
	st := f.c.reps[n].Store()
	for _, ch := range f.chunks {
		for b := range uint16(core.BlocksPerChunk) {
			e, ok := st.Index().Lookup(f.pg().Pool, ch, b)
			if !ok || e.LBA == 0 {
				continue
			}
			crc, err := storedBlockCRC(st, f.c.s.Node(uint32(n)).Disk(0), f.pg().Pool, ch, e, b)
			if err == nil && core.CRC32C(f.block(n, ch, b)) != crc {
				err = disklog.ErrBadChecksum
			}
			if err != nil {
				return fmt.Errorf("disk %d restarted maps block %d of %v at %d under the header at %d: %w", f.c.ids[n], b, ch, e.BlockLBA(b), e.Header, err)
			}
		}
	}
	return nil
}

// storedBlockCRC is the checksum the record header of extent e, chunk c's, stores for block b, read off disk d
// as Store.verify reads it.
func storedBlockCRC(st *Store, d *sim.Disk, pool core.PoolID, c core.ChunkID, e Extent, b uint16) (uint32, error) {
	offset := uint32(uint64(e.Header) % uint64(st.sb.SegmentBlocks))
	want := disklog.Entry{Kind: disklog.EntryWrite, Pool: pool, Chunk: c, Version: e.Version, First: b, Count: 1}
	if slot, ok := st.ix.slotOf(e); ok {
		want.Kind = disklog.EntrySlot
		want.Segment, want.Slot, _ = st.sb.SlotOf(slot)
	}
	at := uint32(e.BlockLBA(b) - e.Header)
	crcs, hb, err := disklog.BlocksCRCs(d.Read(e.Header, 1), st.sb.LogID, offset, &want, at)
	if errors.Is(err, disklog.ErrTruncated) && hb > 1 {
		crcs, _, err = disklog.BlocksCRCs(d.Read(e.Header, uint64(hb)), st.sb.LogID, offset, &want, at)
	}
	if err != nil {
		return 0, err
	}
	return core.GetCRC32C(crcs), nil
}

// A cleaner that frees a segment or chunk slot replay would map again, the floor rule planted off,
// has a restarted store map a chunk to blocks another write reused, which the faults run's check of
// a restarted store's maps against their records' checksums catches, on disks with chunk
// slots, or the store's own, which panics, as it frees such a slot twice: no other check of the run sees it. A freed segment, which one run in 30 or fewer shows, is
// TestTheCleanerKeepsWhatAGatedWriteOverwroteUntilTheFloorPassesIt's.
func TestAPlantedFreePastTheReplayFloorFailsTheFaultsRun(t *testing.T) {
	t.Parallel()
	if n := seeds.For(12, 200); !seeds.Catch(t, nil, 0, n, func(seed uint64) (caught bool, err error) {
		defer func() {
			if p := recover(); p != nil {
				if !strings.Contains(fmt.Sprint(p), "refused a chunk slot the index freed") {
					panic(p)
				}
				caught = true
			}
		}()
		_, err = runFaultsWith(t, seed, 2, 24, &faultPlant{invReuse, func(c *rcluster) {
			c.storePlants.freePastFloor = true
			for _, r := range c.reps {
				r.Store().plant = c.storePlants
			}
		}}, slotDisks, true, nil, true)
		return breaks(err, invReuse)
	}) {
		t.Fatalf("%d seeds from 0 kept %q", n, invReuse)
	}
}
