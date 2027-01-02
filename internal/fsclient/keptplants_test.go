package fsclient

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// plantedFile is a file of 5000 synced bytes with a mount that keeps its buffers, as keptFile's, and the bug c plants.
func plantedFile(t *testing.T, p plants, a areaPlants, at ...int) (*mount, *file) {
	return planted(keptFile(t, 5000, at...), p, a)
}

func planted(f *file, p plants, a areaPlants) (*mount, *file) {
	h := f.c.h
	h.m.plant = p
	f.c.a.plant, f.c.a.lax = a, p != plants{} || a != areaPlants{}
	return h, f
}

// next has the daemon die between two requests and its successor take over.
func (f *file) next(session uint64) {
	a := f.c.a
	h, at := f.c.h, f.c.at
	f.c.at = nil
	st := a.stateNow()
	if session == 0 {
		session = st.session
	}
	h.takeOver(st, session)
	f.c.at = at
}

// holds says how the file, read whole through its second handle and then synced, differs from want.
func (f *file) holds(want []byte) string {
	h := f.c.h
	h.t.Helper()
	got := h.read(f.ino, f.fhs[1], 0, uint32(len(want)+20000))
	if !bytes.Equal(got, want) {
		return fmt.Sprintf("a read gives %d bytes, want %d, the first other one at %d", len(got), len(want), differ(got, want))
	}
	h.ok(h.sync(fuseproto.OpFsync, f.ino, f.fhs[1]))
	return f.stored(want)
}

// stored says how the store differs from want.
func (f *file) stored(want []byte) string {
	h := f.c.h
	if a := h.attr(f.ino); a.Size != uint64(len(want)) || !bytes.Equal(h.data[f.ino][:a.Size], want) {
		return fmt.Sprintf("the store has %d bytes, want %d, the first other one at %d", a.Size, len(want), differ(h.data[f.ino], want))
	}
	return ""
}

func differ(a, b []byte) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}

// The rules of a kept buffer whose loss takes a schedule the random runs seldom draw, each scripted: a valid file and sequence of
// calls, crashes and other nodes' calls in; what the file then holds, and that nobody is told of a loss, out. As built each holds;
// with its rule planted out each breaks:
//   - the next write of flushed bytes, sent through; a lock let go of, a truncate's drain answered and a file closed, each with the entry of
//     the bytes flushed for it still there (clearedLate);
//   - a file closed at its owner with what it owes still buffered (closedUnsettled);
//   - an entry that does not say under which ctime its writes were made (entryNoCtime), so that they outlive another node's truncate;
//   - writes of a session that ended flushed under the next (endedKept), over another node's;
//   - an append no successor's state lists (appendForgotten), in the file twice once two daemons died before its answer;
//   - an entry whose checksum covers bytes a later write changes in place (sumOverData).
func TestPlantedKeptBufferBugsBreakTheirScripts(t *testing.T) {
	fill := func(b byte, n int) []byte { return bytes.Repeat([]byte{b}, n) }
	over := func(b []byte, off int, by []byte) []byte {
		b = append(bytes.Clone(b), make([]byte, max(0, off+len(by)-len(b)))...)
		copy(b[off:], by)
		return b
	}
	lock := func(h *mount, ino, fh, owner uint64, mode uint32) {
		h.t.Helper()
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, owner, 0, wholeFile, mode, false)))
	}
	truncates := func(other *mount, ino, size uint64) {
		other.t.Helper()
		ofh := other.open(ino).Fh
		other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: ofh, Size: size}}))
	}
	drained := func(h *mount, ino uint64) {
		h.m.Drain(&h.ctx, h.ask(ino), &h.out)
		h.serve()
		h.punch(ino, h.m.key(nil, ino, meta.SlotPurge, nil))
	}
	writes := func(other *mount, ino, off uint64, b []byte) {
		other.t.Helper()
		ofh := other.open(ino).Fh
		other.ok(other.write(ino, ofh, off, b))
		other.ok(other.sync(fuseproto.OpFsync, ino, ofh))
	}
	closes := func(t *testing.T, p plants, a areaPlants) string {
		h, f := plantedFile(t, p, a)
		f.write(100, 200)
		h.release(f.ino, f.fhs[0])
		h.release(f.ino, f.fhs[1])
		f.next(0)
		if h.m.lostFiles != 0 || len(h.m.Unreported(nil)) != 0 {
			return fmt.Sprintf("a loss is told of a file that was synced and closed: %+v", h.m.losses)
		}
		return f.stored(f.want)
	}
	for _, tc := range []struct {
		name string
		p    plants
		a    areaPlants
		run  func(t *testing.T, p plants, a areaPlants) string
	}{
		{"a write sent through", plants{}, areaPlants{clearedLate: true}, func(t *testing.T, p plants, a areaPlants) string {
			h, f := plantedFile(t, p, a)
			f.write(100, 200)
			h.read(f.ino, f.fhs[1], 0, 1000)
			h.m.cfg.WriteBack = 0
			f.write(100, 200)
			f.next(0)
			return f.holds(f.want)
		}},
		{"a lock let go of", plants{}, areaPlants{clearedLate: true}, func(t *testing.T, p plants, a areaPlants) string {
			h, f := plantedFile(t, p, a)
			lock(h, f.ino, f.fhs[0], 1, fuseproto.LockWrite)
			f.write(100, 200)
			lock(h, f.ino, f.fhs[0], 1, fuseproto.LockUnlock)
			writes(otherNode(h), f.ino, 0, fill('o', 1000))
			f.next(0)
			return f.holds(over(f.want, 0, fill('o', 1000)))
		}},
		{"a drain", plants{}, areaPlants{clearedLate: true}, func(t *testing.T, p plants, a areaPlants) string {
			h, f := plantedFile(t, p, a)
			f.write(5000, 200)
			truncates(otherNode(h), f.ino, 4000)
			drained(h, f.ino)
			f.next(0)
			return f.holds(f.want[:4000])
		}},
		{"a close", plants{}, areaPlants{clearedLate: true}, closes},
		{"a close with bytes buffered", plants{closedUnsettled: true}, areaPlants{}, closes},
		{"a truncate while no daemon ran", plants{entryNoCtime: true}, areaPlants{}, func(t *testing.T, p plants, a areaPlants) string {
			h, f := plantedFile(t, p, a)
			f.write(5000, 200)
			truncates(otherNode(h), f.ino, 4000)
			f.next(0)
			drained(h, f.ino)
			return f.holds(f.want[:4000])
		}},
		{"a session that ended", plants{endedKept: true}, areaPlants{}, func(t *testing.T, p plants, a areaPlants) string {
			h, f := plantedFile(t, p, a)
			f.write(100, 200)
			writes(otherNode(h), f.ino, 0, fill('o', 1000))
			f.next(9)
			f.fhs[1] = h.openAs(f.ino, rdwr).Fh
			h.sync(fuseproto.OpFsync, f.ino, f.fhs[1]) // which reports the loss
			return f.stored(over(fill('.', 5000), 0, fill('o', 1000)))
		}},
	} {
		if got := tc.run(t, plants{}, areaPlants{}); got != "" {
			t.Errorf("%s: %s", tc.name, got)
		}
		if got := tc.run(t, tc.p, tc.a); got == "" {
			t.Errorf("%s: planted %+v %+v, it breaks nothing", tc.name, tc.p, tc.a)
		} else {
			t.Logf("%s, planted: %s", tc.name, got)
		}
	}

	for _, tc := range []struct {
		name string
		p    plants
		a    areaPlants
		run  func(f *file)
	}{
		{"an append sent again", plants{appendForgotten: true}, areaPlants{}, func(f *file) {
			f.c.call(lk(fuseproto.OpSetlkw, f.ino, f.fhs[0], 1, 0, wholeFile, fuseproto.LockWrite, false))
			f.appends = true
			f.write(0, 200)
		}},
		{"a write over kept bytes", plants{}, areaPlants{sumOverData: true}, func(f *file) {
			f.write(100, 200)
			f.write(150, 20)
		}},
	} {
		for _, planted := range []bool{false, true} {
			p, a := tc.p, tc.a
			if !planted {
				p, a = plants{}, areaPlants{}
			}
			broke, points := "", 0
			for first, more := 0, true; more && !(planted && broke != ""); first++ {
				for second := 0; ; second++ {
					_, f := plantedFile(t, p, a, first, second)
					tc.run(f)
					left := len(f.c.at)
					f.c.at = nil
					if got := f.holds(f.want); got != "" && broke == "" {
						broke = fmt.Sprintf("crashes %d and %d: %s", first, second, got)
					}
					if points++; left > 0 {
						more = left == 1
						break
					}
				}
			}
			if (broke != "") != planted || !planted && points < 20 {
				t.Errorf("%s, planted %t, %d pairs of crashes: %q", tc.name, planted, points, broke)
			}
		}
	}
}

// Each rule of the order of a kept buffer's writes planted out breaks one of the runs whose daemons keep their buffers: an entry set
// once its write is answered, before its bytes are in place or over the one before; one that goes with its bytes though the size is owed,
// as its flush is sent, before the state tells of its loss, as a commit's check fails, or never, where a predecessor's commit had
// landed; a buffer given away before its entry goes; a commit that compares no size; and the entries taken of a state that names no generation, which a daemon of the release before left.
func TestPlantedKeptBufferBugsFailTheAdoptionRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, c := range []struct {
		name string
		run  func(testing.TB, uint64, plants) *fsRun
		p    plants
		a    areaPlants
		seed uint64
		n    int
		inv  string
	}{
		{"answeredFirst", keptMixed, plants{}, areaPlants{answeredFirst: true}, 43, seeds.For(12, 40), invOwnWrites},
		{"entryFirst", keptPlain, plants{entryFirst: true}, areaPlants{}, 27, seeds.For(3, 40), invCloseToOpen},
		{"setInPlace", keptTrunc, plants{}, areaPlants{setInPlace: true}, 16, seeds.For(3, 40), invTruncCut},
		{"entryNoEnd", keptPlain, plants{entryNoEnd: true}, areaPlants{}, 1, seeds.For(10, 40), invCloseToOpen},
		{"clearedAtSend", keptPlain, plants{clearedAtSend: true}, areaPlants{}, 6, seeds.For(4, 40), invLossReported},
		{"clearedUntold", keptTrunc, plants{clearedUntold: true}, areaPlants{}, 201, seeds.For(19, 40), invLossReported},
		{"changedCommitClears", keptTrunc, plants{changedCommitClears: true}, areaPlants{}, 0, seeds.For(40, 40), invTruncCut},
		{"coveredKept", keptTrunc, plants{coveredKept: true}, areaPlants{}, 6, seeds.For(5, 40), invKept},
		{"reusedFirst", keptPlain, plants{}, areaPlants{reusedFirst: true}, 0, seeds.For(17, 40), invCloseToOpen},
		{"sizeUnchecked", keptTrunc, plants{sizeUnchecked: true}, areaPlants{}, 0, seeds.For(28, 40), invExportCheck},
		{"anyGeneration", keptMixed, plants{}, areaPlants{anyGeneration: true}, 0, seeds.For(22, 40), invAdopted},
	} {
		if !seeds.Catch(t, &budget, c.seed, c.n, func(seed uint64) (bool, error) {
			r := c.run(t, seed, c.p)
			r.areaPlant = c.a
			r.inv.Only(c.inv)
			return breaks(r.run(), c.inv)
		}) {
			t.Errorf("planted %s: the scan from seed %d broke no %q", c.name, c.seed, c.inv)
		}
	}
}
