package fsclient

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// keptSize is the size of a traced file at the start, the end of the spec's region 0; region 1 is what follows. A script that writes
// behind (edges) has a file of two chunks, a region each, for the two to be on their way at once.
const keptSize = 5000

// keptTrace writes the runs of one script as a data module of models/keepbuf/trace_keepbuf.tla: before and after each thing the
// daemon does to what outlives it, what the kept area, the state, the store and the kernel's caller then hold of the file. A
// region is told by its byte next to the end of region 0, the stamp of the write it is of.
type keptTrace struct {
	f      *file
	lines  []string
	last   string
	runs   int
	up     bool
	fenced bool
	drain  bool
	open   bool
	lost   bool
	// unlocked is a script whose writes are under no lock.
	unlocked bool
	edges    bool
	// calls is the write each WRITE in hand is, and appends those that are O_APPEND.
	calls   map[uint64]int
	appends []int
	acked   []int
	gens    []uint64
	first   uint64 // the session at the start
	begun   int
}

// bound is the end of region 0.
func (tr *keptTrace) bound() int {
	if tr.edges {
		return edge
	}
	return keptSize
}

// start starts a run of tr: a synced file, which the node locks unless unlocked, whose daemon dies at the points at.
func (tr *keptTrace) start(t *testing.T, p plants, ap areaPlants, at ...int) *keptTrace {
	tr.end()
	h, f := plantedFile(t, p, ap)
	if tr.edges {
		h, f = planted(keptFileIn(t, Config{Grants: granted(0, 1<<12), WriteBack: mountShare, Kept: newArea(t, 32<<20, 16)}, 2*edge), p, ap)
		h.slowDisks = true
	}
	a := f.c.a
	a.gen, a.last = 1, 1
	if !tr.unlocked {
		f.c.call(lk(fuseproto.OpSetlkw, f.ino, f.fhs[0], 1, 0, wholeFile, fuseproto.LockWrite, false))
	}
	a.state = a.stateNow()
	*tr = keptTrace{f: f, unlocked: tr.unlocked, edges: tr.edges, lines: append(tr.lines, ""), runs: tr.runs + 1, up: true, open: true, calls: map[uint64]int{}, first: a.state.session}
	tr.begun = len(tr.lines) - 1
	h.regs, h.point = nil, func() { tr.see(); f.c.point() }
	a.point, a.noted = h.point, tr.see
	a.fell = func() { tr.up = false; tr.see() }
	a.rose = func() { tr.up = true; tr.see() }
	tr.see()
	f.c.at, f.c.n = at, 0
	return tr
}

// end completes the line the last run starts with.
func (tr *keptTrace) end() {
	if tr.runs > 0 {
		tr.see()
		tr.lines[tr.begun] = fmt.Sprintf(`[k |-> "start", appends |-> %s]`, tlaSet(tr.appends))
	}
}

// writes has the node write n bytes that end region 0 or begin region 1.
func (tr *keptTrace) writes(region, n int) {
	f := tr.f
	id := int(f.stamp) + 1
	tr.calls[f.c.h.unique+2] = id
	if f.appends {
		tr.appends = append(tr.appends, id)
	}
	f.write(tr.bound()-n*(1-region), n)
	tr.see()
}

func tlaBool(b bool) string { return strings.ToUpper(fmt.Sprint(b)) }

func tlaSet(xs []int) string {
	return "{" + strings.Trim(strings.ReplaceAll(fmt.Sprint(xs), " ", ", "), "[]") + "}"
}

// see appends what the world shows now, if it changed.
func (tr *keptTrace) see() {
	f := tr.f
	h, a, st := f.c.h, f.c.a, f.c.a.state
	gen := 0
	if st.gen != 0 {
		if !slices.Contains(tr.gens, st.gen) {
			tr.gens = append(tr.gens, st.gen)
		}
		gen = slices.Index(tr.gens, st.gen) + 1
	}
	var e Entry
	for i, x := range a.entries {
		if x.Ino == f.ino && a.gens[i] == st.gen && st.gen != 0 && a.whole(&x) {
			e = x
		}
	}
	dat, R := [2]int{-1, -1}, []int{}
	for r, off := range [2]uint64{uint64(tr.bound()) - 1, uint64(tr.bound())} {
		for _, s := range e.spans() {
			if s.Base > off || off >= s.Hi {
				continue
			}
			R = append(R, r)
			if b := a.held(s.Buf); b != nil {
				dat[r] = tr.stamped(b[off-s.At], -1)
			}
		}
	}
	regions := func(end uint64) int {
		k := uint64(tr.bound())
		return int(min(end, 1) + min(max(end, k)-k, 1))
	}
	var store [2]int
	for r, off := range [2]int{tr.bound() - 1, tr.bound()} {
		if b := h.data[f.ino]; off < len(b) {
			store[r] = tr.stamped(b[off], 0)
		}
	}
	for u, w := range tr.calls {
		if h.answered(u) || h.answered(u|fuseproto.UniqueResend) {
			delete(tr.calls, u)
			tr.acked = append(tr.acked, w)
		}
	}
	slices.Sort(tr.acked)
	listed := []int{}
	for _, x := range st.appends {
		if w := tr.calls[x.Unique&^fuseproto.UniqueResend]; w != 0 {
			listed = append(listed, w)
		}
	}
	for _, x := range st.handles {
		tr.lost = tr.lost || x.Ino == f.ino && (x.Untold || x.Lost && gen == 0)
	}
	for _, x := range st.unreported {
		tr.lost = tr.lost || x.Ino == f.ino
	}
	for _, rd := range h.regs {
		tr.drain = tr.drain && rd.Reg != meta.RegDrained
		tr.open = tr.open && rd.Reg != meta.RegRelease
	}
	s := fmt.Sprintf("dat |-> <<%d, %d>>, R |-> %s, end |-> %d, s |-> %d, g |-> %d, listed |-> %s, lost |-> %s, store |-> <<%d, %d>>, size |-> %d, acked |-> %s, lock |-> %s, open |-> %s, drain |-> %s, up |-> %s, fenced |-> %s",
		dat[0], dat[1], tlaSet(R), regions(e.End), 1+min(st.session-tr.first, 1), gen, tlaSet(listed), tlaBool(tr.lost), store[0], store[1], regions(h.attr(f.ino).Size), tlaSet(tr.acked),
		tlaBool(!tr.fenced && len(lockKeys(h, f.ino)) > 0), tlaBool(tr.open && !tr.fenced), tlaBool(tr.drain && !tr.fenced), tlaBool(tr.up), tlaBool(tr.fenced))
	if s != tr.last {
		tr.last = s
		tr.lines = append(tr.lines, `[k |-> "see", `+s+"]")
	}
}

// held is the bytes of buffer b, nil if it was given away.
func (a *area) held(b core.IOBuf) (mem []byte) {
	defer func() { _ = recover() }()
	return a.Bytes(b)
}

// stamped is the write byte b is of, or none.
func (tr *keptTrace) stamped(b byte, none int) int {
	if b == '.' || b == 0 {
		return 0
	} else if b > tr.f.stamp {
		return none
	}
	return int(b)
}

func (tr *keptTrace) save(t *testing.T, name string) {
	t.Helper()
	if dir := os.Getenv("CONFORM_DIR"); dir != "" {
		b := "---- MODULE trace_data ----\nEXTENDS Integers\nTLocked == " + tlaBool(!tr.unlocked) + "\nTrace == <<\n" + strings.Join(tr.lines, ",\n") + "\n>>\n====\n"
		if err := os.WriteFile(filepath.Join(dir, name+".trace"), []byte(b), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%s: %d runs, %d lines", name, tr.runs, len(tr.lines))
}

// dies has the daemon die between two requests.
func (tr *keptTrace) dies() { tr.f.c.a.fell() }

// restarts has a successor take over under session.
func (tr *keptTrace) restarts(session uint64) {
	c := tr.f.c
	for !c.lives(func() {
		st := *c.a.state
		if st.gen == 0 {
			c.a.last++
			st.gen = c.a.last // which no entry is of, so none counts, as the area's reader has it
		}
		c.h.takeOver(&st, session)
	}) {
	}
	tr.see()
}

func (tr *keptTrace) closes() {
	for _, fh := range tr.f.fhs {
		tr.f.c.call(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: tr.f.ino, Fh: fh})
	}
}

// lands has slow disks take what they were sent, the newest first.
func (tr *keptTrace) lands() {
	slices.Reverse(tr.f.c.h.chunks)
	tr.f.c.land()
	tr.see()
}

// refusesOf has the disks refuse the first n of two chunks' writes on their way, the newer one first, and each handle hear of it.
func (tr *keptTrace) refusesOf(n int) {
	f := tr.f
	f.c.h.noRoom = func(c ChunkCall) bool {
		if !c.Granted || n == 0 {
			return false
		}
		n--
		return true
	}
	tr.writes(0, 100)
	tr.writes(1, edge)
	tr.lands()
	f.c.h.slowDisks = false
	for _, fh := range f.fhs {
		f.c.try(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: f.ino, Fh: fh})
	}
}

type keptScript struct {
	name string
	run  func(tr *keptTrace)
}

// keptScripts are the runs whose traces the spec takes, each made again with the daemon dying at each point of it.
var keptScripts = []keptScript{
	{"writes", func(tr *keptTrace) {
		tr.writes(0, 100)
		tr.writes(1, 100)
		tr.writes(1, 100)
		tr.f.sync(0)
		tr.writes(1, 100)
		tr.f.sync(1)
	}},
	{"grows", func(tr *keptTrace) { tr.writes(0, 100); tr.writes(1, 8000); tr.f.sync(0) }},
	{"append", func(tr *keptTrace) {
		tr.f.appends = true
		tr.writes(1, 100)
		tr.f.sync(0)
	}},
	{"through", func(tr *keptTrace) {
		tr.writes(0, 100)
		tr.f.c.h.m.cfg.WriteBack = 0
		tr.writes(1, 100)
		tr.writes(0, 100)
		tr.f.sync(0)
	}},
	{"lets-go", func(tr *keptTrace) {
		f := tr.f
		tr.writes(1, 100)
		f.c.call(lk(fuseproto.OpSetlkw, f.ino, f.fhs[0], 1, 0, wholeFile, fuseproto.LockUnlock, false))
		tr.see()
		tr.closes()
	}},
	{"closes", func(tr *keptTrace) {
		tr.writes(0, 100)
		tr.writes(1, 100)
		tr.closes()
	}},
	{"closes-unlocked", func(tr *keptTrace) {
		tr.writes(0, 100)
		tr.writes(1, 100)
		tr.closes()
	}},
	{"refused", func(tr *keptTrace) {
		f, refused := tr.f, false
		f.c.h.noRoom = func(c ChunkCall) bool {
			r := c.Granted && !refused
			refused = refused || r
			return r
		}
		tr.writes(0, 100)
		tr.writes(1, 100)
		f.c.try(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: f.ino, Fh: f.fhs[0]})
		f.c.try(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: f.ino, Fh: f.fhs[1]})
	}},
	{"behind", func(tr *keptTrace) {
		tr.writes(0, 100)
		tr.writes(1, edge)
		tr.lands()
		tr.writes(0, 100)
		tr.writes(1, edge)
		tr.writes(0, 50)
		tr.f.sync(0)
	}},
	{"behind-refused", func(tr *keptTrace) { tr.refusesOf(2) }},
	{"behind-half-refused", func(tr *keptTrace) { tr.refusesOf(1) }},
	{"truncate", func(tr *keptTrace) {
		f := tr.f
		c, h := f.c, f.c.h
		tr.writes(1, 100)
		f.sync(0)
		tr.writes(1, 100)
		tr.dies()
		other := otherNode(h)
		other.point = nil
		fh := other.open(f.ino).Fh
		other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: f.ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: fh, Size: keptSize}}))
		h.regs, tr.drain = nil, true
		tr.see()
		tr.restarts(c.a.state.session)
		for !c.lives(func() { h.m.Drain(&h.ctx, h.ask(f.ino), &h.out); h.serve() }) {
			tr.restarts(c.a.state.session)
		}
		tr.see()
		h.punch(f.ino, h.m.key(nil, f.ino, meta.SlotPurge, nil))
		tr.see()
		f.sync(0)
	}},
	{"fence", func(tr *keptTrace) {
		h, c := tr.f.c.h, tr.f.c
		tr.writes(0, 100)
		tr.writes(1, 100)
		tr.fenced = true
		tr.see()
		if !c.lives(func() { h.m.SetSession(9, &h.out); h.serve() }) {
			tr.restarts(9)
		}
	}},
	{"fence-while-down", func(tr *keptTrace) {
		tr.writes(1, 100)
		tr.dies()
		tr.fenced = true
		tr.see()
		tr.restarts(9)
	}},
	{"older", func(tr *keptTrace) {
		c := tr.f.c
		tr.writes(1, 100)
		tr.dies()
		// A daemon of the release before takes over: it calls the file's handles lost and names no generation.
		c.a.rose()
		st := *c.a.state
		st.gen, st.handles = 0, slices.Clone(st.handles)
		for i := range st.handles {
			st.handles[i].Lost, st.handles[i].Untold, st.handles[i].Unkept = true, false, false
		}
		c.a.state = &st
		tr.see()
		tr.dies()
		tr.restarts(st.session)
		c.try(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: tr.f.ino, Fh: tr.f.fhs[0]})
		tr.writes(1, 100)
		tr.f.sync(0)
	}},
}

// traced is script name's trace, of a run with no crash and one with a crash at each point, with p and a planted. A plant's ends
// where the machine finds its own state broken.
func traced(t *testing.T, name string, p plants, a areaPlants) (tr *keptTrace) {
	tr = &keptTrace{unlocked: strings.HasSuffix(name, "-unlocked"), edges: strings.HasPrefix(name, "behind")}
	defer func() {
		if r := recover(); r != nil && p == (plants{}) && a == (areaPlants{}) {
			panic(r)
		}
		tr.end()
	}()
	run := keptScripts[slices.IndexFunc(keptScripts, func(s keptScript) bool { return s.name == name })].run
	run(tr.start(t, p, a))
	for k, more := 0, true; more; k++ {
		run(tr.start(t, p, a, k))
		more = len(tr.f.c.at) == 0
	}
	return tr
}

// Every step of a kept write is one of models/keepbuf/keepbuf.tla: each script's trace is a behavior of the spec, which
// scripts/conform.sh checks.
func TestConformScriptedKept(t *testing.T) {
	for _, s := range keptScripts {
		traced(t, s.name, plants{}, areaPlants{}).save(t, "kept-"+s.name)
	}
}

// Under each rule of the kept buffers planted out, a script's trace is one the spec has no step for, which scripts/conform.sh plants
// kept checks.
func TestKeptPlantsKeepTraces(t *testing.T) {
	for _, c := range []struct {
		name, script string
		p            plants
		a            areaPlants
	}{
		{"answeredFirst", "writes", plants{}, areaPlants{answeredFirst: true}},
		{"clearedLate", "truncate", plants{}, areaPlants{clearedLate: true}},
		{"reusedFirst", "writes", plants{}, areaPlants{reusedFirst: true}},
		{"setInPlace", "writes", plants{}, areaPlants{setInPlace: true}},
		{"sumOverData", "writes", plants{}, areaPlants{sumOverData: true}},
		{"entryFirst", "writes", plants{entryFirst: true}, areaPlants{}},
		{"entryNoEnd", "writes", plants{entryNoEnd: true}, areaPlants{}},
		{"entryNoCtime", "truncate", plants{entryNoCtime: true}, areaPlants{}},
		{"clearedAtSend", "writes", plants{clearedAtSend: true}, areaPlants{}},
		{"clearedUntold", "refused", plants{clearedUntold: true}, areaPlants{}},
		{"behindCleared", "behind", plants{behindCleared: true}, areaPlants{}},
		{"refusedClears", "behind", plants{refusedClears: true}, areaPlants{}},
		{"behindJoins", "behind", plants{behindJoins: true}, areaPlants{}},
		{"coveredKept", "lets-go", plants{coveredKept: true}, areaPlants{}},
		{"closedUnsettled", "closes-unlocked", plants{closedUnsettled: true}, areaPlants{}},
		{"appendForgotten", "append", plants{appendForgotten: true}, areaPlants{}},
		{"endedKept", "fence-while-down", plants{endedKept: true}, areaPlants{}},
		{"leftKeepsGeneration", "fence", plants{leftKeepsGeneration: true}, areaPlants{}},
	} {
		tr := traced(t, c.script, c.p, c.a)
		if slices.Equal(tr.lines, traced(t, c.script, plants{}, areaPlants{}).lines) {
			t.Errorf("planted %s: the trace of %s is the unplanted one", c.name, c.script)
		}
		tr.save(t, "kept-plant-"+c.name)
	}
}
