package ops

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Mount is a volume the node mounts, its pool (0 before its volume record, and from a release
// before it), and where; its state, one of starting, waiting for volume
// record, mounted, refusing changes, attach failed and stopped (its release below the format
// level); Error why it waits, refuses, failed or stopped; Locks "node-local until remount" for a
// mount whose INIT left locks to its node's kernel; LocksRefused the times another session's lock
// refused one of its lock requests since the daemon started; Callers why the daemon could not read which system
// call sent a truncate, the first time it could not, so one after a failed direct write may fail; SessionAgeUs how long ago it took its
// session, Previous the session before it and PreviousFencedAgeUs how long ago it learned an owner
// fenced that one (0 if it never did, as when it resumed it); and InHand,
// while mounted, the daemon's state line by line: its session and lease, the Reads and Txns it
// waits on, and each request in hand with the step it is at, the first MaxInHand lines, with
// Oldest the request in hand the longest, a SETLKW waiting for its holder aside, with its step, and OldestAgeUs how long;
// Ops its requests in hand and Handles its marked handles (MountOp, MountHandle); Answered the requests it answered
// since it started and AnsweredPerSec their rate over the last whole 10 s window that ended within 20 s of the read,
// so slow tells from stuck, once RateKnown (false until a window has passed, and from a release before it); CacheUs
// how long the kernel may now cache attributes and directory entries (a file's own lookup is never cached), Strict
// whether the mount caches nothing, and CacheKnown that the node gives them (a release before does not); OpenHandles
// its file and directory handles, BufferedBytes the pool bytes its write-back buffers hold, PendingErrors its file
// handles whose next request fails (fenced, or lost: MountHandle), LostFiles the files whose acknowledged writes
// were lost after their last close, with no process left to be told, since its daemon started, ForgottenLosses the files whose loss
// it forgot since then, past the 65,536 it keeps, so that no fsync reports it, UnreadableFiles the inodes a read failed of in the last 10 minutes
// because they lost writes no fsync has failed with (at most MaxMountLines), ForgottenCalls the calls it failed because a metadata shard took
// them for late copies of answered ones, which only a bug brings about, and Latency the times it took to answer the
// requests it finished in the same window as AnsweredPerSec, by bucket of half an octave (core.LatHist); Failed the requests it failed with an
// input/output error since its daemon started, by reason, Resume the last suspend its host came back from while the daemon ran, and Takeover
// its daemon's take of the mount from one before it, each absent for none and from a release before them.
type Mount struct {
	Volume       uint32   `json:"volume"`
	Pool         uint32   `json:"pool,omitempty"`
	Path         string   `json:"path" name:"yes"`
	State        string   `json:"state,omitempty" name:"no"`
	Error        string   `json:"error,omitempty" name:"no"`
	Locks        string   `json:"locks,omitempty" name:"no"`
	LocksRefused uint64   `json:"locks_refused,omitempty" name:"no"`
	Callers      string   `json:"callers,omitempty" name:"no"`
	InHand       []string `json:"in_hand,omitempty" name:"no"`

	SessionAgeUs        core.Tick `json:"session_age_us,omitempty"`
	Previous            uint64    `json:"previous_session,omitempty"`
	PreviousFencedAgeUs core.Tick `json:"previous_fenced_age_us,omitempty"`
	Oldest              string    `json:"oldest_in_hand,omitempty" name:"no"`
	OldestAgeUs         core.Tick `json:"oldest_age_us,omitempty"`

	Ops            []MountOp     `json:"ops,omitempty"`
	Handles        []MountHandle `json:"handles,omitempty"`
	Answered       uint64        `json:"answered"`
	AnsweredPerSec uint64        `json:"answered_per_s"`
	CacheUs        core.Tick     `json:"cache_us"`
	Strict         bool          `json:"strict"`
	RateKnown      bool          `json:"answered_per_s_known"`
	CacheKnown     bool          `json:"cache_known"`

	OpenHandles     uint32         `json:"open_handles"`
	BufferedBytes   uint64         `json:"buffered_bytes"`
	PendingErrors   uint32         `json:"pending_errors"`
	LostFiles       uint64         `json:"lost_files,omitempty"`
	ForgottenLosses uint64         `json:"forgotten_losses,omitempty"`
	UnreadableFiles []uint64       `json:"unreadable_files,omitempty"`
	ForgottenCalls  uint64         `json:"forgotten_calls,omitempty"`
	Latency         []LatencyCount `json:"latency_us"`
	Failed          []MountFailed  `json:"failed,omitempty"`
	Resume          *MountResume   `json:"resume,omitempty"`
	Takeover        *MountTakeover `json:"takeover,omitempty"`
}

// LatencyCount is the requests answered in a latency bucket, by its lower bound.
type LatencyCount struct {
	FloorUs core.Tick `json:"floor_us"`
	Count   uint32    `json:"count"`
}

// MaxInHand is the most lines of a mount's state its facts show, and MaxMountLines the most
// requests in hand and marked handles.
const (
	MaxInHand     = 200
	MaxMountLines = 32
)

// MountStatus is a mount: its node, volume, the volume's pool as Mount has it, and the pod from its publish path, its session, and
// whether it works, is cut off (its session fenced), waits for its volume record, refuses changes
// while a process relies on a lock its fence lost, failed to attach or stopped, with Why from its
// node, or is on a node this collector cannot reach; Locks is its node's "node-local until
// remount" for a mount whose locks exclude nothing beyond its node; SessionAgeUs, Previous and
// PreviousFencedAgeUs its session's history, Oldest and OldestAgeUs its request in hand the
// longest, and its requests in hand, marked handles, answers and cache time, as Mount has them; Evicted who asked to evict the session it lost, its own once cut
// off or else its previous one, and why, "" when no node read asked; Refused who asked lately to evict the session it has, and why the leader did not. A CSI mount's daemon has no
// admin port: its session reads "not read", and a pod's claim no mount on its node serves reads
// "no session", each on KubeNode, the Kubernetes node its client node ID is drawn for
// (core.ClientNode); WaitingUs is how long the longest-waiting pending pod of a "no session" mount
// has waited since it was scheduled, and Lost that one of its pods runs, so the session it mounted
// with is gone.
type MountStatus struct {
	Node     uint32 `json:"node"`
	KubeNode string `json:"kube_node,omitempty" name:"yes"`
	Volume   uint32 `json:"volume"`
	Pool     uint32 `json:"pool,omitempty"`
	Name     string `json:"name" name:"yes"`
	Pod      string `json:"pod" name:"yes"`
	Path     string `json:"path" name:"yes"`
	Session  uint64 `json:"session"`
	State    string `json:"state" name:"no"`
	Why      string `json:"why,omitempty" name:"no"`
	Locks    string `json:"locks,omitempty" name:"no"`

	SessionAgeUs        core.Tick `json:"session_age_us"`
	Previous            uint64    `json:"previous_session"`
	PreviousFencedAgeUs core.Tick `json:"previous_fenced_age_us"`
	Oldest              string    `json:"oldest_in_hand,omitempty" name:"no"`
	OldestAgeUs         core.Tick `json:"oldest_age_us,omitempty"`
	Evicted             string    `json:"evicted,omitempty" name:"no"`
	Refused             string    `json:"eviction_refused,omitempty" name:"no"`
	WaitingUs           core.Tick `json:"waiting_us,omitempty"`
	Lost                bool      `json:"lost_session,omitempty"`

	Ops            []MountOp     `json:"ops"`
	Handles        []MountHandle `json:"handles"`
	Answered       uint64        `json:"answered"`
	AnsweredPerSec uint64        `json:"answered_per_s"`
	CacheUs        core.Tick     `json:"cache_us"`
	Strict         bool          `json:"strict"`
	RateKnown      bool          `json:"answered_per_s_known"`
	CacheKnown     bool          `json:"cache_known"`

	Pods            []string  `json:"pods" name:"yes"`
	OpenHandles     uint32    `json:"open_handles"`
	BufferedBytes   uint64    `json:"buffered_bytes"`
	PendingErrors   uint32    `json:"pending_errors"`
	LostFiles       uint64    `json:"lost_files,omitempty"`
	ForgottenLosses uint64    `json:"forgotten_losses,omitempty"`
	UnreadableFiles []uint64  `json:"unreadable_files,omitempty"`
	ForgottenCalls  uint64    `json:"forgotten_calls,omitempty"`
	LatencyP99Us    core.Tick `json:"latency_p99_us"`
	LatencyRequests uint32    `json:"latency_requests"`

	Failed   []MountFailed  `json:"failed,omitempty"`
	Resume   *MountResume   `json:"resume,omitempty"`
	Takeover *MountTakeover `json:"takeover,omitempty"`
	wall     time.Time

	Health State `json:"health"`
}

// MountOp is a request a mount has in hand: its opcode, inode and handle, the step it is at
// (named where the client names it, else a number), the answers it waits for, how long it has
// been in hand, the session it arrived under, and its handle's marks (MountHandle).
type MountOp struct {
	Op      string    `json:"op" name:"no"`
	Inode   uint64    `json:"inode,string" name:"no"`
	Fh      uint64    `json:"fh"`
	Step    string    `json:"step" name:"no"`
	Pending uint32    `json:"pending"`
	AgeUs   core.Tick `json:"age_us"`
	Session uint64    `json:"session"`
	Handle  string    `json:"handle,omitempty" name:"no"`
}

// MountHandle is a file handle with a mark: adopted from a predecessor, fenced (of a session the
// mount left, failing every request), lost (its next FLUSH or FSYNC fails EIO for writes
// acknowledged and lost), unreported (its next fsync alone does), unsynced (acknowledged writes not
// yet stored and committed) or unheld (released, its deregistration unanswered), comma-separated.
type MountHandle struct {
	Fh    uint64 `json:"fh"`
	Inode uint64 `json:"inode,string" name:"no"`
	Marks string `json:"marks" name:"no"`
}

func (v *view) mounts(nodes []NodeStatus) []MountStatus {
	var out []MountStatus
	for _, f := range v.read {
		kubeNode := ""
		if i := slices.IndexFunc(nodes, func(n NodeStatus) bool { return n.Node == f.Node.ID }); i >= 0 {
			kubeNode = nodes[i].Name
		}
		for _, m := range f.Mounts {
			s := MountStatus{Node: f.Node.ID, Volume: m.Volume, Pool: m.Pool, Path: m.Path, Session: f.Session.ID, State: "working", Locks: m.Locks,
				SessionAgeUs: m.SessionAgeUs, Previous: m.Previous, PreviousFencedAgeUs: m.PreviousFencedAgeUs,
				Oldest: m.Oldest, OldestAgeUs: m.OldestAgeUs, Ops: m.Ops, Handles: m.Handles, Answered: m.Answered,
				AnsweredPerSec: m.AnsweredPerSec, CacheUs: m.CacheUs, Strict: m.Strict, RateKnown: m.RateKnown, CacheKnown: m.CacheKnown,
				Pods: []string{}, OpenHandles: m.OpenHandles, BufferedBytes: m.BufferedBytes, PendingErrors: m.PendingErrors, LostFiles: m.LostFiles, ForgottenLosses: m.ForgottenLosses, UnreadableFiles: m.UnreadableFiles, ForgottenCalls: m.ForgottenCalls,
				Failed: m.Failed, Resume: m.Resume, Takeover: m.Takeover}
			s.wall, _ = time.Parse(time.RFC3339Nano, f.Node.Wall)
			s.LatencyP99Us, s.LatencyRequests = p99(m.Latency)
			switch {
			case v.fenced(f.Session.ID):
				s.State = "cut off"
			case m.State == "starting" || m.State == "stuck starting" || m.State == "waiting for volume record" || m.State == "attach failed" || m.State == "refusing changes" || m.State == "stopped":
				s.State, s.Why = m.State, m.Error
			}
			if s.State == "cut off" {
				s.Evicted = v.evicted(s.Session)
			} else {
				if s.Previous != 0 {
					s.Evicted = v.evicted(s.Previous)
				}
				s.Refused = v.refused(s.Session)
			}
			s.KubeNode = kubeNode
			if k := v.in.Kube; k != nil {
				for _, p := range k.Pods {
					if p.UID != "" && strings.Contains(m.Path, "/pods/"+p.UID+"/") {
						s.Pod = p.Namespace + "/" + p.Name
					}
				}
				for _, pv := range k.Volumes {
					if pv.Volume == m.Volume && pv.Volume != 0 {
						s.Name = pv.Claim
					}
				}
				v.podsOf(&s)
			}
			s.Health = mountHealth(s)
			out = append(out, s)
		}
	}
	if v.ctl != nil {
		for _, e := range v.ctl.Sessions.Sessions {
			if v.facts(e.Node) == nil {
				m := MountStatus{Node: e.Node, Session: e.ID, State: "can't reach", Pods: []string{}}
				if e.Node >= core.FirstClientNode {
					m.State, m.Why = "not read", "a CSI mount daemon has no admin port; the session table holds its session"
					v.claimOf(&m)
				}
				if e.Fenced != 0 {
					m.State, m.Evicted = "cut off", v.evicted(e.ID)
				} else {
					m.Refused = v.refused(e.ID)
				}
				m.Health = mountHealth(m)
				out = append(out, m)
			}
		}
		out = append(out, v.unmounted(out)...)
	}
	return out
}

// nodeName names node id: a CSI mount daemon's by the Kubernetes node its ID is drawn for.
func (v *view) nodeName(id uint32) string {
	m := MountStatus{Node: id}
	v.claimOf(&m)
	return mountNode(m)
}

// claimOf fills a CSI mount's Kubernetes node, volume, pool, claim and pods from the node and
// persistent volume whose draw is its node ID.
func (v *view) claimOf(m *MountStatus) {
	k := v.in.Kube
	if k == nil {
		return
	}
	if v.draws == nil {
		v.draws = map[uint32][2]int{}
		for i, n := range k.Nodes {
			for j, pv := range k.Volumes {
				if pv.Volume != 0 {
					v.draws[core.ClientNode(n.Name, pv.Volume)] = [2]int{i, j}
				}
			}
		}
	}
	if d, ok := v.draws[m.Node]; ok {
		pv := k.Volumes[d[1]]
		m.KubeNode, m.Volume, m.Pool, m.Name = k.Nodes[d[0]].Name, pv.Volume, pv.Pool, pv.Claim
		v.podsOf(m)
	}
}

// podsOf fills m's pods: those on its Kubernetes node that use its claim and have not finished,
// and its pod, when it has none, if there is one such.
func (v *view) podsOf(m *MountStatus) {
	for _, p := range v.in.Kube.Pods {
		if m.Name != "" && m.KubeNode != "" && p.Node == m.KubeNode && p.Phase != "Succeeded" && p.Phase != "Failed" && slices.Contains(p.Claims, m.Name) {
			m.Pods = append(m.Pods, p.Namespace+"/"+p.Name)
		}
	}
	if m.Pod == "" && len(m.Pods) == 1 {
		m.Pod = m.Pods[0]
	}
}

// unmounted is a mount for each Kubernetes node and volume that a pod there needs and none of
// mounts serves: the pod waits on a mount whose daemon holds no session.
func (v *view) unmounted(mounts []MountStatus) []MountStatus {
	var out []MountStatus
	k := v.in.Kube
	if k == nil {
		return nil
	}
	for _, p := range k.Pods {
		if p.Node == "" || p.Phase == "Succeeded" || p.Phase == "Failed" {
			continue
		}
		for _, c := range p.Claims {
			i := slices.IndexFunc(k.Volumes, func(pv KubeVolume) bool { return pv.Claim == c && pv.Volume != 0 && pv.Phase == "Bound" })
			has := func(m MountStatus) bool { return i >= 0 && m.KubeNode == p.Node && m.Volume == k.Volumes[i].Volume }
			if i < 0 || slices.ContainsFunc(mounts, has) || slices.ContainsFunc(out, has) {
				continue
			}
			pv := k.Volumes[i]
			m := MountStatus{Node: core.ClientNode(p.Node, pv.Volume), KubeNode: p.Node, Volume: pv.Volume, Pool: pv.Pool, Name: c, State: "no session", Pods: []string{},
				Why: fmt.Sprintf("no mount daemon on %s holds a session for volume %d: CSI has not published it there, or its daemon has not mounted it", p.Node, pv.Volume)}
			v.podsOf(&m)
			for _, q := range k.Pods {
				name := q.Namespace + "/" + q.Name
				if !slices.Contains(m.Pods, name) {
					continue
				}
				switch w := core.Tick(max(0, v.in.At.Sub(q.Scheduled)) / time.Microsecond); {
				case q.Phase == "Running" && !m.Lost:
					m.Pod, m.Lost = name, true
				case q.Phase == "Pending" && !q.Scheduled.IsZero() && w > m.WaitingUs:
					m.WaitingUs = w
					if !m.Lost {
						m.Pod = name
					}
				}
			}
			m.Health = mountHealth(m)
			out = append(out, m)
		}
	}
	return out
}

// mountNode names m's node: a CSI mount's by its Kubernetes node.
func mountNode(m MountStatus) string {
	if m.Node >= core.FirstClientNode && m.KubeNode != "" {
		return m.KubeNode
	}
	return NodeName(m.Node)
}

// p99 is the 99th percentile of the counts' latencies, at its bucket's lower bound, and how many they count.
func p99(counts []LatencyCount) (core.Tick, uint32) {
	var n, sum uint32
	for _, c := range counts {
		n += c.Count
	}
	for _, c := range counts {
		if sum += c.Count; uint64(sum)*100 >= 99*uint64(n) {
			return c.FloorUs, n
		}
	}
	return 0, 0
}

// MountWaitBound is how long a pod may wait for its mount's session after it was scheduled before
// status raises it: a publish takes seconds.
const MountWaitBound = core.Tick(300_000_000)

// SyncLost is the command that has inode ino of the mount at path report the writes it lost, after
// which it reads as it is.
func SyncLost(path string, ino uint64) string {
	return fmt.Sprintf("find %s -xdev -inum %d -exec sync -d {} ';'", path, ino)
}

// mountRules are the rules m raises, with what an item says of it after its name and node.
func mountRules(m MountStatus) []struct{ id, what string } {
	var out []struct{ id, what string }
	add := func(id, what string) { out = append(out, struct{ id, what string }{id, what}) }
	switch m.State {
	case "no session":
		switch {
		case m.Lost:
			add("mount_no_session", "has lost its session")
		case m.WaitingUs >= MountWaitBound:
			add("mount_no_session", "has had no session for "+inHandFor(m.WaitingUs)+" since its pod was scheduled")
		}
	case "cut off":
		add("mount_cut_off", "is cut off")
	case "stuck starting":
		add("mount_stuck_starting", "has not mounted, waiting for "+m.Why)
	case "waiting for volume record":
		add("mount_waiting", "waits for its volume record: "+m.Why)
	case "refusing changes":
		add("mount_refusing_changes", "refuses changes: "+m.Why)
	case "attach failed":
		add("mount_attach_failed", "failed to attach: "+m.Why)
	case "stopped":
		add("mount_stopped", "is stopped: "+m.Why)
	}
	if m.Locks != "" {
		add("mount_locks_local", "takes locks on its node only, until it is mounted again")
	}
	if n := len(m.UnreadableFiles); n > 0 {
		what := fmt.Sprintf("fails reads of inode %#x, which lost writes no fsync has reported", m.UnreadableFiles[0])
		if n > 1 {
			what = fmt.Sprintf("fails reads of %d files, which lost writes no fsync has reported", n)
		}
		add("mount_unreadable", what+"; on that node, where its input/output error is the report: "+SyncLost(m.Path, m.UnreadableFiles[0]))
	}
	return out
}

// mountHealth is the worst state m's rules raise, Degraded while file handles of it fail, and
// NotEnoughRead for a mount on a node this collector cannot reach.
func mountHealth(m MountStatus) State {
	var s State
	for _, f := range mountRules(m) {
		s = max(s, RuleByID(f.id).Raises)
	}
	switch {
	case m.State == "can't reach":
		return NotEnoughRead
	case m.PendingErrors > 0:
		s = max(s, Degraded)
	}
	return s
}

// evicted is the newest ask to evict session among the nodes read, as explain mount prints it.
func (v *view) evicted(session uint64) string {
	var newest *EvictAsk
	var by uint32
	for _, f := range v.read {
		for i, a := range f.Evicted {
			if a.Session == session && (newest == nil || a.AgeUs < newest.AgeUs) {
				newest, by = &f.Evicted[i], f.Node.ID
			}
		}
	}
	if newest == nil {
		return ""
	}
	s := fmt.Sprintf("session %d, asked by %s for group %d %s ago: %s", session, NodeName(by), newest.Group, us(newest.AgeUs), newest.Reason)
	if newest.Inode != 0 {
		s += fmt.Sprintf(" (inode %#x of volume %d)", newest.Inode, newest.Volume)
	}
	return s
}

func (v *view) fenced(session uint64) bool {
	if v.ctl == nil || session == 0 {
		return false
	}
	i := slices.IndexFunc(v.ctl.Sessions.Sessions, func(e SessionEntry) bool { return e.ID == session })
	return i >= 0 && v.ctl.Sessions.Sessions[i].Fenced != 0
}

func countMounts(ms []MountStatus, node uint32) int {
	return len(slices.DeleteFunc(slices.Clone(ms), func(m MountStatus) bool { return m.Node != node }))
}

func mountName(m MountStatus) string {
	switch {
	case m.Pod != "":
		return m.Pod + "'s mount of volume " + cmp.Or(m.Name, strconv.FormatUint(uint64(m.Volume), 10))
	case m.Volume != 0:
		return "the mount of volume " + cmp.Or(m.Name, strconv.FormatUint(uint64(m.Volume), 10))
	}
	return fmt.Sprintf("session %d", m.Session)
}

func mountArg(m MountStatus) string {
	if m.Pod != "" {
		return m.Pod
	}
	return strconv.FormatUint(uint64(m.Volume), 10)
}

// mountLines are explain mount's lines of m's answers, cache, requests in hand and marked handles,
// and, while a request has been in hand SlowInHand, its node's links that were held or closed,
// which a chunk call waits behind.
func (st *Status) mountLines(m *MountStatus) string {
	var b strings.Builder
	switch {
	case m.RateKnown:
		b.WriteString(fmt.Sprintf("answers  %d a second over a 10 s window ended in the last 20 s, %d since it started\n", m.AnsweredPerSec, m.Answered))
	case m.Answered != 0:
		b.WriteString(fmt.Sprintf("answers  rate not measured yet, %d since it started\n", m.Answered))
	}
	switch {
	case m.State != "working":
	case !m.CacheKnown:
		b.WriteString("cache    not reported: its node runs a release before cache times\n")
	case m.Strict:
		b.WriteString("cache    strict: the kernel caches no attribute or entry\n")
	default:
		b.WriteString(fmt.Sprintf("cache    attributes and directory entries for %s; a file's own lookup is never cached\n", us(m.CacheUs)))
	}
	if m.State != "can't reach" && m.State != "not read" && m.State != "no session" {
		b.WriteString(fmt.Sprintf("files    %s open, %s in write-back buffers, %s whose next request fails\n", count(int(m.OpenHandles), "handle"), gibOrMib(m.BufferedBytes), count(int(m.PendingErrors), "file handle")))
	}
	if m.LostFiles > 0 {
		b.WriteString(fmt.Sprintf("lost     writes to %s, with no program left to tell; its daemon's log names each since it started\n", count(int(m.LostFiles), "file")))
	}
	if m.ForgottenLosses > 0 {
		b.WriteString(fmt.Sprintf("forgot   the lost writes of %s, the oldest past 65536 files: no fsync reports them\n", count(int(m.ForgottenLosses), "file")))
	}
	for _, ino := range m.UnreadableFiles {
		b.WriteString(fmt.Sprintf("unreadable inode %#x lost writes no fsync has reported, so reads of it fail with EIO; on its node, where an input/output error is the report, then open it again: %s\n", ino, SyncLost(m.Path, ino)))
	}
	if m.ForgottenCalls > 0 {
		b.WriteString(fmt.Sprintf("bug      %s failed with EIO, taken for late copies of answered ones; please report it\n", count(int(m.ForgottenCalls), "call")))
	}
	b.WriteString(FailedLines(m.Failed, m.Resume, m.Takeover, m.wall))
	if m.LatencyRequests > 0 {
		b.WriteString(fmt.Sprintf("latency  p99 %s over the %d requests it finished in the rate's window\n", us(m.LatencyP99Us), m.LatencyRequests))
	}
	for _, o := range m.Ops {
		b.WriteString(fmt.Sprintf("op       %s inode %#x fh %d, step %s, %d answers awaited, in hand for %s, session %d", o.Op, o.Inode, o.Fh, o.Step, o.Pending, inHandFor(o.AgeUs), o.Session))
		if o.Handle != "" {
			b.WriteString(", handle " + o.Handle)
		}
		b.WriteString("\n")
	}
	for _, h := range m.Handles {
		b.WriteString(fmt.Sprintf("handle   fh %d inode %#x: %s\n", h.Fh, h.Inode, h.Marks))
	}
	if m.OldestAgeUs < SlowInHand {
		return b.String()
	}
	if i := slices.IndexFunc(st.Nodes, func(n NodeStatus) bool { return n.Node == m.Node }); i >= 0 {
		for _, l := range st.Nodes[i].Links {
			if t := strings.Join(slices.DeleteFunc([]string{l.Held(), l.Closed()}, func(s string) bool { return s == "" }), ", "); t != "" {
				b.WriteString(fmt.Sprintf("link     to %s: %s\n", NodeName(l.Node), t))
			}
		}
	}
	return b.String()
}

// explains reports whether explain mount or volume of name covers m: a mount by its pod, a pod it
// serves, its claim or its volume's number; a volume by its claim, its persistent volume's name or
// its number.
func (st *Status) explains(kind, name string, m MountStatus) bool {
	if strconv.Itoa(int(m.Volume)) == name || m.Name == name {
		return true
	}
	if kind == "mount" {
		return m.Pod == name || slices.Contains(m.Pods, name)
	}
	return slices.ContainsFunc(st.Volumes, func(v VolumeStatus) bool { return v.PV == name && v.Volume == m.Volume })
}

// explainMounts writes explain mount or volume of name: each mount it covers, else, for a volume,
// what its persistent volume records.
func (st *Status) explainMounts(b *strings.Builder, kind, name string, ago func(int64) string) error {
	found := false
	for _, m := range st.Mounts {
		if !st.explains(kind, name, m) {
			continue
		}
		found = true
		b.WriteString(fmt.Sprintf("%s on %s  %s\n", mountName(m), mountNode(m), m.State))
		if m.Why != "" {
			b.WriteString("why      " + m.Why + "\n")
		}
		if m.Locks != "" {
			b.WriteString("locks    " + m.Locks + "\n")
		}
		if m.SessionAgeUs != 0 {
			b.WriteString(fmt.Sprintf("session  %d since %s", m.Session, ago(int64(m.SessionAgeUs))))
			switch {
			case m.PreviousFencedAgeUs != 0:
				b.WriteString(fmt.Sprintf(", after session %d was fenced (learned %s)", m.Previous, ago(int64(m.PreviousFencedAgeUs))))
			case m.Previous != 0:
				b.WriteString(fmt.Sprintf(", after session %d", m.Previous))
			}
			b.WriteString("\n")
		}
		if m.Evicted != "" {
			b.WriteString("evicted  " + m.Evicted + "\n")
		}
		if m.Refused != "" {
			b.WriteString("refused  " + m.Refused + "\n")
		}
		if m.Oldest != "" {
			b.WriteString(fmt.Sprintf("oldest   %s, in hand for %s\n", m.Oldest, inHandFor(m.OldestAgeUs)))
		}
		b.WriteString(st.mountLines(&m))
		b.WriteString(fmt.Sprintf("raw      session %d, volume %d, path %s\n", m.Session, m.Volume, cmp.Or(m.Path, "-")))
	}
	if i := slices.IndexFunc(st.Volumes, func(v VolumeStatus) bool {
		return v.PV == name || v.Claim == name || strconv.Itoa(int(v.Volume)) == name
	}); !found && kind == "volume" && i >= 0 {
		v := st.Volumes[i]
		b.WriteString(fmt.Sprintf("volume %d (claim %s, PV %s): pool %d, %s\n", v.Volume, cmp.Or(v.Claim, "-"), cmp.Or(v.PV, "-"), v.Pool, gibOrMib(v.Size)))
		b.WriteString("mounts   none: no node reports one and the session table holds none for it\n")
		found = true
	}
	if !found {
		return fmt.Errorf("%w: no %s %s: %s", ErrExplain, kind, name,
			map[string]string{"mount": "explain mount takes a pod or claim as namespace/name or a volume number", "volume": "explain volume takes a claim as namespace/name, a persistent volume's name or a volume number"}[kind])
	}
	return nil
}
