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
	ctls    int
	facts   []*Facts
	unread  []uint32
	kube    *Kube
	noLead  time.Duration
	violate []Violation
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
	k := &Ctl{Format: 1, Pools: []Pool{{Pool: 1, Replicas: 3, MinLive: 2, PGCount: 6}}, MapV: 3,
		Sessions: SessionTable{Version: 4, Next: 9, Sessions: []SessionEntry{{ID: 8, Node: 1, Incarnation: 1}}},
		Groups:   []Group{{Group: 1, Voters: []Voter{{1, 10, 0}}}, {Group: 2, Voters: []Voter{{1, 1, 1}, {2, 2, 2}, {3, 3, 3}}}}}
	l := &Leader{Pools: []PoolState{{Pool: 1, Ready: true, Capacity: 3 << 20, Held: 1 << 20, Available: 2 << 20}}}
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
	for i := range ctls {
		id := uint64(i + 1)
		f := &Facts{Schema: FactsV1, Node: Node{ID: uint32(10 + i), Release: 7, Roles: []string{"control-plane"}, Hosts: hosts},
			Replicas: []Replica{{Group: 1, ID: id, Leader: 1, Lease: i == 0, Applied: 120 - id}}, Ctl: k}
		if i == 0 {
			f.Leader = l
		}
		c.facts = append(c.facts, f)
	}
	for n := uint32(1); n <= 3; n++ {
		f := &Facts{Schema: FactsV1, Node: Node{ID: n, Release: 7, Roles: []string{"storage"}, Hosts: hosts},
			Disks: []Disk{{Disk: n, State: "open", Path: fmt.Sprintf("/dev/disk/by-id/nvme-%d", n)}}, Table: tb,
			Replicas: []Replica{{Group: 2, ID: uint64(n), Leader: 1}}}
		for j := range uint32(6) {
			if j%3+1 == n {
				f.Members = append(f.Members, Member{Disk: n, Pool: 1, PG: j, Interval: 2, Role: "primary", Active: true, State: "recovered"})
			}
		}
		if n == 1 {
			f.Session = Session{ID: 8, Incarnation: 1}
			f.Mounts = []Mount{{Volume: 3, Path: "/var/lib/kubelet/pods/uid-web-0/volumes/kubernetes.io~csi/pvc-3/mount"}}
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

// down marks node n's disk down in the cluster map, since ageUs ago.
func (c *cluster) down(n uint32, ageUs int64) {
	k := c.node(10).Ctl
	k.Disks[n-1].Up, k.Disks[n-1].DownAgeUs = false, core.Tick(ageUs)
	if l := c.node(10).Leader; l != nil {
		l.Disks[n-1].Mark, l.Disks[n-1].DownAgeUs = "down", core.Tick(ageUs)
	}
	for _, p := range k.Table.Pools {
		for _, g := range p.PGs {
			for i := range g.Members {
				if g.Members[i].Disk == n {
					g.Members[i].Mark = "down"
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
	return Assess(&Input{Cluster: "homelab", At: at, Reads: d.Reads(), Kube: c.kube, NoLeaderFor: c.noLead, Violations: c.violate})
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
}

func TestDiscoveryWithoutKubernetes(t *testing.T) {
	c := newCluster(1)
	b, err := json.Marshal(c.discover(admin(1)).Saved())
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
}

func TestHealthStates(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(c *cluster)
		want  State
	}{
		{"healthy", func(*cluster) {}, Healthy},
		{"a member down", func(c *cluster) { c.down(3, 30_000_000) }, Degraded},
		{"a member listing chunks", func(c *cluster) { c.short(1, 2) }, Degraded},
		{"a metadata group short a voter", func(c *cluster) {
			c.node(10).Ctl.Groups[1].Voters[2].Disk = 9
		}, Degraded},
		{"one clean copy", func(c *cluster) { c.down(3, 30_000_000); c.short(0, 1) }, AtRisk},
		{"below min_live", func(c *cluster) { c.down(2, 30_000_000); c.down(3, 30_000_000) }, Unavailable},
		{"unfound chunks", func(c *cluster) { c.node(1).Members[0].Unfound = 2 }, Unavailable},
		{"a pool full", func(c *cluster) { c.node(10).Leader.Pools[0].Full = true }, Unavailable},
		{"a group without a majority", func(c *cluster) {
			v := c.node(10).Ctl.Groups[1].Voters
			v[1].Disk, v[2].Disk = 8, 9
		}, Unavailable},
		{"a safety check failed", func(c *cluster) { c.violate = []Violation{{"OneWriter", "two writers of volume 3"}} }, SafetyFailed},
		{"not enough read", func(c *cluster) { c.unread = []uint32{2, 3, 10} }, NotEnoughRead},
	} {
		c := newCluster(1)
		tc.setup(c)
		if st := c.status(); st.State != tc.want {
			t.Errorf("%s: state %s, not %s: %+v", tc.name, st.Name, StateName(tc.want), st.Now)
		}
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
	if n.Read || n.Mark != "up" || !n.LoopPort || n.AdminPort {
		t.Fatalf("node 2 %+v", n)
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
	c.kube = &Kube{Nodes: []KubeNode{{Name: "worker-1", Ready: "True", Addrs: []string{"10.0.0.1"}}, {Name: "worker-2", Ready: "True", Addrs: []string{"10.0.0.2"}}},
		Pods:    []KubePod{{Namespace: "web", Name: "web-0", UID: "uid-web-0", Node: "worker-1"}},
		Volumes: []KubeVolume{{Name: "pvc-3", Handle: "3", Claim: "web/shared"}}}
	return c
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
	want, err := os.ReadFile("status-v1.schema.json")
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
		[]byte(`{"items":[{"metadata":{"name":"pvc-3"},"spec":{"csi":{"volumeHandle":"3"},"claimRef":{"namespace":"web","name":"shared"}}}]}`))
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
