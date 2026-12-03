package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// dumpKeep is how many snapshots of every node's facts a run keeps, one a simulated second, and
// dumpCheck how often it looks for the first sight of a broken invariant between its check points.
const (
	dumpKeep  = 5
	dumpCheck = 100_000
)

// factsRing is what a failing run leaves to debug it from: every node's facts, as a collector
// reads them, once a simulated second for the last dumpKeep seconds, those seconds and the facts
// at the first sight of a broken invariant, and the facts at the failure. A run that fails writes
// them to a directory it keeps; the rock-solid commands read one with --from.
type factsRing struct {
	r           *nodesRun
	seed        uint64
	snaps       []snapshot
	next, check core.Tick
	first       *sim.Violation
	firstAt     core.Tick
	beforeFirst []snapshot
	dir         string
}

// snapshot is every node's facts at one tick, as each node's JSON answer.
type snapshot struct {
	at    core.Tick
	nodes []nodeFacts
}

type nodeFacts struct {
	id   uint32
	body []byte
}

// read is node id's answer now, as the collector reads it: a voter's or a storage node's facts,
// none from a node down or paused. It is built at the instant of its read, so no age.
func (r *nodesRun) read(id uint32) ops.Read {
	at := r.s.Time()
	rd := ops.Read{Node: id, Sent: at, Got: at}
	n := r.s.Node(id)
	if !n.Up() || n.Paused() {
		rd.Err = "down"
		return rd
	}
	ctx := n.Context()
	f := &ops.Facts{Schema: ops.FactsV1}
	if id < firstStore {
		var rep CtlReport
		rep.Facts(&ctx, r.vs[id-firstVoter].h, id, 1, f)
	} else {
		sr := r.ns[id-firstStore]
		if sr.nl.N != nil {
			sr.nl.N.Facts(&ctx, f)
		}
		for _, dm := range sr.dms {
			if dm.dl.D == nil {
				f.Disks = append(f.Disks, ops.Disk{Loop: dm.dl.Cfg.Loop, State: "waiting"})
				continue
			}
			var p ops.Facts
			dm.dl.D.Facts(&ctx, &p)
			f.Add(&p)
		}
	}
	f.Node.ID, f.Node.Run = id, r.boots[id]
	rd.Facts = f
	return rd
}

// take is every node's facts now; a node down or paused has none.
func (f *factsRing) take() snapshot {
	s := snapshot{at: f.r.s.Time()}
	for id := uint32(firstVoter); id < firstStore+uint32(len(devicesOn)); id++ {
		if rd := f.r.read(id); rd.Facts != nil {
			b, err := json.Marshal(rd.Facts)
			if err != nil {
				f.r.t.Fatal(err)
			}
			s.nodes = append(s.nodes, nodeFacts{id, b})
		}
	}
	return s
}

// step keeps a snapshot once a simulated second, and looks for a broken invariant every dumpCheck
// until it first finds one, keeping the snapshots before it and one at it.
func (f *factsRing) step() {
	now := f.r.s.Time()
	if now >= f.next {
		if len(f.snaps) == dumpKeep {
			f.snaps = f.snaps[:copy(f.snaps, f.snaps[1:])]
		}
		f.snaps, f.next = append(f.snaps, f.take()), now+Interval
	}
	if f.first == nil && now >= f.check {
		f.check = now + dumpCheck
		if v := f.r.inv.Broken(); v != nil {
			f.first, f.firstAt, f.beforeFirst = v, now, append(slices.Clone(f.snaps), f.take())
		}
	}
}

// write writes the snapshots it kept and every node's facts now to the run's dump directory, and
// appends where they are and how to read them.
func (f *factsRing) write(b []byte) []byte {
	if f.dir == "" {
		dir, err := os.MkdirTemp("", fmt.Sprintf("rock-solid-facts-%s-seed%d-", strings.ReplaceAll(f.r.t.Name(), "/", "_"), f.seed))
		if err != nil {
			return fmt.Appendf(b, "no facts written: %v\n", err)
		}
		f.dir = dir
		f.r.t.Cleanup(func() {
			if !f.r.t.Failed() {
				os.RemoveAll(dir)
			}
		})
	}
	all := append(append(slices.Clone(f.beforeFirst), f.snaps...), f.take())
	slices.SortFunc(all, func(a, b snapshot) int { return int(a.at) - int(b.at) })
	all = slices.CompactFunc(all, func(a, b snapshot) bool { return a.at == b.at })
	b = fmt.Appendf(b, "every node's facts, once a simulated second before the failure, in %s:\n", f.dir)
	var names []string
	for _, s := range all {
		name, err := s.write(f.dir)
		if err != nil {
			return fmt.Appendf(b, "  %v\n", err)
		}
		names = append(names, filepath.Join(f.dir, name))
		b = fmt.Appendf(b, "  %s", name)
		switch {
		case f.first != nil && s.at == f.firstAt:
			b = fmt.Appendf(b, "  the first sight of %q: %v", f.first.Name, f.first.Err)
		case s.at == f.r.s.Time():
			b = append(b, "  now"...)
		}
		b = append(b, '\n')
	}
	last := names[len(names)-1]
	if f.first != nil {
		i := slices.Index(names, filepath.Join(f.dir, snapName(f.firstAt)))
		last = names[i]
		if i > 0 {
			b = fmt.Appendf(b, "  rock-solid facts --diff --from %s,%s\n", names[i-1], last)
		}
	}
	return fmt.Appendf(b, "  rock-solid status --from %s\n", last)
}

// snapName is a snapshot's directory, named by its simulated time in seconds.
func snapName(at core.Tick) string { return fmt.Sprintf("t%06d.%06d", at/1_000_000, at%1_000_000) }

// write writes each node's facts to dir/<snapName>/node-<id>.json, dated at its simulated time
// from the Unix epoch, which the collector takes as the time it read them.
func (s *snapshot) write(dir string) (string, error) {
	name := snapName(s.at)
	d := filepath.Join(dir, name)
	if err := os.MkdirAll(d, 0o755); err != nil {
		return name, err
	}
	at := time.Unix(0, 0).Add(time.Duration(s.at) * time.Microsecond)
	for _, n := range s.nodes {
		p := filepath.Join(d, fmt.Sprintf("node-%d.json", n.id))
		if err := os.WriteFile(p, n.body, 0o644); err != nil {
			return name, err
		}
		if err := os.Chtimes(p, at, at); err != nil {
			return name, err
		}
	}
	return name, nil
}

// A run failing a planted invariant writes every node's facts at the first sight of it, the
// seconds before it and at the failure, and names them with the commands that read them.
func TestAFailingRunWritesItsFacts(t *testing.T) {
	const failAt = 20 * Interval
	r := newNodesRun(t, 0, loopPlants{})
	r.inv.Register("planted", func() error {
		if r.s.Time() >= failAt {
			return errors.New("planted to fail")
		}
		return nil
	})
	err := r.run()
	if err == nil || !strings.Contains(err.Error(), `invariant "planted"`) {
		t.Fatalf("the run gave %v, not the planted invariant", err)
	}
	dir := r.ring.dir
	if dir == "" || !strings.Contains(err.Error(), "rock-solid status --from "+dir) {
		t.Fatalf("the error names no dump directory and command:\n%v", err)
	}
	snaps, _ := filepath.Glob(filepath.Join(dir, "t*"))
	var first string
	for _, s := range snaps {
		var sec, us int64
		if _, err := fmt.Sscanf(filepath.Base(s), "t%d.%d", &sec, &us); err != nil {
			t.Fatal(err)
		}
		if at := core.Tick(sec*1_000_000 + us); at >= failAt && at < failAt+dumpCheck {
			first = s
		}
	}
	if first == "" || len(snaps) < dumpKeep+2 || !strings.Contains(err.Error(), filepath.Base(first)+`  the first sight of "planted"`) {
		t.Fatalf("snapshots %v hold none within %d of %d named as the first sight:\n%v", snaps, dumpCheck, failAt, err)
	}
	files, _ := filepath.Glob(filepath.Join(first, "node-*.json"))
	if len(files) == 0 {
		t.Fatalf("no node's facts at the first sight in %s", first)
	}
	for _, p := range files {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if f, err := ops.DecodeFacts(b); err != nil || fmt.Sprintf("node-%d.json", f.Node.ID) != filepath.Base(p) {
			t.Fatalf("%s: node %d, %v", p, f.Node.ID, err)
		}
	}
}
