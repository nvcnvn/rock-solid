package ops

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// explain mount names the request a mount has held the longest and for how long, and status names
// it past SlowInHand: in #106 a mount read "working" with requests in hand and nothing said whether
// they were stuck.
func TestExplainMountAndStatusNameTheOldestRequestInHand(t *testing.T) {
	c := newCluster(1)
	m := &c.node(1).Mounts[0]
	m.Oldest, m.OldestAgeUs = "LOOKUP", 2_500_000
	st := c.status()
	if ex, err := st.Explain("mount", "3"); err != nil || !strings.Contains(ex, "\noldest   LOOKUP, in hand for 2.5s\n") {
		t.Fatalf("explain mount: %v\n%s", err, ex)
	}
	if text := st.Text(); strings.Contains(text, "in hand for") {
		t.Fatalf("status names a request in hand under SlowInHand:\n%s", text)
	}
	m.OldestAgeUs = 255_000_000
	if text := c.status().Text(); !strings.Contains(text, " on node-1 has had a LOOKUP in hand for 4m15s\n") {
		t.Fatalf("status of a mount with a request in hand 4m15s:\n%s", text)
	}
}

// explain mount says who asked to evict the session a mount lost and why, newest ask first among
// the nodes read: in eio35 a mount's session was fenced and nothing said which owner asked or why.
func TestExplainMountSaysWhoEvictedItsSessionAndWhy(t *testing.T) {
	c := newCluster(1)
	m := &c.node(1).Mounts[0]
	m.SessionAgeUs, m.Previous, m.PreviousFencedAgeUs = 90_000_000, 6, 95_000_000
	c.node(2).Evicted = []EvictAsk{{Session: 6, Group: 3, Reason: "not re-registered with a new owner within a lease", AgeUs: 99_000_000}}
	c.node(3).Evicted = []EvictAsk{{Session: 6, Group: 4, Reason: "did not answer a purge's drain within recall_timeout", Volume: 3, Inode: 0x2a, AgeUs: 97_000_000},
		{Session: 7, Group: 4, AgeUs: 1}}
	st := c.status()
	want := "session 6, asked by node-3 for group 4 1m37s ago: did not answer a purge's drain within recall_timeout (inode 0x2a of volume 3)"
	if st.Mounts[0].Evicted != want {
		t.Fatalf("evicted %q, want %q", st.Mounts[0].Evicted, want)
	}
	if ex, err := st.Explain("mount", "3"); err != nil || !strings.Contains(ex, "\nevicted  "+want+"\n") {
		t.Fatalf("explain mount: %v\n%s", err, ex)
	}
}

// explain mount says that an ask to evict the session it has was refused, and which storage node its restarted daemon
// waits for: on a node read, and on a CSI node, whose daemon has no admin port.
func TestExplainMountSaysAnEvictionWasRefused(t *testing.T) {
	const want = "node-2 asked to evict it 4s ago and the control-plane leader refused, as its restarted daemon serves again only once every storage node with a disk up holds the newest session table; not yet: node-3 (check that it reaches the control-plane leader)"
	c := newCluster(1)
	k := c.node(10).Ctl
	k.Sessions.Version, k.Sessions.Acked = 5, 4
	k.Sessions.Sessions = append(k.Sessions.Sessions, SessionEntry{ID: 900, Node: core.FirstClientNode + 7, Incarnation: 2})
	c.node(1).Map.Sessions, c.node(2).Map.Sessions = 5, 5
	own := c.node(1).Session.ID
	c.node(10).Leader.Refused = []RefusedEviction{{Session: own, AskedBy: 2, AgeUs: 4_000_000, Waits: true}, {Session: 900, AskedBy: 2, AgeUs: 4_000_000, Waits: true}}
	st := c.status()
	for _, id := range []uint64{own, 900} {
		if i := slices.IndexFunc(st.Mounts, func(m MountStatus) bool { return m.Session == id }); i < 0 || st.Mounts[i].Refused != want {
			t.Errorf("the mount of session %d: %+v, want refused %q", id, st.Mounts, want)
		}
	}
	if ex, err := st.Explain("mount", "3"); err != nil || !strings.Contains(ex, "\nrefused  "+want+"\n") {
		t.Fatalf("explain mount: %v\n%s", err, ex)
	}
}

// explain mount lists each request in hand with its step and its handle's marks, the handles a
// successor adopted or marked lost, the mount's answer rate and cache time, and, for a request in
// hand past SlowInHand, the node's links that were held or closed: in sqlitesuite and bug124 only
// the facts' in_hand lines showed these, and a lost handle read the same as one with data in hand.
func TestExplainMountListsRequestsHandlesAndRate(t *testing.T) {
	c := newCluster(1)
	m := &c.node(1).Mounts[0]
	m.Answered, m.AnsweredPerSec, m.CacheUs, m.RateKnown, m.CacheKnown = 9000, 0, 975_000, true, true
	m.Oldest, m.OldestAgeUs = "WRITE at step chunk", 40_000_000
	m.Ops = []MountOp{{Op: "WRITE", Inode: 0x2a, Fh: 3, Step: "chunk", Pending: 2, AgeUs: 40_000_000, Session: 5, Handle: "adopted, unsynced"}}
	m.Handles = []MountHandle{{Fh: 3, Inode: 0x2a, Marks: "adopted, unsynced"}, {Fh: 4, Inode: 0x2b, Marks: "lost"}}
	c.node(1).Links = []Link{{Node: 2, LastClose: "no_buffer", LastCloseAgeUs: 2_000_000}}
	st := c.status()
	ex, err := st.Explain("mount", "3")
	for _, want := range []string{
		"\nanswers  0 a second over a 10 s window ended in the last 20 s, 9000 since it started\n",
		"\ncache    attributes and directory entries for 975ms; a file's own lookup is never cached\n",
		"\nop       WRITE inode 0x2a fh 3, step chunk, 2 answers awaited, in hand for 40s, session 5, handle adopted, unsynced\n",
		"\nhandle   fh 3 inode 0x2a: adopted, unsynced\nhandle   fh 4 inode 0x2b: lost\n",
		"\nlink     to node-2: last closed 2s ago: no_buffer\n",
	} {
		if err != nil || !strings.Contains(ex, want) {
			t.Errorf("explain mount lacks %q: %v\n%s", want, err, ex)
		}
	}
	m.RateKnown, m.CacheKnown = false, false
	ex, _ = c.status().Explain("mount", "3")
	for _, want := range []string{"\nanswers  rate not measured yet, 9000 since it started\n", "\ncache    not reported: its node runs a release before cache times\n"} {
		if !strings.Contains(ex, want) {
			t.Errorf("explain mount of a rate not measured and a cache not reported lacks %q:\n%s", want, ex)
		}
	}
	if text := st.Text(); !strings.Contains(text, " has had a WRITE at step chunk in hand for 40s\n") {
		t.Errorf("status of a stuck write does not name its step:\n%s", text)
	}
}

// A mount stuck starting is not working and says what it waits for in status and explain; one
// still starting is not working either, and raises nothing (#196).
func TestAMountStuckStartingShowsWhyInStatus(t *testing.T) {
	c := newCluster(1)
	scenarios["mount_stuck_starting"](c)
	st := c.status()
	ex, err := st.Explain("mount", "3")
	if err != nil {
		t.Fatal(err)
	}
	text := st.Text() + st.MountsText() + ex
	for _, want := range []string{"has not mounted, waiting for no shard map: no membership answer from the control plane's leader · mount_stuck_starting", "0 working", "why      no shard map: no membership answer from the control plane's leader\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("status lacks %q:\n%s", want, text)
		}
	}
	c = newCluster(1)
	c.node(1).Mounts[0].State = "starting"
	if st := c.status(); st.Mounts[0].State != "starting" || st.State != Healthy {
		t.Fatalf("a mount starting: %v, mount %+v", st.State, st.Mounts[0])
	}
}

// A CSI mount's daemon has no admin port: status lists its session as a mount on the Kubernetes
// node its client node ID was drawn for, not as a node it can't reach, discovery neither asks it
// nor waits on it, and a pod whose claim no mount on its node serves shows as a mount with no
// session, which explain mount finds by the pod or its claim. In k8swalk every mount daemon read
// "can't reach node-<id>" and the pod that never mounted (#196) showed nowhere. The summary counts
// it apart from mounts that wait or failed, and an eviction of its session names its Kubernetes node.
func TestStatusClaimedSessionIsAMount(t *testing.T) {
	c := newCluster(1)
	mounted := core.ClientNode("worker-2", 3)
	c.node(10).Ctl.Sessions.Sessions = append(c.node(10).Ctl.Sessions.Sessions, SessionEntry{ID: 9, Node: mounted, Incarnation: 1})
	c.node(10).Leader.Evictions = []Eviction{{Session: 9, Node: mounted, FenceInUs: 4_000_000}}
	for _, f := range c.facts {
		f.Node.Hosts = append(f.Node.Hosts, Host{Node: mounted, Addr: "10.0.0.22:0"})
	}
	c.kube = &Kube{Nodes: []KubeNode{{Name: "worker-1", Ready: "True", Addrs: []string{"10.0.0.1"}}, {Name: "worker-2", Ready: "True", Addrs: []string{"10.0.0.2"}}, {Name: "worker-3", Ready: "True", Addrs: []string{"10.0.0.3"}}},
		Pods: []KubePod{{Namespace: "web", Name: "app-1", UID: "u1", Node: "worker-2", Phase: "Running", Claims: []string{"web/shared"}},
			{Namespace: "web", Name: "app-2", UID: "u2", Node: "worker-3", Phase: "Pending", Claims: []string{"web/shared"}},
			{Namespace: "web", Name: "job-1", UID: "u3", Node: "worker-2", Phase: "Succeeded", Claims: []string{"web/shared"}},
			{Namespace: "web", Name: "job-2", UID: "u4", Node: "worker-4", Phase: "Failed", Claims: []string{"web/shared"}}},
		Volumes: []KubeVolume{{Name: "pvc-3", Handle: "3", Volume: 3, Claim: "web/shared", Phase: "Bound"}}}
	d := c.discover(admin(1), admin(2), admin(3), admin(10))
	if !d.Full() || slices.ContainsFunc(d.Reads(), func(r Read) bool { return r.Node == mounted }) {
		t.Fatalf("discovery waits on or reads the mount daemon: full %t, reads %+v", d.Full(), d.Reads())
	}
	st := Assess(&Input{Cluster: "homelab", At: at, Reads: d.Reads(), Kube: c.kube})
	if slices.ContainsFunc(st.Nodes, func(n NodeStatus) bool { return n.Node == mounted }) || slices.ContainsFunc(st.Now, func(it Item) bool { return it.Rule == "node_unreached" }) {
		t.Fatalf("the mount daemon is a node:\n%s", st.Text())
	}
	i := slices.IndexFunc(st.Mounts, func(m MountStatus) bool { return m.Node == mounted })
	if i < 0 || st.Mounts[i].State != "not read" || st.Mounts[i].KubeNode != "worker-2" || st.Mounts[i].Volume != 3 || st.Mounts[i].Pod != "web/app-1" || st.Mounts[i].Health != Healthy {
		t.Fatalf("mounts %+v", st.Mounts)
	}
	if slices.ContainsFunc(st.Mounts, func(m MountStatus) bool { return m.KubeNode == "worker-4" }) {
		t.Fatalf("a finished pod waits on a mount: %+v", st.Mounts)
	}
	if text := st.MountsText(); !strings.Contains(text, "not read     worker-2   web/app-1's mount of volume web/shared") || !strings.Contains(text, "no session   worker-3   web/app-2's mount of volume web/shared") {
		t.Fatalf("status mounts:\n%s", text)
	}
	if ex, err := st.Explain("mount", "web/app-2"); err != nil || !strings.Contains(ex, "web/app-2's mount of volume web/shared on worker-3  no session\nwhy      no mount daemon on worker-3 holds a session for volume 3") {
		t.Fatalf("explain mount of the pod that never mounted: %v\n%s", err, ex)
	}
	if ex, err := st.Explain("mount", "web/shared"); err != nil || !strings.Contains(ex, "on worker-2  not read") || !strings.Contains(ex, "on worker-3  no session") {
		t.Fatalf("explain mount of the claim: %v\n%s", err, ex)
	}
	if text := st.Text(); !strings.Contains(text, "mounts    3: 1 working, 0 cut off, 1 waiting or failed, 1 not read (CSI), 0 on nodes") || !strings.Contains(text, "session 9 on worker-2 is being evicted") {
		t.Fatalf("status of a CSI mount:\n%s", text)
	}
}

// explain volume of a volume no node reports a mount of prints what its persistent volume records,
// found by its PV's name, its claim or its number.
func TestExplainVolumeFromRecord(t *testing.T) {
	c := newCluster(1)
	c.kube = &Kube{Volumes: []KubeVolume{{Name: "pvc-7", Handle: "7", Volume: 7, Pool: 1, Claim: "db/data", Size: 1 << 30}}}
	st := c.status()
	for _, name := range []string{"pvc-7", "db/data", "7"} {
		ex, err := st.Explain("volume", name)
		if err != nil || !strings.HasPrefix(ex, "volume 7 (claim db/data, PV pvc-7): pool 1, 1.0 GiB\nmounts   none: no node reports one and the session table holds none for it\n") {
			t.Fatalf("explain volume %s: %v\n%s", name, err, ex)
		}
	}
}

// A claim re-created under its old name while the old persistent volume lingers (Released, its
// delete pending) names two PVs; the pod's mount of the bound one is no "no session" mount.
func TestStaleReleasedPVIsNoUnmountedPod(t *testing.T) {
	c := newCluster(1)
	mounted := core.ClientNode("worker-2", 6)
	c.node(10).Ctl.Sessions.Sessions = append(c.node(10).Ctl.Sessions.Sessions, SessionEntry{ID: 9, Node: mounted, Incarnation: 1})
	c.kube = &Kube{Nodes: []KubeNode{{Name: "worker-2", Ready: "True", Addrs: []string{"10.0.0.2"}}},
		Pods:    []KubePod{{Namespace: "web", Name: "app-1", UID: "u1", Node: "worker-2", Phase: "Running", Claims: []string{"web/data"}}},
		Volumes: []KubeVolume{{Name: "pvc-a-old", Handle: "5", Volume: 5, Claim: "web/data", Phase: "Released"}, {Name: "pvc-b-new", Handle: "6", Volume: 6, Claim: "web/data", Phase: "Bound"}}}
	st := c.status()
	if i := slices.IndexFunc(st.Mounts, func(m MountStatus) bool { return m.State == "no session" }); i >= 0 {
		t.Fatalf("a pod whose mount holds a session reads %+v", st.Mounts[i])
	}
}

// status at a modest Kubernetes scale: 100 nodes, 2,000 persistent volumes each mounted on one
// node. claimOf hashes every node with every PV for every session.
func TestStatusAtScale(t *testing.T) {
	c := newCluster(1)
	k := &Kube{}
	for n := range 100 {
		k.Nodes = append(k.Nodes, KubeNode{Name: fmt.Sprintf("worker-%d", n), Ready: "True"})
	}
	ss := &c.node(10).Ctl.Sessions.Sessions
	for v := range uint32(2000) {
		node := fmt.Sprintf("worker-%d", v%100)
		claim := fmt.Sprintf("ns/claim-%d", v)
		k.Volumes = append(k.Volumes, KubeVolume{Name: fmt.Sprintf("pvc-%d", v), Handle: fmt.Sprint(v + 10), Volume: v + 10, Pool: 1, Claim: claim})
		k.Pods = append(k.Pods, KubePod{Namespace: "ns", Name: fmt.Sprintf("pod-%d", v), UID: fmt.Sprint(v), Node: node, Phase: "Running", Claims: []string{claim}})
		*ss = append(*ss, SessionEntry{ID: uint64(100 + v), Node: core.ClientNode(node, v+10), Incarnation: 1})
	}
	c.kube = k
	start := time.Now()
	st := c.status()
	took := time.Since(start)
	t.Logf("status of 2,000 mounts on 100 nodes took %v", took)
	if n := len(st.Mounts); n < 2000 {
		t.Fatalf("%d mounts", n)
	}
	if took > 2*time.Second {
		t.Fatalf("status of 2,000 mounts on 100 nodes took %v", took)
	}
}

// A pod scheduled past MountWaitBound whose claim no mount on its node serves is a now item
// naming the pod, its node and claim, with explain mount as its next step; one within the bound is
// none: in #196 a pod never mounted and status read healthy.
func TestAPodWaitingToMountIsAnItem(t *testing.T) {
	c := newCluster(1)
	kube := func(scheduled time.Duration) *Kube {
		k, err := DecodeKube([]byte(`{"items":[]}`),
			[]byte(`{"items":[{"metadata":{"namespace":"web","name":"app-2","uid":"u2"},"spec":{"nodeName":"worker-3","volumes":[{"name":"d","persistentVolumeClaim":{"claimName":"shared"}}]},`+
				`"status":{"phase":"Pending","conditions":[{"type":"Initialized","status":"True","lastTransitionTime":"2026-11-28T13:00:00Z"},{"type":"PodScheduled","status":"True","lastTransitionTime":"`+at.Add(-scheduled).Format(time.RFC3339)+`"}]}}]}`),
			[]byte(`{"items":[{"metadata":{"name":"pvc-3"},"spec":{"csi":{"driver":"csi.rock-solid.io","volumeHandle":"3"},"claimRef":{"namespace":"web","name":"shared"}},"status":{"phase":"Bound"}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	c.kube = kube(4 * time.Minute)
	if st := c.status(); slices.ContainsFunc(st.Now, func(it Item) bool { return it.Rule == "mount_no_session" }) || st.State != Healthy {
		t.Fatalf("a pod scheduled 4m ago raises:\n%s", st.Text())
	}
	c.kube = kube(6 * time.Minute)
	st := c.status()
	i := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "mount_no_session" })
	if i < 0 || st.State != Degraded {
		t.Fatalf("a pod scheduled 6m ago raises nothing:\n%s", st.Text())
	}
	want := Item{Rule: "mount_no_session", State: Degraded, Text: "web/app-2's mount of volume web/shared on worker-3 has had no session for 6m0s since its pod was scheduled", Explain: "rock-solid explain mount web/app-2"}
	if it := st.Now[i]; it.Text != want.Text || it.Explain != want.Explain || it.State != want.State {
		t.Fatalf("item %+v, want %+v", it, want)
	}
}

// explain mount says when a mount took its session and that an owner fenced the one before it, and
// status -o json carries both: in bug84 and bug89 a mount's session changed under it and nothing said so.
func TestExplainMountNamesTheFenceBeforeItsSession(t *testing.T) {
	c := newCluster(1)
	m := &c.node(1).Mounts[0]
	m.SessionAgeUs, m.Previous, m.PreviousFencedAgeUs = 90_000_000, 6, 95_000_000
	st := c.status()
	if s := st.Mounts[0]; s.SessionAgeUs != 90_000_000 || s.Previous != 6 || s.PreviousFencedAgeUs != 95_000_000 {
		t.Fatalf("mount status %+v", s)
	}
	ex, err := st.Explain("mount", "3")
	if err != nil || !strings.Contains(ex, "\nsession  8 since ") || !strings.Contains(ex, ", after session 6 was fenced (learned ") {
		t.Fatalf("explain mount: %v\n%s", err, ex)
	}
	m.PreviousFencedAgeUs = 0
	if ex, _ := c.status().Explain("mount", "3"); !strings.Contains(ex, ", after session 6\n") {
		t.Fatalf("explain mount after a move without a fence:\n%s", ex)
	}
}

// A mount waiting for its volume record is not working, and says why; one whose locks are
// node-local says so beside its state.
func TestAMountWaitingForItsVolumeOrWithNodeLocalLocksShowsInStatus(t *testing.T) {
	c := newCluster(1)
	scenarios["mount_waiting"](c)
	scenarios["mount_locks_local"](c)
	st := c.status()
	if m := st.Mounts[0]; m.State != "waiting for volume record" || m.Why != "the volume is deleting" || m.Locks != "node-local until remount" {
		t.Fatalf("mount status %+v", m)
	}
	ex, err := st.Explain("mount", "3")
	if err != nil {
		t.Fatal(err)
	}
	text := st.Text() + st.MountsText() + ex
	for _, want := range []string{"waits for its volume record: the volume is deleting · mount_waiting", "takes locks on its node only, until it is mounted again · mount_locks_local", "0 working", "waiting for volume record node-1     the mount of volume 3: the volume is deleting; locks node-local until remount", "why      the volume is deleting\n", "locks    node-local until remount\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("status lacks %q:\n%s", want, text)
		}
	}
	c = newCluster(1)
	scenarios["mount_refusing_changes"](c)
	if text := c.status().Text(); !strings.Contains(text, "refuses changes: pid 5 may rely on a lock of inode 0x6 that its session's fence lost; changes fail until it unlocks or closes the file · mount_refusing_changes") {
		t.Errorf("status lacks the refusal:\n%s", text)
	}
	c = newCluster(1)
	scenarios["mount_attach_failed"](c)
	if text := c.status().Text(); !strings.Contains(text, "failed to attach: mount /mnt/v3: no such device · mount_attach_failed") {
		t.Errorf("status lacks the attach failure:\n%s", text)
	}
}

// A pod whose PodScheduled time is ahead of the collector's clock (the API server's clock runs
// ahead of the machine running the CLI, or a saved bundle's kube files were read after its
// manifest's time) has waited no time: status raises nothing for it.
func TestAPodScheduledAheadOfTheCollectorsClockHasNotWaited(t *testing.T) {
	c := newCluster(1)
	scenarios["mount_no_session"](c)
	c.kube.Pods[0].Scheduled = at.Add(2 * time.Second)
	st := c.status()
	if i := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "mount_no_session" }); i >= 0 || st.State != Healthy {
		t.Fatalf("a pod scheduled 2s after the read raises (waiting_us %d):\n%s", st.Mounts[len(st.Mounts)-1].WaitingUs, st.Text())
	}
	c.kube.Pods[0].Scheduled = time.Time{}
	if st := c.status(); st.State != Healthy {
		t.Fatalf("a pod with no PodScheduled time raises:\n%s", st.Text())
	}
}

// Of several pods waiting on one mount, the item names the one that has waited longest, by its
// PodScheduled condition alone, and its explain mount step answers.
func TestSeveralPodsWaitingOnOneMountNameTheLongestWaiting(t *testing.T) {
	c := newCluster(1)
	k, err := DecodeKube([]byte(`{"items":[]}`),
		[]byte(`{"items":[`+
			`{"metadata":{"namespace":"web","name":"new","uid":"u1"},"spec":{"nodeName":"worker-1","volumes":[{"name":"d","persistentVolumeClaim":{"claimName":"data"}}]},"status":{"phase":"Pending","conditions":[{"type":"PodScheduled","status":"True","lastTransitionTime":"`+at.Add(-time.Minute).Format(time.RFC3339)+`"},{"type":"Initialized","status":"True","lastTransitionTime":"`+at.Add(-time.Hour).Format(time.RFC3339)+`"}]}},`+
			`{"metadata":{"namespace":"web","name":"old","uid":"u2"},"spec":{"nodeName":"worker-1","volumes":[{"name":"d","persistentVolumeClaim":{"claimName":"data"}}]},"status":{"phase":"Pending","conditions":[{"type":"PodScheduled","status":"True","lastTransitionTime":"`+at.Add(-7*time.Minute).Format(time.RFC3339)+`"}]}},`+
			`{"metadata":{"namespace":"web","name":"other","uid":"u3"},"spec":{"nodeName":"worker-2","volumes":[{"name":"d","persistentVolumeClaim":{"claimName":"data"}}]},"status":{"phase":"Pending","conditions":[{"type":"PodScheduled","status":"True","lastTransitionTime":"`+at.Add(-time.Minute).Format(time.RFC3339)+`"}]}}]}`),
		[]byte(`{"items":[{"metadata":{"name":"pvc-9"},"spec":{"csi":{"driver":"csi.rock-solid.io","volumeHandle":"9"},"claimRef":{"namespace":"web","name":"data"}},"status":{"phase":"Bound"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	k.Volumes[0].Pool = 1
	c.kube = k
	st := c.status()
	var items []Item
	for _, it := range st.Now {
		if it.Rule == "mount_no_session" {
			items = append(items, it)
		}
	}
	want := "web/old's mount of volume web/data on worker-1 has had no session for 7m0s since its pod was scheduled"
	if len(items) != 1 || items[0].Text != want || items[0].Explain != "rock-solid explain mount web/old" {
		t.Fatalf("items %+v, want one: %q", items, want)
	}
	if ex, err := st.Explain("mount", "web/old"); err != nil || !strings.Contains(ex, "no session") {
		t.Fatalf("explain mount web/old: %v\n%s", err, ex)
	}
	if i := slices.IndexFunc(st.Volumes, func(v VolumeStatus) bool { return v.Volume == 9 }); i < 0 || st.Volumes[i].State != Degraded {
		t.Fatalf("volume 9 with a pod waiting 7m: %+v", st.Volumes)
	}
}

// A pod that is running mounted its volume when it started: a session gone from its node now (its
// mount daemon restarting, or the pod being deleted after CSI unpublished it) has not been missing
// since the pod was scheduled, so the item does not say it has.
func TestARunningPodWhoseSessionWentAwayIsNotCalledWaitingSinceScheduled(t *testing.T) {
	c := newCluster(1)
	scenarios["mount_no_session"](c)
	c.kube.Pods[0].Phase = "Running"
	st := c.status()
	for _, it := range st.Now {
		if it.Rule == "mount_no_session" && strings.Contains(it.Text, "since its pod was scheduled") {
			t.Fatalf("a running pod scheduled 1h ago whose session is gone now: %q", it.Text)
		}
	}
	if !slices.ContainsFunc(st.Now, func(it Item) bool {
		return it.Text == "web/app's mount of volume web/data on worker-1 has lost its session" && it.Explain == "rock-solid explain mount web/app"
	}) || st.State != Degraded {
		t.Fatalf("a running pod whose session is gone is no now item:\n%s", st.Text())
	}
	c.kube.Pods[0].Scheduled = at.Add(-time.Minute)
	if st := c.status(); st.State != Degraded {
		t.Fatalf("a running pod scheduled 1m ago whose session is gone is not degraded:\n%s", st.Text())
	}
}

// A mount that fails reads of files whose lost writes no fsync reported says so in status, with the
// command that ends it, and explain mount names each file.
func TestExplainMountNamesTheFilesALossMakesUnreadable(t *testing.T) {
	c := newCluster(1)
	m := &c.node(1).Mounts[0]
	m.UnreadableFiles = []uint64{0x2a}
	one := "fails reads of inode 0x2a, which lost writes no fsync has reported; on that node, where its input/output error is the report: " + SyncLost(m.Path, 0x2a) + " · mount_unreadable"
	if text := c.status().Text(); !strings.Contains(text, one) {
		t.Fatalf("status lacks %q:\n%s", one, text)
	}
	m.UnreadableFiles = append(m.UnreadableFiles, 0x2b)
	st := c.status()
	if text := st.Text(); !strings.Contains(text, "fails reads of 2 files, which lost writes no fsync has reported; on that node, where its input/output error is the report: ") {
		t.Fatalf("status of two such files:\n%s", text)
	}
	ex, err := st.Explain("mount", "3")
	for _, ino := range m.UnreadableFiles {
		if err != nil || !strings.Contains(ex, SyncLost(m.Path, ino)+"\n") {
			t.Errorf("explain mount lacks the command for inode %#x: %v\n%s", ino, err, ex)
		}
	}
}

// A mount that failed a call it took for a late copy of an answered one says so, as a bug to report.
func TestAMountsForgottenCallsAreShownAsABug(t *testing.T) {
	var st Status
	const line = "bug      2 calls failed with EIO, taken for late copies of answered ones; please report it\n"
	if got := st.mountLines(&MountStatus{ForgottenCalls: 2}); !strings.Contains(got, line) {
		t.Errorf("2 forgotten calls show as %q", got)
	}
	if got := st.mountLines(&MountStatus{}); strings.Contains(got, "bug") {
		t.Errorf("none show as %q", got)
	}
}
