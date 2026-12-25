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

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// dumpKeep is how many snapshots of every node's facts a run keeps, one a simulated second.
const dumpKeep = 5

// factsRing is what a failing run leaves to debug it from: every node's facts, as a collector
// reads them, once a simulated second for the last dumpKeep seconds, those seconds and the facts
// at the first sight of a broken invariant, the facts at each of the last dumpKeep stores' stops,
// and the facts at the failure. A run that fails writes them to a directory it keeps; the
// rock-solid commands read one with --from.
type factsRing struct {
	r           *nodesRun
	seed        uint64
	snaps       []snapshot
	stopped     map[*chunkstore.Store]bool
	stops       []snapshot
	next        core.Tick
	first       *sim.Violation
	firstAt     core.Tick
	beforeFirst []snapshot
	dir         string
}

// snapshot is every node's facts at one tick, as each node's JSON answer, and why it was taken
// off the once-a-second beat.
type snapshot struct {
	at    core.Tick
	nodes []nodeFacts
	why   string
}

// nodeFacts is a node's JSON answer, or for a node down or paused why it has none.
type nodeFacts struct {
	id   uint32
	body []byte
	down bool
}

// read is node id's answer now, as the collector reads it: a voter's or a storage node's facts,
// none from a node down or paused. It is built at the instant of its read, so no age; its hosts are
// what a daemon's command line would name: a voter's the voters, a storage node's every node.
func (r *nodesRun) read(id uint32) ops.Read {
	at := r.s.Time()
	rd := ops.Read{Node: id, Sent: at, Got: at}
	n := r.s.Node(id)
	switch {
	case !n.Up():
		rd.Err = "down"
		return rd
	case n.Paused():
		rd.Err = "paused"
		return rd
	}
	ctx := n.Context()
	f := &ops.Facts{Schema: ops.FactsV1}
	if id < firstStore {
		var rep CtlReport
		v := r.vs[id-firstVoter]
		rep.Facts(&ctx, v.h, id, 1, f)
		if v.ask != nil {
			_, err := v.ask.Done()
			f.CtlVoter = &ops.CtlVoter{Asking: true, Fenced: err != nil, Silent: v.ask.Silent(nil), NoLog: v.ask.Named(nil)}
		}
	} else {
		sr := r.client
		if sr == nil || id != sr.id {
			sr = r.ns[id-firstStore]
		}
		if sr.nl.N != nil {
			sr.nl.N.Facts(&ctx, f)
		}
		if sr.wb != nil {
			m := ops.Mount{Volume: 1, State: "mounted"}
			sr.wb.fact(ctx.Now, &m)
			f.Mounts = append(f.Mounts, m)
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
	for h := uint32(firstVoter); h < firstStore+uint32(len(devicesOn)); h++ {
		if h != id && (h < firstStore || id >= firstStore) {
			f.Node.Hosts = append(f.Node.Hosts, ops.Host{Node: h, Addr: fmt.Sprintf("10.0.0.%d:7000", h), Ctl: h < firstStore})
		}
	}
	rd.Facts = f
	return rd
}

// take is every node's facts now, or that it is down or paused.
func (f *factsRing) take() snapshot {
	s := snapshot{at: f.r.s.Time()}
	var ids []uint32
	for id := uint32(firstVoter); id < firstStore+uint32(len(devicesOn)); id++ {
		ids = append(ids, id)
	}
	if f.r.client != nil {
		ids = append(ids, f.r.client.id)
	}
	for _, id := range ids {
		rd := f.r.read(id)
		if rd.Facts == nil {
			s.nodes = append(s.nodes, nodeFacts{id, []byte(rd.Err + " when the run saved its facts\n"), true})
			continue
		}
		b, err := json.Marshal(rd.Facts)
		if err != nil {
			f.r.t.Fatal(err)
		}
		s.nodes = append(s.nodes, nodeFacts{id, b, false})
	}
	return s
}

// step keeps a snapshot once a simulated second, and looks for a broken invariant, a recorded one
// at every step and any at each snapshot, until it first finds one, keeping the snapshots up to
// it and one at it: a recorded one is a field read, the others walk stores and histories.
func (f *factsRing) step() {
	now := f.r.s.Time()
	snap := now >= f.next
	if snap {
		if len(f.snaps) == dumpKeep {
			f.snaps = f.snaps[:copy(f.snaps, f.snaps[1:])]
		}
		f.snaps, f.next = append(f.snaps, f.take()), now+Interval
	}
	f.stepStops()
	if f.first != nil {
		return
	}
	v := f.r.inv.Recorded()
	if v == nil && snap {
		v = f.r.inv.Broken()
	}
	if v != nil {
		f.first, f.firstAt, f.beforeFirst = v, now, slices.Clone(f.snaps)
		if !snap {
			f.beforeFirst = append(f.beforeFirst, f.take())
		}
	}
}

// stepStops takes a snapshot when a store stops, so a dump shows a store's state as it stopped
// however long before the failure.
func (f *factsRing) stepStops() {
	for _, sr := range f.r.ns {
		for _, dm := range sr.dms {
			d := dm.dl.D
			if d == nil || d.Store() == nil || d.Store().Err() == nil || f.stopped[d.Store()] {
				continue
			}
			if f.stopped == nil {
				f.stopped = map[*chunkstore.Store]bool{}
			}
			f.stopped[d.Store()] = true
			why := fmt.Sprintf("node %d device %#x's store stopped: %v", sr.id, dm.dl.Cfg.Device, d.Store().Err())
			if n := len(f.stops); n > 0 && f.stops[n-1].at == f.r.s.Time() {
				f.stops[n-1].why += "; " + why
				continue
			}
			if len(f.stops) == dumpKeep {
				f.stops = f.stops[:copy(f.stops, f.stops[1:])]
			}
			s := f.take()
			s.why = why
			f.stops = append(f.stops, s)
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
	all := append(append(append(slices.Clone(f.stops), f.beforeFirst...), f.snaps...), f.take())
	slices.SortStableFunc(all, func(a, b snapshot) int { return int(a.at) - int(b.at) })
	all = slices.CompactFunc(all, func(a, b snapshot) bool { return a.at == b.at })
	b = fmt.Appendf(b, "every node's facts, once a simulated second before the failure and at each store's stop, in %s:\n", f.dir)
	var names []string
	for _, s := range all {
		name, err := s.write(f.dir)
		if err != nil {
			return fmt.Appendf(b, "  %v\n", err)
		}
		names = append(names, filepath.Join(f.dir, name))
		b = fmt.Appendf(b, "  %s", name)
		if s.why != "" {
			b = fmt.Appendf(b, "  %s", s.why)
		}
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

// write writes each node's facts to dir/<snapName>/node-<id>.json, or why it has none to
// node-<id>.down, dated at its simulated time from the Unix epoch, which the collector takes as
// the time it read them.
func (s *snapshot) write(dir string) (string, error) {
	name := snapName(s.at)
	d := filepath.Join(dir, name)
	if err := os.MkdirAll(d, 0o755); err != nil {
		return name, err
	}
	at := time.Unix(0, 0).Add(time.Duration(s.at) * time.Microsecond)
	for _, n := range s.nodes {
		p := filepath.Join(d, fmt.Sprintf("node-%d.json", n.id))
		if n.down {
			p = filepath.Join(d, fmt.Sprintf("node-%d.down", n.id))
		}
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
		if at := core.Tick(sec*1_000_000 + us); at >= failAt && at < failAt+Interval {
			first = s
		}
	}
	if first == "" || len(snaps) < dumpKeep+2 || !strings.Contains(err.Error(), filepath.Base(first)+`  the first sight of "planted"`) {
		t.Fatalf("snapshots %v hold none within %d of %d named as the first sight:\n%v", snaps, Interval, failAt, err)
	}
	for _, s := range snaps {
		if all, _ := filepath.Glob(filepath.Join(s, "node-*")); len(all) != firstStore+len(devicesOn)-firstVoter {
			t.Fatalf("%s holds %v, not one file a node", s, all)
		}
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

// firstGrants is node id's first grant, at the first sight of a broken invariant, buffered past
// it or flushed and buffered past its budget, from its facts in the snapshot taken then; "" for
// none.
func (f *factsRing) firstGrants(id uint32) string {
	if len(f.beforeFirst) == 0 {
		return ""
	}
	for _, n := range f.beforeFirst[len(f.beforeFirst)-1].nodes {
		if n.id != id {
			continue
		}
		fs, err := ops.DecodeFacts(n.body)
		if err != nil {
			return ""
		}
		for _, g := range fs.Session.Grants {
			if g.Buffered > g.Grant || g.Flushed+g.Buffered > g.Budget() {
				return fmt.Sprintf("%+v", g)
			}
		}
	}
	return ""
}

// A storage node whose disks fail every write stops their stores and the MetaStore replicas on
// them, and the facts a failing run leaves name each replica and disk with its error, which status
// reads as a halted replica and a failing disk.
func TestTheDumpNamesAHaltedReplica(t *testing.T) {
	const failAt, failed = 20 * Interval, firstStore + 1
	r := newNodesRun(t, 0, loopPlants{})
	injected := false
	r.planted = func() {
		if !injected && r.s.Time() >= failAt {
			injected = true
			for i := range devicesOn[failed-firstStore] {
				r.s.Node(failed).Disk(i).Inject(sim.Fault{Effect: sim.FailIO, When: sim.OnKind(core.ActDiskWrite)})
			}
		}
	}
	err := r.run()
	if err == nil || r.ring.dir == "" {
		t.Fatalf("the run gave %v and wrote no facts", err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("node %d device ", failed)) || !strings.Contains(err.Error(), "'s store stopped: ") {
		t.Fatalf("the dump names no snapshot at node %d's stores' stop:\n%v", failed, err)
	}
	snaps, _ := filepath.Glob(filepath.Join(r.ring.dir, "t*"))
	in := ops.Input{Cluster: "sim"}
	files, _ := filepath.Glob(filepath.Join(snaps[len(snaps)-1], "node-*.json"))
	var replica, disk string
	for _, p := range files {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		f, err := ops.DecodeFacts(b)
		if err != nil {
			t.Fatal(err)
		}
		for _, rp := range f.Replicas {
			if rp.Error != "" {
				replica = fmt.Sprintf("group %d replica %d: %s", rp.Group, rp.ID, rp.Error)
			}
		}
		for _, k := range f.Disks {
			if k.Error != "" {
				disk = k.Error
			}
		}
		in.Reads = append(in.Reads, ops.Read{Node: f.Node.ID, Facts: &f, Addr: p})
	}
	text := ops.Assess(&in).Text()
	if replica == "" || disk == "" || !strings.Contains(text, "by its own store") || !strings.Contains(text, "its store stopped: "+disk) {
		t.Fatalf("node %d's facts name replica %q and disk error %q; status:\n%s", failed, replica, disk, text)
	}
	t.Logf("%s; status:\n%s", replica, text)
}

// shortRun is a node run stopped at the time at.
func shortRun(t *testing.T, at core.Tick) *nodesRun {
	r := newNodesRun(t, 0, loopPlants{})
	r.inv.Register("stop", func() error {
		if r.s.Time() >= at {
			return errors.New("stop")
		}
		return nil
	})
	if err := r.run(); err == nil {
		t.Fatal("the run did not stop")
	}
	return r
}

// A node run's trace names each message by its chunkstore kind, or as a group's, as a daemon's
// does, not by its first byte.
func TestANodeRunsTraceNamesItsMessages(t *testing.T) {
	tr := string(shortRun(t, 5*Interval).s.Trace())
	for _, name := range []string{"NetSend peer=", "msg=group", "msg=chunk_heartbeat"} {
		if !strings.Contains(tr, name) {
			t.Fatalf("the run's trace has no %q", name)
		}
	}
}

// The control-plane leader's facts give each node's last report's age, which facts --diff sets
// beside a disk's own heartbeat to tell a disk loop that stopped heartbeating from a node the
// leader cannot hear (issue #26).
func TestTheLeadersFactsGiveEachNodesReportAge(t *testing.T) {
	r := shortRun(t, 5*Interval)
	for id := uint32(firstVoter); id < firstStore; id++ {
		f := r.read(id).Facts
		if f == nil || f.Leader == nil {
			continue
		}
		for s := range devicesOn {
			node := firstStore + uint32(s)
			if i := slices.IndexFunc(f.Leader.Nodes, func(n ops.LeaderNode) bool { return n.Node == node }); i < 0 || f.Leader.Nodes[i].HeardAgeUs > 2*Interval {
				t.Fatalf("the leader's facts give nodes %+v, not node %d heard within %d", f.Leader.Nodes, node, 2*Interval)
			}
		}
		return
	}
	t.Fatal("no voter's facts hold the leader's soft state")
}

// A write-back run's facts list its mount on node 4, as a node started with a mount reports it,
// with its session's age and what it holds in hand: in bug107 status read "mounts 0" and the
// dump could not say what a stuck WRITE waited on.
func TestAWriteBackRunsFactsListItsMount(t *testing.T) {
	w := newWbRun(t, wbFirstSeed)
	if err := w.volumes(); err != nil {
		t.Fatal(err)
	}
	if !w.until(setupWithin, func() bool { return w.mounted && w.g.History().Took != 0 }) {
		t.Fatalf("at %d the mount is not ready", w.s.Time())
	}
	w.until(Interval, func() bool { return false })
	f := w.read(w.sr.id).Facts
	if f == nil || len(f.Mounts) != 1 || f.Mounts[0].Volume != 1 || f.Mounts[0].State != "mounted" || f.Mounts[0].SessionAgeUs == 0 || len(f.Mounts[0].InHand) == 0 {
		t.Fatalf("node %d's facts list mounts %+v", w.sr.id, f)
	}
}

// The swarm run's facts list the mount of its client-only node too, whose daemon the run kills as it does the other's.
func TestASwarmRunsFactsListTheClientNodesMount(t *testing.T) {
	w := handOnRun(t, swarmDraw{})
	for _, n := range w.ring.take().nodes {
		var f ops.Facts
		if n.id != swarmClient {
			continue
		}
		if err := json.Unmarshal(n.body, &f); err != nil || len(f.Mounts) != 1 || f.Mounts[0].State != "mounted" || len(f.Mounts[0].InHand) == 0 {
			t.Fatalf("node %d's facts list mounts %+v, error %v", n.id, f.Mounts, err)
		}
		return
	}
	t.Fatalf("the facts leave out node %d", swarmClient)
}
