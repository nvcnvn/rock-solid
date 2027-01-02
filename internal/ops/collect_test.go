package ops

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
)

var update = flag.Bool("update", false, "rewrite the golden files of status and explain")

var at = time.Date(2026, 11, 28, 14, 6, 30, 0, time.UTC)

// cluster is a fact scenario: control-plane voters 10 to 9+ctls, node 10 leading, and storage
// nodes 1 to 3, each with disk n, holding pool 1's 6 PGs on three copies, min_live 2, PG j's
// primary on disk j%3+1, and metadata group 2 with a voter on each.
type cluster struct {
	ctls   int
	facts  []*Facts
	unread []uint32
	kube   *Kube
	noLead time.Duration
	// leaderless is how long each metadata group has been read without a leader.
	leaderless []Leaderless
	violate    []Violation
	unanswered []Unanswered
}

func admin(node uint32) string { return fmt.Sprintf("10.0.0.%d:9400", node) }

func newCluster(ctls int) *cluster {
	c := &cluster{ctls: ctls}
	var hosts []Host
	for n := uint32(1); n <= 3; n++ {
		hosts = append(hosts, Host{Node: n, Addr: fmt.Sprintf("10.0.0.%d:7000", n)})
	}
	for i := range ctls {
		hosts = append(hosts, Host{Node: uint32(10 + i), Addr: fmt.Sprintf("10.0.0.%d:7100", 10+i), Ctl: true})
	}
	tb := Table{Epoch: 7, Pools: []PoolTable{{Pool: 1, Replicas: 3, MinLive: 2}}}
	k := &Ctl{Format: 7, Pools: []Pool{{Pool: 1, Replicas: 3, MinLive: 2, PGCount: 6}}, MapV: 3,
		Sessions: SessionTable{Version: 4, Next: 9, Sessions: []SessionEntry{{ID: 8, Node: 1, Incarnation: 1}}},
		Groups:   []Group{{Group: 1}, {Group: 2, Voters: []Voter{{1, 1, 1}, {2, 2, 2}, {3, 3, 3}}}}}
	l := &Leader{Pools: []PoolState{{Pool: 1, Ready: true, Capacity: 3 << 20, Held: 1 << 20, Available: 2 << 20, Raw: 3 << 20, Balanced: 3 << 20}}}
	for j := range uint32(6) {
		var ms []TableMember
		for k := range uint32(3) {
			ms = append(ms, TableMember{Disk: (j+k)%3 + 1, Mark: "up"})
		}
		tb.Pools[0].PGs = append(tb.Pools[0].PGs, PG{Interval: 2, Activated: 2, Recovered: true, Members: ms})
		l.PGs = append(l.PGs, LeadPG{Pool: 1, PG: j, Interval: 2, Active: true})
	}
	for n := uint32(1); n <= 3; n++ {
		k.Disks = append(k.Disks, RecordedDisk{Disk: n, Log: uint64(100 + n), Node: n, Device: uint64(n), Up: true, Class: "ssd"})
		l.Disks = append(l.Disks, LeaderDisk{Disk: n, Mark: "up", HeardAgeUs: 400_000})
	}
	k.Table = tb
	var followers []Follower
	for i := range ctls {
		k.Groups[0].Voters = append(k.Groups[0].Voters, Voter{ID: uint64(i + 1), Node: uint32(10 + i)})
		if i > 0 {
			followers = append(followers, Follower{ID: uint64(i + 1), Match: 119 - uint64(i), Live: true})
		}
	}
	for i := range ctls {
		id := uint64(i + 1)
		f := &Facts{Schema: FactsV1, Node: Node{ID: uint32(10 + i), Release: 7, Roles: []string{"control-plane"}, Hosts: hosts},
			Replicas: []Replica{{Group: 1, ID: id, Term: 4, Leader: 1, Lease: i == 0, Applied: 120 - id}}, Ctl: k}
		if i == 0 {
			f.Leader, f.Replicas[0].Followers = l, followers
		}
		c.facts = append(c.facts, f)
	}
	for n := uint32(1); n <= 3; n++ {
		f := &Facts{Schema: FactsV1, Node: Node{ID: n, Release: 7, Roles: []string{"storage"}, Hosts: hosts},
			Disks: []Disk{{Disk: n, State: "open", Path: fmt.Sprintf("/dev/disk/by-id/nvme-%d", n)}}, Table: tb,
			Map:      Map{Epoch: 7, Sessions: 4, ShardMap: 3, Format: 7, ReportsTo: 10},
			Replicas: []Replica{{Group: 2, ID: uint64(n), Term: 2, Leader: 1, Commit: 10, Applied: 10}}}
		for j := range uint32(6) {
			if j%3+1 == n {
				f.Members = append(f.Members, Member{Disk: n, Pool: 1, PG: j, Interval: 2, Role: "primary", Active: true, State: "recovered"})
			}
		}
		if n == 1 {
			f.Replicas[0].Followers = []Follower{{ID: 2, Match: 10, Live: true}, {ID: 3, Match: 10, Live: true}}
			f.Session = Session{ID: 8, Incarnation: 1}
			f.Mounts = []Mount{{Volume: 3, Pool: 1, Path: "/var/lib/kubelet/pods/uid-web-0/volumes/kubernetes.io~csi/pvc-3/mount"}}
		}
		c.facts = append(c.facts, f)
	}
	return c
}

func (c *cluster) node(id uint32) *Facts {
	for _, f := range c.facts {
		if f.Node.ID == id {
			return f
		}
	}
	return nil
}

// down marks node n's disk down in the cluster map, since ageUs ago, its PGs' next up member
// leading those it led.
func (c *cluster) down(n uint32, ageUs int64) {
	k := c.node(10).Ctl
	k.Disks[n-1].Up, k.Disks[n-1].DownAgeUs = false, core.Tick(ageUs)
	if l := c.node(10).Leader; l != nil {
		l.Disks[n-1].Mark, l.Disks[n-1].DownAgeUs = "down", core.Tick(ageUs)
	}
	for _, p := range k.Table.Pools {
		for j, g := range p.PGs {
			for i := range g.Members {
				if g.Members[i].Disk == n {
					g.Members[i].Mark = "down"
				}
			}
			if i := slices.IndexFunc(g.Members, func(m TableMember) bool { return m.Mark == "up" }); i > 0 && g.Members[0].Disk == n {
				if f := c.node(g.Members[i].Disk); f != nil {
					f.Members = append(f.Members, Member{Disk: g.Members[i].Disk, Pool: p.Pool, PG: uint32(j), Interval: g.Interval, Role: "primary", Active: true, State: "active"})
				}
			}
		}
	}
	c.unread = append(c.unread, n)
}

// short has PG pg's primary and its last heartbeat report the member at place p lacking copies.
func (c *cluster) short(pg uint32, p uint) {
	for _, f := range c.facts {
		for i := range f.Members {
			if m := &f.Members[i]; m.PG == pg && m.Role == "primary" {
				m.Short, m.Lacking, m.State = m.Short|1<<p, m.Lacking+10, "active"
			}
		}
	}
	c.node(10).Ctl.Table.Pools[0].PGs[pg].Recovered = false
	l := c.node(10).Leader
	l.PGs[pg].Short, l.PGs[pg].Lacking = l.PGs[pg].Short|1<<p, l.PGs[pg].Lacking+10
}

// answer is the read of addr: the node's facts, or no answer from a node in unread.
func (c *cluster) answer(addr string) Read {
	for _, f := range c.facts {
		if admin(f.Node.ID) == addr {
			if slices.Contains(c.unread, f.Node.ID) {
				return Read{Addr: addr, Err: "dial tcp " + addr + ": i/o timeout", LoopPort: true}
			}
			b, err := json.Marshal(f)
			if err != nil {
				panic(err)
			}
			d, err := DecodeFacts(b)
			if err != nil {
				panic(err)
			}
			return Read{Addr: addr, Facts: &d, LoopPort: true, AdminPort: true}
		}
	}
	return Read{Addr: addr, Err: "connection refused"}
}

// discover reads the cluster from seeds as the command line does.
func (c *cluster) discover(seeds ...string) *Discovery {
	d := NewDiscovery(seeds, "9400")
	for next := d.Next(); len(next) > 0; next = d.Next() {
		for _, a := range next {
			d.Took(c.answer(a))
		}
	}
	return d
}

func (c *cluster) status() *Status {
	d := c.discover(admin(1), admin(2), admin(3), admin(10))
	return Assess(&Input{Cluster: "homelab", At: at, Reads: d.Reads(), Kube: c.kube, NoLeaderFor: c.noLead, Leaderless: c.leaderless, Violations: c.violate, Unanswered: c.unanswered})
}

func TestDiscoveryFromOneNode(t *testing.T) {
	c := newCluster(3)
	d := c.discover("10.0.0.2")
	var got []uint32
	for _, r := range d.Reads() {
		if r.Facts != nil {
			got = append(got, r.Node)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, []uint32{1, 2, 3, 10, 11, 12}) || !d.Full() {
		t.Fatalf("from one node the collector read %v of every node", got)
	}

	c = newCluster(1)
	c.facts = append(c.facts, &Facts{Schema: FactsV1, Node: Node{ID: 20, Release: 7, Roles: []string{"client"}}, Session: Session{ID: 9, Incarnation: 1}})
	k := c.node(10).Ctl
	k.Sessions.Sessions = append(k.Sessions.Sessions, SessionEntry{ID: 9, Node: 20, Incarnation: 1})
	if d := c.discover(admin(2)); d.Full() || slices.Contains(d.Saved(nil).Nodes, admin(20)) {
		t.Fatalf("a read that never found client-only node 20, which the session table names, is full: %v", d.Saved(nil).Nodes)
	}
	v := c.node(10)
	v.Node.Hosts = append(slices.Clone(v.Node.Hosts), Host{Node: 20, Addr: "10.0.0.20:0"})
	d = c.discover(admin(2))
	if !d.Full() || !slices.Contains(d.Saved(nil).Nodes, admin(20)) || !slices.ContainsFunc(d.Reads(), func(r Read) bool { return r.Node == 20 && r.Facts != nil }) {
		t.Fatalf("client-only node 20, which its voter saw dial in, is not read: full %v, saved %v", d.Full(), d.Saved(nil).Nodes)
	}
}

func TestDiscoveryWithoutKubernetes(t *testing.T) {
	c := newCluster(1)
	b, err := json.Marshal(c.discover(admin(1)).Saved(nil))
	if err != nil {
		t.Fatal(err)
	}
	saved, err := DecodeSaved(b)
	if err != nil {
		t.Fatal(err)
	}
	c.unread = []uint32{1}
	d := c.discover(Seeds("", "", saved.Nodes, nil)...)
	var got []uint32
	for _, r := range d.Reads() {
		if r.Facts != nil {
			got = append(got, r.Node)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, []uint32{2, 3, 10}) {
		t.Fatalf("with Kubernetes down and the first node silent, the saved list found %v", got)
	}
	if s := Seeds("10.0.0.9", "10.0.0.8", saved.Nodes, []string{"10.0.0.7"}); !slices.Equal(s, []string{"10.0.0.9"}) {
		t.Fatalf("--nodes does not override the other seeds: %v", s)
	}
	if s := c.discover(admin(2)).Saved(append(saved.Nodes, "10.0.0.30:9400")).Nodes; !slices.Contains(s, "10.0.0.30:9400") || !slices.Contains(s, admin(1)) {
		t.Fatalf("a read merged with the saved list drops its nodes: %v", s)
	}
	c.unread = []uint32{3}
	c.node(10).Ctl.Disks[2].Gone = true
	if s := c.discover(admin(2)).Saved(saved.Nodes).Nodes; slices.Contains(s, admin(3)) || !slices.Contains(s, admin(1)) {
		t.Fatalf("the saved list keeps node 3, which the cluster map marks gone and did not answer: %v", s)
	}
	c.unread = nil
	if s := c.discover(admin(2)).Saved(saved.Nodes).Nodes; !slices.Contains(s, admin(3)) {
		t.Fatalf("the saved list drops node 3, which the cluster map marks gone but answered: %v", s)
	}
}

func TestHealthStates(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(c *cluster)
		want  State
		ctls  int
	}{
		{"healthy", func(*cluster) {}, Healthy, 1},
		{"a member down", func(c *cluster) { c.down(3, 30_000_000) }, Degraded, 1},
		{"a member listing chunks", func(c *cluster) { c.short(1, 2) }, Degraded, 1},
		{"a metadata group short a voter", func(c *cluster) {
			c.node(10).Ctl.Groups[1].Voters[2].Disk = 9
		}, Degraded, 1},
		{"a metadata group with no voter placed yet", func(c *cluster) { c.node(10).Ctl.Groups[1].Voters = nil }, Degraded, 1},
		{"a metadata group placed on two voters", func(c *cluster) {
			g := &c.node(10).Ctl.Groups[1]
			g.Voters = g.Voters[:2]
		}, Degraded, 1},
		{"one clean copy", func(c *cluster) { c.down(3, 30_000_000); c.short(0, 1) }, AtRisk, 1},
		{"below min_live", func(c *cluster) { c.down(2, 30_000_000); c.down(3, 30_000_000) }, Unavailable, 1},
		{"unfound chunks", func(c *cluster) { c.node(1).Members[0].Unfound = 2 }, Unavailable, 1},
		{"a pool full", func(c *cluster) { c.node(10).Leader.Pools[0].Full = true }, Unavailable, 1},
		{"a group without a majority", func(c *cluster) {
			v := c.node(10).Ctl.Groups[1].Voters
			v[1].Disk, v[2].Disk = 8, 9
		}, Unavailable, 1},
		{"a group with a voter halted and one down", func(c *cluster) {
			c.node(1).Replicas[0].HaltIndex = 50
			c.node(10).Ctl.Groups[1].Voters[1].Disk = 9
		}, Unavailable, 1},
		{"a control-plane voter the leader does not hear from", func(c *cluster) {
			c.node(10).Replicas[0].Followers[1].Live = false
		}, Degraded, 3},
		{"a control-plane learner and a voter the leader does not hear from", func(c *cluster) {
			f := &c.node(10).Replicas[0].Followers
			(*f)[1].Live = false
			*f = append(*f, Follower{ID: 4, Live: true, Learner: true})
		}, Degraded, 3},
		{"a joint control-plane configuration, each half short a voter", func(c *cluster) {
			r := &c.node(10).Replicas[0]
			r.Followers[1].Live = false
			r.Followers = append(r.Followers, Follower{ID: 4})
			r.Incoming, r.Outgoing = []uint64{1, 2, 4}, []uint64{1, 2, 3}
		}, Degraded, 3},
		{"a control-plane voter halted", func(c *cluster) { c.node(11).Replicas[0].HaltIndex = 9 }, Degraded, 3},
		{"a stopped PG", func(c *cluster) {
			c.node(10).Leader.Pools[0].Blocked = []Blocked{{PG: 1, Stopped: true}}
			c.node(2).Members[0].Active, c.node(2).Members[0].State = false, "peering"
		}, Unavailable, 1},
		{"a cut-off mount on a node out of reach", func(c *cluster) {
			c.node(10).Ctl.Sessions.Sessions[0].Fenced = 4
			c.unread = []uint32{1}
		}, Degraded, 1},
		{"a safety check failed", func(c *cluster) { c.violate = []Violation{{"OneWriter", "two writers of volume 3"}} }, SafetyFailed, 1},
		{"not enough read", func(c *cluster) { c.unread = []uint32{2, 3, 10} }, NotEnoughRead, 1},
	} {
		c := newCluster(tc.ctls)
		tc.setup(c)
		if st := c.status(); st.State != tc.want {
			t.Errorf("%s: state %s, not %s: %+v", tc.name, st.Name, StateName(tc.want), st.Now)
		}
	}
}

// A halted voter's group says how the voter halted and what that calls for.
func TestAHaltedVoterSaysWhyItHalted(t *testing.T) {
	for cause, want := range map[string]string{"decode": "run the release of the group's other voters", "comparison": "rock-solid support-bundle",
		"lost log": "volatile write cache"} {
		c := newCluster(1)
		c.node(1).Replicas[0].HaltIndex, c.node(1).Replicas[0].HaltCause = 50, cause
		st := c.status()
		if i := slices.IndexFunc(st.Now, func(it Item) bool { return strings.HasPrefix(it.Text, "metadata group") }); i < 0 || !strings.Contains(st.Now[i].Text, want) {
			t.Errorf("%s: items %+v, want one saying %q", cause, st.Now, want)
		} else if !strings.Contains(st.Now[i].Action, "delete no copy yet") {
			t.Errorf("%s: its action is %q", cause, st.Now[i].Action)
		}
	}
}

// A group whose every voter a replica comparison halted says none is replaced, so it stays down
// until recovered, and that a support bundle keeps no replica's state.
func TestAGroupAComparisonHaltedWholeSaysItStaysDown(t *testing.T) {
	c := newCluster(1)
	for n := uint32(1); n <= 3; n++ {
		c.halt(n, "comparison")
	}
	st := c.status()
	i := slices.IndexFunc(st.Now, func(it Item) bool { return strings.HasPrefix(it.Text, "metadata group") })
	if i < 0 || !strings.Contains(st.Now[i].Text, "replaces none") || !strings.Contains(st.Now[i].Text, "keeps no replica's state") {
		t.Fatalf("items %+v", st.Now)
	}
}

// A group whose every voter its own store stopped says none is replaced, so it stays down until
// a majority of those stores open again.
func TestAGroupWhoseStoresAllStoppedSaysItStaysDown(t *testing.T) {
	c := newCluster(1)
	for n := uint32(1); n <= 3; n++ {
		c.node(n).Replicas[0].Error = "round 9: I/O error"
	}
	st := c.status()
	i := slices.IndexFunc(st.Now, func(it Item) bool { return strings.HasPrefix(it.Text, "metadata group") })
	if i < 0 || !strings.Contains(st.Now[i].Text, "replaces none") || strings.Contains(st.Now[i].Text, "after refill_after") {
		t.Fatalf("items %+v", st.Now)
	}
}

// A group whose replacement voter never heard from a leader, after the voter it replaced lost its
// log, has no majority and no leader (#92): the empty replica does not count as up, and explain
// shows each replica's term and commit.
func TestAGroupWithAnEmptyVoterAndNoLeaderHasNoMajority(t *testing.T) {
	c := newCluster(1)
	g := &c.node(10).Ctl.Groups[1]
	g.Voters = g.Voters[1:]
	for n := uint32(1); n <= 3; n++ {
		c.node(n).Replicas[0].Leader = 0
	}
	c.node(1).Replicas = nil
	c.node(3).Replicas[0].Term, c.node(3).Replicas[0].Commit = 0, 0
	st := c.status()
	i := slices.IndexFunc(st.Now, func(it Item) bool { return strings.HasPrefix(it.Text, "metadata group 2") })
	if st.State != Unavailable || i < 0 || !strings.Contains(st.Now[i].Text, "1 of 2 voters up") || !strings.Contains(st.Now[i].Text, "no leader") {
		t.Fatalf("state %s, items %+v", st.Name, st.Now)
	}
	out, err := st.Explain("group", "2")
	if err != nil || !strings.Contains(out, "replica 2 on disk 2, term 2, commit 10, no leader known") || !strings.Contains(out, "replica 3 on disk 3, empty: term 0") {
		t.Fatalf("explain group 2: %v\n%s", err, out)
	}
}

func TestHighestStateWins(t *testing.T) {
	c := newCluster(1)
	c.short(1, 2)
	c.node(1).Members[0].Unfound = 1
	c.down(2, 1_000_000)
	if st := c.status(); st.State != Unavailable || len(st.Now) < 2 || st.Now[0].State != Unavailable {
		t.Fatalf("a degraded PG and an unavailable one give %s, items %+v", st.Name, st.Now)
	}
	c = newCluster(1)
	c.violate = []Violation{{"OneWriter", "two writers of volume 3"}}
	c.unread = []uint32{2, 3, 10}
	st := c.status()
	if st.State != NotEnoughRead || !strings.Contains(st.Text(), "OneWriter: two writers of volume 3") {
		t.Fatalf("a violation under state 5: %s\n%s", st.Name, st.Text())
	}
}

func TestUnreachableIsNotDown(t *testing.T) {
	c := newCluster(1)
	c.unread = []uint32{2}
	st := c.status()
	if st.State != Healthy {
		t.Fatalf("a node the cluster map marks up but this collector cannot reach gives %s: %+v", st.Name, st.Now)
	}
	n := st.Nodes[slices.IndexFunc(st.Nodes, func(n NodeStatus) bool { return n.Node == 2 })]
	if n.Read || n.Mark != "up" || !n.LoopPort || n.AdminPort || n.CantReach() != "can't reach node-2, which the cluster map marks up (loop port open, admin port not accepting)" {
		t.Fatalf("node 2 %+v: %s", n, n.CantReach())
	}
	for _, p := range st.PGs {
		if p.Members[0].Node == 2 && (p.From != "leader" || !p.Known || p.Clean != 3) {
			t.Fatalf("PG %d.%d, its primary unread, does not take the leader's heartbeat fields: %+v", p.Pool, p.PG, p)
		}
	}
	text := st.Text()
	if strings.Contains(text, "node-2 down") || !strings.Contains(text, "can't reach node-2") {
		t.Fatalf("node 2 shown as down, or not as can't reach:\n%s", text)
	}
	c.node(3).Node.Release, c.node(3).Unanswered = 0, []uint32{0}
	if text := c.status().Text(); !strings.Contains(text, "node-3 (release unknown)") {
		t.Fatalf("node 3, its loop 0 unanswered, is not shown with its release unknown:\n%s", text)
	}
}

// A node whose flight recorder's last write failed is named with the error, a warning that
// leaves the state as it was.
func TestRecorderNotWritingWarns(t *testing.T) {
	c := newCluster(1)
	c.node(3).Recorder = Recorder{Dir: "/var/lib/rock-solid/recorder/3", Error: "mkdir /var/lib/rock-solid: permission denied", LinesLost: 12}
	st := c.status()
	if text := st.Text(); st.State != Healthy || !strings.Contains(text, "node-3: the flight recorder is not writing: mkdir /var/lib/rock-solid: permission denied, 12 lines lost") {
		t.Fatalf("%s:\n%s", st.Name, text)
	}
}

// A lone node before any pool is healthy with no pool yet, and its -o json lists are [], not null.
func TestNoPoolYet(t *testing.T) {
	f := &Facts{Schema: FactsV1, Node: Node{ID: 1, Release: 7, Roles: []string{"control-plane", "storage"}},
		Replicas: []Replica{{Group: 1, ID: 1, Leader: 1, Lease: true, Applied: 5}},
		Ctl:      &Ctl{Format: 7, Groups: []Group{{Group: 1, Voters: []Voter{{ID: 1, Node: 1}}}}}, Leader: &Leader{}}
	st := Assess(&Input{Cluster: "homelab", At: at, Reads: []Read{{Addr: admin(1), Node: 1, Facts: f}}})
	if text := st.Text(); st.State != Healthy || !strings.Contains(st.Summary, "No pool yet") || !strings.Contains(text, "pgs       none: no pool yet") {
		t.Fatalf("%s:\n%s", st.Name, text)
	}
	if b := mustJSON(t, st); bytes.Contains(b, []byte("null")) {
		t.Fatalf("-o json holds a null:\n%s", b)
	}
}

// A headline that is not a PG's says whether the PGs' data is safe beside it.
func TestDataSafetyBesideAnotherHeadline(t *testing.T) {
	c := newCluster(1)
	v := c.node(10).Ctl.Groups[1].Voters
	v[1].Disk, v[2].Disk = 8, 9
	if st := c.status(); st.State != Unavailable || !strings.Contains(st.Summary, "metadata group 2: 1 of 3 voters up, no majority. PGs: Data is safe") {
		t.Fatalf("%s: %q", st.Name, st.Summary)
	}
	c = newCluster(1)
	c.down(2, 30_000_000)
	c.down(3, 30_000_000)
	if st := c.status(); strings.Contains(st.Summary, "PGs:") {
		t.Fatalf("a PG headline repeats the PGs' safety: %q", st.Summary)
	}
	for _, lost := range []Mount{{UnreadableFiles: []uint64{42}}, {LostFiles: 1}} {
		c = newCluster(1)
		m := &c.node(1).Mounts[0]
		m.UnreadableFiles, m.LostFiles, m.Locks = lost.UnreadableFiles, lost.LostFiles, "node-local until remount"
		if st := c.status(); st.State != Degraded || !strings.HasPrefix(st.Summary, "A mount lost writes") || strings.Contains(st.Summary, "Data is safe") {
			t.Fatalf("%s beside lost writes: %q", st.Name, st.Summary)
		}
	}
}

// A seed address that does not answer and that no node names is no node: outside the count, as an address.
func TestAnUnnamedSeedIsNoNode(t *testing.T) {
	c := newCluster(1)
	d := c.discover(admin(1), "10.0.0.99:9400")
	st := Assess(&Input{Cluster: "homelab", At: at, Reads: d.Reads()})
	if text := st.Text(); !strings.Contains(text, "read 4 of 4 nodes; no answer at 10.0.0.99:9400, which no node names\n") || strings.Contains(text, "can't reach 10.0.0.99") {
		t.Fatalf("%s", text)
	}
}

// explain pg names the members' nodes the primary's node has no address for, in its text and its
// document, and explain node the recorder.
func TestExplainNamesPeersAndRecorder(t *testing.T) {
	c := newCluster(1)
	c.node(10).Leader.Pools[0].Blocked = []Blocked{{PG: 0, Stopped: true}}
	c.node(1).Members[0].Active = false
	for _, n := range []uint32{1, 2, 3} {
		c.node(n).Node.Hosts = slices.DeleteFunc(slices.Clone(c.node(n).Node.Hosts), func(h Host) bool { return !h.Ctl && h.Node != n })
	}
	c.node(1).Recorder = Recorder{Dir: "/var/lib/rock-solid/recorder"}
	m := &c.node(1).Map
	m.Memberships, m.MembershipAgeUs, m.MovesInUs = 14, 2_100_000, 5_400_000
	c.node(3).Map.MovesInUs = 7_500_000
	st := c.status()
	if s, err := st.Explain("pg", "1.0"); err != nil || !strings.Contains(s, "peers    node-1, which holds the primary's copy, has no address for node-2, node-3, from the control plane or its -peers") {
		t.Fatalf("%v:\n%s", err, s)
	}
	if d, _ := st.ExplainDoc("pg", "1.0"); !slices.Equal(d.NoAddressFor, []uint32{2, 3}) {
		t.Fatalf("explain pg -o json names %v as the nodes its primary has no address for", d.NoAddressFor)
	}
	if s, err := st.Explain("pg", "1.1"); err != nil || strings.Contains(s, "peers") {
		t.Fatalf("a healthy PG names peers: %v:\n%s", err, s)
	}
	if s, _ := st.Explain("node", "node-1"); !strings.Contains(s, "recorder writing to /var/lib/rock-solid/recorder\n") ||
		!strings.Contains(s, "reports  to the control-plane voter on node-10, the last of 14 memberships 2.1s ago; it moves to the next voter in 5.4s if none comes\n") {
		t.Fatalf("%s", s)
	}
	if s, _ := st.Explain("node", "node-2"); !strings.Contains(s, "reports  to the control-plane voter on node-10\n") {
		t.Fatalf("a node whose facts have no membership fields (an older release's, or one voter's) reads:\n%s", s)
	}
	if s, _ := st.Explain("node", "node-3"); !strings.Contains(s, "reports  to the control-plane voter on node-10, no membership since it started; it moves to the next voter in 7.5s if none comes\n") {
		t.Fatalf("%s", s)
	}
	if s, _ := st.Explain("node", "node-2"); !strings.Contains(s, "recorder off\n") {
		t.Fatalf("%s", s)
	}
}

func TestUnreadPGsUnknown(t *testing.T) {
	c := newCluster(1)
	c.unread = []uint32{2}
	c.node(10).Leader.PGs = nil
	st := c.status()
	if st.State != Degraded {
		t.Fatalf("PGs neither their primary nor the leader reports give %s", st.Name)
	}
	unknown := 0
	for _, p := range st.PGs {
		if p.Members[0].Node == 2 {
			if p.Known || p.State != "unknown" || p.Health != Degraded {
				t.Fatalf("PG %d.%d %+v", p.Pool, p.PG, p)
			}
			unknown++
		}
	}
	if unknown != 2 || !strings.Contains(st.Now[0].Text, "2 PGs unknown") {
		t.Fatalf("%d PGs unknown, items %+v", unknown, st.Now)
	}

	c = newCluster(1)
	c.node(10).Leader.PGs = nil
	c.down(3, 30_000_000)
	c.unread = append(c.unread, 2)
	if st := c.status(); st.State != Degraded || strings.HasPrefix(st.Summary, "Data is safe") {
		t.Fatalf("unknown PGs with a member down in the cluster map give %s: %q", st.Name, st.Summary)
	}
	c = newCluster(1)
	c.node(10).Ctl.Table.Pools[0].MinLive = 1
	c.node(10).Leader.PGs = nil
	c.down(2, 30_000_000)
	c.down(3, 30_000_000)
	c.unread = append(c.unread, 1)
	for _, p := range c.status().PGs {
		if p.Known || p.Health != AtRisk {
			t.Fatalf("PG %d.%d, unknown with one member of three up, is %s", p.Pool, p.PG, StateName(p.Health))
		}
	}
}

func TestNoLeaderIsUnavailable(t *testing.T) {
	for _, tc := range []struct {
		for_ time.Duration
		want State
	}{{2 * time.Second, Degraded}, {Failover + time.Second, Unavailable}} {
		c := newCluster(3)
		for _, f := range c.facts[:3] {
			f.Replicas[0].Leader, f.Replicas[0].Lease, f.Leader = 0, false, nil
		}
		c.noLead = tc.for_
		st := c.status()
		if st.State != tc.want || st.Map.From != "voter" || st.Map.Node != 10 {
			t.Errorf("no leader for %v: %s from %+v, not %s", tc.for_, st.Name, st.Map, StateName(tc.want))
		}
	}
	c := newCluster(3)
	c.node(10).Replicas[0].Lease = false
	c.noLead = Failover + time.Second
	if st := c.status(); st.State != Unavailable || st.Map.From != "voter" || st.Groups[0].Leader != 0 {
		t.Errorf("a leader whose lease lapsed is read as the leader: %s from %+v, %s", st.Name, st.Map, st.Groups[0].Text)
	}
}

// A metadata group whose voters, a majority up, name no leader is electing within a failover's
// budget and Unavailable past it.
func TestAMetadataGroupWithNoLeaderPastAFailoverIsUnavailable(t *testing.T) {
	for _, tc := range []struct {
		for_ time.Duration
		want State
		rule string
	}{{2 * time.Second, Degraded, "electing"}, {Failover + time.Second, Unavailable, "no_leader"}} {
		c := newCluster(1)
		for n := uint32(1); n <= 3; n++ {
			c.node(n).Replicas[0].Term, c.node(n).Replicas[0].Leader = 3, 0
		}
		c.leaderless = []Leaderless{{Group: 2, For: tc.for_}}
		st := c.status()
		if st.State != tc.want || !slices.ContainsFunc(st.Now, func(it Item) bool { return it.Rule == tc.rule }) || !st.Groups[1].Leaderless() {
			t.Errorf("no leader for %v: %s, items %+v", tc.for_, st.Name, st.Now)
		}
	}
}

// golden compares got with testdata/name, rewriting it under -update.
func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s differs; got:\n%s", path, got)
	}
}

// degraded is a scenario with something on every screen: node 3 down 2 minutes, node 2 out of
// reach, a cut-off mount and a PG recovering.
func degraded() *cluster {
	c := newCluster(1)
	c.down(3, 120_000_000)
	c.short(1, 2)
	c.unread = append(c.unread, 2)
	c.node(10).Ctl.Sessions.Sessions[0].Fenced = 4
	k := &c.node(1).Disks[0]
	k.Segments, k.Writes = Segments{Free: 40, Used: 20, Slot: 2, LiveTenths: [10]uint32{1, 0, 2, 3, 4, 2, 3, 2, 1, 2}}, LogWrites{Data: 1000, Disk: 4500}
	k.Health.SMARTAgeUs, k.Health.WearPercent, k.Health.WrittenDayBytes = 1, 3, 12<<30
	c.kube = &Kube{Nodes: []KubeNode{{Name: "worker-1", Ready: "True", Addrs: []string{"10.0.0.1"}}, {Name: "worker-2", Ready: "True", Addrs: []string{"10.0.0.2"}}},
		Pods:    []KubePod{{Namespace: "web", Name: "web-0", UID: "uid-web-0", Node: "worker-1"}},
		Volumes: []KubeVolume{{Name: "pvc-3", Handle: "3", Volume: 3, Claim: "web/shared", Phase: "Bound"}}}
	return c
}

// A group's replicas carry their last checks from the facts, the control plane's too.
func TestAGroupsReplicasCarryTheirChecks(t *testing.T) {
	c := newCluster(1)
	n := 0
	for _, f := range c.facts {
		for j := range f.Replicas {
			n++
			f.Replicas[j].Checks, f.Replicas[j].CheckIndex, f.Replicas[j].CheckHash, f.Replicas[j].CheckReplayed = true, 9, 77, true
		}
	}
	for _, g := range c.status().Groups {
		for _, r := range g.Replicas {
			if n--; !r.Checks || r.CheckIndex != 9 || r.CheckHash != 77 || !r.CheckReplayed {
				t.Errorf("group %d, control plane %v: replica %+v", g.Group, g.Control, r)
			}
		}
	}
	if n != 0 {
		t.Errorf("%d replicas of the facts are in no group", n)
	}
}

func TestStatusGolden(t *testing.T) {
	st := degraded().status()
	golden(t, "status.golden", []byte(st.Text()+"\n"+st.MountsText()))
	golden(t, "status-healthy.golden", []byte(newCluster(1).status().Text()))
}

func TestExplainGolden(t *testing.T) {
	st := degraded().status()
	var b bytes.Buffer
	for _, q := range [][2]string{{"pg", "1.1"}, {"pg", "1.0"}, {"node", "node-2"}, {"node", "node-3"}, {"disk", "3"},
		{"group", "2"}, {"group", "control-plane"}, {"mount", "web/web-0"}, {"volume", "web/shared"}} {
		s, err := st.Explain(q[0], q[1])
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "$ rock-solid explain %s %s\n%s", q[0], q[1], s)
	}
	golden(t, "explain.golden", b.Bytes())
	c := degraded()
	c.node(10).Leader.Evictions = []Eviction{{Session: 9, Node: 1, FenceInUs: 4_000_000, AskedBy: 2, AgeUs: 2_000_000}}
	c.node(10).Ctl.Table.Pools[0].PGs[0].Members[0].Disk = 7
	c.node(1).Disks[0].Floor = ReplayFloor{Held: true, Gated: true, Pool: 1, PG: 0, AgeUs: 1, LagBytes: 96 << 20, WindowBytes: 64 << 20}
	st = c.status()
	var docs []*ExplainDoc
	for _, q := range [][2]string{{"pg", "1.1"}, {"node", "node-1"}, {"node", "node-2"}, {"node", "node-3"}, {"disk", "1"}, {"disk", "3"}, {"pool", "1"},
		{"group", "2"}, {"group", "control-plane"}, {"mount", "web/web-0"}, {"volume", "web/shared"}} {
		d, err := st.ExplainDoc(q[0], q[1])
		if err != nil {
			t.Fatal(err)
		}
		docs = append(docs, d)
	}
	j, err := json.MarshalIndent(docs, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "explain.json", append(j, '\n'))
	if _, err := st.Explain("pg", "9.9"); !errors.Is(err, ErrExplain) {
		t.Fatalf("explain of a PG the map lacks: %v", err)
	}
}

// keys is every object key path of a JSON value, arrays read through.
func keys(v any, path string, dst []string) []string {
	switch x := v.(type) {
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(x)) {
			dst = keys(x[k], path+"/"+k, append(dst, path+"/"+k))
		}
	case []any:
		for _, e := range x {
			dst = keys(e, path, dst)
		}
	}
	return dst
}

// inSchema reports whether the schema s has a property at path.
func inSchema(s map[string]any, path string) bool {
	for _, k := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		for s["type"] == "array" {
			s = s["items"].(map[string]any)
		}
		p, ok := s["properties"].(map[string]any)[k].(map[string]any)
		if !ok {
			return false
		}
		s = p
	}
	return true
}

func TestStatusSchemaGolden(t *testing.T) {
	got, err := document(StatusV1, Status{})
	if err != nil {
		t.Fatal(err)
	}
	want, err := schemas.ReadFile("status-v1.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var g, w map[string]any
	if err := errors.Join(json.Unmarshal(got, &g), json.Unmarshal(want, &w)); err != nil {
		t.Fatal(err)
	}
	if p := lost(w, g, ""); p != "" {
		t.Fatalf("status-v1.schema.json: the types no longer generate %s, which only a v2 may drop or change", p)
	} else if !bytes.Equal(got, want) {
		t.Fatalf("status-v1.schema.json lacks fields the types add; they generate:\n%s", got)
	}
	b, err := json.Marshal(degraded().status())
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["schema"] != StatusV1 {
		t.Fatalf("schema %v", doc["schema"])
	}
	for _, k := range keys(doc, "", nil) {
		if !inSchema(w, k) {
			t.Errorf("-o json holds %s, which its schema lacks", k)
		}
	}
}

func FuzzDecodeSaved(f *testing.F) {
	f.Add([]byte(`{"schema":"rock-solid.io/nodes/v1","nodes":["10.0.0.1:9400"]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		s, err := DecodeSaved(b)
		if err != nil {
			return
		}
		again, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if r, err := DecodeSaved(again); err != nil || !slices.Equal(r.Nodes, s.Nodes) {
			t.Fatalf("a saved list does not survive its own encoding: %v", err)
		}
	})
}

func FuzzDecodeKube(f *testing.F) {
	f.Add([]byte(`{"items":[{"metadata":{"name":"w1"},"status":{"conditions":[{"type":"Ready","status":"True"}],"addresses":[{"address":"10.0.0.1"}]}}]}`),
		[]byte(`{"items":[{"metadata":{"namespace":"web","name":"web-0","uid":"u","labels":{"app.kubernetes.io/name":"rock-solid"}},"spec":{"nodeName":"w1"},"status":{"hostIP":"10.0.0.1"}}]}`),
		[]byte(`{"items":[{"metadata":{"name":"pvc-3"},"spec":{"csi":{"driver":"csi.rock-solid.io","volumeHandle":"3","volumeAttributes":{"pool":"2"}},"capacity":{"storage":"10Gi"},"claimRef":{"namespace":"web","name":"shared"}}}]}`))
	f.Fuzz(func(t *testing.T, nodes, pods, pvs []byte) {
		k, err := DecodeKube(nodes, pods, pvs)
		if err != nil {
			return
		}
		for _, h := range k.Hosts() {
			if h == "" {
				t.Fatal("an empty seed")
			}
		}
	})
}

// The primary is the first member marked up, so with the first member's disk down the peers line
// is about the second member's node.
func TestExplainPeersOfTheActingPrimary(t *testing.T) {
	c := newCluster(1)
	c.down(1, 30_000_000)
	c.node(2).Node.Hosts = slices.DeleteFunc(slices.Clone(c.node(2).Node.Hosts), func(h Host) bool { return !h.Ctl && h.Node != 2 })
	st := c.status()
	s, err := st.Explain("pg", "1.0")
	if err != nil || !strings.Contains(s, "peers    node-2, which holds the primary's copy, has no address for") ||
		!strings.Contains(s, "disk 2 (node-2)        up, primary") || strings.Contains(s, "down, primary") {
		t.Fatalf("%v:\n%s", err, s)
	}
	c.down(2, 30_000_000)
	c.down(3, 30_000_000)
	if s, err := c.status().Explain("pg", "1.0"); err != nil || !strings.Contains(s, "primary  none: no member is up") {
		t.Fatalf("%v:\n%s", err, s)
	}
}

// A disk the leader's figures leave out, its size unknown since a failover, is named once though two pools leave it out.
func TestStatusNamesAnUnsizedDisk(t *testing.T) {
	c := newCluster(1)
	l := c.node(10).Leader
	l.Pools[0].Unsized = []uint32{3}
	l.Pools = append(l.Pools, PoolState{Pool: 2, Ready: true, Unsized: []uint32{3}})
	st := c.status()
	var named []string
	for _, it := range st.Now {
		if strings.Contains(it.Text, "size unknown") {
			named = append(named, it.Text)
		}
	}
	if st.State != Degraded || !slices.Equal(named, []string{"disk 3: size unknown, its node has not reported to this leader"}) {
		t.Fatalf("state %v, items %q", st.State, named)
	}
}

// A node both -peers and -ctl give an address for, as a control-plane voter that also stores, is one host.
func TestHostsListedOnce(t *testing.T) {
	c := newCluster(1)
	c.node(1).Node.Hosts = append(slices.Clone(c.node(1).Node.Hosts), Host{Node: 2, Addr: "10.0.0.2:7100", Ctl: true})
	st := c.status()
	if i := slices.IndexFunc(st.Nodes, func(n NodeStatus) bool { return n.Node == 1 }); i < 0 || !slices.Equal(st.Nodes[i].Hosts, []uint32{1, 2, 3, 10}) {
		t.Fatalf("node-1's hosts: %+v", st.Nodes)
	}
}

// A pool whose figures are not ready reads Degraded once a grace passes, naming the disk whose size
// the leader waits on; before the grace, as in the second after every failover, nothing is raised.
func TestStatusNamesAPoolNotReady(t *testing.T) {
	c := newCluster(1)
	p := &c.node(10).Leader.Pools[0]
	p.Ready, p.Unsized, p.NotReadyUs = false, []uint32{3}, notReadyGrace-1
	if st := c.status(); st.State != Healthy {
		t.Fatalf("within the grace: %s %+v", st.Name, st.Now)
	}
	p.NotReadyUs = notReadyGrace
	st := c.status()
	var named []string
	for _, it := range st.Now {
		if strings.Contains(it.Text, "not ready") || strings.Contains(it.Text, "size unknown") {
			named = append(named, it.Text)
		}
	}
	if st.State != Degraded || !slices.Equal(named, []string{"pool 1: figures not ready, waiting on disk 3's size", "disk 3: size unknown, its node has not reported to this leader"}) {
		t.Fatalf("past the grace: %s %q", st.Name, named)
	}
}

// A node restarted inside node_down_after keeps its up mark, and until its new run leads its PGs
// again the leader still holds the old run's last report of them, active and clean; the node's own
// answer, listing itself a member of each and primary of none, is the fresher, so those PGs are
// peering and status reads no Healthy for them.
func TestARestartedPrimarysOwnAnswerOutweighsTheLeadersLastReport(t *testing.T) {
	c := newCluster(1)
	for i := range c.node(2).Members {
		m := &c.node(2).Members[i]
		m.Role, m.Active, m.State = "member", false, ""
	}
	st := c.status()
	if st.State == Healthy {
		t.Fatalf("node 2's PGs, which its new run does not lead yet, read Healthy")
	}
	for _, p := range st.PGs {
		if p.Members[0].Node == 2 && (p.State != "peering" || p.Known) {
			t.Fatalf("PG %d.%d, its primary's run not leading it, reads %+v", p.Pool, p.PG, p)
		}
	}
}
