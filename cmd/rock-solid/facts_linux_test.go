package main

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// runNode runs a node of cfg in the test process, its admin port on a port of its own.
func runNode(t *testing.T, cfg nodeConfig) *storageNode {
	t.Helper()
	p, _ := runNodeStop(t, cfg)
	return p
}

// runNodeStop is runNode, and returns what stops it as well.
func runNodeStop(t *testing.T, cfg nodeConfig) (*storageNode, func()) {
	t.Helper()
	cfg.Admin = "127.0.0.1:0"
	p, err := newNode(cfg)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- p.Run() }()
	stop := sync.OnceFunc(func() {
		p.Stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(stop)
	return p, stop
}

// get is the answer on path from the admin port s listens on, an error unless 200 OK.
func get(s *facts, path string) ([]byte, error) {
	rp, err := http.Get("http://" + s.ln.Addr().String() + path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rp.Body.Close() }()
	b, err := io.ReadAll(rp.Body)
	if err != nil {
		return nil, err
	}
	if rp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", rp.Status, b)
	}
	return b, nil
}

// getFacts is the decoded answer on GET /facts from s's admin port.
func getFacts(t *testing.T, s *facts) ops.Facts {
	t.Helper()
	b, err := get(s, "/facts")
	if err != nil {
		t.Fatal(err)
	}
	f, err := ops.DecodeFacts(b)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func local(port int) netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port))
}

// countFills counts each loop's calls of s.fill and s.pg.
func countFills(s *facts) func() map[int]int {
	var mu sync.Mutex
	calls := map[int]int{}
	fill, pg := s.fill, s.pg
	s.fill = func(i int, ctx *core.Context, f *ops.Facts) {
		mu.Lock()
		calls[i]++
		mu.Unlock()
		fill(i, ctx, f)
	}
	s.pg = func(i int, ctx *core.Context, p *ops.PGFacts) bool {
		mu.Lock()
		calls[i]++
		mu.Unlock()
		return pg(i, ctx, p)
	}
	return func() map[int]int {
		mu.Lock()
		defer mu.Unlock()
		return maps.Clone(calls)
	}
}

// The admin port answers a CPU profile, gzip as `go tool pprof` reads it, and none of net/http/pprof's other pages.
func TestTheAdminPortAnswersACPUProfile(t *testing.T) {
	base := freeBase(t, 2)
	p := runNode(t, nodeConfig{Node: 3, Ctls: []voter{{1, local(base + 1)}}, Group: ctlGroup, Listen: local(base), Client: true})
	b, err := get(&p.facts, "/debug/pprof/profile?seconds=1")
	if err != nil || !bytes.HasPrefix(b, []byte{0x1f, 0x8b}) {
		t.Fatalf("GET /debug/pprof/profile: %v %.200q", err, b)
	}
	for _, path := range []string{"/debug/pprof/", "/debug/pprof/cmdline"} {
		if _, err := get(&p.facts, path); err == nil {
			t.Fatalf("GET %s was answered", path)
		}
	}
}

// A storage node's answer holds each loop's part, each copied by one call on its loop per request:
// the node machine's on loop 0, each device's disk and the MetaStore replica the shard map places
// on it on the device's loop; a control-plane voter's holds its replica, as leader the table, and the
// address each node that dialed it came from.
func TestFactsAnsweredByEachLoop(t *testing.T) {
	t.Parallel()
	dir := testDir(t)
	c := runCtl(t, dir)
	a, b := filepath.Join(dir, "facts-dev-a"), filepath.Join(dir, "facts-dev-b")
	device(t, a, false)
	device(t, b, false)
	base := freeBase(t, 3)
	p := runNode(t, nodeConfig{Node: 2, Ctls: []voter{{1, local(c.Port)}}, Group: ctlGroup, Listen: local(base), Devices: []string{a, b},
		Class: "ssd", Flags: []ops.Flag{{Name: "node", Value: "2"}}})
	calls := countFills(&p.facts)
	var f ops.Facts
	if !settles(c, func() bool {
		f = getFacts(t, &p.facts)
		return len(f.Disks) == 2 && f.Disks[0].State == "open" && f.Disks[1].State == "open" && len(f.Replicas) == 1 && f.Replicas[0].Leader == f.Replicas[0].ID
	}) {
		t.Fatalf("the node never reported both disks open and a replica leading: %+v", f)
	}
	if n := calls(); n[0] != n[1] || n[1] != n[2] || len(n) != 3 {
		t.Fatalf("calls per loop %v", n)
	}
	if f.Node.ID != 2 || !slices.Equal(f.Node.Roles, []string{"storage"}) || f.Node.BootUs == 0 || f.Node.Run == 0 || f.Node.Wall == "" ||
		f.Map.ReportsTo != 1 || len(f.Node.Hosts) != 1 || f.Node.Hosts[0] != (ops.Host{Node: 1, Addr: local(c.Port).String(), Ctl: true}) || f.Unanswered != nil {
		t.Fatalf("the node's part: %+v %+v %v", f.Node, f.Map, f.Unanswered)
	}
	for i, k := range f.Disks {
		if k.Loop != uint32(i+1) || k.Path != []string{a, b}[i] || k.Device != deviceID(k.Path) || k.Disk == 0 || k.Log == 0 || k.Run == 0 {
			t.Fatalf("disk %d: %+v", i, k)
		}
	}
	if r := f.Replicas[0]; r.Group != dataGroup || r.Loop == 0 || r.Leader != r.ID || r.Commit == 0 {
		t.Fatalf("the replica %+v", r)
	}

	v := getFacts(t, &c.facts)
	if len(v.Replicas) != 1 || v.Replicas[0].Group != ctlGroup || v.Replicas[0].Leader != 1 || v.Map.ReportsTo != 1 ||
		!slices.Equal(v.Node.Roles, []string{"control-plane"}) || !slices.Contains(v.Node.Hosts, ops.Host{Node: 2, Addr: "127.0.0.1:0"}) {
		t.Fatalf("the voter's answer, which names the node that dialed it: %+v", v)
	}
}

// Requests within a second, at once or one after another, build one answer per path: each loop
// is called once, and the answer carries the CLOCK_BOOTTIME it was built at, so a reader sees its
// age. A PG no loop's table holds is refused, and its refusal is not kept.
func TestFactsServerBuildsOncePerSecond(t *testing.T) {
	base := freeBase(t, 2)
	p := runNode(t, nodeConfig{Node: 3, Ctls: []voter{{1, local(base + 1)}}, Group: ctlGroup, Listen: local(base), Client: true})
	calls := countFills(&p.facts)
	start, before := time.Now(), boottime()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := get(&p.facts, "/facts"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	first := getFacts(t, &p.facts)
	if built := first.Node.BuiltUs; built < before || built > boottime() {
		t.Fatalf("an answer built after %d says it was built at %d", before, built)
	}
	if again := getFacts(t, &p.facts); again.Node.BuiltUs == first.Node.BuiltUs && (again.AgeUs <= first.AgeUs || again.AgeUs >= core.Tick(time.Second/time.Microsecond)) {
		t.Fatalf("an answer served again from its build says it is %d µs old, the one before %d µs", again.AgeUs, first.AgeUs)
	}
	if n := calls(); n[0] != 1 && time.Since(start) < time.Second {
		t.Fatalf("nine requests within a second called loop 0 %d times", n[0])
	}
	for range 2 {
		if _, err := get(&p.facts, "/facts/pg/1.0"); err == nil {
			t.Fatal("a PG the node holds no table of was answered")
		}
	}
	if n := calls(); n[0] != 2 && time.Since(start) < time.Second {
		t.Fatalf("/facts and two refused requests for one PG within a second called loop 0 %d times, not once per path", n[0])
	}
	time.Sleep(time.Second)
	if f := getFacts(t, &p.facts); f.Node.BuiltUs < first.Node.BuiltUs+core.Tick(time.Second/time.Microsecond) {
		t.Fatalf("an answer a second later was built at %d, the first at %d", f.Node.BuiltUs, first.Node.BuiltUs)
	}
	if n := calls(); n[0] != 3 {
		t.Fatalf("a request a second later called loop 0 %d times in all, not 3", n[0])
	}
}

// A loop that does not answer in time is named in the answer, beside the parts the other loops
// gave; it gets no new call while it holds one, so later answers come without waiting for it, and
// once it runs its call it answers again.
func TestFactsWithAStuckLoop(t *testing.T) {
	dir := testDir(t)
	a, b := filepath.Join(dir, "stuck-dev-a"), filepath.Join(dir, "stuck-dev-b")
	device(t, a, false)
	device(t, b, false)
	base := freeBase(t, 2)
	p := runNode(t, nodeConfig{Node: 2, Ctls: []voter{{1, local(base + 1)}}, Group: ctlGroup, Listen: local(base), Devices: []string{a, b}, Class: "ssd"})
	stuck := make(chan struct{})
	release := sync.OnceFunc(func() { close(stuck) })
	t.Cleanup(release)
	fill := p.facts.fill
	p.facts.fill = func(i int, ctx *core.Context, f *ops.Facts) {
		if i == 2 {
			<-stuck
		}
		fill(i, ctx, f)
	}
	p.facts.wait = 300 * time.Millisecond
	f := getFacts(t, &p.facts)
	if !slices.Equal(f.Unanswered, []uint32{2}) || len(f.Disks) != 1 || f.Disks[0].Loop != 1 || f.Node.ID != 2 || len(f.Node.Roles) == 0 {
		t.Fatalf("the answer with loop 2 stuck: %+v", f)
	}
	time.Sleep(time.Second)
	at := time.Now()
	f = getFacts(t, &p.facts)
	if took := time.Since(at); took >= p.facts.wait || !slices.Equal(f.Unanswered, []uint32{2}) || len(f.Disks) != 1 {
		t.Fatalf("a second answer took %v: %+v", took, f)
	}
	m := &p.loops[2].mail
	m.mu.Lock()
	queued := len(m.fs)
	m.mu.Unlock()
	if queued != 0 {
		t.Fatalf("the stuck loop was posted %d calls more", queued)
	}
	release()
	time.Sleep(time.Second)
	if f = getFacts(t, &p.facts); f.Unanswered != nil || len(f.Disks) != 2 {
		t.Fatalf("the answer once loop 2 ran its call: %+v", f)
	}
}

// A request that waited on a build a stuck loop held past a second builds again rather than take
// that build's parts, which the other loops copied when it started: no answer is older than a second.
func TestFactsWaitedPastASecondAreBuiltAgain(t *testing.T) {
	dir := testDir(t)
	a, b := filepath.Join(dir, "waited-dev-a"), filepath.Join(dir, "waited-dev-b")
	device(t, a, false)
	device(t, b, false)
	base := freeBase(t, 2)
	p := runNode(t, nodeConfig{Node: 2, Ctls: []voter{{1, local(base + 1)}}, Group: ctlGroup, Listen: local(base), Devices: []string{a, b}, Class: "ssd"})
	stuck, started := make(chan struct{}), make(chan struct{}, 1)
	release := sync.OnceFunc(func() { close(stuck) })
	t.Cleanup(release)
	fill := p.facts.fill
	p.facts.fill = func(i int, ctx *core.Context, f *ops.Facts) {
		switch i {
		case 0:
			select {
			case started <- struct{}{}:
			default:
			}
		case 2:
			<-stuck
		}
		fill(i, ctx, f)
	}
	p.facts.wait = ops.AnswerAge + 500*time.Millisecond
	calls := countFills(&p.facts)
	first := make(chan error, 1)
	go func() {
		_, err := get(&p.facts, "/facts")
		first <- err
	}()
	<-started
	f := getFacts(t, &p.facts)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if n := calls()[0]; n != 2 || !slices.Equal(f.Unanswered, []uint32{2}) {
		t.Fatalf("loop 0 copied its part %d times for a request that waited %v on a build: %+v", n, p.facts.wait, f)
	}
}

// A storage node and a client-only node whose voter does not answer still answer from their own
// state: the device waiting for its first membership. A node that joined, then lost its voter,
// still reports its table, its members and its replica.
func TestFactsWithoutControlPlane(t *testing.T) {
	t.Run("never joined", func(t *testing.T) {
		dir := testDir(t)
		a := filepath.Join(dir, "facts-alone-dev")
		device(t, a, false)
		base := freeBase(t, 4)
		ctls := []voter{{1, local(base + 3)}}
		p := runNode(t, nodeConfig{Node: 2, Ctls: ctls, Group: ctlGroup, Listen: local(base), Devices: []string{a}, Class: "ssd"})
		q := runNode(t, nodeConfig{Node: 3, Ctls: ctls, Group: ctlGroup, Listen: local(base + 2), Client: true})
		f := getFacts(t, &p.facts)
		if f.Node.ID != 2 || len(f.Disks) != 1 || f.Disks[0].State != "waiting" || f.Disks[0].Path != a || f.Map.Epoch != 0 || f.Map.ReportsTo != 1 {
			t.Fatalf("the storage node's answer: %+v", f)
		}
		g := getFacts(t, &q.facts)
		if g.Node.ID != 3 || !slices.Equal(g.Node.Roles, []string{"client"}) || len(g.Disks) != 0 || g.Session.LeaseLeftUs != 0 {
			t.Fatalf("the client's answer: %+v", g)
		}
	})
	t.Run("joined", func(t *testing.T) {
		dir := testDir(t)
		c, stop := runCtlOn(t, dir, 0, true)
		a := filepath.Join(dir, "facts-joined-dev")
		device(t, a, false)
		p := runNode(t, nodeConfig{Node: 2, Ctls: []voter{{1, local(c.Port)}}, Group: ctlGroup, Listen: local(freeBase(t, 1)), Devices: []string{a}, Class: "ssd"})
		var f ops.Facts
		if !settles(c, func() bool {
			f = getFacts(t, &p.facts)
			return len(f.Disks) == 1 && f.Disks[0].State == "open" && len(f.Replicas) == 1
		}) {
			t.Fatalf("the node never joined: %+v", f)
		}
		if code, said := admin(c, "pool", "1", "-replicas", "1", "-min-live", "1", "-failure-domain", "disk", "-pg-count", "4"); code != 0 {
			t.Fatalf("the pool command exited %d: %s", code, said)
		}
		// A primary is active before the leader commits the table that records its activation.
		settled := func() {
			t.Helper()
			if _, ok := moving(func() (string, bool) {
				epoch := onLeader(t, c, func(_ *core.Context, c *meta.Control) uint64 { return c.Table().Epoch })
				f = getFacts(t, &p.facts)
				return fmt.Sprint(voterState(c), epoch, f.Map), len(f.Members) == 4 && f.Map.Epoch == epoch && f.Disks[0].Epoch == epoch &&
					!slices.ContainsFunc(f.Members, func(m ops.Member) bool { return m.Role != "primary" || !m.Active || m.Activated != m.Interval })
			}); !ok {
				t.Fatalf("the node never led the pool's PGs at the leader's table: %+v", f)
			}
		}
		settled()
		col := collector{cluster: "test", nodes: c.facts.ln.Addr().String() + "," + p.facts.ln.Addr().String(), kubectl: "/nonexistent", timeout: 3 * time.Second, config: t.TempDir()}
		var st *ops.Status
		if !within(30*time.Second, func() bool {
			st = col.collect()
			return healthyButFewNodes(st) && st.Map.From == "leader" && len(st.PGs) == 4 && len(st.Nodes) == 2
		}) {
			t.Fatalf("the collector reads the running cluster as %s:\n%s", st.Name, st.Text())
		}
		settled()
		stop()
		time.Sleep(2 * time.Second)
		g := getFacts(t, &p.facts)
		gm, fm := g.Map, f.Map
		gm.MembershipAgeUs, gm.MovesInUs, fm.MembershipAgeUs, fm.MovesInUs = 0, 0, 0, 0
		if gm != fm || !reflect.DeepEqual(g.Members, f.Members) || len(g.Replicas) != 1 || g.Replicas[0].Group != f.Replicas[0].Group ||
			g.Disks[0].State != "open" || g.Disks[0].Epoch != f.Map.Epoch || g.Unanswered != nil {
			t.Fatalf("with its voter gone the node answers %+v, having answered %+v", g, f)
		}
	})
}

// Every voter answers on its admin port; a follower reports its replica supporting the leader, and
// copies its cluster map again only once its applied index moves, so a second answer allocates
// nothing. The leader, under its lease, reads each follower live while its fortification runs, and
// a stopped follower not live once its grants lapse.
func TestFactsOfAFollowingVoter(t *testing.T) {
	cs, stops, _ := runVoters(t, 3)
	read := func(p *ctl) (ops.Facts, bool) {
		b, err := get(&p.facts, "/facts")
		if err != nil {
			return ops.Facts{}, false
		}
		f, err := ops.DecodeFacts(b)
		if err != nil {
			t.Fatal(err)
		}
		return f, true
	}
	live := func(f ops.Facts) (n int) {
		for _, fl := range f.Replicas[0].Followers {
			if fl.Live {
				n++
			}
		}
		return n
	}
	var fs []ops.Facts
	if !within(60*time.Second, func() bool {
		fs = fs[:0]
		for _, p := range cs {
			f, ok := read(p)
			if !ok {
				return false
			}
			fs = append(fs, f)
		}
		leaders := 0
		for _, f := range fs {
			if len(f.Replicas) != 1 || f.Replicas[0].Leader == 0 || f.Replicas[0].Leader != fs[0].Replicas[0].Leader {
				return false
			}
			if r := f.Replicas[0]; r.Leader == r.ID && r.Lease && live(f) == 2 {
				leaders++
			}
		}
		return leaders == 1
	}) {
		t.Fatalf("the voters never agreed on one leader: %+v", fs)
	}
	for _, f := range fs {
		if r := f.Replicas[0]; r.Leader != r.ID && (r.Group != ctlGroup || f.Map.ReportsTo != 0 || len(r.Followers) != 0 || r.Term == 0 || f.Ctl == nil || f.Leader != nil) {
			t.Fatalf("a follower's answer: %+v", f)
		} else if r.Leader == r.ID && (f.Ctl == nil || f.Leader != nil && !r.Lease) {
			t.Fatalf("the leader's answer lacks its cluster map, or holds soft state without its lease: %+v", f)
		}
	}
	follower := slices.IndexFunc(fs, func(f ops.Facts) bool { return f.Replicas[0].Leader != f.Replicas[0].ID })
	lead := slices.IndexFunc(fs, func(f ops.Facts) bool { return f.Replicas[0].Leader == f.Replicas[0].ID })
	other := 3 - follower - lead
	stops[other]()
	var f ops.Facts
	if !within(10*time.Second, func() bool {
		var ok bool
		f, ok = read(cs[lead])
		return ok && len(f.Replicas) == 1 && len(f.Replicas[0].Followers) == 2 && live(f) == 1 &&
			slices.ContainsFunc(f.Replicas[0].Followers, func(fl ops.Follower) bool { return fl.ID == uint64(other+1) && !fl.Live })
	}) {
		t.Fatalf("with voter %d stopped the leader reads its followers %+v", other+1, f.Replicas)
	}
	stops[lead]()
	p := cs[follower]
	allocs := make(chan float64)
	p.call(func(ctx *core.Context, h *meta.CtlHost) {
		var f ops.Facts
		fill := func() {
			f.Reset()
			p.m.report.Facts(ctx, h, p.cfg.Node, 0, &f)
		}
		allocs <- testing.AllocsPerRun(20, fill)
	})
	if n := <-allocs; n != 0 {
		t.Fatalf("a follower's facts allocate %v times per answer", n)
	}
}

// healthyButFewNodes reports whether st is healthy but for metadata groups placed on fewer than
// three voters, as a test cluster of fewer than three storage nodes reads.
func healthyButFewNodes(st *ops.Status) bool {
	return st.State == ops.Healthy || st.State == ops.Degraded && !slices.ContainsFunc(st.Now, func(it ops.Item) bool {
		return it.State != ops.Healthy && !strings.Contains(it.Text, "voters placed, so one node stopping")
	})
}
