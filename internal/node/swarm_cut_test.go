package node

import (
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const (
	swarmCutName = "x"
	// swarmCutMax is the most the cut job's file grows to, within one chunk.
	swarmCutMax = 128 << 10
)

// cutChange is a change of the cut job: a write of words of id from from to to, a truncate to from, or a punch.
type cutChange struct {
	kind     uint64
	from, to int64
	id       uint64
	lockedChange
}

func (c cutChange) String() string {
	return fmt.Sprintf("{%s of %d to %d, write %d, by mount %d under the lock of %d, lost %t}", swarmCallNames[c.kind], c.from, c.to, c.id, c.by.m.k, c.granted, c.lost())
}

// word is what the change leaves in word i, if it reaches it.
func (c *cutChange) word(i int64) (uint64, bool) {
	at := 8 * i
	switch c.kind {
	case sim.FileTruncate:
		return 0, at >= c.from
	case sim.FileWrite:
		return c.id<<32 | uint64(i), c.from <= at && at < c.to
	}
	return 0, c.from <= at && at < c.to
}

// sizes is the sizes the change may leave a file of a size of s: a write that may be lost may have been committed in part.
func (c *cutChange) sizes(s []int64) []int64 {
	var next []int64
	for _, size := range s {
		if c.lost() {
			next = append(next, size)
		}
		switch c.kind {
		case sim.FileTruncate:
			next = append(next, c.from)
		case sim.FileWrite:
			next = append(next, max(size, c.to))
			for at := c.from - c.from%sim.PageSize + sim.PageSize; c.lost() && at < c.to; at += sim.PageSize {
				next = append(next, max(size, at))
			}
		default:
			next = append(next, size)
		}
	}
	slices.Sort(next)
	return slices.Compact(next)
}

// cutFile is what the cut job's file must hold: base, a file every mount reads so, and the changes since, in the order the
// lock gave them. One that may be lost may have happened to any of its words, or not.
type cutFile struct {
	swarmLock
	base  [swarmCutMax / 8]uint64
	size  int64
	since []cutChange
	ids   uint64
}

// read checks data, the whole file as a process of mount m read it under the lock. The changes before another mount's
// are committed; once they all are, data is the new base.
func (f *cutFile) read(data []byte, m *swarmMount) error {
	sizes := []int64{f.size}
	for i := range f.since {
		sizes = f.since[i].sizes(sizes)
	}
	if !slices.Contains(sizes, int64(len(data))) {
		return fmt.Errorf("%d bytes, want one of %v after %v", len(data), sizes, f.since)
	}
	for i := range int64(len(data) / 8) {
		got := binary.LittleEndian.Uint64(data[8*i:])
		if want, ok := f.may(i, got); !ok {
			return fmt.Errorf("offset %d holding %#x, want one of %#x after %v", 8*i, got, want, f.since)
		}
	}
	if slices.ContainsFunc(f.since, func(c cutChange) bool { return c.by.m == m }) {
		return nil
	}
	f.since, f.size, f.base = nil, int64(len(data)), [swarmCutMax / 8]uint64{}
	for i := range data[:len(data)/8] {
		f.base[i] = binary.LittleEndian.Uint64(data[8*i:])
	}
	return nil
}

// kept takes the let-go of p's hold: every later reader finds its changes.
func (f *cutFile) kept(p *swarmProc) {
	for i := range f.since {
		if c := &f.since[i]; c.by == p && c.granted == p.log.granted && !c.failed {
			c.synced = true
		}
	}
}

// may reports whether word i may hold got, and what it may hold.
func (f *cutFile) may(i int64, got uint64) ([]uint64, bool) {
	var want []uint64
	for k := len(f.since) - 1; k >= 0; k-- {
		c := &f.since[k]
		v, reaches := c.word(i)
		if !reaches {
			continue
		}
		if want = append(want, v); v == got || !c.lost() {
			return want, v == got
		}
	}
	return append(want, f.base[i]), f.base[i] == got
}

const (
	cutLock = iota
	cutRead
	cutChanges
	cutLook
	cutLetGo
)

// cutNext makes the cut job's next call: under the file's lock a process reads the file whole, changes it a few times by writes, truncates and
// punches, may sync and read it again, and lets go by an unlock or its close.
func (p *swarmProc) cutNext() {
	w, l, f := p.w, &p.log, &p.w.cut
	if p.p.Fh() == 0 {
		if w.draining {
			p.closed = true
			return
		}
		p.step, p.failed = cutLock, false
		p.p.Open(swarmCutName, flagsWrite)
		return
	}
	if l.granted == 0 {
		p.step = cutLock
	}
	if !p.lockKnown() {
		return
	}
	if l.granted != 0 && !p.trusted() {
		p.step = cutLetGo
	}
	switch p.step {
	case cutLock:
		if w.draining || p.failed || p.rng.Chance(1, 8) {
			p.p.Close()
			return
		}
		p.p.Lock(true)
		p.step = cutRead
	case cutRead:
		p.p.Read(0, swarmCutMax+sim.PageSize)
		p.step = cutChanges
	case cutChanges:
		p.changeCut(f)
		if p.rng.Chance(1, 2) {
			p.step = cutLook
		}
	case cutLook:
		p.step = cutLetGo
		switch p.rng.Below(4) {
		case 0:
			p.p.Fsync()
			return
		case 1:
			p.p.Read(0, swarmCutMax+sim.PageSize)
			return
		}
		fallthrough
	case cutLetGo:
		l.letGo = true
		if f.holder == p {
			f.holder = nil
		}
		if p.rng.Chance(1, 2) {
			p.p.Close()
		} else {
			p.p.Lock(false)
		}
	}
}

// changeCut makes one change of the file, of whole words, near the size the changes before it left.
func (p *swarmProc) changeCut(f *cutFile) {
	size := f.shown()
	upTo := func(n int64) int64 { return 8 * int64(p.rng.Below(uint64(min(n, swarmCutMax))/8)) }
	c := cutChange{kind: sim.FileWrite, from: upTo(size + 2*sim.PageSize), lockedChange: p.change()}
	c.to = min(c.from+8*int64(p.rng.Range(1, 2*sim.PageSize/8)), swarmCutMax)
	switch p.rng.Below(4) {
	case 0:
		c.kind, c.from, c.to = sim.FileTruncate, upTo(size+sim.PageSize), 0
	case 1:
		if c.kind = sim.FilePunch; p.rng.Chance(1, 2) {
			c.from -= c.from % sim.PageSize
			c.to = c.from + sim.PageSize*int64(p.rng.Range(1, 4))
		}
	default:
		f.ids++
		c.id = f.ids
	}
	f.since = append(f.since, c)
	switch p.w.cutMade++; c.kind {
	case sim.FileTruncate:
		p.p.Truncate(c.from)
	case sim.FilePunch:
		p.p.Punch(c.from, c.to-c.from)
	default:
		p.p.Write(c.from, wbWords(c.id, c.from, int(c.to-c.from)))
	}
}

// shown is the file's size if no change was lost.
func (f *cutFile) shown() int64 {
	size := f.size
	for _, c := range f.since {
		switch c.kind {
		case sim.FileTruncate:
			size = c.from
		case sim.FileWrite:
			size = max(size, c.to)
		}
	}
	return size
}

func (p *swarmProc) cutTook(op sim.Op) {
	w, l, f := p.w, &p.log, &p.w.cut
	kind, ok := op.Input[0]&0xff, op.Output[0] == 0
	if !ok {
		l.lost, p.failed = true, true
	}
	for i := range f.since {
		f.since[i].heard(p, kind, ok)
	}
	switch {
	case kind == sim.FileLock && op.Input[1] == 1:
		if ok {
			f.grant(p, op)
		}
	case kind == sim.FileRead && p.trusted():
		if p.p.AttrDrop() >= l.granted {
			w.dropped++
			l.lost = true
			return
		}
		if err := f.read(p.p.Data, p.m); err != nil {
			w.fail(fmt.Errorf("client %d on mount %d, holding the cut file's lock since %d, reads %w", p.client, p.m.k, l.granted, err))
			return
		}
		w.cutReads++
	case l.letGo:
		if ok && !l.lost && !p.m.lost[p.fh] && !p.m.left(l.granted) {
			f.kept(p)
		}
		*l = logProc{}
	}
}

// readCut reads the cut job's file through each mount, from what its kernel holds and again from the disks.
func (w *swarmRun) readCut() error {
	for _, m := range w.mounts {
		p := m.procs[0]
		if err := w.report(p, swarmCutName); err != nil {
			return err
		}
		if err := w.do(p, probeWithin, "last open of the cut file", func(p *sim.Process) { p.Open(swarmCutName, flagsRead) }); err != nil {
			return err
		}
		for range 2 {
			if err := w.do(p, probeWithin, "last read of the cut file", func(p *sim.Process) { p.Read(0, swarmCutMax+sim.PageSize) }); err != nil {
				return err
			}
			if err := w.cut.read(p.p.Data, m); err != nil {
				return fmt.Errorf("%s: at %d mount %d's last read of the cut file finds %w", invSwarmCalls, w.s.Time(), m.k, err)
			}
			m.kern.DropCache(w.inos[swarmCutName])
		}
		if err := w.do(p, probeWithin, "last close of the cut file", (*sim.Process).Close); err != nil {
			return err
		}
	}
	return nil
}

// A change let go of by an unlock that succeeded is there for the next holder, whatever becomes of its mount since; one whose
// mount left before that unlock may be lost.
func TestACutLetGoOfIsSureThoughItsMountDiesLater(t *testing.T) {
	for _, c := range []struct {
		name string
		left core.Tick
		sure bool
	}{{"left after the unlock", 500, true}, {"left before it", 150, false}} {
		w := &swarmRun{}
		near, far := &swarmMount{w: w, k: 0, lost: map[uint64]bool{}}, &swarmMount{w: w, k: 1}
		p := &swarmProc{w: w, m: near, fh: 7}
		p.log = logProc{granted: 100, letGo: true}
		w.cut.size = 80
		w.cut.since = []cutChange{{kind: sim.FileTruncate, from: 8, lockedChange: p.change()}}
		if !c.sure {
			near.leaves = []core.Tick{c.left}
		}
		p.cutTook(sim.Op{Complete: 200, Input: [sim.OpWords]uint64{sim.FileLock}})
		near.leaves = []core.Tick{c.left}
		if err := w.cut.read(make([]byte, 80), far); (err != nil) != c.sure {
			t.Errorf("%s: the truncate is missing at 600: %v", c.name, err)
		}
	}
}
