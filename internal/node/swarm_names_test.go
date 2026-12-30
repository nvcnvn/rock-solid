package node

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anishathalye/porcupine"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const (
	swarmShared     = 2
	swarmOwnName    = "t"
	swarmSharedName = "s"
	// swarmLinkName is of the names a link alone makes and nothing renames: a rename of one name of a file over another leaves both.
	swarmLinkName = "n"
)

// nameNext makes the names job's next call: it creates its own name or a shared one, renames its own
// over a shared one, links either to a third, unlinks and opens any, closing what it opened first.
func (p *swarmProc) nameNext() {
	if p.p.Fh() != 0 {
		p.p.Close()
		return
	}
	if p.w.draining {
		p.closed = true
		return
	}
	own, shared := fmt.Sprintf("%s%d", swarmOwnName, p.slot), fmt.Sprintf("%s%d", swarmSharedName, p.rng.Below(swarmShared))
	name := own
	if p.rng.Chance(1, 2) {
		name = shared
	}
	link := fmt.Sprintf("%s%d", swarmLinkName, p.rng.Below(swarmShared))
	switch p.rng.Below(8) {
	case 5:
		p.p.Link(name, link)
	case 6:
		p.p.Unlink(link)
	case 7:
		p.p.Open(link, flagsRead)
	case 0, 1:
		p.p.Create(name, flagsCreate)
	case 2:
		p.p.Rename(own, shared)
	case 3:
		p.p.Unlink(name)
	case 4:
		p.p.Open(name, flagsRead)
	}
}

// namesWithin is how long the search for an order of one name's calls may take; it takes well under a second.
const namesWithin = time.Minute

// What a call did to one name, as the names model takes it.
const (
	nameSet = iota
	nameGone
	nameSeen
	nameTaken
	nameMissing
	nameNot
)

// anyIno is a name present as an inode the run does not know: a create or rename that may have worked
// tells none. The first answer that names the inode settles it.
const anyIno = math.MaxUint64

// nameOp is a call's effect on one name: nameSet makes it ino, from absent if fresh, nameGone removes
// it, nameSeen found it as ino, nameTaken found it present, nameMissing absent and nameNot another file than ino.
type nameOp struct {
	kind  int
	ino   uint64
	fresh bool
	// maybe is a call that failed or never returned, which may have worked at any time since.
	maybe bool
	// before is a maybe that returned, so it worked before then or never.
	before bool
	call   int
}

// namesModel is one name's state: the inode it names, 0 for none.
var namesModel = (&porcupine.NondeterministicModel{
	Init: func() []any { return []any{uint64(0)} },
	Step: func(state, input, _ any) []any {
		at, o := state.(uint64), input.(nameOp)
		next, ok := at, at == 0
		switch o.kind {
		case nameSet:
			next, ok = setName(at, o), !o.fresh || at == 0 || o.maybe
		case nameGone:
			next, ok = 0, at != 0 || o.maybe
		case nameSeen:
			next, ok = o.ino, at == o.ino || at == anyIno
		case nameTaken:
			ok = at != 0
		case nameNot:
			ok = at != o.ino
		}
		switch {
		case !ok:
			return nil
		case o.before:
			return []any{at, next}
		}
		return []any{next}
	},
}).ToModel()

func setName(at uint64, o nameOp) uint64 {
	if o.fresh && at != 0 {
		return at
	}
	return o.ino
}

// resent reports whether op's daemon died before it answered, so that the kernel sent op again: a link its first send made answers ENOENT then
// if the file is gone (namespace-operations.md).
func (w *swarmRun) resent(op sim.Op) bool {
	m := w.mountOf[op.Client]
	return m != nil && slices.ContainsFunc(m.adopted, func(t core.Tick) bool { return t >= op.Invoke && t <= op.Complete })
}

// namesChecked checks every call on names in the run's history: each name's calls fit one order in
// which each took effect between its start and its return, one that failed EIO or ESTALE or never returned at
// any time since its start or never: a create whose file another call removed before its open fails ESTALE. One sent again
// that answers ENOENT took effect before that answer or never. A link answers ENOENT for a file it found only once that file is gone, so no name is it
// from then on. It returns how many effects of the names job's calls it placed.
func (w *swarmRun) namesChecked() (int, error) { return w.namesIn(w.hist.Ops()) }

// namesIn is namesChecked of calls ops.
func (w *swarmRun) namesIn(ops []sim.Op) (int, error) {
	byName := map[string][]porcupine.Operation{}
	var names []string
	add := func(name string, i int, o nameOp) {
		if byName[name] == nil {
			names = append(names, name)
		}
		o.call = i
		p := porcupine.Operation{ClientId: int(ops[i].Client), Input: o, Call: int64(ops[i].Invoke), Return: int64(ops[i].Complete)}
		if o.maybe && !o.before {
			p.Return = math.MaxInt64
		}
		byName[name] = append(byName[name], p)
	}
	var gone []int
	for i, op := range ops {
		e := fuseproto.Errno(op.Output[0])
		before := op.Done && e == fsclient.ENOENT && op.Output[1] != 0 && w.resent(op)
		maybe := before || !op.Done || e == fsclient.EIO || e == fsclient.ESTALE
		name, ino := sim.UnpackName(op.Input[2]), op.Output[1]
		if maybe && !before || ino == 0 {
			ino = anyIno
		}
		if op.Input[0]&0xff == sim.FileLink && op.Done && e == fsclient.ENOENT && op.Output[1] != 0 {
			gone = append(gone, i)
		}
		switch kind := op.Input[0] & 0xff; {
		case e == fsclient.ESTALE && kind == sim.FileOpen:
		case kind == sim.FileCreate && e == fsclient.EEXIST:
			add(name, i, nameOp{kind: nameTaken})
		case kind == sim.FileCreate:
			add(name, i, nameOp{kind: nameSet, ino: ino, fresh: true, maybe: maybe})
		case kind == sim.FileLink && op.Done && op.Output[1] == 0:
			// The file's own name was missing, or its lookup failed.
			if e == fsclient.ENOENT {
				add(name, i, nameOp{kind: nameMissing})
			}
		case kind == sim.FileLink && e == fsclient.EEXIST:
			add(sim.UnpackName(op.Input[3]), i, nameOp{kind: nameTaken})
		case kind == sim.FileLink && e == fsclient.ENOENT && !maybe:
			// The name was there, and its file gone by the LINK.
		case kind == sim.FileLink:
			if !maybe {
				add(name, i, nameOp{kind: nameSeen, ino: ino})
				w.links++
			}
			add(sim.UnpackName(op.Input[3]), i, nameOp{kind: nameSet, ino: ino, fresh: true, maybe: maybe, before: before})
		case e == fsclient.ENOENT && (kind == sim.FileOpen || kind == sim.FileUnlink || kind == sim.FileRename):
			add(name, i, nameOp{kind: nameMissing})
		case kind == sim.FileUnlink:
			add(name, i, nameOp{kind: nameGone, maybe: maybe})
		case kind == sim.FileRename:
			add(name, i, nameOp{kind: nameGone, maybe: maybe})
			add(sim.UnpackName(op.Input[3]), i, nameOp{kind: nameSet, ino: ino, maybe: maybe})
		case kind == sim.FileOpen && !maybe:
			add(name, i, nameOp{kind: nameSeen, ino: ino})
		}
	}
	for _, i := range gone {
		at := int64(ops[i].Complete) + 1
		for _, name := range names {
			for _, o := range byName[name] {
				if in := o.Input.(nameOp); in.kind == nameSeen && in.ino == ops[i].Output[1] && o.Call >= at {
					return 0, fmt.Errorf("client %d: %s found its file gone, and client %d: %s finds it", ops[i].Client, swarmCall(ops[i]), o.ClientId, swarmCall(ops[in.call]))
				}
			}
			byName[name] = append(byName[name], porcupine.Operation{ClientId: int(ops[i].Client), Input: nameOp{kind: nameNot, ino: ops[i].Output[1], call: i}, Call: at, Return: at})
		}
	}
	placed := 0
	for _, name := range names {
		switch porcupine.CheckOperationsTimeout(namesModel, byName[name], namesWithin) {
		case porcupine.Unknown:
			return placed, fmt.Errorf("no answer within %v whether the %d calls on name %q fit one order", namesWithin, len(byName[name]), name)
		case porcupine.Illegal:
			at := illegal(byName[name])

			from := int64(at)
			for _, o := range byName[name] {
				if o.Return == int64(at) {
					from = min(from, o.Call)
				}
			}
			var b strings.Builder
			for _, o := range byName[name] {
				if in := o.Input.(nameOp); o.Return >= from-1_000_000 && o.Call <= int64(at) {
					fmt.Fprintf(&b, "\n  client %d: %s", o.ClientId, swarmCall(ops[in.call]))
				}
			}
			return placed, fmt.Errorf("the calls on name %q that returned by %d fit no order; the last of them:%s", name, at, b.String())
		}
		if name[:1] == swarmOwnName || name[:1] == swarmSharedName || name[:1] == swarmLinkName {
			placed += len(byName[name])
		}
	}
	return placed, nil
}

// illegal is when the first call returned with which ops, which fit no order, stop fitting one.
func illegal(ops []porcupine.Operation) core.Tick {
	fits := func(by int64) bool {
		var cut []porcupine.Operation
		for _, o := range ops {
			if o.Call > by {
				continue
			}
			if in := o.Input.(nameOp); o.Return > by {
				if in.kind != nameSet && in.kind != nameGone {
					continue
				}
				in.maybe, o.Input, o.Return = true, in, math.MaxInt64
			}
			cut = append(cut, o)
		}
		return porcupine.CheckOperationsTimeout(namesModel, cut, namesWithin) != porcupine.Illegal
	}
	var ends []int64
	for _, o := range ops {
		if o.Return != math.MaxInt64 {
			ends = append(ends, o.Return)
		}
	}
	slices.Sort(ends)
	i, _ := slices.BinarySearchFunc(ends, 0, func(end int64, _ int) int {
		if fits(end) {
			return -1
		}
		return 1
	})
	return core.Tick(ends[min(i, len(ends)-1)])
}

// A link sent again over its daemon's restart that answers ENOENT may have made its name before it answered, of the file it
// names, and a call meanwhile may find it; a name that comes after the answer, or of another file, fails the check, and so does the answer while any name of the file stands.
func TestALinkSentAgainMadeItsNameBeforeItAnswered(t *testing.T) {
	w := &swarmRun{mountOf: map[uint32]*swarmMount{1: {adopted: []core.Tick{300}}}}
	link := sim.Op{Client: 1, Invoke: 100, Complete: 500, Done: true,
		Input: [sim.OpWords]uint64{sim.FileLink, 0, sim.PackName("s0"), sim.PackName("n1")}, Output: [sim.OpWords]uint64{uint64(fsclient.ENOENT), 5}}
	open := func(from core.Tick, errno fuseproto.Errno, ino uint64) sim.Op {
		return sim.Op{Client: 2, Invoke: from, Complete: from + 10, Done: true, Input: [sim.OpWords]uint64{sim.FileOpen, 0, sim.PackName("n1")}, Output: [sim.OpWords]uint64{uint64(errno), ino}}
	}
	unlink := open(300, 0, 5)
	unlink.Input[0] = sim.FileUnlink
	other := open(600, 0, 5)
	other.Input[2] = sim.PackName("t0")
	made := sim.Op{Client: 2, Invoke: 10, Complete: 20, Done: true, Input: [sim.OpWords]uint64{sim.FileCreate, 0, sim.PackName("t0")}, Output: [sim.OpWords]uint64{0, 5}}
	unsure := made
	unsure.Output = [sim.OpWords]uint64{uint64(fsclient.EIO)}
	for _, c := range []struct {
		name string
		ops  []sim.Op
		ok   bool
	}{
		{"made before the restart", []sim.Op{open(110, fsclient.ENOENT, 0), link, open(200, 0, 5), unlink, open(600, fsclient.ENOENT, 0)}, true},
		{"planted, its name stands", []sim.Op{link, open(200, 0, 5), open(600, 0, 5)}, false},
		{"planted, another name of the file stands", []sim.Op{made, link, other}, false},
		{"planted, a name whose file was unknown finds it", []sim.Op{unsure, link, other}, false},
		{"never made", []sim.Op{link, open(200, fsclient.ENOENT, 0), open(600, fsclient.ENOENT, 0)}, true},
		{"planted, made after its answer", []sim.Op{link, open(510, fsclient.ENOENT, 0), open(600, 0, 5)}, false},
		{"planted, another file", []sim.Op{link, open(200, 0, 6)}, false},
	} {
		if _, err := w.namesIn(c.ops); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	w.mountOf[1].adopted = nil
	if _, err := w.namesIn([]sim.Op{link, open(200, 0, 5)}); err == nil {
		t.Error("a link that failed with no restart made its name, and the check took it")
	}
}
