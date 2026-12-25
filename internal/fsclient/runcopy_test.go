package fsclient

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const invCopyRead = "a read through the handle of an acknowledged copy_file_range returns the bytes it copied, or fails"

// copyAt is where a writer's copies land: past every byte the run's reads and close-to-open
// check, so a copied word, at another offset than its own, never meets them.
const copyAt = 64 << 10

// In a run with a small disk a copy lands up to copySteps steps of copyStep further, so many go where the
// file holds no data yet: a full disk takes a copy over data, and the file's first few would leave no other.
const (
	copyStep  = 16 << 10
	copySteps = 64
)

// copyRange is a copy that returned: n bytes of the writer's own words from src to dst.
type copyRange struct {
	src, dst int64
	n        int
}

// copies has r's writers copy their files' bytes and read them back.
func (r *fsRun) copies() {
	r.copying = true
	r.inv.Register(invCopyRead, func() error { return r.copyErr })
}

// copyCall copies a range of the words pr wrote to copyAt past it, or further, or reads its last copy back.
func (pr *runProc) copyCall() {
	r, rng := pr.d.r, pr.d.r.rng
	if c := pr.copied; c.n > 0 && rng.Chance(1, 2) {
		pr.backing = true
		pr.p.Read(c.dst, c.n)
		return
	}
	src := 8 * int64(rng.Below(uint64(pr.written)/8))
	n := 8 * int(rng.Range(1, min(1024, uint64(pr.written-src)/8)))
	dst := copyAt + src
	if r.fillRng != nil {
		dst += copyStep * int64(r.fillRng.Below(copySteps))
	}
	pr.copying, pr.reach, pr.took = true, r.copied[pr.ino], 0
	r.copied[pr.ino] = max(pr.reach, dst+int64(n))
	pr.p.CopyRange(src, dst, n)
}

// copyNext takes pr's last call if a copy or its read back: a read that returned must hold the
// copy's bytes, all of them unless a fault on its node cut it short or the handle holds a loss to
// report, a crash's, a refused flush's or a new session's, which may take back the size the copy
// raised: the kernel takes the committed size from another request's attributes and reads to it.
func (r *fsRun) copyNext(pr *runProc) {
	if !pr.copying && !pr.backing {
		return
	}
	op := r.hist.Ops()[pr.op]
	switch {
	case pr.copying && pr.p.Errno == 0:
		pr.copied = copyRange{int64(op.Input[1]), int64(op.Input[3]), int(op.Output[1])}
	case pr.backing && pr.p.Errno == 0 && r.copyErr == nil:
		c, got := pr.copied, pr.p.Data
		want := words(pr.id, c.src, c.n)
		k := pr.d.k
		cut := r.faulted(k, op.Invoke, op.Complete) || pr.lost || pr.owed != 0 || within(r.takes[k], pr.openAt, op.Complete)
		if len(got) > c.n || !bytes.Equal(got, want[:len(got)]) || len(got) < c.n && !cut {
			at := 0
			for at < min(len(got), c.n) && got[at] == want[at] {
				at++
			}
			r.copyErr = fmt.Errorf("client %d's read back %+v of its copy %+v returned %d bytes, the first wrong at %d", pr.client, op, c, len(got), at)
		}
	}
	pr.copying, pr.backing = false, false
}

// The adoption run writing back, its writers copying too: a copy whose bytes a crash lost from the
// buffer is never read back as the bytes before it.
func TestTheMountsAdoptionRunKeepsItsInvariantsCopying(t *testing.T) {
	seeds.Run(t, 1, 10, func(seed uint64) {
		r := newFSRun(t, seed, plants{})
		r.adopting, r.writeBack = true, true
		r.copies()
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// The copying adoption run's found seeds: 3 reads, through a handle open at a refused flush, the
// page the kernel cached before the READ after it failed, with no error (issue #30), 7 read a copy
// a crash lost from the buffer back as zeros through its adopted handle, 59 through a handle the
// mount's new session fenced while the read flushed it (issue #25), 987 resends a refused chunk
// write at a resume under the lease the node has not ended yet (issue #43), 1560 leaves a flush the
// pool refused unsent once its daemon idles past its lease (issue #232).
func TestTheMountsAdoptionRunKeepsItsInvariantsCopyingOnTheirFoundSeeds(t *testing.T) {
	runFound(t, []uint64{3, 7, 59, 987, 1560}, func(seed uint64) *fsRun {
		r := newFSRun(t, seed, plants{})
		r.adopting, r.writeBack = true, true
		r.copies()
		return r
	})
}

// The crash run, its writers copying too, writing through. A full disk refuses copies in some seeds.
func TestAMountsHistoriesKeepTheirInvariantsCopying(t *testing.T) {
	var full fullTally
	run := func(seed uint64) {
		r := newDrawnRun(t, seed, plants{})
		r.copies()
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		full.add(r)
	}
	seeds.Run(t, 1, 10, run)
	full.meet(t, 11, 1700, 1, 20, run)
}
