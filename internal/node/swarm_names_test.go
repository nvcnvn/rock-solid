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

// resent reports whether op's daemon died before it answered, so that the kernel sent op again: a link its first send made answers ENOENT then
// if the file is gone (namespace-operations.md).
func (w *swarmRun) resent(op sim.Op) bool {
	for _, m := range w.mounts {
		if slices.ContainsFunc(m.procs, func(p *swarmProc) bool { return p.client == op.Client }) {
			return slices.ContainsFunc(m.adopted, func(t core.Tick) bool { return t >= op.Invoke && t <= op.Complete })
		}
	}
	return false
}

// namesChecked checks every call on names in the run's history: each name's calls fit one order in
// which each took effect between its start and its return, one that failed EIO or ESTALE or never returned at
// any time since its start or never: a create whose file another call removed before its open fails ESTALE. It returns
// how many effects of the names job's calls it placed.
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
		maybe := !op.Done || e == fsclient.EIO || e == fsclient.ESTALE || e == fsclient.ENOENT && op.Output[1] != 0 && w.resent(op)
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
			add(sim.UnpackName(op.Input[3]), i, nameOp{kind: nameSet, ino: ino, fresh: true, maybe: maybe})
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
