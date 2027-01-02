package fsclient

import (
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// keptMounts has every mount of these tests that buffers writes, a scripted one's or a random run's daemon, buffer them in
// a kept area, which checks each entry against what the machine holds: go test ./internal/fsclient -kept. A
// successor finds the area's entries void, as one does a state of another generation.
var keptMounts = flag.Bool("kept", false, "buffer writes in a checked kept area")

// area is a kept area that records what the machine does to it, beside the mount's replies and calls, in log, and checks
// that no buffer is freed while an entry names it, no entry names bytes of a buffer freed, and no
// two files' entries one buffer.
type area struct {
	core.BufPool
	t testing.TB
	// machine is the one that uses the area, m the one it saw last: a new one finds every entry void.
	machine func() *Machine
	m       *Machine
	entries map[uint32]Entry
	places  int
	free    []uint32
	next    uint32
	log     []string
	// told is the handles of each state written in the middle of a step, appends the appends it lists, and
	// unreported whether the last names a file's loss. onSet sees each entry as it is set.
	told       [][]Handle
	appends    [][]Append
	unreported bool
	onSet      func(*Entry)
	// quiet records nothing, as a random run's, whose state onState writes.
	quiet   bool
	onState func()
	// point is called before each store, and state, once a test follows it (follow), the mount's as last written, which
	// each pass then writes before its replies, as Mount.Flush does.
	point func()
	state *keptState
	// noted, fell and rose are called, if set, after each store, at a daemon's death and as its successor starts.
	noted, fell, rose func()
	// gen is the generation entries are set under, gens each one's, and last the highest ever drawn.
	gen, last uint64
	gens      map[uint32]uint64
	// mem is the buffers' memory, which a successor's area lies in too, and taken is set in that one until its machine is there,
	// whose entries are those of before (succeed).
	mem   []byte
	taken bool
	// plant is what the area does wrong, and lax has it check nothing, as a run with a bug planted breaks its rules.
	plant areaPlants
	lax   bool
	// late are the stores a plant has wait, and asked each entry as the machine last set it.
	late []func()
	// both counts the entries set of two chunks.
	both  int
	asked map[uint32]Entry
	sums  map[uint32]uint32
	// failing has the next state written in the middle of a step fail, and failed is set once it did, after which the area must
	// stay as it is.
	failing, failed bool
}

// keptState is what a successor takes of the mount's state.
type keptState struct {
	gen, session uint64

	handles    []Handle
	locks      []Lock
	appends    []Append
	unreported []Unreported
}

func (a *area) stateNow() *keptState {
	a.current()
	return &keptState{a.gen, a.m.cfg.Session, a.m.Handles(nil), a.m.Locks(nil), a.m.Appends(nil), a.m.Unreported(nil)}
}

// NewGeneration has a successor find the entries of before void once a state names the new one (kept).
func (a *area) NewGeneration() {
	a.at()
	a.gen++
	a.last = max(a.last, a.gen)
	a.made()
}

func (a *area) at() {
	if a.failed {
		a.t.Errorf("a store to the area, or a state, after a failed write of the state")
	}
	if a.point != nil {
		a.point()
	}
}

// made is a point after a store, for a random run alone: a script counts the points before each.
func (a *area) made() {
	if a.quiet {
		a.at()
	}
}

// flushed writes the state after a step that changed it.
func (a *area) flushed() {
	if a.state != nil && !a.failed && (a.m.unsavedAppend() || a.m.changed) {
		a.at()
		a.m.changed, a.state = false, a.stateNow()
		a.note("state")
	}
}

func newArea(t testing.TB, bytes, places int) *area {
	return areaIn(t, make([]byte, bytes), places)
}

// areaIn is an area with no entry whose buffers lie in mem.
func areaIn(t testing.TB, mem []byte, places int) *area {
	return &area{BufPool: &sim.Pool{Pool: core.NewPool([][]byte{mem}, 0)}, mem: mem, t: t, places: places, entries: map[uint32]Entry{}, gens: map[uint32]uint64{}, sums: map[uint32]uint32{}, asked: map[uint32]Entry{}}
}

func (a *area) current() {
	if m := a.machine(); a.taken && m != nil {
		a.m, a.taken = m, false
	} else if a.m != m {
		a.m, a.entries, a.asked, a.free, a.next = m, map[uint32]Entry{}, map[uint32]Entry{}, nil, 0
	}
}

func (a *area) note(s string) {
	if !a.quiet {
		a.log = append(a.log, s)
	}
	if a.noted != nil {
		a.noted()
	}
}

func (a *area) Set(e *Entry) bool {
	a.t.Helper()
	a.current()
	if e.Index == 0 {
		switch {
		case len(a.free) > 0:
			e.Index, a.free = a.free[0], a.free[1:]
		case int(a.next) < a.places:
			a.next++
			e.Index = a.next
		default:
			a.note("full")
			return false
		}
	}
	for _, s := range e.Spans {
		if s.Buf == core.NoBuf || a.lax {
			continue
		}
		held := uint64(len(a.Bytes(s.Buf)))
		if e.Ino == 0 || s.Base >= s.Hi || s.At > s.Base || s.Hi-s.At > uint64(s.Size) || uint64(s.Size) > held || s.At%core.BlockSize != 0 {
			a.t.Errorf("an entry of a buffer of %d bytes: %+v", held, *e)
		}
		for i, o := range a.entries {
			if i != e.Index && slices.ContainsFunc(o.Spans[:], func(x Span) bool { return x.Buf == s.Buf }) {
				a.t.Errorf("entries of files %#x and %#x name one buffer", o.Ino, e.Ino)
			}
		}
	}
	for i, s := range e.Spans[1:] {
		for _, o := range e.Spans[:i+1] {
			if s != (Span{}) && (o.Buf == core.NoBuf || s.Buf == core.NoBuf || s.Buf == o.Buf || s.Base/core.ChunkSize == o.Base/core.ChunkSize && !a.lax) {
				a.t.Errorf("an entry of several buffers: %+v", *e)
			}
		}
	}
	if a.onSet != nil {
		a.onSet(e)
	}
	a.put(e)
	s := "entry"
	for _, b := range e.Spans {
		if b.Buf != core.NoBuf {
			s += fmt.Sprintf(" [%d,%d)", b.Base, b.Hi)
		}
	}
	if e.End != 0 {
		s += fmt.Sprintf(" end %d", e.End)
	}
	a.note(s)
	return true
}

func (a *area) Clear(e *Entry) {
	if e.Index == 0 {
		return
	}
	a.current()
	a.end(e.Index)
	e.Index = 0
	a.note("clear")
}

func (a *area) WriteState() error {
	a.current()
	if a.failing {
		a.failed = true
		return errors.New("no room for the state")
	}
	a.at()
	if a.note("state"); a.quiet {
		a.onState()
		a.made()
		return nil
	}
	if a.state != nil {
		a.state = a.stateNow()
	}
	a.told, a.appends = append(a.told, a.m.Handles(nil)), append(a.appends, a.m.Appends(nil))
	a.unreported = len(a.m.Unreported(nil)) > 0
	return nil
}

func (a *area) Free(b core.IOBuf) {
	a.t.Helper()
	if !a.plant.reusedFirst && a.delay(func() { a.Free(b) }) {
		return
	}
	a.at()
	for _, e := range a.entries {
		for _, s := range e.Spans {
			if s.Buf == b && !a.lax {
				a.t.Errorf("the buffer of [%d, %d) of file %#x is freed while its entry names it", s.Base, s.Hi, e.Ino)
			}
		}
	}
	a.BufPool.Free(b)
	a.note("free")
	a.made()
}

// check compares each file's entry with what the machine holds of its writes.
func (a *area) check() {
	a.t.Helper()
	if a.current(); a.m == nil || a.lax || a.failed {
		return
	}
	named := 0
	for ino, n := range a.m.nodes {
		e, end := a.entries[n.entry.Index], min(n.written, n.acked)
		if n.entry.Index != 0 {
			named++
			if e != n.entry || e.Ino != ino {
				a.t.Errorf("file %#x: its entry is %+v, the machine's %+v", ino, e, n.entry)
			}
		}
		if n.unkept {
			continue
		}
		drains := n.draining && n.busy != nil && n.busy.step == drainAnswer
		var holds []Span
		for _, w := range append(n.sent[:], n.wb) {
			if w.buf != core.NoBuf && w.base < w.hi {
				holds = append(holds, Span{w.buf, uint32(w.size), w.at, w.base, w.hi})
			}
		}
		if !slices.Equal(holds, e.spans()) || len(holds) > 0 && e.End != end {
			a.t.Errorf("file %#x: the machine buffers %+v of writes up to %d, its entry is %+v", ino, holds, end, e)
		}
		// A size that covered the writes and that a truncate of another node's lowered since leaves no claim: the drain
		// that truncate waits for cuts it, as the writes are from before its ctime.
		void := e.End == 0 && n.wctime < n.attr.Ctime
		if owes := uncommitted(n) && !drains && !void; owes && (e.End != end || e.Ctime != n.wctime) || e.End != 0 && !n.wrote {
			a.t.Errorf("file %#x: the machine owes the size up to %d of writes under ctime %d, its entry is %+v", ino, end, n.wctime, e)
		}
	}
	if named != len(a.entries) {
		a.t.Errorf("%d entries of %d files", len(a.entries), named)
	}
}

// keptMount is a mount whose buffers lie in an area of places entries.
func keptMount(t testing.TB, blocks uint64, places int) (*mount, *area) {
	a := newArea(t, 16<<20, places)
	h := newMount(t, Config{Grants: granted(0, blocks), WriteBack: 1 << 20, Kept: a})
	return h, a
}

// saw logs what a step of the machine asks of the world, after its stores, and checks the entries.
func (a *area) saw(o *Output) {
	a.t.Helper()
	a.check()
	a.summed()
	a.flushed()
	for b := o.Replies; len(b) > 0; b = b[binary.LittleEndian.Uint32(b):] {
		if errno := int32(binary.LittleEndian.Uint32(b[4:])); binary.LittleEndian.Uint64(b[8:]) == 0 {
			continue
		} else if errno != 0 {
			a.log = append(a.log, fmt.Sprintf("answer %d", -errno))
		} else {
			a.log = append(a.log, "answer")
		}
	}
	for range o.Data {
		a.log = append(a.log, "answer")
	}
	for _, c := range o.Chunks {
		switch {
		case c.Read:
			a.log = append(a.log, "read")
		case c.Punch != 0:
			a.log = append(a.log, "punch")
		case c.Granted:
			a.log = append(a.log, fmt.Sprintf("flush [%d,%d)", c.Off, c.Off+c.len()))
		default:
			a.log = append(a.log, fmt.Sprintf("write [%d,%d)", c.Off, c.Off+c.len()))
		}
	}
	for range o.Txns {
		a.log = append(a.log, "txn")
	}
	for _, rd := range o.Reads {
		switch rd.Reg {
		case meta.RegDrained:
			a.log = append(a.log, "drained")
		case meta.RegRelease:
			a.log = append(a.log, "closed")
		}
	}
}

// steps runs f and returns what the machine did in it: its stores to the area and, after those of each step,
// what it answered and sent.
func (a *area) steps(f func()) string {
	a.t.Helper()
	a.log = nil
	f()
	a.check()
	return strings.Join(a.log, ", ")
}

// checkKept checks a random run's area, if it has one.
func (g *Mount) checkKept() {
	if a, ok := g.cfg.Kept.(*area); ok {
		a.check()
	}
}
