package ops

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// auditCluster is a healthy cluster's facts: the leading voter, node 1, read before and after
// storage nodes 4 and 5, which hold disks 1 and 2 of PG 1.0, node 4 its primary and a session's
// daemon.
type auditCluster struct {
	lead, lead2, n4, n5 Facts
}

func newAuditCluster() *auditCluster {
	c := &auditCluster{}
	c.lead = Facts{Schema: FactsV1, Node: Node{ID: 1, Run: 11, Roles: []string{"control-plane"}},
		Replicas: []Replica{{Group: 7, ID: 1, Term: 3, Leader: 1, Commit: 50, Applied: 50, Lease: true}},
		Ctl: &Ctl{Table: Table{Epoch: 5}, Disks: []RecordedDisk{{Disk: 1, Log: 101, Node: 4, Up: true}, {Disk: 2, Log: 102, Node: 5, Up: true}},
			Sessions: SessionTable{Version: 9, Acked: 9, Next: 4, Sessions: []SessionEntry{{ID: 3, Node: 4, Incarnation: 1}}}},
		Leader: &Leader{}}
	c.lead2 = c.lead
	c.lead2.Replicas = slices.Clone(c.lead.Replicas)
	c.n4 = Facts{Schema: FactsV1, Node: Node{ID: 4, Run: 44, Roles: []string{"storage", "mount"}}, Map: Map{Epoch: 5, Sessions: 9},
		Disks:   []Disk{{Loop: 1, Disk: 1, Log: 101, State: "open", Run: 7, Epoch: 5, Sessions: 9}},
		Members: []Member{{Disk: 1, Pool: 1, PG: 0, Interval: 3, Activated: 3, Role: "primary", ReadLease: 3_000_000, Margin: 10_000}},
		Session: Session{ID: 3, Incarnation: 1, LeaseLeftUs: 8_000_000}}
	c.n5 = Facts{Schema: FactsV1, Node: Node{ID: 5, Run: 55, Roles: []string{"storage"}}, Map: Map{Epoch: 5, Sessions: 9},
		Disks:   []Disk{{Loop: 1, Disk: 2, Log: 102, State: "open", Run: 8, Epoch: 5, Sessions: 9}},
		Members: []Member{{Disk: 2, Pool: 1, PG: 0, Interval: 3, Activated: 3, Role: "member"}}}
	return c
}

// reads is the leader read, node 4, node 5 and the leader again, each a millisecond after the last.
func (c *auditCluster) reads() []Read {
	var rs []Read
	for i, f := range []*Facts{&c.lead, &c.n4, &c.n5, &c.lead2} {
		f := *f
		at := 10_000 + core.Tick(i)*2000
		rs = append(rs, Read{Node: f.Node.ID, Facts: &f, Sent: at, Got: at + 1000})
	}
	return rs
}

func audit(earlier, now []Read) *Audit {
	return NewAudit("test", time.Unix(0, 0), earlier, now, 0)
}

func results(au *Audit) map[string]string {
	m := map[string]string{}
	for _, c := range au.Checks {
		m[c.Check] = c.Result
	}
	return m
}

func TestAuditorPassesAHealthyCluster(t *testing.T) {
	au := audit(nil, append(newAuditCluster().reads(), Read{Node: 6, Err: "down"}))
	if !slices.Equal(au.Unread, []string{"node-6: down"}) || !strings.Contains(au.Text(), "can't read node-6: down") {
		t.Errorf("unread %q", au.Unread)
	}
	for _, c := range au.Checks {
		if c.Result != Passed {
			t.Errorf("%s: %s %s %v", c.Check, c.Result, c.Why, c.Violations)
		}
	}
	if au.State() != Healthy || !strings.Contains(au.Text(), "8 passed, 0 unknown, 0 failed") {
		t.Fatalf("state %d:\n%s", au.State(), au.Text())
	}
}

// Each check fires on the facts its property's planted bug leaves, the plant named where the code has one.
func TestAuditorCatchesPlants(t *testing.T) {
	for _, p := range []struct {
		check, plant string
		bug          func(c *auditCluster, earlier *[]Read)
	}{
		{"AtMostOneLeader", "raftshard.restartCommitAtBase", func(c *auditCluster, _ *[]Read) {
			c.n5.Replicas = []Replica{{Group: 7, ID: 2, Term: 3, Leader: 2, Commit: 40, Applied: 40}}
		}},
		{"DiskIsItsLog", "none: a cloned disk the record took", func(c *auditCluster, _ *[]Read) {
			c.n5.Disks[0].Log = 101
		}},
		{"DiskIsItsLog", "none: one log recorded under two disk IDs", func(c *auditCluster, _ *[]Read) {
			c.lead2.Ctl = &Ctl{Table: c.lead.Ctl.Table, Sessions: c.lead.Ctl.Sessions,
				Disks: []RecordedDisk{{Disk: 1, Log: 101, Node: 4, Up: true}, {Disk: 2, Log: 101, Node: 5, Up: true}}}
		}},
		{"NothingAheadOfCommit", "none: a table handed out before it committed", func(c *auditCluster, _ *[]Read) {
			c.n5.Disks[0].Epoch = 6
		}},
		{"OneReader", "chunkstore.freshGrantNoCheck", func(c *auditCluster, _ *[]Read) {
			c.n5.Members[0].Role, c.n5.Members[0].Interval, c.n5.Members[0].ReadLease, c.n5.Members[0].Margin = "primary", 4, 3_000_000, 10_000
		}},
		{"NoFencedWriteApplied", "meta.ackReachableOnly", func(c *auditCluster, _ *[]Read) {
			c.n5.Map.Sessions = 8
		}},
		{"NoFenceWhileLeased", "meta.evictAtOnce", func(c *auditCluster, _ *[]Read) {
			c.lead.Ctl = &Ctl{Table: c.lead.Ctl.Table, Disks: c.lead.Ctl.Disks,
				Sessions: SessionTable{Version: 9, Acked: 8, Next: 4, Sessions: []SessionEntry{{ID: 3, Node: 4, Incarnation: 1, Fenced: 9}}}}
		}},
		{"TablesForward", "none: a member's table going back", func(c *auditCluster, earlier *[]Read) {
			was := c.n4
			was.Members = []Member{c.n4.Members[0]}
			was.Members[0].Activated = 4
			*earlier = []Read{{Node: 4, Facts: &was, Sent: 1000, Got: 2000}}
		}},
		{"ReportsHold", "none: a commit index going down", func(c *auditCluster, _ *[]Read) {
			c.lead.Replicas[0].Commit, c.lead.Replicas[0].Applied = 60, 60
		}},
	} {
		c := newAuditCluster()
		var earlier []Read
		p.bug(c, &earlier)
		au := audit(earlier, c.reads())
		for _, r := range au.Checks {
			want := Passed
			if r.Check == p.check {
				want = Failed
			}
			if r.Result != want {
				t.Errorf("%s (plant %s): %s reads %s, not %s: %s %v", p.check, p.plant, r.Check, r.Result, want, r.Why, r.Violations)
			}
		}
		if au.State() != SafetyFailed {
			t.Errorf("%s: state %d", p.check, au.State())
		}
	}
}

func TestAuditorUnknownOnSkew(t *testing.T) {
	for _, s := range []struct {
		name   string
		checks []string
		skew   func(c *auditCluster, rs []Read) ([]Read, []Read)
	}{
		{"no leader read, only a lagging follower's", []string{"DiskIsItsLog", "NothingAheadOfCommit", "NoFencedWriteApplied", "NoFenceWhileLeased"},
			func(c *auditCluster, rs []Read) ([]Read, []Read) {
				for _, i := range []int{0, 3} {
					rs[i].Facts.Replicas[0].Leader, rs[i].Facts.Replicas[0].Lease = 2, false
					rs[i].Facts.Ctl.Table.Epoch = 4
				}
				return nil, rs
			}},
		{"a leader that has not applied what it committed", []string{"DiskIsItsLog", "NothingAheadOfCommit", "NoFencedWriteApplied", "NoFenceWhileLeased"},
			func(c *auditCluster, rs []Read) ([]Read, []Read) {
				rs[0].Facts.Replicas[0].Applied, rs[3].Facts.Replicas[0].Applied = 49, 49
				return nil, rs
			}},
		{"reads too close to order", []string{"NothingAheadOfCommit", "NoFencedWriteApplied", "NoFenceWhileLeased", "TablesForward", "ReportsHold"},
			func(c *auditCluster, rs []Read) ([]Read, []Read) {
				for i := range rs {
					rs[i].Sent, rs[i].Got = 0, 7000
				}
				rs[2].Facts.Map.Sessions = 8
				return nil, rs
			}},
		{"a node restarted between reads", []string{"TablesForward", "ReportsHold"},
			func(c *auditCluster, rs []Read) ([]Read, []Read) {
				was := c.n4
				was.Node.Run, was.Map.Epoch = 43, 6
				return []Read{{Node: 4, Facts: &was, Sent: 1000, Got: 2000}}, rs
			}},
		{"a restarted node holding no table yet", []string{"NoFencedWriteApplied"},
			func(c *auditCluster, rs []Read) ([]Read, []Read) {
				rs[2].Facts.Map.Sessions = 0
				return nil, rs
			}},
	} {
		c := newAuditCluster()
		earlier, now := s.skew(c, c.reads())
		au := audit(earlier, now)
		got := results(au)
		for _, k := range checks {
			want := Passed
			if slices.Contains(s.checks, k.name) {
				want = Unknown
			}
			if got[k.name] != want {
				t.Errorf("%s: %s reads %s, not %s", s.name, k.name, got[k.name], want)
			}
		}
		if au.State() == SafetyFailed {
			t.Errorf("%s: failed:\n%s", s.name, au.Text())
		}
	}
}

func TestAuditorConfirmsBeforeFailing(t *testing.T) {
	c := newAuditCluster()
	c.n5.Map.Sessions = 8
	first := audit(nil, c.reads())
	if first.State() != SafetyFailed || !slices.Equal(first.Named(), []uint32{1, 5}) {
		t.Fatalf("first read: state %d, named %v", first.State(), first.Named())
	}
	for _, s := range []struct {
		name   string
		second func(c *auditCluster)
		want   string
	}{
		{"shown again", func(*auditCluster) {}, Failed},
		{"gone on the second read", func(c *auditCluster) { c.n5.Map.Sessions = 9 }, Unknown},
		{"shown again by a restarted node", func(c *auditCluster) { c.n5.Node.Run = 56 }, Unknown},
	} {
		c2 := newAuditCluster()
		c2.n5.Map.Sessions = 8
		s.second(c2)
		au := audit(nil, c.reads())
		au.Confirm(audit(nil, c2.reads()))
		got := results(au)["NoFencedWriteApplied"]
		if got != s.want {
			t.Errorf("%s: %s, not %s", s.name, got, s.want)
		}
		if s.want == Failed && (au.State() != SafetyFailed || len(au.Violations()) != 1) {
			t.Errorf("%s: state %d, violations %v", s.name, au.State(), au.Violations())
		}
		if s.want == Unknown && (au.State() == SafetyFailed || len(au.Violations()) != 0) {
			t.Errorf("%s: state %d, violations %v", s.name, au.State(), au.Violations())
		}
	}
}

// Two leases of 3 s at a 1% margin overlap only when their reads, up to 100 ms each, start less
// than their shortened length apart, the later answer up to age old.
func TestLeaseOverlapBounds(t *testing.T) {
	const lease, rtt = core.Tick(3_000_000), core.Tick(100_000)
	short := within(lease, 10_000)
	if short != 2_970_000 {
		t.Fatalf("within: %d", short)
	}
	for _, c := range []struct {
		gap, age core.Tick
		want     bool
	}{
		{0, 0, true},
		{short - rtt - 1, 0, true},
		{short - rtt, 0, false},
		{short - rtt - 1, 1, false},
		{lease - rtt - 1, 0, false},
		{short - rtt - 1_000_001, 1_000_000, true},
	} {
		if got := Overlap(0, rtt, short, c.gap, c.gap+rtt, short, c.age); got != c.want {
			t.Errorf("reads %d µs apart, answers up to %d µs old: overlap %v", c.gap, c.age, got)
		}
		if got := Overlap(c.gap, c.gap+rtt, short, 0, rtt, short, c.age); got != c.want {
			t.Errorf("reads %d µs apart the other way: overlap %v", c.gap, got)
		}
	}
	c := newAuditCluster()
	m := &c.n5.Members[0]
	m.Role, m.Interval, m.ReadLease, m.Margin = "primary", 4, 3_000_000, 10_000
	rs := c.reads()
	for _, s := range []struct {
		at   core.Tick
		want string
	}{{2_000_000, Failed}, {2_980_999, Failed}, {2_981_000, Passed}} {
		rs[2].Sent, rs[2].Got = s.at, s.at+1000
		rs[3].Sent, rs[3].Got = s.at+2000, s.at+3000
		au := audit(nil, rs)
		if got := results(au)["OneReader"]; got != s.want {
			t.Errorf("node 5 read at %d: %s, not %s", s.at, got, s.want)
		}
	}
}

func TestAuditExplainsEachCheck(t *testing.T) {
	au := audit(nil, newAuditCluster().reads())
	for _, k := range checks {
		s, err := au.Explain(strings.ToLower(k.name))
		if err != nil || !strings.Contains(s, k.property) || !strings.HasPrefix(s, k.name+": passed") {
			t.Errorf("%s: %v\n%s", k.name, err, s)
		}
	}
	if _, err := au.Explain("NoSuchCheck"); err == nil || !strings.Contains(err.Error(), "AtMostOneLeader") {
		t.Fatal(err)
	}
}
