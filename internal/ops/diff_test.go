package ops

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// diff reads the cluster as status does and diffs it at at, remembering in s.
func (c *cluster) diff(s *Seen, at time.Time, added ...Inspect) *Diff {
	d := c.discover(admin(1), admin(2), admin(3), admin(10))
	return s.Diff(&Input{Cluster: "homelab", At: at, Reads: d.Reads(), Kube: c.kube}, added)
}

func rowOf(df *Diff, kind string) *Row {
	for i := range df.Rows {
		if df.Rows[i].Kind == kind {
			return &df.Rows[i]
		}
	}
	return nil
}

// fence has the cluster map fence node 1's session, its daemon reporting leftUs of its own lease.
func (c *cluster) fence(leftUs int64) {
	c.node(10).Ctl.Sessions.Sessions[0].Fenced = 4
	c.node(1).Session.LeaseLeftUs = core.Tick(leftUs)
}

type disagreement struct {
	kind, class string
	make        func(c *cluster)
}

// disagreements is a scenario per row of the disagreement table in docs/design/operating.md, by the kind it raises
// and the class it gets on first sight.
var disagreements = []disagreement{
	{"old-table", Settling, func(c *cluster) { c.node(2).Map.Epoch = 6 }},
	{"old-session-table", Settling, func(c *cluster) { c.node(2).Map.Sessions = 3 }},
	{"fenced-session", Settling, func(c *cluster) { c.fence(0) }},
	{"fenced-session-lease-running", Settling, func(c *cluster) { c.fence(3_000_000) }},
	{"member-down", Settling, func(c *cluster) { c.down(3, 120_000_000) }},
	{"recovering", Settling, func(c *cluster) { c.short(1, 2) }},
	{"stuck", Act, func(c *cluster) { c.short(1, 2); c.node(10).Leader.Pools[0].Stuck = []uint32{1} }},
	{"catching-up", Settling, func(c *cluster) { c.node(10).Replicas[0].Commit = 130 }},
	{"down-disk-open", Settling, func(c *cluster) {
		c.down(2, 2_000_000)
		c.unread = nil
		c.node(2).Node.UptimeUs = 3_600_000_000
	}},
	{"leader-soft-state", Settling, func(c *cluster) {
		l := c.node(10).Leader
		l.Disks, l.Pools[0].Ready = l.Disks[:2], false
	}},
	{"halted", Act, func(c *cluster) { c.halt(2, "decode") }},
	{"halted-by-comparison", Act, func(c *cluster) { c.halt(2, "comparison") }},
	{"halted-lost-log", Act, func(c *cluster) { c.halt(2, "lost log") }},
	{"purger-missing", Settling, func(c *cluster) { c.node(1).Replicas[0].Purge = &PurgeFacts{HasTable: true} }},
	{"purge-pending", Settling, func(c *cluster) {
		c.node(1).Replicas[0].Purge = &PurgeFacts{HasTable: true, Running: true, Pending: 2, StalledUs: 5_000_000}
	}},
	{"no-leader", Settling, func(c *cluster) { c.unread = append(c.unread, 10) }},
	{"attached-to-fenced", Settling, func(c *cluster) {
		c.fence(0)
		c.kube = degraded().kube
		c.kube.Attachments = []KubeAttachment{{Node: "worker-1", Volume: "pvc-3", Attached: true}}
	}},
}

// halt halts the replica on node n for cause 30 s ago, at entry 50.
func (c *cluster) halt(n uint32, cause string) {
	r := &c.node(n).Replicas[0]
	r.HaltIndex, r.HaltCause, r.HaltAgeUs = 50, cause, 30_000_000
}

func TestDisagreementClasses(t *testing.T) {
	if df := newCluster(3).diff(&Seen{}, at); len(df.Rows) != 0 {
		t.Fatalf("a healthy cluster disagrees: %+v", df.Rows)
	} else if b := mustJSON(t, df); bytes.Contains(b, []byte("null")) {
		t.Fatalf("-o json holds a null:\n%s", b)
	}
	for _, x := range disagreements {
		c := newCluster(3)
		x.make(c)
		df := c.diff(&Seen{}, at)
		r := rowOf(df, x.kind)
		if r == nil {
			t.Errorf("%s: no row in %+v", x.kind, df.Rows)
			continue
		}
		if r.Class != x.class || r.Text == "" || r.Meaning == "" || r.Action == "" || r.Since == "" || r.Subject == "" {
			t.Errorf("%s: %+v, want class %s with every field filled", x.kind, *r, x.class)
		}
		if strings.HasPrefix(r.Action, "none") || (r.Class == Settling) != (r.Meanwhile != "") {
			t.Errorf("%s: action %q, meanwhile %q: a settling row keeps its action beside what to do meanwhile", x.kind, r.Action, r.Meanwhile)
		}
		checkAction(t, c, r)
	}
}

// checkAction parses each command r's action names as that command would: explain resolves its
// name in the same reads, support-bundle's --since is RFC 3339, and the taint names a Kubernetes node.
func checkAction(t *testing.T, c *cluster, r *Row) {
	t.Helper()
	for _, m := range regexp.MustCompile(`rock-solid explain (\S+) ([^\s,;:]+)`).FindAllStringSubmatch(r.Action, -1) {
		if _, err := c.status().Explain(m[1], m[2]); err != nil {
			t.Errorf("%s: %q: %v", r.Kind, m[0], err)
		}
	}
	for _, m := range regexp.MustCompile(`rock-solid support-bundle --since (\S+)`).FindAllStringSubmatch(r.Action, -1) {
		if _, err := time.Parse(time.RFC3339, m[1]); err != nil {
			t.Errorf("%s: %q: %v", r.Kind, m[0], err)
		}
	}
	if strings.Contains(r.Action, "kubectl") {
		m := regexp.MustCompile(`kubectl taint nodes (\S+) node\.kubernetes\.io/out-of-service=nodeshutdown:NoExecute`).FindStringSubmatch(r.Action)
		if m == nil || c.kube == nil || !slices.ContainsFunc(c.kube.Nodes, func(n KubeNode) bool { return n.Name == m[1] }) {
			t.Errorf("%s: %q names no out-of-service taint of a Kubernetes node", r.Kind, r.Action)
		}
	}
}

func TestSettlingDeadlines(t *testing.T) {
	stamp := func(d time.Duration) string { return Stamp(at.Add(d)) }
	for _, x := range []struct {
		kind, deadline string
		make           func(c *cluster)
	}{
		{"old-table", stamp(2*time.Second + AnswerAge), nil},
		{"old-session-table", stamp(2*time.Second + AnswerAge), nil},
		{"fenced-session", stamp(2*time.Second + AnswerAge), nil},
		{"attached-to-fenced", stamp(2*time.Second + AnswerAge), nil},
		{"no-leader", stamp(Failover + AnswerAge), nil},
		{"member-down", stamp(-2*time.Minute + 10*time.Minute), nil},
		{"member-down", stamp(-2*time.Minute + time.Minute), func(c *cluster) { c.down(3, 120_000_000); c.down(2, 120_000_000) }},
		{"recovering", "", nil},
		{"catching-up", "", nil},
		{"down-disk-open", stamp(-2*time.Second + 5*time.Second), nil},
		{"down-disk-open", stamp(-1*time.Second + 5*time.Second), func(c *cluster) {
			c.down(2, 2_000_000)
			c.unread = nil
			c.node(2).Node.UptimeUs = 1_000_000
		}},
		{"down-disk-open", stamp(-2*time.Second + 10*time.Minute), func(c *cluster) {
			c.down(2, 2_000_000)
			c.unread = nil
			c.node(2).Node.UptimeUs = 3_600_000_000
			c.node(10).Leader.Disks[1].Flaps = 5
		}},
		{"down-disk-open", stamp(-2*time.Second + 5*time.Second), func(c *cluster) { c.down(2, 2_600_000); c.unread = nil; c.node(2).Node.UptimeUs = 3_600_000_000 }},
		{"leader-soft-state", stamp(2*time.Second + AnswerAge), nil},
		{"halted", stamp(-30*time.Second + 10*time.Minute), nil},
		{"halted-by-comparison", stamp(-30*time.Second + 10*time.Minute), nil},
		{"purge-pending", stamp(-5*time.Second + time.Minute), nil},
	} {
		c := newCluster(3)
		if x.make != nil {
			x.make(c)
		} else {
			i := slices.IndexFunc(disagreements, func(d disagreement) bool { return d.kind == x.kind })
			disagreements[i].make(c)
		}
		r := rowOf(c.diff(&Seen{}, at), x.kind)
		if r == nil || r.Deadline != x.deadline {
			t.Errorf("%s: deadline of %+v, want %q", x.kind, r, x.deadline)
		}
	}
}

func TestSettlingBecomesAct(t *testing.T) {
	c := newCluster(3)
	c.node(2).Map.Epoch = 6
	c.node(10).Replicas[0].Commit = 130
	s := Seen{Watch: true}
	if r := rowOf(c.diff(&s, at), "old-table"); r.Class != Settling {
		t.Fatalf("an older table on first sight: %+v", *r)
	}
	df := c.diff(&s, at.Add(3*time.Second))
	if r := rowOf(df, "old-table"); r.Class != Act || r.Since != Stamp(at) || !strings.Contains(df.Text(), r.Text) {
		t.Fatalf("an older table past two heartbeats: %+v", *r)
	}
	if r := rowOf(df, "catching-up"); r.Class != Settling || strings.Contains(df.Text(), r.Text) {
		t.Fatalf("a lag younger than a minute is shown: %+v", *r)
	}
	if r := rowOf(c.diff(&s, at.Add(61*time.Second)), "catching-up"); r.Class != Act {
		t.Fatalf("a lag that has not shrunk for a minute: %+v", *r)
	}
	for i := range c.node(10).Replicas[0].Followers {
		c.node(10).Replicas[0].Followers[i].Match = 125
	}
	if r := rowOf(c.diff(&s, at.Add(62*time.Second)), "catching-up"); r.Class != Settling || r.Since != Stamp(at.Add(62*time.Second)) {
		t.Fatalf("a lag that shrank keeps its age: %+v", *r)
	}
	c.node(2).Map.Epoch = 7
	if rowOf(c.diff(&s, at.Add(63*time.Second)), "old-table") != nil {
		t.Fatal("a table that reached its node still disagrees")
	}
	c.node(2).Map.Epoch = 6
	if r := rowOf(c.diff(&s, at.Add(64*time.Second)), "old-table"); r.Class != Settling {
		t.Fatalf("a disagreement that went and came back keeps its first sight: %+v", *r)
	}

	d := newCluster(3)
	d.down(3, 11*60_000_000)
	if r := rowOf(d.diff(&Seen{}, at), "member-down"); r.Class != Act || r.SinceFrom != "facts" {
		t.Fatalf("a member down past refill_after: %+v", *r)
	}
}

func TestFencedSessionRows(t *testing.T) {
	c := newCluster(3)
	c.fence(0)
	df := c.diff(&Seen{}, at)
	if r := rowOf(df, "fenced-session"); r == nil || r.Class != Settling || rowOf(df, "fenced-session-lease-running") != nil || df.Shown() {
		t.Fatalf("a fenced session whose daemon's lease ended: %+v", df.Rows)
	}
	if df.Wait() == 0 {
		t.Fatal("a one-shot read does not read again to age a fenced session")
	}
	c.fence(3_000_000)
	var s Seen
	c.diff(&s, at)
	df = c.diff(&s, at.Add(ReadAgain))
	if r := rowOf(df, "fenced-session-lease-running"); r == nil || r.Class != Never || rowOf(df, "fenced-session") != nil || !strings.Contains(df.Text(), "NEVER") {
		t.Fatalf("a fenced session whose daemon's lease runs: %+v", df.Rows)
	}
	if r := rowOf(c.diff(&s, at.Add(time.Hour)), "fenced-session-lease-running"); r.Class != Never {
		t.Fatalf("a never row ages into %s", r.Class)
	}
}

func TestCutOffMountWording(t *testing.T) {
	for _, left := range []int64{0, 3_000_000} {
		c := newCluster(3)
		c.fence(left)
		c.kube = degraded().kube
		c.kube.Attachments = []KubeAttachment{{Node: "worker-1", Volume: "pvc-3", Attached: true}}
		df := c.diff(&Seen{}, at.Add(time.Minute))
		var texts []string
		for _, r := range df.Rows {
			if r.Node != 1 {
				continue
			}
			texts = append(texts, r.Text+" "+r.Meaning+" "+r.Action)
			if !strings.Contains(r.Meaning, "cut off") {
				t.Errorf("%s: %q does not say the mount is cut off", r.Kind, r.Meaning)
			}
		}
		texts = append(texts, df.Text())
		if len(texts) < 3 {
			t.Fatalf("lease left %d: rows %+v", left, df.Rows)
		}
		for _, s := range texts {
			for _, w := range []string{"writer", "writing", "split", "both", "two "} {
				if strings.Contains(strings.ToLower(s), w) {
					t.Errorf("lease left %d: %q reads as a second writer (%q)", left, s, w)
				}
			}
		}
		if !slices.ContainsFunc(df.Rows, func(r Row) bool {
			return strings.Contains(r.Meaning, "web/web-0's mount of volume web/shared is cut off")
		}) {
			t.Errorf("the cut-off mount is not named by its pod and claim: %+v", df.Rows)
		}
	}
}

func TestInspectedDiskBesideMap(t *testing.T) {
	c := newCluster(1)
	c.down(3, 120_000_000)
	in := Inspect{Schema: InspectV1, Wall: "2026-11-28T14:00:00.5Z", Disk: InspectDisk{Path: "/dev/disk/by-id/nvme-3", Log: 103},
		PGCount: 6, Members: []InspectMember{{Pool: 1, PG: 2, Decided: 2, SinceDecision: 4}}, Listed: []Listed{{Pool: 1, PG: 2}},
		Replicas: []InspectReplica{{Group: 2, ID: 3, Term: 4, Commit: 90, Last: 95}}}
	c.node(1).Replicas[0].Commit = 120
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if in, err = DecodeInspect(b); err != nil {
		t.Fatal(err)
	}
	df := c.diff(&Seen{}, at, in)
	got := df.Inspected[0]
	want := Inspected{ReadAt: "2026-11-28 14:00:00 UTC", Path: "/dev/disk/by-id/nvme-3", Disk: 3, Node: 3, Mark: "down",
		PGs:      []InspectedPG{{Pool: 1, PG: 2, Decided: 2, SinceDecision: 4, Listed: 1, Interval: 2, Member: true}},
		Replicas: []InspectedReplica{{Group: 2, ID: 3, Term: 4, Commit: 90, Last: 95, LeaderCommit: 120}}}
	if g, w := mustJSON(t, got), mustJSON(t, want); !bytes.Equal(g, w) {
		t.Fatalf("inspected disk\n got %s\nwant %s", g, w)
	}
	if !strings.Contains(df.Text(), "disk 3 (node-3, down in the cluster map)") {
		t.Fatalf("text:\n%s", df.Text())
	}
}

func mustJSON(t *testing.T, v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDiffSchemaGolden(t *testing.T) {
	got, err := document(DiffV1, Diff{})
	if err != nil {
		t.Fatal(err)
	}
	want, err := schemas.ReadFile("facts-diff-v1.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var g, w map[string]any
	if err := errors.Join(json.Unmarshal(got, &g), json.Unmarshal(want, &w)); err != nil {
		t.Fatal(err)
	}
	if p := lost(w, g, ""); p != "" {
		t.Fatalf("facts-diff-v1.schema.json: the types no longer generate %s, which only a v2 may drop or change", p)
	} else if !bytes.Equal(got, want) {
		t.Fatalf("facts-diff-v1.schema.json lacks fields the types add; they generate:\n%s", got)
	}
	c := newCluster(3)
	for _, x := range disagreements {
		x.make(c)
	}
	var doc map[string]any
	b := mustJSON(t, c.diff(&Seen{}, at, Inspect{Members: []InspectMember{{}, {PG: 1}}, Replicas: []InspectReplica{{}, {ID: 2}}}, Inspect{}))
	if bytes.Contains(b, []byte("null")) {
		t.Errorf("-o json holds a null where its schema has an array: %s", b)
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	kinds := []string{"old-table", "old-session-table", "fenced-session", "fenced-session-lease-running", "member-down", "recovering",
		"stuck", "catching-up", "down-disk-open", "leader-soft-state", "halted", "attached-to-fenced", "no-leader",
		"halted-by-comparison", "purger-missing", "purge-pending"}
	for _, k := range kinds {
		if !slices.ContainsFunc(disagreements, func(x disagreement) bool { return x.kind == k }) {
			t.Errorf("no scenario raises kind %q, which only a v2 may rename or drop", k)
		}
	}
	for _, k := range keys(doc, "", nil) {
		if !inSchema(w, k) {
			t.Errorf("-o json holds %s, which its schema lacks", k)
		}
	}
}

func FuzzDecodeInspect(f *testing.F) {
	f.Add([]byte(`{"schema":"rock-solid.io/inspect/v1","wall":"2026-11-28T14:00:00Z","disk":{"log":"103"},"members":[{"pool":1,"pg":2}]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		in, err := DecodeInspect(b)
		if err != nil {
			return
		}
		roundTrip(t, mustJSON(t, in), DecodeInspect)
		var s Seen
		s.Diff(&Input{At: at}, []Inspect{in}).Text()
	})
}

func FuzzDecodeAttachments(f *testing.F) {
	f.Add([]byte(`{"items":[{"spec":{"nodeName":"worker-1","source":{"persistentVolumeName":"pvc-3"}},"status":{"attached":true}}]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		as, err := DecodeAttachments(b)
		if err != nil {
			return
		}
		k := &Kube{Attachments: as}
		var s Seen
		s.Diff(&Input{At: at, Kube: k}, nil)
	})
}

func rowOn(df *Diff, kind string, node uint32) *Row {
	i := slices.IndexFunc(df.Rows, func(r Row) bool { return r.Kind == kind && r.Node == node })
	if i < 0 {
		return nil
	}
	return &df.Rows[i]
}

// A daemon's cached answer can show its lease running while the leader's answer, built a moment
// later, already holds the fence, so a never row first read beside another row the collector dates
// is not printed until a second read in a row holds it.
func TestNeverSeenTwice(t *testing.T) {
	c := newCluster(3)
	c.node(2).Map.Epoch = 6
	var s Seen
	if c.diff(&s, at).Wait() == 0 {
		t.Fatal("an older table does not take a second read")
	}
	c.fence(3_000_000)
	df := c.diff(&s, at.Add(ReadAgain))
	if r := rowOf(df, "fenced-session-lease-running"); r == nil || r.Class != Settling || !r.Unconfirmed ||
		strings.Contains(df.Text(), "NEVER") || df.Wait() != ReadAgain {
		t.Fatalf("a never row on its first sight: %+v\n%s", df.Rows, df.Text())
	}

	c.fence(0)
	df = c.diff(&s, at.Add(2*ReadAgain))
	if rowOf(df, "fenced-session-lease-running") != nil || strings.Contains(df.Text(), "NEVER") {
		t.Fatalf("a cached lease that the next read shows ended: %+v", df.Rows)
	}
	c.fence(3_000_000)
	c.diff(&s, at.Add(3*ReadAgain))
	if r := rowOf(c.diff(&s, at.Add(4*ReadAgain)), "fenced-session-lease-running"); r == nil || r.Class != Never {
		t.Fatalf("a never row two reads in a row hold: %+v", r)
	}
	o := newCluster(3)
	o.fence(3_000_000)
	if df := o.diff(&Seen{}, at); !df.Shown() || !strings.Contains(df.Text(), "1 possible never row, not confirmed: run again") || strings.Contains(df.Text(), "settling, hidden") {
		t.Fatalf("a never row seen once, as a last read sees it:\n%s", df.Text())
	}
}

// A node read one table behind at each read, a different table each time, is following the
// leader's deltas; only one stuck on the same table past the deadline acts.
func TestTableChurnSettles(t *testing.T) {
	c := newCluster(3)
	k := c.node(10).Ctl
	c.node(2).Map.Epoch, c.node(2).Map.Sessions = 6, 3
	var s Seen
	c.diff(&s, at)
	k.Table.Epoch, k.Sessions.Version = 8, 5
	c.node(2).Map.Epoch, c.node(2).Map.Sessions = 7, 4
	df := c.diff(&s, at.Add(ReadAgain))
	for _, kind := range []string{"old-table", "old-session-table"} {
		if r := rowOn(df, kind, 2); r == nil || r.Class != Settling || r.Since != Stamp(at.Add(ReadAgain)) || r.Epoch != 7-map[bool]uint64{true: 0, false: 3}[kind == "old-table"] {
			t.Errorf("%s of a node that advanced: %+v", kind, r)
		}
	}
	df = c.diff(&s, at.Add(2*ReadAgain))
	for _, kind := range []string{"old-table", "old-session-table"} {
		if r := rowOn(df, kind, 2); r == nil || r.Class != Act {
			t.Errorf("%s of a node stuck on its table past the deadline: %+v", kind, r)
		}
	}
}

// A lag's minute needs reads a minute apart: a one-shot neither re-reads nor dates it, and with
// --watch it acts once the follower's match has not advanced for a minute, however small its lag.
func TestCatchingUpNeedsWatch(t *testing.T) {
	c := newCluster(3)
	c.node(10).Replicas[0].Commit = 119
	df := c.diff(&Seen{}, at)
	r := rowOf(df, "catching-up")
	if r == nil || r.Deadline != "" || r.Lag != 1 || !strings.Contains(r.Text, "1 update behind") || !strings.Contains(r.Meaning, "--watch") ||
		strings.HasPrefix(r.Meanwhile, "none: the protocol") || df.Wait() != 0 {
		t.Fatalf("a lag on a one-shot read: %+v", df.Rows)
	}
	c.short(1, 2)
	if rowOf(c.diff(&Seen{}, at), "recovering") == nil || c.diff(&Seen{}, at).Wait() != 0 {
		t.Fatal("a one-shot read reads again for recovery, which has no deadline")
	}
	w := Seen{Watch: true}
	if r := rowOf(c.diff(&w, at), "catching-up"); r.Deadline != Stamp(at.Add(time.Minute+AnswerAge)) || strings.Contains(r.Meaning, "--watch") {
		t.Fatalf("a lag under --watch: %+v", *r)
	}
	if r := rowOf(c.diff(&w, at.Add(time.Minute+AnswerAge)), "catching-up"); r.Class != Act {
		t.Fatalf("a follower whose match held for a minute under --watch: %+v", *r)
	}

	c = newCluster(2)
	w = Seen{Watch: true}
	for i := range 32 {
		lead := &c.node(10).Replicas[0]
		lead.Commit = 200 + 10*uint64(i)
		lead.Followers[0].Match = lead.Commit - 1
		if r := rowOf(c.diff(&w, at.Add(time.Duration(i)*2*time.Second)), "catching-up"); r == nil || r.Class != Settling {
			t.Fatalf("read %d: a follower that keeps pace one entry behind: %+v", i, r)
		}
	}
}

// Without a control-plane leader one row says so, settling for a failover, and a row whose
// deadline the leader keeps has none, rather than one a frozen record age pushes on forever; a
// leader at the next read ends it, and the deadlines it keeps start from its first read.
func TestNoLeaderDeadlines(t *testing.T) {
	c := newCluster(3)
	c.down(3, 120_000_000)
	c.node(2).Map.Epoch = 6
	c.unread = append(c.unread, 10)
	var s Seen
	df := c.diff(&s, at)
	if r := rowOf(df, "no-leader"); r == nil || r.Class != Settling || df.Shown() || df.Wait() != Failover+AnswerAge {
		t.Fatalf("no leader answers: %+v, wait %v", df.Rows, df.Wait())
	}
	for _, kind := range []string{"member-down", "old-table"} {
		if r := rowOf(df, kind); r == nil || r.Class != Settling || r.Deadline != "unknown" {
			t.Errorf("%s without a leader: %+v", kind, r)
		}
	}
	if !strings.Contains(df.Text(), "the first at "+Stamp(at.Add(Failover+AnswerAge))) {
		t.Fatalf("the first deadline is not the no-leader row's:\n%s", df.Text())
	}
	later := at.Add(df.Wait())
	if r := rowOf(c.diff(&s, later), "no-leader"); r == nil || r.Class != Act {
		t.Fatalf("no leader a failover later: %+v", r)
	}
	s = Seen{}
	c.diff(&s, at)
	c.unread = c.unread[:len(c.unread)-1]
	df = c.diff(&s, later)
	if r := rowOf(df, "old-table"); rowOf(df, "no-leader") != nil || r == nil || r.Class != Settling || r.Since != Stamp(later) || df.Shown() {
		t.Fatalf("a leader a failover later: %+v", df.Rows)
	}
}

// A node this collector cannot read is named as unknown, and a read of no node at all never says
// there is no disagreement.
func TestUnreadNodesUnknown(t *testing.T) {
	c := newCluster(3)
	c.unread = append(c.unread, 2)
	df := c.diff(&Seen{}, at)
	if !slices.ContainsFunc(df.Unknown, func(u string) bool {
		return strings.Contains(u, "node-2") && strings.Contains(u, "i/o timeout") && strings.Contains(u, "not checked")
	}) ||
		!slices.Equal(df.Unread, []uint32{2}) || strings.Contains(df.Text(), "every node report agrees") || !strings.Contains(df.Text(), "no disagreement among the reports read") {
		t.Fatalf("node-2 unread: %q\n%s", df.Unknown, df.Text())
	}
	c.unread = []uint32{1, 2, 3, 10, 11, 12}
	df = c.diff(&Seen{}, at)
	if txt := df.Text(); strings.Contains(txt, "no disagreement") || !strings.Contains(txt, "ACT      no node answered") || !df.Shown() || df.Wait() != 0 ||
		!strings.Contains(txt, "UNKNOWN  4 nodes or addresses did not answer") {
		t.Fatalf("nothing read is act at once, its unread nodes on one line, wait %s:\n%s", df.Wait(), txt)
	}
}

// A volume attached to a node whose daemon answers with its lease ended settles as that daemon's
// fence does, since it starts a new session; one whose node does not answer is act, and its
// action is the out-of-service taint of its Kubernetes node.
func TestAttachedToFenced(t *testing.T) {
	c := newCluster(3)
	i := slices.IndexFunc(disagreements, func(d disagreement) bool { return d.kind == "attached-to-fenced" })
	disagreements[i].make(c)
	var s Seen
	if r := rowOf(c.diff(&s, at), "attached-to-fenced"); r.Class != Settling {
		t.Fatalf("its daemon answers: %+v", *r)
	}
	if r := rowOf(c.diff(&s, at.Add(ReadAgain)), "attached-to-fenced"); r.Class != Act {
		t.Fatalf("its daemon answers past two heartbeats: %+v", *r)
	}
	c.unread = append(c.unread, 1)
	r := rowOf(c.diff(&Seen{}, at), "attached-to-fenced")
	if r == nil || r.Class != Act || !strings.Contains(r.Action, "kubectl taint nodes worker-1 ") || strings.Contains(r.Action, "for good") {
		t.Fatalf("its node does not answer: %+v", r)
	}
	checkAction(t, c, r)
}

// Without Kubernetes one line says so, rather than an unknown fact.
func TestKubernetesUnknown(t *testing.T) {
	c := newCluster(3)
	c.kube = degraded().kube
	c.kube.AttachmentsErr = "volumeattachments is forbidden"
	df := c.diff(&Seen{}, at)
	if len(df.Unknown) != 1 || !strings.Contains(df.Unknown[0], "forbidden") || !strings.Contains(df.Text(), "UNKNOWN") {
		t.Fatalf("a refused attachments read: %q\n%s", df.Unknown, df.Text())
	}
	d := c.discover(admin(1), admin(2), admin(3), admin(10))
	df = (&Seen{}).Diff(&Input{Cluster: "homelab", At: at, Reads: d.Reads(), KubeErr: "no Kubernetes read (kubectl: exec: not found)"}, nil)
	if len(df.Unknown) != 0 || df.Kubernetes != "no Kubernetes read (kubectl: exec: not found)" || !strings.Contains(df.Text(), "\nno Kubernetes read (kubectl: exec: not found)\n") {
		t.Fatalf("no Kubernetes read: %q %q\n%s", df.Unknown, df.Kubernetes, df.Text())
	}
}

func TestAPurgeThatWaitsPastItsDeadlineIsActAndAYoungOneIsNotShown(t *testing.T) {
	for _, c := range []struct {
		stalled time.Duration
		class   string
	}{{500 * time.Millisecond, ""}, {5 * time.Second, Settling}, {purgeStallAfter - time.Second, Settling}, {purgeStallAfter, Act}, {10 * time.Minute, Act}} {
		cl := newCluster(3)
		cl.node(1).Replicas[0].Purge = &PurgeFacts{HasTable: true, Running: true, Pending: 2, StalledUs: core.Tick(c.stalled.Microseconds())}
		r := rowOf(cl.diff(&Seen{}, at), "purge-pending")
		switch {
		case c.class == "" && r != nil:
			t.Errorf("a purge held %v shows a row: %+v", c.stalled, *r)
		case c.class != "" && (r == nil || r.Class != c.class):
			t.Errorf("a purge held %v is %+v, want class %s", c.stalled, r, c.class)
		}
	}
	cl := newCluster(3)
	cl.node(1).Replicas[0].Purge = &PurgeFacts{HasTable: true, Running: true, Pending: 2, StalledUs: 100_000, Drain: &DrainWait{Session: 6, Node: 4, ForUs: 3_600_000_000}}
	if r := rowOf(cl.diff(&Seen{}, at), "purge-pending"); r == nil || r.Class != Act {
		t.Errorf("a drain an hour old, on a purger that last finished an entry 0.1 s ago, is %+v, want class %s", r, Act)
	}
	cl = newCluster(3)
	cl.node(1).Replicas[0].Purge = &PurgeFacts{HasTable: false}
	if r := rowOf(cl.diff(&Seen{}, at), "purger-missing"); r != nil {
		t.Errorf("a leader that holds no placement table yet is missing its purger: %+v", *r)
	}
}

func TestAMissingPurgerSettlesForASecondBeforeItIsAct(t *testing.T) {
	c := newCluster(3)
	c.node(1).Replicas[0].Purge = &PurgeFacts{HasTable: true}
	var s Seen
	if r := rowOf(c.diff(&s, at), "purger-missing"); r == nil || r.Class != Settling {
		t.Fatalf("a purger missing at first sight is %+v, want class %s", r, Settling)
	}
	if r := rowOf(c.diff(&s, at.Add(purgeSeen+AnswerAge)), "purger-missing"); r == nil || r.Class != Act {
		t.Fatalf("a purger still missing a second on is %+v, want class %s", r, Act)
	}
}

func TestAHaltedLeaderRaisesOnlyTheHaltedRow(t *testing.T) {
	for _, p := range []PurgeFacts{{HasTable: true}, {HasTable: true, Running: true, Pending: 2, StalledUs: 90_000_000}} {
		c := newCluster(3)
		c.node(1).Replicas[0].Purge = &p
		c.halt(1, "decode")
		df := c.diff(&Seen{}, at)
		if rowOf(df, "halted") == nil || rowOf(df, "purger-missing") != nil || rowOf(df, "purge-pending") != nil {
			t.Errorf("a halted leader with purger %+v raises %+v, want the halted row alone", p, df.Rows)
		}
		if st := c.status(); st.Fires("purge_stalled") {
			t.Errorf("a halted leader with purger %+v raises purge_stalled:\n%s", p, st.Text())
		}
	}
}

// A node behind on the session table that dropped tables as malformed is told to match the
// leader's release, not to check its link.
func TestAnOldSessionTableNamesTheTablesDroppedAsMalformed(t *testing.T) {
	c := newCluster(3)
	c.node(2).Map.Sessions = 3
	c.node(2).Map.SessionsMalformed = 4
	if r := rowOf(c.diff(&Seen{}, at), "old-session-table"); r == nil || !strings.Contains(r.Action, "dropped 4 session tables as malformed") {
		t.Fatalf("row %+v", r)
	}
}

// A disk down in the map that its node reports open names the heartbeat the leader misses: the
// disk loop's alone while the node's report still reaches the leader, as in #26, where full disk
// loop pools stopped their heartbeats and the old hint sent the agent to check the network.
func TestADownDiskOpenNamesTheHeartbeatTheLeaderMisses(t *testing.T) {
	for _, tc := range []struct {
		name          string
		heard         []LeaderNode
		meaning, does string
	}{
		{"the node's report heard", []LeaderNode{{Node: 2, HeardAgeUs: 400_000}},
			"node-2's report reaches the leader (heard 400ms ago) but loop 3's heartbeat for disk 2 does not",
			"check loop 3 on node-2, its buffer pool and its link to the control-plane leader node-10: rock-solid explain node node-2"},
		{"the node's report stale", []LeaderNode{{Node: 2, HeardAgeUs: 30_000_000}},
			"node-2 reaches this collector but neither its report nor loop 3's heartbeat for disk 2 reaches the leader",
			"check the network between node-2 and the control-plane leader node-10: rock-solid explain node node-2"},
		{"the node never heard", nil,
			"node-2 reaches this collector but neither its report nor loop 3's heartbeat for disk 2 reaches the leader",
			"check the network between node-2 and the control-plane leader node-10: rock-solid explain node node-2"},
	} {
		c := newCluster(3)
		i := slices.IndexFunc(disagreements, func(d disagreement) bool { return d.kind == "down-disk-open" })
		disagreements[i].make(c)
		c.node(2).Disks[0].Loop = 3
		c.node(10).Leader.Nodes = tc.heard
		r := rowOf(c.diff(&Seen{}, at), "down-disk-open")
		if r == nil || !strings.HasSuffix(r.Meaning, "; past that, "+tc.meaning) || r.Action != tc.does {
			t.Errorf("%s: %+v", tc.name, r)
		}
	}
}
