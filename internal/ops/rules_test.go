package ops

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// scenarios set up, from newCluster(1), facts each rule fires on.
var scenarios = map[string]func(c *cluster){
	"pg_unavailable":    func(c *cluster) { c.down(1, 0); c.down(2, 0) },
	"unfound":           func(c *cluster) { c.node(1).Members[0].Unfound = 2 },
	"group_no_majority": func(c *cluster) { c.down(1, 0); c.down(2, 0) },
	"pool_full":         func(c *cluster) { c.node(10).Leader.Pools[0].Full = true },
	"one_clean_copy":    func(c *cluster) { c.short(0, 1); c.short(0, 2) },
	"failing_needed":    func(c *cluster) { c.down(3, 0); c.node(1).Disks[0].Health.IOErrors = 1 },
	"member_down":       func(c *cluster) { c.down(3, 0) },
	"leader_cut_off": func(c *cluster) {
		l := c.node(10).Leader
		l.CutOff, l.Disks[2].Doubted, l.Disks[2].HeardAgeUs = &CutOff{AgeUs: 3_000_000, LeftUs: 4_500_000}, true, 6_000_000
	},
	"pg_short":    func(c *cluster) { c.short(0, 1) },
	"pg_peering":  func(c *cluster) { c.node(1).Members[0].Active = false },
	"write_stuck": func(c *cluster) { m := &c.node(1).Members[0]; m.Writes, m.OldestWriteAgeUs = 2, 6_000_000 },
	"pg_unknown": func(c *cluster) {
		c.unread = append(c.unread, 1)
		l := c.node(10).Leader
		l.PGs = slices.DeleteFunc(l.PGs, func(p LeadPG) bool { return p.PG%3 == 0 })
	},
	"group_short":       func(c *cluster) { c.down(3, 0) },
	"voter_cannot_read": func(c *cluster) { c.node(10).Ctl, c.node(10).Leader = nil, nil },
	"maintenance": func(c *cluster) {
		c.node(10).Ctl.Disks[0].Maintenance = true
		for _, g := range c.node(10).Ctl.Table.Pools[0].PGs {
			for i := range g.Members {
				if g.Members[i].Disk == 1 {
					g.Members[i].Mark = "maintenance"
				}
			}
		}
	},
	"halted_replica": func(c *cluster) { c.node(1).Replicas[0].HaltIndex = 5 },
	"failing_disk":   func(c *cluster) { c.node(1).Disks[0].Health.CriticalWarning = 4 },
	"flickering_disk": func(c *cluster) {
		c.node(10).Leader.Disks[0].Flicker = Flicker{Count: 3, Limit: 10, WindowUs: 86_400_000_000}
	},
	"disk_out": func(c *cluster) {
		c.node(10).Leader.Disks[0].Flicker = Flicker{Count: 10, Limit: 10, WindowUs: 86_400_000_000, Out: true}
	},
	"floor_held": func(c *cluster) {
		c.node(1).Disks[0].Floor = ReplayFloor{Held: true, Gated: true, Unreadable: true, LagBytes: 640 << 20, WindowBytes: 64 << 20}
	},
	"over_temperature": func(c *cluster) { c.node(1).Disks[0].Health.CriticalWarning = temperatureWarning },
	"disk_work_stuck":  func(c *cluster) { c.node(1).Disks[0].OldestJobUs = StuckWork },
	"unrepaired_block": func(c *cluster) {
		h := &c.node(1).Disks[0].Health
		h.Unrepaired, h.UnrepairedChunks = 2, []Chunk{{Volume: 1, Inode: 7, Index: 0}}
	},
	"failed_device": func(c *cluster) { c.node(1).Disks = append(c.node(1).Disks, usedDrive) },
	"drive_busy":    func(c *cluster) { c.node(1).Disks = append(c.node(1).Disks, heldDrive(2_000_000)) },
	"drive_held":    func(c *cluster) { c.node(1).Disks = append(c.node(1).Disks, heldDrive(heldTooLong)) },
	"drive_formatting": func(c *cluster) {
		c.node(1).Disks = append(c.node(1).Disks, startingDrive("formatting", 90_000_000, 0))
	},
	"drive_start_stuck": func(c *cluster) {
		c.node(1).Disks = append(c.node(1).Disks, startingDrive("recovering", 90_000_000, startStuck))
	},
	"export_failed": func(c *cluster) {
		c.node(10).Ctl.Export = Export{At: 1795835820, LastVerified: 1795749420, Every: 86400}
	},
	"export_overdue": func(c *cluster) {
		c.node(10).Ctl.Export = Export{At: 1795576620, Verified: true, LastVerified: 1795576620, Every: 86400}
	},
	"writes_wait": func(c *cluster) {
		p := &c.node(10).Leader.Pools[0]
		p.WritesWait, p.UnheardMounts, p.Unheard = true, 2, 2*65536
	},
	"near_full":        func(c *cluster) { c.node(10).Leader.Pools[0].NearFull = true },
	"stuck":            func(c *cluster) { c.node(10).Leader.Pools[0].Stuck = []uint32{2} },
	"cannot_reprotect": func(c *cluster) { c.node(10).Leader.Pools[0].CannotReprotect = true },
	"unbalanced":       func(c *cluster) { c.node(10).Leader.Pools[0].Unbalanced = true },
	"stranded":         func(c *cluster) { c.node(10).Leader.Pools[0].Stranded = true },
	"pool_not_ready": func(c *cluster) {
		p := &c.node(10).Leader.Pools[0]
		p.Ready, p.NotReadyUs = false, notReadyGrace
	},
	"disk_unsized":  func(c *cluster) { c.node(10).Leader.Pools[0].Unsized = []uint32{1} },
	"mount_cut_off": func(c *cluster) { c.node(10).Ctl.Sessions.Sessions[0].Fenced = 4 },
	"mount_no_session": func(c *cluster) {
		c.kube = &Kube{Pods: []KubePod{{Namespace: "web", Name: "app", Node: "worker-1", Phase: "Pending", Claims: []string{"web/data"}, Scheduled: at.Add(-time.Hour)}},
			Volumes: []KubeVolume{{Name: "pvc-9", Handle: "9", Volume: 9, Claim: "web/data", Phase: "Bound"}}}
	},
	"mount_stuck_starting": func(c *cluster) {
		m := &c.node(1).Mounts[0]
		m.State, m.Error = "stuck starting", "no shard map: no membership answer from the control plane's leader"
	},
	"mount_waiting": func(c *cluster) {
		m := &c.node(1).Mounts[0]
		m.State, m.Error = "waiting for volume record", "the volume is deleting"
	},
	"mount_attach_failed": func(c *cluster) {
		m := &c.node(1).Mounts[0]
		m.State, m.Error = "attach failed", "mount /mnt/v3: no such device"
	},
	"mount_refusing_changes": func(c *cluster) {
		m := &c.node(1).Mounts[0]
		m.State, m.Error = "refusing changes", "pid 5 may rely on a lock of inode 0x6 that its session's fence lost; changes fail until it unlocks or closes the file"
	},
	"mount_stopped": func(c *cluster) {
		m := &c.node(1).Mounts[0]
		m.State, m.Error = "stopped", "meta: the cluster's format level is above this release"
	},
	"mount_unreadable":  func(c *cluster) { c.node(1).Mounts[0].UnreadableFiles = []uint64{0x2a} },
	"mount_locks_local": func(c *cluster) { c.node(1).Mounts[0].Locks = "node-local until remount" },
	"mixed_releases":    func(c *cluster) { c.node(1).Node.Build, c.node(2).Node.Build = "v1.0.1", "v1.0.0" },
	"lossy_link":        func(c *cluster) { c.node(1).Links = []Link{{Node: 2, LostHour: 3}} },
	"buffer_pool_full": func(c *cluster) {
		c.node(1).Loops = []Loop{{Loop: 2, PoolBytes: 64 << 20, Used: 63 << 20, Live: 10512, LargestFree: 8 << 10, Refused: 312}}
	},
	"over_message_limit": func(c *cluster) {
		c.node(1).Links = []Link{{Node: 2, OverLimit: 40, OverLimitAgeUs: 3e6}}
		c.node(1).Loops = []Loop{{Loop: 2, PoolBytes: 64 << 20, TooLong: 7, Longest: 18 << 20}}
	},
	"no_control_plane_read": func(c *cluster) { c.unread = append(c.unread, 10) },
	"electing":              func(c *cluster) { c.node(10).Replicas[0].Lease = false },
	"no_leader":             func(c *cluster) { c.node(10).Replicas[0].Lease = false; c.noLead = Failover + time.Second },
	"safety_check_failed":   func(c *cluster) { c.violate = []Violation{{"OneWriter", "two writers of volume 3"}} },
	"not_enough_read":       func(c *cluster) { c.unread = append(c.unread, 10, 2, 3) },
	"node_unreached":        func(c *cluster) { c.unread = append(c.unread, 2) },
	"loops_unanswered":      func(c *cluster) { c.node(1).Unanswered = []uint32{1} },
	"recorder_not_writing":  func(c *cluster) { c.node(1).Recorder.Error = "no space left on device" },
	"disk_formatting":       formatting,
	"voter_asking":          func(c *cluster) { asking(c, &CtlVoter{Asking: true, Silent: []uint32{2}}) },
	"voter_waits_replace":   func(c *cluster) { asking(c, &CtlVoter{Asking: true, Silent: []uint32{2}, NoLog: []uint32{3}}) },
	"voter_fenced":          func(c *cluster) { asking(c, &CtlVoter{Asking: true, Fenced: true}) },
	"voter_format_failed":   func(c *cluster) { asking(c, &CtlVoter{FormatError: "lsm: bad config"}) },
	"voter_replaced": func(c *cluster) {
		asking(c, &CtlVoter{Asking: true, Fenced: true})
		c.node(10).Ctl.VotersFenced = []uint32{11}
	},
	"rebuild_pending": func(c *cluster) { c.down(3, 0) },
	"disk_rebuilding": func(c *cluster) { c.node(1).Disks[0].Store = "replaying" },
	"disk_lost_record": func(c *cluster) {
		c.node(1).Disks[0].Floor = ReplayFloor{Lost: 9, LostPGs: []PGName{{Pool: 1, PG: 0}}}
	},
	"older_spec": func(c *cluster) { c.kube = behind() },
	"group_lost": lostVoter,
	"restore_loading": func(c *cluster) {
		c.node(1).Replicas[0].Restoring, c.node(1).Replicas[0].RestoreIdleUs = true, 2_000_000
	},
	"restore_unfinished": func(c *cluster) {
		c.node(1).Replicas[0].Restoring, c.node(1).Replicas[0].RestoreIdleUs = true, 60_000_000
	},
	"sessions_behind": func(c *cluster) {
		c.node(1).Replicas[0].SessionsWant, c.node(1).Replicas[0].SessionsWaitUs = 99, 9_000_000
	},
	"session_evicting": func(c *cluster) {
		c.node(10).Leader.Evictions = []Eviction{{Session: 1, Node: 1, FenceInUs: 9_000_000}}
	},
	"purge_stalled": func(c *cluster) {
		c.node(1).Replicas[0].Purge = &PurgeFacts{HasTable: true, Running: true, Pending: 3, StalledUs: 90_000_000}
	},
	"sweep_stalled": func(c *cluster) {
		c.node(1).Disks[0].SweepLeft = &SweepLeft{Volume: 3, Inode: 0x2a, Chunk: 4, PG: &PGName{Pool: 1, PG: 7}, ForUs: 90_000_000, Chunks: 1}
	},
	"worn_out": func(c *cluster) { c.node(1).Disks[0].Health = DiskHealth{WearPercent: 100, WrittenBytes: 2 << 40} },
	"wear": func(c *cluster) {
		c.node(1).Disks[0].Health = DiskHealth{WearPercent: 50, WrittenBytes: 2 << 40, WrittenDayBytes: 1 << 40}
	},
}

// quiet set up, from newCluster(1), routine events, each with the rules it must leave at 0; the
// driver's tests hold that a peer's restart or stop counts no break of its link.
var quiet = map[string]struct {
	set     func(c *cluster)
	rules   []string
	healthy bool
}{
	"one fault breaking both loops' links to a peer": {func(c *cluster) { loopsSaw(c.node(1), Link{Node: 2, LostHour: 1}) }, []string{"lossy_link"}, true},
	"a loop's pool busy below nine tenths": {func(c *cluster) {
		c.node(1).Loops = []Loop{{Loop: 1, PoolBytes: 64 << 20, Used: 57 << 20, Live: 900, LargestFree: 7 << 20}}
	}, []string{"buffer_pool_full"}, true},
	"a loop's links closed for want of a buffer once, or long ago, or for a frame its pool now takes": {func(c *cluster) {
		c.node(1).Loops = []Loop{{Loop: 1, PoolBytes: 64 << 20, Used: 40 << 20, Live: 900, LargestFree: 2 << 20, NoBuffer: 1, NoBufferUs: 1_000_000, NoBufferRun: 4 << 20},
			{Loop: 2, PoolBytes: 64 << 20, Used: 40 << 20, Live: 900, LargestFree: 2 << 20, NoBuffer: 5, NoBufferUs: 3_600_000_000, NoBufferRun: 4 << 20},
			{Loop: 3, PoolBytes: 64 << 20, Used: 40 << 20, Live: 900, LargestFree: 8 << 20, NoBuffer: 5, NoBufferUs: 1_000_000, NoBufferRun: 4 << 20}}
	}, []string{"buffer_pool_full"}, true},
	"a rolling upgrade, each node restarted once, one on the new release": {func(c *cluster) {
		for n := uint32(1); n <= 3; n++ {
			loopsSaw(c.node(n), Link{Node: n%3 + 1, LostHour: 1}, Link{Node: (n+1)%3 + 1, LostHour: 1})
		}
		c.node(1).Node.Release, c.node(1).Node.Build, c.node(2).Node.Build = 8, "v2.0.0", "v1.0.0"
	}, []string{"lossy_link", "mixed_releases"}, true},
	"a stopped node": {func(c *cluster) { c.down(2, 0) }, []string{"lossy_link", "failing_needed"}, false},
	"the detector marking a voter's disk down": {func(c *cluster) { c.down(3, 0); c.node(10).Leader.Disks[2].Failed = "its log failed" }, []string{"failing_needed"}, false},
	"an election": {scenarios["electing"], []string{"group_short", "group_no_majority", "no_leader"}, false},
	"a metadata group's election": {func(c *cluster) {
		for n := uint32(1); n <= 3; n++ {
			c.node(n).Replicas[0].Term, c.node(n).Replicas[0].Leader = 3, 0
		}
	}, []string{"group_short", "group_no_majority", "no_leader"}, false},
}

// loopsSaw has two loops of node f each report links, as f's answer adds them up.
func loopsSaw(f *Facts, links ...Link) {
	for range 2 {
		f.Add(&Facts{Links: links})
	}
}

// Mixed builds on one format level are an upgrade in progress only while this host's walk is
// unfinished; outside one they are Degraded.
func TestMixedBuildsAreDegradedOutsideAnUpgrade(t *testing.T) {
	c := newCluster(1)
	c.node(1).Node.Build, c.node(2).Node.Build = "v1.0.1", "v1.0.0"
	d := c.discover(admin(1), admin(2), admin(3), admin(10))
	for _, walking := range []bool{false, true} {
		st := Assess(&Input{Cluster: "homelab", At: at, Reads: d.Reads(), Upgrading: walking})
		if st.UpgradeInProgress != walking || st.Fires("mixed_releases") != !walking || st.Format != 7 {
			t.Errorf("walking %v: in progress %v, format %d, now %+v", walking, st.UpgradeInProgress, st.Format, st.Now)
		}
	}
}

// A node the collector cannot reach whose last report to the leader ran a release below the format
// level is named as stopping for it.
func TestAnUnreachedNodeBelowTheFormatLevelIsNamed(t *testing.T) {
	c := newCluster(1)
	c.unread = append(c.unread, 2)
	c.node(10).Leader.Nodes = append(c.node(10).Leader.Nodes, LeaderNode{Node: 2, Release: 6})
	st := c.status()
	i := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "node_unreached" })
	if i < 0 || !strings.Contains(st.Now[i].Text, "release 6, below the cluster's format level 7") {
		t.Fatalf("now %+v", st.Now)
	}
}

func TestRoutineEventsStayQuiet(t *testing.T) {
	for name, q := range quiet {
		c := newCluster(1)
		q.set(c)
		st := c.status()
		for _, id := range q.rules {
			if st.Fires(id) || strings.Contains(st.Metrics(), fmt.Sprintf("rock_solid_rule{id=%q,raises=%q} 1", id, StateName(RuleByID(id).Raises))) {
				t.Errorf("%s fires %s: %+v", name, id, st.Now)
			}
		}
		if q.healthy && st.State != Healthy {
			t.Errorf("%s leaves the cluster %s: %+v", name, StateName(st.State), st.Now)
		}
	}
}

var gauge = regexp.MustCompile(`^(rock_solid_state|rock_solid_rule\{id="([a-z_]+)",raises="([a-z ]+)"\}) ([01-5])$`)

func TestExporterMatchesStatus(t *testing.T) {
	for _, r := range Rules {
		set, ok := scenarios[r.ID]
		if !ok {
			t.Errorf("rule %s has no scenario", r.ID)
			continue
		}
		c := newCluster(1)
		set(c)
		st := c.status()
		b, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			State  State `json:"state"`
			Now    []Item
			Coming []Item `json:"coming_up"`
		}
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatal(err)
		}
		fired := map[string]bool{}
		for _, it := range append(doc.Now, doc.Coming...) {
			fired[it.Rule] = true
		}
		if !fired[r.ID] {
			t.Errorf("%s: its scenario does not fire it: %+v", r.ID, doc.Now)
		}
		state, rules := -1, 0
		for sc := bufio.NewScanner(strings.NewReader(st.Metrics())); sc.Scan(); {
			if strings.HasPrefix(sc.Text(), "#") {
				continue
			}
			if strings.HasPrefix(sc.Text(), "rock_solid_disk_") {
				continue
			}
			m := gauge.FindStringSubmatch(sc.Text())
			if m == nil {
				t.Fatalf("%s: unparsable line %q", r.ID, sc.Text())
			}
			v, _ := strconv.Atoi(m[4])
			if m[2] == "" {
				state = v
				continue
			}
			rules++
			if (v == 1) != fired[m[2]] || m[3] != StateName(RuleByID(m[2]).Raises) {
				t.Errorf("%s: gauge %q, while status -o json fires %v", r.ID, sc.Text(), fired)
			}
		}
		if state != int(doc.State) || rules != len(Rules) {
			t.Errorf("%s: rock_solid_state %d against state %d, %d rule gauges of %d", r.ID, state, doc.State, rules, len(Rules))
		}
		for _, it := range append(doc.Now, doc.Coming...) {
			if it.State != RuleByID(it.Rule).Raises {
				t.Errorf("%s: item %q raises %d, its rule %d", r.ID, it.Text, it.State, RuleByID(it.Rule).Raises)
			}
		}
	}
}

// slug is GitHub's anchor of a Markdown heading.
func slug(h string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(h) {
		switch {
		case r == ' ':
			b.WriteRune('-')
		case r == '-' || r == '_' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
		}
	}
	return b.String()
}

func TestRuleReasonsResolve(t *testing.T) {
	files, _ := filepath.Glob("../../docs/design/*.md")
	var doc []byte
	for _, f := range append(files, "../../docs/design.md") {
		b, err := os.ReadFile(f)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		doc = append(doc, b...)
	}
	if len(doc) == 0 {
		t.Fatal("no design document")
	}
	anchors := map[string]bool{}
	for _, l := range strings.Split(string(doc), "\n") {
		if h, ok := strings.CutPrefix(strings.TrimLeft(l, "#"), " "); ok && strings.HasPrefix(l, "#") {
			anchors["#"+slug(h)] = true
		}
	}
	seen := map[string]bool{}
	for _, r := range Rules {
		if !anchors[r.Reason] {
			t.Errorf("rule %s: %s is no heading of the design", r.ID, r.Reason)
		}
		if seen[r.ID] || r.Facts == "" || r.Action == "" {
			t.Errorf("rule %s repeated, or without facts or action", r.ID)
		}
		seen[r.ID] = true
	}
}

func TestFailingDisk(t *testing.T) {
	if why := Failing(&DiskHealth{MediaErrors: 9, WearPercent: 80, WrittenBytes: 1, RecoveryRate: 1}, &LeaderDisk{Flaps: 2}); why != "" {
		t.Fatalf("a disk with old media errors, wear and flaps alone is failing: %s", why)
	}
	if Failing(&DiskHealth{IOErrors: 3, IOErrorAgeUs: errorWindow, ChecksumErrors: 1, ChecksumErrorAgeUs: errorWindow}, nil) != "" {
		t.Fatal("errors an hour old make a disk failing")
	}
	if Failing(&DiskHealth{}, nil) != "" {
		t.Fatal("a disk is failing with no leader read")
	}
	if why := Failing(&DiskHealth{CriticalWarning: 0x02}, nil); why != "" {
		t.Fatalf("a drive's temperature warning alone makes it failing: %s", why)
	}
	c := newCluster(1)
	c.node(1).Disks[0].Health = DiskHealth{IOErrors: 1, SMARTError: "no CAP_SYS_ADMIN"}
	if out, err := c.status().Explain("disk", "1"); err != nil || !strings.Contains(out, "failing  an I/O error 0s ago\n") || !strings.Contains(out, "smart    unread: no CAP_SYS_ADMIN\n") {
		t.Fatalf("explain disk: %v\n%s", err, out)
	}
	c.node(1).Disks[0].Health = DiskHealth{MediaErrorsDay: 1, SMARTError: "timeout", SMARTAgeUs: 60_000_000}
	if out, _ := c.status().Explain("disk", "1"); !strings.Contains(out, "smart    last read failed: timeout; counters read ") {
		t.Fatalf("explain disk after a failed read: %s", out)
	}
	for name, c := range map[string]struct {
		h DiskHealth
		l LeaderDisk
	}{
		"critical warning": {h: DiskHealth{CriticalWarning: 1}},
		"media errors":     {h: DiskHealth{MediaErrors: 9, MediaErrorsDay: 1}},
		"I/O errors":       {h: DiskHealth{IOErrors: 1, IOErrorAgeUs: errorWindow - 1}},
		"checksum":         {h: DiskHealth{ChecksumErrors: 1}},
		"found failed":     {l: LeaderDisk{Failed: "its log failed"}},
		"slow":             {l: LeaderDisk{Slow: true}},
	} {
		if Failing(&c.h, &c.l) == "" {
			t.Errorf("%s: not failing", name)
		}
	}
}

func TestNoEstimateWithoutRate(t *testing.T) {
	c := newCluster(1)
	c.short(0, 1)
	c.node(10).Leader.Pools[0].Disks = []PoolDisk{{Disk: 1, Data: 600, Members: 6}, {Disk: 3, Data: 600, Members: 6}}
	rebuild := func() Rebuild {
		st := c.status()
		if len(st.Rebuilds) != 1 {
			t.Fatalf("rebuilds %+v", st.Rebuilds)
		}
		return st.Rebuilds[0]
	}
	r := rebuild()
	if r.Source != 1 || !slices.Equal(r.Destination, []uint32{2}) || r.Bytes != 100*core.BlockSize || r.Estimate != "" {
		t.Fatalf("with no rate measured: %+v", r)
	}
	h := &c.node(2).Disks[0].Health
	h.LastRebuildRate = 100 * core.BlockSize
	if r := rebuild(); r.Estimate != time.Second.String() {
		t.Fatalf("at the last rebuild's rate: %+v", r)
	}
	h.RecoveryRate = 10 * core.BlockSize
	if r := rebuild(); r.Estimate != (10 * time.Second).String() {
		t.Fatalf("at the last minute's rate: %+v", r)
	}
	c.short(0, 0)
	c.node(1).Disks[0].Health.LastRebuildRate = 50 * core.BlockSize
	if r := rebuild(); !slices.Equal(r.Destination, []uint32{1, 2}) || r.Estimate != (2*time.Second).String() {
		t.Fatalf("a second destination that has not started: %+v, want the slower last rebuild's rate", r)
	}
	c.node(1).Disks[0].Health.RecoveryRate = 5 * core.BlockSize
	if r := rebuild(); r.Estimate != (20 * time.Second).String() {
		t.Fatalf("both destinations recovering: %+v, want the slower's rate", r)
	}
}

func TestCapacityFiguresArePoolFigures(t *testing.T) {
	p := chunkstore.Pool{Replicas: 3, MinLive: 2, FailureDomain: chunkstore.DomainNode, MaxPerDomain: 1, Locality: chunkstore.LocalitySpread, WriteLimit: 90, PGCount: 6}
	var disks []chunkstore.Disk
	for n := uint32(1); n <= 4; n++ {
		disks = append(disks, chunkstore.Disk{ID: n, Node: n, Blocks: uint64(n) << 20, Live: 1 << 18, Own: 1 << 17, Slots: 4})
	}
	fig := p.Capacity(disks, 0, 0)
	var cond chunkstore.Conditions
	cond.Update(&fig, true, 0)
	c := newCluster(1)
	PoolFigures(&c.node(10).Leader.Pools[0], 1, &fig, &cond)
	st := c.status()
	var raw uint64
	for _, d := range fig.Disks {
		raw += d.Blocks
	}
	want := Capacity{Pool: 1, Raw: raw * core.BlockSize, Usable: fig.Balanced * core.BlockSize, Stored: fig.Held * core.BlockSize,
		Free: fig.Available * core.BlockSize, FitsAfterLargest: fig.Held <= fig.Reprotectable, WriteLimit: 90, NearFull: 80}
	if len(st.Capacity) != 1 || st.Capacity[0] != want {
		t.Fatalf("capacity %+v, the pool's figures give %+v", st.Capacity, want)
	}
}

// The chart's alerts read only the series the exporter publishes, and each state's alert is named for that state.
func TestChartAlertsOnExporterSeries(t *testing.T) {
	b, err := os.ReadFile("../../charts/rock-solid/templates/alerts.yaml")
	if err != nil {
		t.Fatal(err)
	}
	alert, series := regexp.MustCompile(`- alert: RockSolid(\w+)\n\s+expr: (.*)`), regexp.MustCompile(`rock_solid_\w+`)
	published := newCluster(1).status().Metrics()
	states := map[State]bool{}
	for _, m := range alert.FindAllStringSubmatch(string(b), -1) {
		for _, s := range series.FindAllString(m[2], -1) {
			if !strings.Contains(published, "# TYPE "+s+" ") {
				t.Errorf("alert %s reads %s, which the exporter does not publish", m[1], s)
			}
		}
		if n, ok := strings.CutPrefix(m[2], "rock_solid_state == "); ok {
			s, _ := strconv.Atoi(n)
			states[State(s)] = true
			if !strings.EqualFold(m[1], strings.ReplaceAll(StateName(State(s)), " ", "")) {
				t.Errorf("alert %s fires on state %d, %s", m[1], s, StateName(State(s)))
			}
		}
	}
	absent := `absent(rock_solid_state{job="{{ .Release.Name }}-exporter", namespace="{{ .Release.Namespace }}"})`
	if len(states) != int(NotEnoughRead) || !strings.Contains(string(b), absent) {
		t.Errorf("the chart alerts on states %v, and on its own release's series' absence: %v", states, strings.Contains(string(b), absent))
	}
	labels := regexp.MustCompile(`(?m)^kind: (\w+)\nmetadata:\n  name: .*\n  labels: \{\{- include "rock-solid.monitoringLabels" \. \| nindent 4 \}\}$`)
	if kinds := labels.FindAllStringSubmatch(string(b), -1); len(kinds) != 2 || kinds[0][1] != "ServiceMonitor" || kinds[1][1] != "PrometheusRule" {
		t.Errorf("the ServiceMonitor and PrometheusRule carry monitoring.labels: %v", kinds)
	}
}

// With no node answering, status says so rather than reading 0 of 0 nodes on no releases.
func TestNoControlPlaneReadListedOnce(t *testing.T) {
	c := newCluster(1)
	scenarios["no_control_plane_read"](c)
	if n := len(slices.DeleteFunc(c.status().Now, func(it Item) bool { return it.Rule != "no_control_plane_read" })); n != 1 {
		t.Fatalf("no_control_plane_read listed %d times", n)
	}
}

func TestStatusWithNothingRead(t *testing.T) {
	c := newCluster(1)
	c.unread = []uint32{1, 2, 3, 10}
	st := c.status()
	text := st.Text()
	if !strings.HasPrefix(text, "homelab · "+st.At+" · no node answered at ") || strings.Contains(text, "releases") || st.Now[0].Rule != "not_enough_read" || st.Now[0].Name != "not enough read" {
		t.Fatalf("%s\n%+v", text, st.Now)
	}
}

func TestAClientNodeTheClusterListsThatDoesNotAnswerIsNamedAsSuch(t *testing.T) {
	c := newCluster(1)
	c.facts = append(c.facts, &Facts{Schema: FactsV1, Node: Node{ID: 20, Release: 7, Roles: []string{"client"}}, Session: Session{ID: 9, Incarnation: 1}})
	c.node(10).Ctl.Sessions.Sessions = append(c.node(10).Ctl.Sessions.Sessions, SessionEntry{ID: 9, Node: 20, Incarnation: 1})
	for _, f := range c.facts {
		f.Node.Hosts = append(f.Node.Hosts, Host{Node: 20, Addr: "10.0.0.20:0"})
	}
	c.unread = append(c.unread, 20)
	st := Assess(&Input{Cluster: "homelab", At: at, Reads: c.discover(admin(1), admin(2), admin(3), admin(10)).Reads()})
	want := "can't reach node-20, which holds no disk in the cluster map (loop port open, admin port not accepting); the session table lists 1 mount on it"
	if !strings.Contains(st.Text(), "■ "+want+" · node_unreached") {
		t.Fatalf("status does not say the client node did not answer:\n%s", st.Text())
	}
}

// formatting adds voter 11, which answers while it formats its disk file.
func formatting(c *cluster) {
	c.node(10).Node.Hosts = append(c.node(10).Node.Hosts, Host{Node: 11, Addr: "10.0.0.11:7100", Ctl: true})
	c.facts = append(c.facts, &Facts{Schema: FactsV1, Node: Node{ID: 11}, Formatting: &Formatting{Path: "/var/lib/ctl", Bytes: 120 << 20, Of: 512 << 20}})
}

func TestStatusSaysAVoterIsFormatting(t *testing.T) {
	c := newCluster(1)
	formatting(c)
	if text, want := c.status().Text(), "node-11 is formatting its disk file /var/lib/ctl before it serves: 120.0 MiB of 512.0 MiB written"; !strings.Contains(text, want) {
		t.Fatalf("status says\n%s\nwant it to hold %q", text, want)
	}
}

func TestExplainDiskSaysWhyItIsDownAndWhenItRejoins(t *testing.T) {
	for _, c := range []struct {
		name  string
		set   func(l *LeaderDisk)
		cause string
		wait  string
	}{
		{"silent", func(l *LeaderDisk) { l.Cause = "silent" }, "silent: no heartbeat for node_down_after, or no answer to a probe", "at its next normal heartbeat"},
		{"silent and normal", func(l *LeaderDisk) { l.Cause, l.Normal = "silent", true }, "silent: no heartbeat for node_down_after, or no answer to a probe", "at the leader's next pass: its heartbeats are normal"},
		{"stalled once", func(l *LeaderDisk) { l.Cause, l.Needed = "stalled", true }, "stalled once: its oldest I/O passed member_timeout, or a probe showed it so; a first stall within flap_window is not counted as failing", "at its next normal heartbeat"},
		{"failed, not normal yet", func(l *LeaderDisk) { l.Cause = "failed" }, "failed: it stalled again within flap_window, past node_down_after or under an earlier leader, its log failed, a probe showed either, or its latency stayed past slow_disk_factor for slow_disk_window",
			"after slow_disk_window (1m0s) of normal heartbeats, which have not started; sooner while a PG it belongs to cannot serve without it"},
		{"failed, normal for 20 s", func(l *LeaderDisk) { l.Cause, l.Normal, l.NormalAgeUs = "failed", true, 20_000_000 }, "failed: it stalled again within flap_window, past node_down_after or under an earlier leader, its log failed, a probe showed either, or its latency stayed past slow_disk_factor for slow_disk_window",
			"after slow_disk_window (1m0s) of normal heartbeats: normal for 20s, so in 40s; sooner while a PG it belongs to cannot serve without it"},
		{"failed, normal past the window", func(l *LeaderDisk) { l.Cause, l.Normal, l.NormalAgeUs = "failed", true, 90_000_000 }, "failed: it stalled again within flap_window, past node_down_after or under an earlier leader, its log failed, a probe showed either, or its latency stayed past slow_disk_factor for slow_disk_window",
			"at the leader's next pass: its heartbeats have been normal for 1m30s, past slow_disk_window (1m0s); sooner while a PG it belongs to cannot serve without it"},
		{"full", func(l *LeaderDisk) { l.Cause, l.Needed = "full", true }, "its log is full: no room for a peering decision even in the reserve segment lent to decisions, or for a recovery copy it kept refusing; held down while its heartbeats say full", "once its heartbeats stop saying full, as a failed disk; nothing frees its log for it: free space on it or add a disk to the pool, and do not declare it lost, as it still serves recovery reads"},
		{"damped", func(l *LeaderDisk) {
			l.Cause, l.Damped, l.Normal, l.NormalAgeUs, l.Flaps = "failed", true, true, 180_000_000, 5
		}, "failed: it stalled again within flap_window, past node_down_after or under an earlier leader, its log failed, a probe showed either, or its latency stayed past slow_disk_factor for slow_disk_window; flap damping holds it down too, after 5 marks within flap_window",
			"after flap_window (10m0s) of normal heartbeats: normal for 3m0s, so in 7m0s; sooner while a PG it belongs to cannot serve without it and placement cannot refill its member there"},
		{"damped, needed but refilled", func(l *LeaderDisk) {
			l.Cause, l.Damped, l.Normal, l.NormalAgeUs, l.Flaps, l.Needed, l.Refilled = "failed", true, true, 180_000_000, 5, true, true
		}, "failed: it stalled again within flap_window, past node_down_after or under an earlier leader, its log failed, a probe showed either, or its latency stayed past slow_disk_factor for slow_disk_window; flap damping holds it down too, after 5 marks within flap_window",
			"after flap_window (10m0s) of normal heartbeats: normal for 3m0s, so in 7m0s; not lifted early though a PG it belongs to cannot serve without it: placement can refill its member there"},
		{"damped and needed", func(l *LeaderDisk) {
			l.Cause, l.Damped, l.Normal, l.NormalAgeUs, l.Flaps, l.Needed = "failed", true, true, 180_000_000, 5, true
		},
			"failed: it stalled again within flap_window, past node_down_after or under an earlier leader, its log failed, a probe showed either, or its latency stayed past slow_disk_factor for slow_disk_window; flap damping holds it down too, after 5 marks within flap_window",
			"at the leader's next pass: a PG it belongs to cannot serve without it, and placement cannot refill its member there"},
		{"failed and needed, not normal yet", func(l *LeaderDisk) { l.Cause, l.Needed = "failed", true }, "failed: it stalled again within flap_window, past node_down_after or under an earlier leader, its log failed, a probe showed either, or its latency stayed past slow_disk_factor for slow_disk_window",
			"at its next normal heartbeat: a PG it belongs to cannot serve without it"},
		{"out of use", func(l *LeaderDisk) { l.Cause, l.Flicker.Out = "stalled", true }, "stalled once: its oldest I/O passed member_timeout, or a probe showed it so; a first stall within flap_window is not counted as failing",
			"only while a PG it belongs to cannot serve without it: it is out of use for flickering; take it back with rock-solid disk undrain 3"},
		{"out of use and needed", func(l *LeaderDisk) { l.Cause, l.Flicker.Out, l.Needed = "stalled", true, true }, "stalled once: its oldest I/O passed member_timeout, or a probe showed it so; a first stall within flap_window is not counted as failing",
			"once its heartbeats have been normal for node_down_after (5s), though it is out of use for flickering: a PG it belongs to cannot serve without it; take it back with rock-solid disk undrain 3"},
	} {
		cl := degraded()
		c.set(&cl.node(10).Leader.Disks[2])
		got, err := cl.status().Explain("disk", "3")
		if err != nil {
			t.Fatal(err)
		}
		if want := "cause    " + c.cause + "\nrejoin   " + c.wait + "\n"; !strings.Contains(got, want) {
			t.Errorf("%s: explain disk 3 says\n%s\nwant it to hold\n%s", c.name, got, want)
		}
	}
}

func TestExplainNodeSaysHowOldItsAnswerWas(t *testing.T) {
	cl := degraded()
	cl.node(1).AgeUs = 400_000
	if got, _ := cl.status().Explain("node", "node-1"); !strings.Contains(got, ", from an answer built 400ms before it was served\n") {
		t.Errorf("explain node says\n%s", got)
	}
}

func TestStatusSaysFlapDampingHoldsADownNode(t *testing.T) {
	cl := degraded()
	cl.node(10).Leader.Disks[2].Damped = true
	want := "■ node-3 is down in the cluster map; flap damping holds disk 3 down until its heartbeats have been normal for flap_window · member_down\n      → bring the node back before its refill starts · rock-solid explain disk 3"
	if got := cl.status().Text(); !strings.Contains(got, want) {
		t.Errorf("status says\n%s\nwant it to hold\n%s", got, want)
	}
	cl.node(10).Leader.Disks[2].Needed = true
	want = "■ node-3 is down in the cluster map; flap damping holds disk 3, which a PG cannot serve without and placement cannot refill, so it rejoins at the leader's next pass once its heartbeats are normal · member_down"
	if got := cl.status().Text(); !strings.Contains(got, want) {
		t.Errorf("with a PG needing the disk status says\n%s\nwant it to hold\n%s", got, want)
	}
}

// The leader of a group a restore has not loaded runs no purger, by design: the restore is the item.
func TestAGroupBeingRestoredIsNotFlaggedForItsPurger(t *testing.T) {
	cl := newCluster(1)
	r := &cl.node(1).Replicas[0]
	r.Restoring, r.Purge = true, &PurgeFacts{HasTable: true}
	if st := cl.status(); !st.Fires("restore_loading") || st.Fires("purge_stalled") || strings.Contains(st.Text(), "purger") {
		t.Errorf("status of a group being restored:\n%s", st.Text())
	}
}

func TestStatusFlagsAPurgerThatIsMissingOrHoldsEntriesTooLong(t *testing.T) {
	for _, c := range []struct {
		name  string
		purge PurgeFacts
		item  string
	}{
		{"missing", PurgeFacts{HasTable: true}, "metadata group 2: no purger runs on its leader node-1, so its purge entries are never run · purge_stalled"},
		{"stalled", PurgeFacts{HasTable: true, Running: true, Pending: 3, StalledUs: 90_000_000}, "metadata group 2: its purger on node-1 holds 3 purge entries, none finished for 1m30s · purge_stalled"},
		{"stalled behind a long pass", PurgeFacts{HasTable: true, Running: true, Pending: 3, StalledUs: 90_000_000, PassSlots: 3200, PassUs: 450_000},
			"metadata group 2: its purger on node-1 holds 3 purge entries, none finished for 1m30s; its last pass read 3200 slots in 450ms · purge_stalled"},
		{"stalled on a node whose writes wait for disks", PurgeFacts{HasTable: true, Running: true, Pending: 1, StalledUs: 90_000_000, Drain: &DrainWait{Session: 6, Node: 4, Volume: 3, Inode: 0x2a, ForUs: 89_000_000, Flushing: true, PG: &PGName{Pool: 1, PG: 7}}},
			"metadata group 2: its purger on node-1 holds 1 purge entry, none finished for 1m30s; it waits for node-4 (session 6) to drain inode 0x2a of volume 3, for 1m29s: the node runs and its I/O of the file waits on PG 1.7, which is not known to serve it (rock-solid explain pg 1.7); the purge ends once it is done · purge_stalled"},
		{"stalled on a silent node", PurgeFacts{HasTable: true, Running: true, Pending: 1, StalledUs: 90_000_000, Drain: &DrainWait{Session: 6, Node: 4, Volume: 3, Inode: 0x2a, ForUs: 20_000_000}},
			"metadata group 2: its purger on node-1 holds 1 purge entry, none finished for 1m30s; it waits for node-4 (session 6) to drain inode 0x2a of volume 3, for 20s: the node has not answered, and is evicted once it says nothing for recall_timeout · purge_stalled"},
		{"an old drain while other files' entries end", PurgeFacts{HasTable: true, Running: true, Pending: 2, StalledUs: 5_000_000, Drain: &DrainWait{Session: 6, Volume: 3, Inode: 0x2a, ForUs: 3_600_000_000}},
			"metadata group 2: its purger on node-1 holds 2 purge entries, none finished for 5s; it waits for a mount (session 6) to drain inode 0x2a of volume 3, for 1h0m0s: the session table the leader holds lists no node for it yet, and it is asked once a newer one does · purge_stalled"},
		{"files of a silent PG left while others' purges end", PurgeFacts{HasTable: true, Running: true, Pending: 7, StalledUs: 5_000_000, Left: &PurgeLeft{Volume: 3, Inode: 0x2a, Chunk: 4, PG: &PGName{Pool: 1, PG: 7}, ForUs: 90_000_000, Files: 7}},
			"metadata group 2: its purger on node-1 holds 7 purge entries, none finished for 5s; it can't free chunk 4 of inode 0x2a of volume 3, for 1m30s: PG 1.7 does not serve; bring its disks back (rock-solid explain pg 1.7); 7 files wait so; a write that extends such a file waits too, other files' purges go on · purge_stalled"},
		{"a file with an unfound chunk", PurgeFacts{HasTable: true, Running: true, Pending: 1, StalledUs: 5_000_000, Left: &PurgeLeft{Volume: 3, Inode: 0x2a, Chunk: 4, PG: &PGName{Pool: 1, PG: 7}, ForUs: 90_000_000, Unfound: true, Files: 1}},
			"metadata group 2: its purger on node-1 holds 1 purge entry, none finished for 5s; it can't free chunk 4 of inode 0x2a of volume 3, for 1m30s: no disk that is up holds the chunk's newest copy; bring back a disk that held it, as a give-up takes every unfound chunk of PG 1.7, with the last writes of files still in use (rock-solid explain pg 1.7); a write that extends such a file waits too, other files' purges go on · purge_stalled"},
		{"a file left on an active PG", PurgeFacts{HasTable: true, Running: true, Pending: 1, StalledUs: 5_000_000, Left: &PurgeLeft{Volume: 3, Inode: 0x2a, Chunk: 4, PG: &PGName{Pool: 1, PG: 1}, ForUs: 90_000_000, Files: 1}},
			"metadata group 2: its purger on node-1 holds 1 purge entry, none finished for 5s; it can't free chunk 4 of inode 0x2a of volume 3, for 1m30s: PG 1.1 is active but does not answer in time; it is tried again, and if this lasts, check that node-1 reaches the PG's primary, node-2 (rock-solid explain pg 1.1); a write that extends such a file waits too, other files' purges go on · purge_stalled"},
		{"a file whose PG refuses the punch", PurgeFacts{HasTable: true, Running: true, Pending: 1, StalledUs: 5_000_000, Left: &PurgeLeft{Volume: 3, Inode: 0x2a, Chunk: 4, PG: &PGName{Pool: 1, PG: 1}, ForUs: 90_000_000, Refused: true, Files: 1}},
			"metadata group 2: its purger on node-1 holds 1 purge entry, none finished for 5s; it can't free chunk 4 of inode 0x2a of volume 3, for 1m30s: PG 1.1 refuses to free it, as a PG with a full disk does; make room on its disks (rock-solid explain pg 1.1); a write that extends such a file waits too, other files' purges go on · purge_stalled"},
		{"an entry that can't be read", PurgeFacts{HasTable: true, Running: true, Pending: 2, Unread: &PurgeUnread{Volume: 3, Inode: 0x2a, ForUs: 90_000_000, Files: 2}},
			"metadata group 2: its purger on node-1 holds 2 purge entries, none finished for 0s; it can't read the purge entry of inode 0x2a of volume 3, for 1m30s, and keeps it: if node-1 runs an older version than other nodes, upgrade it; else take a support bundle and open an issue; 2 files have such an entry; until it is read, a truncate of such a file fails with EIO, a write that extends it waits, and a delete frees no space; other files' purges go on · purge_stalled"},
		{"a file left for less than a minute", PurgeFacts{HasTable: true, Running: true, Pending: 1, StalledUs: 5_000_000, Left: &PurgeLeft{Volume: 3, Inode: 0x2a, ForUs: 50_000_000, Files: 1}}, ""},
		{"waiting for a table", PurgeFacts{NoTableUs: 59_000_000}, ""},
		{"no table for a minute", PurgeFacts{NoTableUs: 90_000_000}, "metadata group 2: its leader node-1 has held no placement table for 1m30s, which its purger waits for · purge_stalled"},
		{"young", PurgeFacts{HasTable: true, Running: true, Pending: 3, StalledUs: 59_000_000}, ""},
		{"idle", PurgeFacts{HasTable: true, Running: true}, ""},
	} {
		cl := newCluster(1)
		cl.node(1).Replicas[0].Purge = &c.purge
		st := cl.status()
		if got := strings.Contains(st.Text(), "■ "+c.item); got != (c.item != "") || st.Fires("purge_stalled") != (c.item != "") {
			t.Errorf("%s: status\n%s\nwant the item %q: %v", c.name, st.Text(), c.item, c.item != "")
		}
		if c.name == "stalled" {
			got, err := st.Explain("group", "2")
			if want := "purger   its purger on node-1 holds 3 purge entries, none finished for 1m30s\n"; err != nil || !strings.Contains(got, want) {
				t.Errorf("explain group 2 says %q, %v; want it to hold %q", got, err, want)
			}
		}
	}
}

// cli-gaps review: with no control-plane voter read, the collector holds no cluster map, so an unread
// storage node must not be described as holding no disk in it.
func TestAnUnreadStorageNodeWithNoMapReadIsNotCalledDiskless(t *testing.T) {
	c := newCluster(1)
	c.unread = []uint32{3, 10}
	text := c.status().Text()
	if strings.Contains(text, "node-3, which holds no disk in the cluster map") {
		t.Fatalf("status calls storage node-3 diskless though it read no cluster map:\n%s", text)
	}
}

// A disk whose store stopped names its store's error in status and explain disk.
func TestADiskWhoseStoreStoppedShowsItsError(t *testing.T) {
	c := newCluster(1)
	c.node(1).Disks[0].Error = "chunkstore: no free segment"
	st := c.status()
	ex, err := st.Explain("disk", "1")
	if err != nil || !strings.Contains(st.Text(), "disk 1 (node-1) is failing: its store stopped: chunkstore: no free segment") ||
		!strings.Contains(ex, "failing  its store stopped: chunkstore: no free segment") {
		t.Fatalf("%v; status:\n%s\nexplain disk 1:\n%s", err, st.Text(), ex)
	}
}

// usedDrive is a device its node refused at start, as one holding a filesystem is.
var usedDrive = Disk{Loop: 2, Path: "/dev/disk/by-id/nvme-used", Device: 9, State: "failed", Error: "disk holds no valid superblock but is not blank", HeldData: "unknown"}

// heldDrive is a device its node has waited for since held ago, as something else holds it.
func heldDrive(held core.Tick) Disk {
	return Disk{Loop: 2, Path: "/dev/disk/by-id/nvme-held", Device: 9, State: "held", Error: "uring: opening /dev/disk/by-id/nvme-held: device or resource busy", HeldUs: held}
}

// A drive something else holds is named with its path and for how long: a note for the seconds a killed daemon's I/O
// takes to end, then a finding, and never a failed device.
func TestStatusNamesADriveSomethingElseHolds(t *testing.T) {
	for held, rule := range map[core.Tick]string{2_000_000: "drive_busy", heldTooLong - 1: "drive_busy", heldTooLong: "drive_held"} {
		c := newCluster(1)
		c.node(1).Disks = append(c.node(1).Disks, heldDrive(held))
		st := c.status()
		var got []string
		for _, it := range st.Now {
			got = append(got, it.Rule)
		}
		want := fmt.Sprintf("node-1 waits for drive /dev/disk/by-id/nvme-held, which something else has held for %v: ", us(held).Round(time.Second))
		if !slices.Equal(got, []string{rule}) || !strings.HasPrefix(st.Now[0].Text, want) || (st.State == Healthy) != (rule == "drive_busy") {
			t.Errorf("held for %v: state %v, items %+v", us(held), st.State, st.Now)
		}
	}
}

// A device its node failed at start is a "now" item naming its node, path and reason, so an
// install that names a used drive says which and why from status alone.
func TestStatusFailedDeviceIsNow(t *testing.T) {
	c := newCluster(1)
	scenarios["failed_device"](c)
	st := c.status()
	i := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "failed_device" })
	if i < 0 || st.Now[i].Text != "node-1: device /dev/disk/by-id/nvme-used failed: disk holds no valid superblock but is not blank; it may have held rock-solid data" ||
		st.Now[i].Explain != "rock-solid explain node node-1" || !strings.Contains(st.Text(), st.Now[i].Text) {
		t.Fatalf("items %+v\n%s", st.Now, st.Text())
	}
}

// disk failed gives each device the leader lists failed its path and reason from its node's facts,
// and whether it ever held rock-solid data, in text and JSON; a device its node opened is one the
// leader refused, which did, and one whose node was not read says so.
func TestDiskFailedNamesPathAndReason(t *testing.T) {
	c := newCluster(1)
	scenarios["failed_device"](c)
	var reads []Read
	for _, f := range c.facts {
		reads = append(reads, Read{Node: f.Node.ID, Facts: f})
	}
	c.node(1).Disks = append(c.node(1).Disks, Disk{Loop: 3, Path: "/dev/disk/by-id/nvme-small", Device: 10, State: "failed", Error: "disk too small", HeldData: "no"},
		Disk{Loop: 4, Path: "/dev/disk/by-id/nvme-torn", Device: 11, State: "failed", Error: "log corrupt at LSN 9", HeldData: "yes"})
	d := DiskFailed{Devices: []FailedDevice{{Node: 1, Device: 9}, {Node: 1, Device: 10}, {Node: 1, Device: 11}, {Node: 2, Device: 2}, {Node: 5, Device: 7}}}
	c.node(2).Disks[0].Device = 2
	d.Describe(reads)
	const want = "node-1: device /dev/disk/by-id/nvme-used failed: disk holds no valid superblock but is not blank; it may have held rock-solid data\n" +
		"node-1: device /dev/disk/by-id/nvme-small failed: disk too small; it never held rock-solid data\n" +
		"node-1: device /dev/disk/by-id/nvme-torn failed: log corrupt at LSN 9; it held rock-solid data\n" +
		"node-2: device /dev/disk/by-id/nvme-2 failed: its node opened it, and the control-plane leader refused its log; it held rock-solid data\n" +
		"node-5: device 0x7 failed: its node's facts, which give its path and why, were not read: give its admin address in -nodes\n"
	if got := d.Text(); got != want {
		t.Fatalf("disk failed:\n%s", got)
	}
	b, err := json.Marshal(&d)
	if err != nil || !strings.Contains(string(b), `{"node":1,"device":"9","read":true,"path":"/dev/disk/by-id/nvme-used","state":"failed","error":"disk holds no valid superblock but is not blank","held_data":"unknown"}`) ||
		!strings.Contains(string(b), `"device":"7","read":false,"path":"","state":"","error":"","held_data":"unknown"}`) || !strings.Contains(string(b), `"state":"open","error":"","held_data":"yes"}`) ||
		!strings.Contains(string(b), `"schema":"`+DiskFailedV1+`"`) {
		t.Fatalf("%v: %s", err, b)
	}
	if got := (&DiskFailed{}).Text(); got != "no failed devices\n" {
		t.Fatalf("none failed: %q", got)
	}
}

// explain node lists every device of the node with its state, its disk once open and why one failed.
func TestExplainNodeDevices(t *testing.T) {
	c := newCluster(1)
	scenarios["failed_device"](c)
	c.node(1).Disks = append(c.node(1).Disks, Disk{Loop: 3, Path: "/dev/disk/by-id/nvme-new", Device: 10, State: "formatting"})
	s, err := c.status().Explain("node", "node-1")
	for _, want := range []string{"\ndevice   /dev/disk/by-id/nvme-1 open, disk 1\n",
		"\ndevice   /dev/disk/by-id/nvme-used failed: disk holds no valid superblock but is not blank\n",
		"\ndevice   /dev/disk/by-id/nvme-new formatting\n"} {
		if err != nil || !strings.Contains(s, want) {
			t.Fatalf("explain node lacks %q: %v\n%s", want, err, s)
		}
	}
}

// explain disk names the write holding the disk's replay floor once the log past it passes the
// replay window or what waits on the floor keeps the cleaner short of clean_free, and not before:
// till then it gives only the chunk slots waiting.
func TestExplainDiskNamesTheWriteHoldingTheReplayFloor(t *testing.T) {
	c := newCluster(1)
	f := &c.node(1).Disks[0].Floor
	*f = ReplayFloor{Held: true, Gated: true, Pool: 1, PG: 3, AgeUs: 4_200_000, LagBytes: 32 << 20, Segments: 3, Slots: 12, WindowBytes: 64 << 20}
	if s, err := c.status().Explain("disk", "1"); err != nil || strings.Contains(s, "held by") ||
		!strings.Contains(s, "\nfloor    12 chunk slots wait for the replay floor: free once PG 1.3 decides the gated write holding the floor, and a checkpoint passes them, or sooner once the store is short of room\n") {
		t.Fatalf("a floor within its window: %v\n%s", err, s)
	}
	f.LagBytes = 96 << 20
	const held = "\nfloor    replay floor held by an undecided gated write of PG 1.3, durable 4.2s ago, 96.0 MiB of log past it against a 64.0 MiB replay window; 3 segments and 12 chunk slots wait on it\n"
	if s, err := c.status().Explain("disk", "1"); err != nil || !strings.Contains(s, held) {
		t.Fatalf("a floor past its window: %v\n%s", err, s)
	}
	f.LagBytes, f.CleanerShort = 1<<20, true
	if s, _ := c.status().Explain("disk", "1"); !strings.Contains(s, "1.0 MiB of log past it against a 64.0 MiB replay window; 3 segments and 12 chunk slots wait on it, and the cleaner is short of clean_free\n") {
		t.Fatalf("a floor keeping the cleaner short:\n%s", s)
	}
}

// An unbalanced pool's item leads to explain pool, which lists each disk the leader's placement
// leaves outside its fill margin and why each other disk takes no move: #9's agent found which
// moves balance refused only by stepping through placement in a debugger.
func TestExplainPoolSaysWhyBalanceStalls(t *testing.T) {
	c := newCluster(1)
	scenarios["unbalanced"](c)
	const stall = "disk 3 holds 0 members, target 4.0 ± 1.0; from disks 1, 2: failure domain full for 8 PGs"
	c.node(10).Leader.Pools[0].Stalls = []string{stall}
	st := c.status()
	i := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "unbalanced" })
	if i < 0 || st.Now[i].Explain != "rock-solid explain pool 1" {
		t.Fatalf("items %+v", st.Now)
	}
	if s, err := st.Explain("pool", "1"); err != nil || s != "pool 1  unbalanced\nstalled  "+stall+"\ngrants   at most 0.0 MiB in all\n" {
		t.Fatalf("explain pool: %v\n%s", err, s)
	}
}

// explain pool gives each disk's grant gap and log reserve as the leader counts them, so a pool
// that grants nothing names the disk whose gap is 0; a down disk is outside the cap.
func TestExplainPoolGivesEachDisksGrantGapAndReserve(t *testing.T) {
	c := newCluster(1)
	p := &c.node(10).Leader.Pools[0]
	p.Disks = []PoolDisk{{Disk: 1, Members: 6, Gap: 2560, Reserve: 512}, {Disk: 2, Members: 6, Gap: 0, Reserve: 512}, {Disk: 3, Members: 6}}
	c.down(3, 5_000_000)
	s, err := c.status().Explain("pool", "1")
	for _, want := range []string{"\ngrants   at most 0.0 MiB in all\n",
		"\ndisk 1   grant gap 10.0 MiB, log reserve 2.0 MiB, 6 members\n",
		"\ndisk 2   grant gap 0.0 MiB, log reserve 2.0 MiB, 6 members: the pool grants nothing while it stays 0\n",
		"\ndisk 3   down, outside the grant cap, 6 members\n"} {
		if err != nil || !strings.Contains(s, want) {
			t.Fatalf("explain pool lacks %q: %v\n%s", want, err, s)
		}
	}
}

// explain pool gives held and reprotectable beside the pool's own data on each failure domain: held
// averages the members' data, so a domain short of the others shows a member refilling, during
// which CannotReprotect keeps the value last evaluated while no PG copied (#103).
func TestExplainPoolGivesEachDomainsOwnBesideHeld(t *testing.T) {
	c := newCluster(1)
	p := &c.node(10).Leader.Pools[0]
	p.Held, p.Reprotectable = 1050, 1000
	p.Domains = []PoolDomain{{Domain: 0, Data: 788}, {Domain: 1, Data: 788}, {Domain: 2, Data: 787}, {Domain: 3, Data: 600}}
	s, err := c.status().Explain("pool", "1")
	const want = "\nheld     4.1 MiB, reprotectable 3.9 MiB; own data by failure domain: 0 3.1 MiB, 1 3.1 MiB, 2 3.1 MiB, 3 2.3 MiB\n"
	if err != nil || !strings.Contains(s, want) {
		t.Fatalf("explain pool lacks %q: %v\n%s", want, err, s)
	}
}

// While PGs copy, cannot_reprotect is held at the value last evaluated while no PG copied, which explain pool and
// the status item say beside held and reprotectable that may contradict it (#103).
func TestCannotReprotectHeldWhileCopyingIsNoted(t *testing.T) {
	c := newCluster(1)
	p := &c.node(10).Leader.Pools[0]
	p.Held, p.Reprotectable, p.CannotReprotect, p.ReprotectCopying = 987, 1000, true, 3
	p.Domains = []PoolDomain{{Domain: 0, Data: 788}, {Domain: 1, Data: 600}}
	st := c.status()
	const note = " (cannot_reprotect held while 3 PGs copy, last evaluated while no PG copied)"
	i := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "cannot_reprotect" })
	if i < 0 || !strings.HasSuffix(st.Now[i].Text, note) {
		t.Fatalf("items %+v", st.Now)
	}
	if s, err := st.Explain("pool", "1"); err != nil || !strings.Contains(s, "1 2.3 MiB"+note+"\n") {
		t.Fatalf("explain pool lacks %q: %v\n%s", note, err, s)
	}
}

// A peering primary names the members it waits on and how often it asked them: in #22, node-2's
// peering of PG 1.0 asked node-3 eight times, and only a support bundle's rings.trace showed it.
// Below min_live the primary asks nobody: explain pg says how many members are up, not that all have answered.
// A peering primary waiting on a member whose log is full says so in status and explain pg, its
// text and its document, and
// explain disk shows that log's room: in logroom2 one disk that could not log a missing list held
// up the peering of every PG it was a member of, and only the code showed why.
// A link's last close says why, in lossy_link and in explain node: in #22 node-2's link to node-3
// broke every second with no syscall error, closed by node-3's driver for want of a buffer.
func TestALinkSaysWhyItLastClosed(t *testing.T) {
	c := newCluster(1)
	c.node(2).Links = []Link{{Node: 3, LostHour: 30, LastClose: "peer_closed", LastCloseAgeUs: 2_000_000}}
	c.node(3).Links = []Link{{Node: 2, LastClose: "no_buffer", LastCloseAgeUs: 2_000_000}}
	st := c.status()
	i := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "lossy_link" })
	if i < 0 || st.Now[i].Text != "the link from node-2 to node-3 broke 30 times in the last hour, last closed 2s ago: peer_closed" {
		t.Fatalf("items %+v", st.Now)
	}
	if s, err := st.Explain("node", "node-3"); err != nil || !strings.Contains(s, "\nlink     to node-2: last closed 2s ago: no_buffer\n") {
		t.Fatalf("explain node: %v\n%s", err, s)
	}
}

// A link held for a pool buffer says so in explain node, with its longest hold across the node's
// loops and the bytes they all keep waiting: in #28 a short pool closed node-3's link where a hold
// would have kept it, and only a debugger showed a link or a recovery's image waiting on a pool.
func TestALinkHeldForABufferSaysHowLongAndWhatWaits(t *testing.T) {
	c := newCluster(1)
	f := c.node(2)
	f.Add(&Facts{Links: []Link{{Node: 3, HeldUs: 3_200_000, HeldBytes: 600 << 10, HeldReserveBytes: 256 << 10}}})
	f.Add(&Facts{Links: []Link{{Node: 3, HeldUs: 1_000_000, HeldBytes: 553 << 10, HeldReserveBytes: 256 << 10}}})
	if s, err := c.status().Explain("node", "node-2"); err != nil || !strings.Contains(s, "\nlink     to node-3: held 3.2s for a buffer, 1.1 MiB waiting, 0.5 MiB of it a recovery's image\n") {
		t.Fatalf("explain node: %v\n%s", err, s)
	}
}

// lossy_link forgets one partition's breaks once the link has held linkHeld: in #29's soak a 10 s
// partition kept it raised for the hour after the link healed. A link that breaks every second
// stays raised.
func TestALossyLinkClearsOnceTheLinkHolds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		link  Link
		fires bool
	}{
		{"broke twice in a partition, held two minutes since", Link{Node: 2, LostHour: 2, LastBreakAgeUs: 120_000_000, LastClose: "timeout", LastCloseAgeUs: 120_000_000}, false},
		{"held ten minutes, then closed for a limit of its own", Link{Node: 2, LostHour: 2, LastBreakAgeUs: 600_000_000, LastClose: "no_buffer", LastCloseAgeUs: 1_000_000}, false},
		{"held ten minutes, its close evicted", Link{Node: 2, LostHour: 2, LastBreakAgeUs: 600_000_000}, false},
		{"breaks every second", Link{Node: 2, LostHour: 60, LastBreakAgeUs: 1_000_000, LastClose: "peer_closed", LastCloseAgeUs: 1_000_000}, true},
	} {
		c := newCluster(1)
		loopsSaw(c.node(1), tc.link)
		if st := c.status(); st.Fires("lossy_link") != tc.fires {
			t.Errorf("%s: lossy_link fires %v, want %v: %+v", tc.name, st.Fires("lossy_link"), tc.fires, st.Now)
		}
	}
}

// The disk record's maintenance and hold deadlines show on the disk lines of explain node and
// explain disk, and a node out of service says so on its status and explain node lines.
func TestNodeActionsShowOnNodeAndDiskLines(t *testing.T) {
	c := newCluster(1)
	k := c.node(10).Ctl
	k.Disks[1].Maintenance, k.Disks[1].MaintenanceLeftUs = true, 30*60_000_000
	c.down(3, 600_000_000)
	k.Disks[2].Hold, k.Disks[2].HoldLeftUs = true, 2*3600_000_000
	k.OutOfService = []uint32{3}
	st := c.status()
	until := func(us int64) string { return Stamp(at.Add(time.Duration(us) * time.Microsecond)) }
	node2, _ := st.Explain("node", "node-2")
	disk2, _ := st.Explain("disk", "2")
	node3, _ := st.Explain("node", "node-3")
	disk3, _ := st.Explain("disk", "3")
	for _, c := range []struct{ text, want string }{
		{st.Text(), "node-3 down and out of service"},
		{node2, ", maintenance until " + until(30*60_000_000)},
		{disk2, "maint    until " + until(30*60_000_000) + ", or sooner: once the node is back, or by node maintenance -end"},
		{node3, "node-3  down, out of service"},
		{disk3, "hold     refills held until " + until(2*3600_000_000) + ", or sooner: once the node is back, or by node hold -end"},
	} {
		if !strings.Contains(c.text, c.want) {
			t.Errorf("want %q in:\n%s", c.want, c.text)
		}
	}
}

// The newest export failing verification is At risk, naming when it and the newest verified one
// were taken; a verified export after it clears it.
func TestAFailedExportIsAtRisk(t *testing.T) {
	c := newCluster(1)
	scenarios["export_failed"](c)
	st := c.status()
	want := "the newest metadata export, taken 2026-11-28T03:17:00Z, failed verification; the newest verified one was taken 2026-11-27T03:17:00Z · export_failed"
	if st.State != AtRisk || !strings.Contains(st.Text(), want) {
		t.Fatalf("state %s, status says\n%s\nwant it to hold\n%s", StateName(st.State), st.Text(), want)
	}
	c.node(10).Ctl.Export = Export{At: 1795835900, Verified: true, LastVerified: 1795835900, Every: 86400}
	if st := c.status(); st.Fires("export_failed") || st.State != Healthy {
		t.Fatalf("a verified export after it leaves %s: %+v", StateName(st.State), st.Now)
	}
}

// No export recorded for twice the time within which its exporter runs the next is At risk, as an
// export that fails before its verdict records nothing; within that time, or with no export ever
// recorded, it is not.
func TestAnOverdueExportIsAtRisk(t *testing.T) {
	c := newCluster(1)
	scenarios["export_overdue"](c)
	st := c.status()
	want := "no metadata export recorded since 2026-11-25T03:17:00Z, though one is due every 24h0m0s · export_overdue"
	if st.State != AtRisk || !strings.Contains(st.Text(), want) {
		t.Fatalf("state %s, status says\n%s\nwant it to hold\n%s", StateName(st.State), st.Text(), want)
	}
	for _, e := range []Export{{At: 1795705590, Verified: true, LastVerified: 1795705590, Every: 86400}, {}} {
		c.node(10).Ctl.Export = e
		if st := c.status(); st.Fires("export_overdue") || st.State != Healthy {
			t.Fatalf("export %+v leaves %s: %+v", e, StateName(st.State), st.Now)
		}
	}
}
