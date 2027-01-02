package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lsm"
)

// replayReuseWorkload runs the two replay-reuse cases one after the other, each under a
// persisted decision with a checkpoint frozen before it, so that replay would hold it again: a
// gated write mapped, then a member's write logged, each overwriting the last live blocks of a
// segment of its own; the cleaner then runs over every segment, more writes take the segments it
// freed, and the next decision settles the write. Writes, overwrites, a punch and a drop come
// between.
func replayReuseWorkload(h *harness) {
	h.inv.Off(invMove)
	h.inv.Off(invReads)
	a, b, d, big := chunk(2), chunk(3), chunk(4), chunk(1)
	overwrites := func(n int, v byte) {
		for i := range n {
			h.sync(h.write(big, 0, fill(64*core.BlockSize, v+byte(i)), 0))
		}
	}
	reuse := func(interval uint32) {
		h.clean(int(h.s.sb.SegmentCount))
		h.sync(h.write(chunk(5), 0, fill(64*core.BlockSize, byte(interval)), 0))
		h.sync(h.write(chunk(6), 0, fill(64*core.BlockSize, byte(interval)), 0))
		h.sync(h.persist(0, 1, interval+1, nil))
	}
	h.sync(h.persist(0, 1, 2, nil))
	h.sync(h.write(a, 0, fill(4*core.BlockSize, 0x11), 0))
	h.sync(h.write(d, 100, fill(3*core.BlockSize, 0x13), 0))
	h.sync(h.punch(d, core.BlockSize, core.BlockSize, 0))
	overwrites(4, 0x20)
	h.gated(a, 0, fill(4*core.BlockSize, 0x22), 2)
	h.settle()
	v := h.s.Newest(testPool, a)
	h.sync(h.drop(d, 1))
	h.s.beginCheckpoint(&h.ctx, true, &h.out)
	h.commit(a, v)
	reuse(2)
	h.sync(h.write(b, 0, fill(4*core.BlockSize, 0x12), 0))
	overwrites(4, 0x30)
	h.s.beginCheckpoint(&h.ctx, true, &h.out)
	h.sync(h.memberWrite(b, 0, 4, MakeVersion(3, 1), 0x23))
	reuse(3)
	h.s.beginCheckpoint(&h.ctx, true, &h.out)
	h.settle()
}

// replayReuseConfig checkpoints every 512 blocks of log, so that between a gated write's
// mapping and the decision that settles it no checkpoint but the one frozen before completes: the
// crash oracle holds a gated write until a decision, as replay does, and knows nothing of a
// manifest frozen after its mapping, which maps it.
func replayReuseConfig() Config {
	cfg := cleanConfig()
	cfg.Log.MaxReplayBytes = 512 * core.BlockSize
	return cfg
}

// mapsOwnCRCs is the first block the store's index maps whose bytes on disk fail the checksum its
// record's header stores, or whose header is gone or names another block: a segment or chunk slot freed and reused while
// replay would map it again.
func (h *harness) mapsOwnCRCs() error {
	var it lsm.Iter
	h.s.ix.Tree().Iter(&it)
	for ok := it.SeekGE(nil); ok; ok = it.Next() {
		e, ok := decodeExtent(it.Key(), it.Value())
		k, err := DecodeKey(it.Key())
		if !ok || e.LBA == 0 || err != nil {
			continue
		}
		for b := e.First; b < e.First+e.Count; b++ {
			crc, err := storedBlockCRC(h.s, h.disk, k.Pool, k.Chunk, e, b)
			if err == nil && core.CRC32C(h.disk.Read(e.BlockLBA(b), 1)) != crc {
				err = disklog.ErrBadChecksum
			}
			if err != nil {
				return fmt.Errorf("the index maps block %d of version %#x at %d under the header at %d: %w", b, e.Version, e.BlockLBA(b), e.Header, err)
			}
		}
	}
	return nil
}

// [property] The replay-reuse workload, crashed at each of its disk actions with no unflushed
// block landing, a seeded half of them, all of them, and all but each unflushed write, dropped or
// torn, recovers to what was acknowledged, no segment reused under a record its index needs and
// every block it maps matching its record's checksum.
func TestEveryCrashPointRecovers(t *testing.T) {
	t.Parallel()
	crashEveryAction(t, replayReuseConfig(), nil, replayReuseWorkload, true)
}

// The two replay-reuse bugs of 2026-12, planted back, each fail the crash points: a gated write
// mapped, or a member's write replay holds logged, without noting what it overwrote for the replay
// floor lets the cleaner free and reuse a segment the restarted index maps again.
func TestEveryCrashPointFindsTheReplayReuseBugs(t *testing.T) {
	t.Parallel()
	for name, p := range map[string]plants{"gated": {gatedUnnoted: true}, "member": {memberUnnoted: true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := &fatalCatcher{TB: t}
			func() {
				defer func() {
					if r := recover(); r != nil && r != errCaught {
						panic(r)
					}
				}()
				crashEveryAction(c, replayReuseConfig(), nil, func(h *harness) {
					h.plant, h.s.plant = p, p
					replayReuseWorkload(h)
				}, true)
			}()
			if c.msg == "" {
				t.Fatal("every crash point recovered")
			}
			t.Log(c.msg)
		})
	}
}
