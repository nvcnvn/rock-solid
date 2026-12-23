package node

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// reviewWatch sees the run before each step, and so what each fault met.
type reviewWatch struct {
	w     *swarmRun
	next  int
	up    map[uint32]bool
	cut   map[[2]uint32]bool
	busy  int
	count map[string]int
}

func (v *reviewWatch) look(w *swarmRun) {
	if v.next != w.next {
		f := w.draw.plan[v.next]
		name := faultNames[f.kind]
		v.count["due "+name]++
		if v.busy > 0 {
			v.count["in a call: "+name]++
		}
		switch f.kind {
		case faultLink:
			a, b := linkEnds[f.target], linkEnds[f.peer]
			switch {
			case v.cut[[2]uint32{a, b}] || v.cut[[2]uint32{b, a}]:
				v.count["noop "+name+": already cut"]++
			case !v.up[a] || !v.up[b]:
				v.count["noop "+name+": an end down"]++
			}
		case faultRestart:
			down := 0
			for _, id := range linkEnds {
				if !v.up[id] {
					down++
				}
			}
			if down == len(linkEnds) {
				v.count["noop "+name+": all down"]++
			}
		}
		v.next = w.next
	}
	v.up, v.cut, v.busy = map[uint32]bool{}, map[[2]uint32]bool{}, 0
	for _, id := range linkEnds {
		v.up[id] = w.s.Node(id).Up()
	}
	for _, c := range w.cuts {
		if c.healAt > w.s.Time() {
			v.cut[[2]uint32{c.a, c.b}] = true
		}
	}
	for _, m := range w.mounts {
		for _, p := range m.procs {
			if p.p.Busy() {
				v.busy++
			}
		}
	}
}

// reviewOps counts what the history's calls did, and the reads close-to-open held to an earlier close.
func reviewOps(w *swarmRun, count map[string]int) {
	type open struct {
		name string
		at   core.Tick
	}
	held := map[uint32]open{}
	type closed struct {
		at  core.Tick
		end uint64
		by  uint32
	}
	closes := map[string][]closed{}
	wrote := map[uint32]uint64{}
	for _, op := range w.hist.Ops() {
		kind := op.Input[0] & 0xff
		name := swarmCallNames[kind]
		if !op.Done {
			count["op "+name+" never returned"]++
			continue
		}
		e := fmt.Sprint(op.Output[0])
		if op.Output[0] == uint64(fsclient.EIO) {
			e = "EIO"
		}
		job := "?"
		switch kind {
		case sim.FileOpen, sim.FileCreate, sim.FileUnlink, sim.FileRename:
			job = sim.UnpackName(op.Input[2])[:1]
		default:
			if o, ok := held[op.Client]; ok {
				job = o.name[:1]
			}
		}
		count["op "+job+" "+name+" "+e]++
		switch kind {
		case sim.FileOpen, sim.FileCreate:
			if op.Output[0] == 0 {
				held[op.Client] = open{sim.UnpackName(op.Input[2]), op.Invoke}
				wrote[op.Client] = 0
			}
		case sim.FileWrite:
			if op.Output[0] == 0 {
				wrote[op.Client] = max(wrote[op.Client], op.Input[1]+op.Output[1])
			}
		case sim.FileClose:
			if o := held[op.Client]; op.Output[0] == 0 && wrote[op.Client] > 0 && o.name != "" && o.name[:1] == swarmFileName {
				closes[o.name] = append(closes[o.name], closed{op.Complete, wrote[op.Client], op.Client})
			}
			delete(held, op.Client)
		case sim.FileRead:
			o := held[op.Client]
			if op.Output[0] != 0 || o.name == "" || o.name[:1] != swarmFileName {
				continue
			}
			for _, c := range closes[o.name] {
				if c.at < o.at && op.Input[1] < c.end {
					count["file reads held to a close"]++
					if c.by/swarmProcs%2 != op.Client/swarmProcs%2 {
						count["file reads held to a close of another client group"]++
					}
					break
				}
			}
		}
	}
}

// TestReviewSwarmCounts prints what each seed of the swarm run really did.
func TestReviewSwarmCounts(t *testing.T) {
	all := map[string]int{}
	seeds.Run(t, 0, 1, func(seed uint64) {
		count := map[string]int{}
		v := &reviewWatch{count: count}
		d := drawSwarm(seed)
		w := newSwarmRun(t, seed, d, v.look)
		err := w.run()
		reviewOps(w, count)
		from := time.Now()
		if _, e := w.namesChecked(); e != nil {
			t.Error(e)
		}
		if took := time.Since(from); took > 9*time.Second {
			count["names check timed out"]++
		}
		for _, f := range d.plan {
			count["planned "+faultNames[f.kind]]++
		}
		for k, n := range w.fired {
			count["fired "+faultNames[k]] += n
		}
		for _, j := range d.jobs {
			count["procs "+jobNamesOf[j]]++
		}
		for _, n := range w.each() {
			count["count "+n.name] = *n.n
		}
		count["skipped 476"] = w.skipped[issue476]
		var keys []string
		for k, n := range count {
			all[k] += n
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		for _, k := range keys {
			fmt.Fprintf(&b, "\nREVIEW|%d|%s|%d", seed, k, count[k])
		}
		t.Log(b.String())
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}
