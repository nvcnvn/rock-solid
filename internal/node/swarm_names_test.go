package node

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/anishathalye/porcupine"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// What a call did to one name, as the names model takes it.
const (
	nameSet = iota
	nameGone
	nameSeen
	nameTaken
	nameMissing
)

// anyIno is a name present as an inode the run does not know: a create or rename that may have worked
// tells none. The first answer that names the inode settles it.
const anyIno = math.MaxUint64

// nameOp is a call's effect on one name: nameSet makes it ino, from absent if fresh, nameGone removes
// it, nameSeen found it as ino, nameTaken found it present and nameMissing absent.
type nameOp struct {
	kind  int
	ino   uint64
	fresh bool
	// maybe is a call that failed or never returned, which may have worked at any time since.
	maybe bool
	call  int
}

// namesModel is one name's state: the inode it names, 0 for none.
var namesModel = porcupine.Model{
	Init: func() any { return uint64(0) },
	Step: func(state, input, _ any) (bool, any) {
		at, o := state.(uint64), input.(nameOp)
		switch o.kind {
		case nameSet:
			return !o.fresh || at == 0 || o.maybe, setName(at, o)
		case nameGone:
			return at != 0 || o.maybe, uint64(0)
		case nameSeen:
			return at == o.ino || at == anyIno, o.ino
		case nameTaken:
			return at != 0, at
		}
		return at == 0, at
	},
}

func setName(at uint64, o nameOp) uint64 {
	if o.fresh && at != 0 {
		return at
	}
	return o.ino
}

// namesChecked checks every call on names in the run's history: each name's calls fit one order in
// which each took effect between its start and its return, one that failed EIO or ESTALE or never returned at
// any time since its start or never: a create whose file another call removed before its open fails ESTALE. It returns how many calls it placed.
func (w *swarmRun) namesChecked() (int, error) {
	ops := w.hist.Ops()
	byName := map[string][]porcupine.Operation{}
	var names []string
	add := func(name string, i int, o nameOp) {
		if byName[name] == nil {
			names = append(names, name)
		}
		o.call = i
		p := porcupine.Operation{ClientId: int(ops[i].Client), Input: o, Call: int64(ops[i].Invoke), Return: int64(ops[i].Complete)}
		if o.maybe {
			p.Return = math.MaxInt64
		}
		byName[name] = append(byName[name], p)
	}
	for i, op := range ops {
		e := fuseproto.Errno(op.Output[0])
		maybe := !op.Done || e == fsclient.EIO || e == fsclient.ESTALE
		name, ino := sim.UnpackName(op.Input[2]), op.Output[1]
		if maybe || ino == 0 {
			ino = anyIno
		}
		switch kind := op.Input[0] & 0xff; {
		case e == fsclient.ESTALE && kind == sim.FileOpen:
		case kind == sim.FileCreate && e == fsclient.EEXIST:
			add(name, i, nameOp{kind: nameTaken})
		case kind == sim.FileCreate:
			add(name, i, nameOp{kind: nameSet, ino: ino, fresh: true, maybe: maybe})
		case e == fsclient.ENOENT && (kind == sim.FileOpen || kind == sim.FileUnlink || kind == sim.FileRename):
			if kind != sim.FileOpen && w.keepsOut() && replacedBeside(ops, i, name) {
				w.skipped[issue476]++
				continue
			}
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
	placed := 0
	for _, name := range names {
		if at, ok := illegal(byName[name]); !ok {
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
		placed += len(byName[name])
	}
	return placed, nil
}

// illegal is when the first call returned with which ops fit no order, false if they do.
func illegal(ops []porcupine.Operation) (core.Tick, bool) {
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
		return porcupine.CheckOperationsTimeout(namesModel, cut, 10*time.Second) != porcupine.Illegal
	}
	if fits(math.MaxInt64 - 1) {
		return 0, true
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
	return core.Tick(ends[min(i, len(ends)-1)]), false
}
