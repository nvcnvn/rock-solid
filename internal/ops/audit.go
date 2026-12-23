package ops

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// AuditV1 is the schema of `rock-solid audit -o json`.
const AuditV1 = "rock-solid.io/audit/v1"

// A check's results.
const (
	Passed  = "passed"
	Unknown = "unknown"
	Failed  = "failed"
)

// Audit is the auditor's answer: each check's result over the reads it was given and a summary line.
type Audit struct {
	Schema  string `json:"schema" name:"no"`
	Cluster string `json:"cluster" name:"yes"`
	At      string `json:"at" name:"no"`
	Summary string `json:"summary" name:"no"`
	// Leader is the leading voter's last read the checks compared with, nil for none.
	Leader *AuditLeader  `json:"leader"`
	Checks []CheckResult `json:"checks"`
	// Unread is the nodes, or addresses of unknown nodes, a read of now got no answer from, and why.
	Unread []string `json:"unread" name:"yes"`
	// oneRead is set when the audit had no earlier reads.
	oneRead bool
}

// AuditLeader is the leading voter as read: its node, the address it answered at and its term.
type AuditLeader struct {
	Node uint32 `json:"node"`
	Addr string `json:"addr" name:"yes"`
	Term uint64 `json:"term"`
}

// CheckResult is one check: passed, unknown and why, or failed with what it found and the runs of
// the nodes it read for that; Confirmed once a second read showed the failure again.
type CheckResult struct {
	Check      string      `json:"check" name:"no"`
	Property   string      `json:"property" name:"no"`
	Result     string      `json:"result" name:"no"`
	Why        string      `json:"why" name:"yes"`
	Violations []Violation `json:"violations"`
	Nodes      []NodeRun   `json:"nodes"`
	Confirmed  bool        `json:"confirmed"`
	// settle is set when only a second read tells the violations from a healthy cluster.
	settle bool
}

// NodeRun is a node and the run ID it answered under.
type NodeRun struct {
	Node uint32 `json:"node"`
	Run  uint64 `json:"run,string" name:"no"`
}

// check is one of the auditor's checks: its name, the spec property or design rule it stands for,
// what it holds, how it can read unknown, the planted bug it fires on in a run that reports facts
// or why it has none and what catches that bug instead, and its run over the reads.
type check struct {
	name, property, holds, unknown, plant string
	run                                   func(a *auditor, c *finding)
}

var checks = []check{
	{"AtMostOneLeader", "models/voters/voters.tla AtMostOneLeader",
		"at most one replica of a metadata or control-plane group reports leading it in any one term",
		"never: a replica's claim to lead a term holds whenever it was read",
		"raftshard's voteEveryone, a vote granted to every candidate (TestAuditorCatchesPlants)", (*auditor).oneLeader},
	{"DiskIsItsLog", "docs/design/epochs.md, A disk is its log",
		"no disk ID in the leader's disk record holds two log IDs and no log ID is under two disk IDs, and every open disk a node reports holds the log the record gives its disk ID",
		"without a leader read, or for a disk the record read does not hold yet",
		"none: the runs that report facts format each disk once and clone none; a record that takes a cloned disk is caught by chunkstore's TestPlantedCloneJoinsBreaksTheDiskIDs, a reformatted disk that keeps its ID by its TestPlantedPeeringBugsBreakTheOracle", (*auditor).diskIsItsLog},
	{"NothingAheadOfCommit", "models/epoch/epoch.tla TablesForward; models/sessions/sessions.tla TypeOK",
		"no node or disk holds a table epoch or session-table version newer than the leader, read after it, reports committed",
		"for a node with no leader read after it",
		"none: a host hands nodes only the tables and session tables its Control applied, and no plant hands one out sooner; a bug that did would fire here as soon as a node held such a table, as TestAuditChecksFireOnTheirViolations shows on facts built so", (*auditor).aheadOfCommit},
	{"OneReader", "models/epoch/epoch.tla OneReader",
		"no disk reports a read lease of a PG in an older interval, read after another disk reported one in a newer, and no two disks report leases of one interval whose times left, each shortened by the widest margin of the leases its disk's loop holds, overlap on the collector's clock whatever the skew of the two reads within their round trips; with one read of each node, leases of two intervals that overlap so are read again, and saved answers of them read unknown",
		"never: two leases that may not overlap pass, and so does one read before the newer interval's, as a primary leaves its lease early when it takes a newer table",
		"chunkstore's freshGrantNoCheck, a fresh grant with no table check, on a primary cut from the voters but not from its PG's members (TestAuditorCatchesPlants)", (*auditor).oneReader},
	{"NoFencedWriteApplied", "models/sessions/sessions.tla NoFencedWriteApplied (AckCommit)",
		"no storage node, read after the leader, holds an older session-table version than the leader records as acknowledged while its disks are up in the record, since a version is acknowledged only once every such node holds it",
		"for a node with no leader read before it, or that holds no session table yet (a restarted node fetches its table)",
		"meta's ackReachableOnly, an acknowledgement counting only the nodes this leader heard from, on a new leader before every node with a disk up reported to it (TestAuditorCatchesPlants)", (*auditor).ackedHeld},
	{"NoFenceWhileLeased", "models/sessions/sessions.tla NoFenceWhileLeased",
		"no session the leader, read before its daemon, reports fenced while the daemon reports its own lease running past the read's round trip and max_margin",
		"for a daemon with no leader read before it, or whose lease may have ended before the fence",
		"meta's evictAtOnce, an eviction fenced at once (TestAuditorCatchesPlants)", (*auditor).fenceWhileLeased},
	{"TablesForward", "models/epoch/epoch.tla TablesForward and Monotonic",
		"within one run of a node and of its disk, no table epoch, interval number or last activated interval goes backwards between two reads",
		"for a node read once, or whose run ID changed between reads",
		"none: a node, its device and its replica take a table only if it is newer, so no plant moves one back within a run; the plants that break the epoch model's TablesForward break what it says of activation, which facts do not show, and chunkstore's TestPlantedPeeringBugsBreakTheOracle catches them", (*auditor).tablesForward},
	{"ReportsHold", "models/voters/voters.tla ReportsHold and CommittedNeverLost",
		"within one run of a node and of the disk under a replica, no replica's term or commit index goes down between two reads",
		"for a node read once, or whose run ID changed between reads",
		"none: within a run a replica's term and commit live in etcd-raft's memory and only grow; the plants that lose them, raftshard's oldHardState and restartCommitAtBase, do so across a restart, a new run ID where the check reads unknown, and raftshard's TestRoundsThatLeaveTheCommitOfASwapBehindElectTwoLeaders and TestARestartAtItsBasesCommitElectsTwoLeaders catch them", (*auditor).reportsHold},
	{"NamedHalted", "models/compare/compare.tla NamedHalted, with Apply taken only by a running replica",
		"within one run of a node and of the disk under a replica, a halted replica's state machine applies nothing more: its applied index stays put between two reads",
		"for a node read once, or whose run ID changed between reads",
		"meta's applyPastHalt, a halt that leaves the Raft replica running and applying (TestAuditorCatchesPlants)", (*auditor).namedHalted},
}

// auditor holds the reads a check runs over: now's, each node read at its own time with the leader
// read before and after them, and earlier ones the sequence checks compare them with. Age is how
// old an answer can be when a read gets it, which orders two reads only when they are further apart.
type auditor struct {
	earlier, now []Read
	age          core.Tick
}

// oneRead is the summary's note on an audit with no earlier reads.
const oneRead = "; one read, so the sequence checks compared only the leader's two reads"

// rereadHint is the unknown sequence checks' hint, which an audit of saved answers drops.
const rereadHint = "; --watch reads them again"

// Saved marks au as an audit of saved answers: one read of each node, which nothing reads again, so
// a failure only a second read could settle is unknown.
func (au *Audit) Saved() {
	for i := range au.Checks {
		c := &au.Checks[i]
		c.Why = strings.ReplaceAll(c.Why, rereadHint, "")
		if c.Result == Failed && c.settle {
			c.Result, c.Why = Unknown, "one read of each node cannot tell this from a PG that moved between the reads: "+c.Violations[0].Text
			c.Violations, c.Nodes = []Violation{}, []NodeRun{}
		}
	}
	au.summarize()
	au.Summary = strings.Replace(au.Summary, oneRead, "; saved answers: one read of each node", 1)
}

// finding gathers one check's violations, the nodes named, and why a part of it reads unknown.
type finding struct {
	name    string
	vs      []Violation
	nodes   []NodeRun
	unknown []string
	settle  bool
}

func (c *finding) fire(text string, reads ...*Read) {
	c.vs = append(c.vs, Violation{Check: c.name, Text: text})
	for _, r := range reads {
		nr := NodeRun{r.Facts.Node.ID, r.Facts.Node.Run}
		if !slices.Contains(c.nodes, nr) {
			c.nodes = append(c.nodes, nr)
		}
	}
}

func (c *finding) skip(why string) {
	if !slices.Contains(c.unknown, why) {
		c.unknown = append(c.unknown, why)
	}
}

// NewAudit runs every check over now, the sequence checks against earlier too, answers being up
// to age old.
func NewAudit(cluster string, at time.Time, earlier, now []Read, age time.Duration) *Audit {
	a := &auditor{earlier: answered(earlier), now: answered(now), age: core.Tick(age / time.Microsecond)}
	au := &Audit{Schema: AuditV1, Cluster: cluster, At: Stamp(at), Checks: []CheckResult{}, oneRead: len(earlier) == 0}
	au.Unread = []string{}
	if l := a.latestLeader(); l != nil {
		au.Leader = &AuditLeader{Node: l.Facts.Node.ID, Addr: l.Addr, Term: l.Facts.Replicas[0].Term}
	}
	for _, r := range now {
		if r.Facts == nil {
			name := r.Addr
			if r.Node != 0 {
				name = NodeName(r.Node)
			}
			au.Unread = append(au.Unread, name+": "+r.Err)
		}
	}
	for _, k := range checks {
		c := &finding{name: k.name}
		if len(a.now) == 0 {
			c.skip("no node answered")
		} else {
			k.run(a, c)
		}
		res := CheckResult{Check: k.name, Property: k.property, Result: Passed, Violations: c.vs, Nodes: c.nodes, settle: c.settle}
		switch {
		case len(c.vs) > 0:
			res.Result = Failed
		case len(c.unknown) > 0:
			res.Result, res.Why = Unknown, strings.Join(c.unknown, "; ")
		}
		noNullSlices(&res)
		au.Checks = append(au.Checks, res)
	}
	au.summarize()
	return au
}

func noNullSlices(r *CheckResult) {
	if r.Violations == nil {
		r.Violations = []Violation{}
	}
	if r.Nodes == nil {
		r.Nodes = []NodeRun{}
	}
}

func answered(rs []Read) []Read {
	var out []Read
	for _, r := range rs {
		if r.Facts != nil {
			out = append(out, r)
		}
	}
	return out
}

// Named is the nodes the failed checks read for what they found, the second read's to take.
func (au *Audit) Named() []uint32 {
	var ns []uint32
	for _, c := range au.Checks {
		for _, n := range c.Nodes {
			if c.Result == Failed && !slices.Contains(ns, n.Node) {
				ns = append(ns, n.Node)
			}
		}
	}
	slices.Sort(ns)
	return ns
}

// Confirm keeps each failure that second, an audit of a second read of the nodes it named, shows
// again from the same runs of those nodes, and turns every other into unknown.
func (au *Audit) Confirm(second *Audit) {
	for i := range au.Checks {
		c := &au.Checks[i]
		if c.Result != Failed {
			continue
		}
		j := slices.IndexFunc(second.Checks, func(s CheckResult) bool { return s.Check == c.Check })
		switch {
		case j < 0 || second.Checks[j].Result != Failed:
			c.Result, c.Why = Unknown, "not confirmed: a second read did not show it: "+c.Violations[0].Text
		case !sameRuns(c.Nodes, second.Checks[j].Nodes):
			c.Result, c.Why = Unknown, "not confirmed: a node it named restarted before the second read: "+c.Violations[0].Text
		default:
			c.Confirmed = true
			continue
		}
		c.Violations, c.Nodes = []Violation{}, []NodeRun{}
	}
	au.summarize()
}

// sameRuns reports whether every node of was that now names too answered now under its run then.
func sameRuns(was, now []NodeRun) bool {
	for _, w := range was {
		for _, n := range now {
			if n.Node == w.Node && n.Run != w.Run {
				return false
			}
		}
	}
	return true
}

// Violations is every violation of the confirmed failures.
func (au *Audit) Violations() []Violation {
	var vs []Violation
	for _, c := range au.Checks {
		if c.Result == Failed && c.Confirmed {
			vs = append(vs, c.Violations...)
		}
	}
	return vs
}

// State is the audit's exit code: SafetyFailed with a failure, NotEnoughRead when no check could
// tell, else Healthy.
func (au *Audit) State() State {
	told := false
	for _, c := range au.Checks {
		if c.Result == Failed {
			return SafetyFailed
		}
		told = told || c.Result == Passed
	}
	if !told {
		return NotEnoughRead
	}
	return Healthy
}

func (au *Audit) summarize() {
	var n [3]int
	for _, c := range au.Checks {
		n[slices.Index([]string{Passed, Unknown, Failed}, c.Result)]++
	}
	au.Summary = fmt.Sprintf("%d passed, %d unknown, %d failed", n[0], n[1], n[2])
	if au.oneRead {
		au.Summary += oneRead
	}
}

// Text is the audit as `rock-solid audit` prints it: the summary line, then a line per check.
func (au *Audit) Text() string {
	var b strings.Builder
	lead := "no leading voter read"
	if l := au.Leader; l != nil {
		lead = fmt.Sprintf("leader %s", NodeName(l.Node))
		if l.Addr != "" {
			lead += " at " + l.Addr
		}
		lead += fmt.Sprintf(" in term %d", l.Term)
	}
	b.WriteString(fmt.Sprintf("audit of %s at %s, %s: %s\n", au.Cluster, au.At, lead, au.Summary))
	for _, c := range au.Checks {
		res := c.Result
		if res == Failed {
			res = "FAILED"
		}
		line := c.Why
		if len(c.Violations) > 0 {
			line = c.Violations[0].Text
			if more := len(c.Violations) - 1; more > 0 {
				line += fmt.Sprintf(" (and %d more)", more)
			}
		}
		b.WriteString(fmt.Sprintf("  %-8s %-21s %s\n", res, c.Check, line))
	}
	if len(au.Unread) > 0 {
		b.WriteString(fmt.Sprintf("can't read %s\n", strings.Join(au.Unread, "; ")))
	}
	if slices.ContainsFunc(au.Checks, func(c CheckResult) bool { return c.Result == Unknown }) {
		b.WriteString("unknown proves nothing either way: the reads could not rule out skew, a restart or a missing leader read\n")
	}
	b.WriteString("→ rock-solid audit --explain <check>\n")
	return b.String()
}

// ErrCheck reports a check name the auditor does not have.
var ErrCheck = errors.New("ops: no such check")

// Explain is what check holds, the property it stands for, when it reads unknown, and its result in au.
func (au *Audit) Explain(name string) (string, error) {
	i := slices.IndexFunc(checks, func(k check) bool { return strings.EqualFold(k.name, name) })
	if i < 0 {
		var names []string
		for _, k := range checks {
			names = append(names, k.name)
		}
		return "", fmt.Errorf("%w %q; the checks are %s", ErrCheck, name, strings.Join(names, ", "))
	}
	k, c := checks[i], au.Checks[i]
	var b strings.Builder
	b.WriteString(fmt.Sprintf("%s: %s\n", k.name, c.Result))
	b.WriteString(fmt.Sprintf("  holds     %s\n", k.holds))
	b.WriteString(fmt.Sprintf("  property  %s\n", k.property))
	b.WriteString(fmt.Sprintf("  unknown   %s\n", k.unknown))
	b.WriteString(fmt.Sprintf("  plant     %s\n", k.plant))
	if c.Why != "" {
		b.WriteString(fmt.Sprintf("  why       %s\n", c.Why))
	}
	for _, v := range c.Violations {
		b.WriteString(fmt.Sprintf("  ■ %s\n", v.Text))
	}
	if len(c.Nodes) > 0 {
		var ns []string
		for _, n := range c.Nodes {
			ns = append(ns, fmt.Sprintf("%s (run %d)", NodeName(n.Node), n.Run))
		}
		b.WriteString(fmt.Sprintf("  read      %s\n", strings.Join(ns, ", ")))
	}
	if c.Result == Failed && c.Confirmed {
		b.WriteString("  → collect a support bundle before changing anything: rock-solid support-bundle\n")
	}
	return b.String(), nil
}

// leads reports whether f is the leading voter's, whose committed state is the cluster's: it leads
// its group under its lease and applied everything it committed.
func leads(f *Facts) bool {
	if f.Ctl == nil || f.Leader == nil || len(f.Replicas) == 0 {
		return false
	}
	r := f.Replicas[0]
	return r.Leader == r.ID && r.Lease && r.Applied >= r.Commit
}

// before reports whether x's answer was built before y's: x got it before any y could have.
func (a *auditor) before(x, y *Read) bool { return x.Got+a.age < y.Sent }

// leaderBefore is the latest leader read of now built before r's, nil for none.
func (a *auditor) leaderBefore(r *Read) *Read {
	var l *Read
	for i := range a.now {
		x := &a.now[i]
		if leads(x.Facts) && a.before(x, r) && (l == nil || x.Got > l.Got) {
			l = x
		}
	}
	return l
}

// leaderAfter is the earliest leader read of now built after r's, nil for none.
func (a *auditor) leaderAfter(r *Read) *Read {
	var l *Read
	for i := range a.now {
		x := &a.now[i]
		if leads(x.Facts) && a.before(r, x) && (l == nil || x.Sent < l.Sent) {
			l = x
		}
	}
	return l
}

func (a *auditor) oneLeader(c *finding) {
	type claim struct {
		group, term, id uint64
		r               *Read
	}
	var claims []claim
	for i := range a.now {
		r := &a.now[i]
		for _, rep := range r.Facts.Replicas {
			if rep.Leader != rep.ID || rep.ID == 0 {
				continue
			}
			j := slices.IndexFunc(claims, func(k claim) bool { return k.group == rep.Group && k.term == rep.Term && k.id != rep.ID })
			if j >= 0 {
				k := claims[j]
				c.fire(fmt.Sprintf("group %d term %d: replica %d on %s and replica %d on %s both report leading", rep.Group, rep.Term,
					k.id, NodeName(k.r.Facts.Node.ID), rep.ID, NodeName(r.Facts.Node.ID)), k.r, r)
				continue
			}
			claims = append(claims, claim{rep.Group, rep.Term, rep.ID, r})
		}
	}
}

// latestLeader is the last leader read of now, nil for none.
func (a *auditor) latestLeader() *Read {
	var l *Read
	for i := range a.now {
		if x := &a.now[i]; leads(x.Facts) && (l == nil || x.Got > l.Got) {
			l = x
		}
	}
	return l
}

func (a *auditor) diskIsItsLog(c *finding) {
	l := a.latestLeader()
	if l == nil {
		c.skip("no leader read")
		return
	}
	rec := l.Facts.Ctl.Disks
	for i, d := range rec {
		for _, e := range rec[:i] {
			if d.Log != 0 && d.Log == e.Log {
				c.fire(fmt.Sprintf("the disk record holds log %d under disks %d and %d", d.Log, e.Disk, d.Disk), l)
			}
		}
	}
	for i := range a.now {
		r := &a.now[i]
		for _, d := range r.Facts.Disks {
			if d.State != "open" || d.Disk == 0 || d.Log == 0 {
				continue
			}
			j := slices.IndexFunc(rec, func(e RecordedDisk) bool { return e.Disk == d.Disk })
			switch {
			case j < 0:
				c.skip(fmt.Sprintf("disk %d is not in the record read", d.Disk))
			case rec[j].Log != d.Log:
				c.fire(fmt.Sprintf("%s opens disk %d on log %d, the record holds log %d", NodeName(r.Facts.Node.ID), d.Disk, d.Log, rec[j].Log), r, l)
			}
		}
	}
}

func (a *auditor) aheadOfCommit(c *finding) {
	for i := range a.now {
		r := &a.now[i]
		l := a.leaderAfter(r)
		if l == nil && leads(r.Facts) {
			l = r
		}
		if l == nil {
			c.skip(fmt.Sprintf("no leader read after %s", NodeName(r.Facts.Node.ID)))
			continue
		}
		k := l.Facts.Ctl
		ahead := func(what string, held, committed uint64) {
			if held > committed {
				c.fire(fmt.Sprintf("%s holds %s %d, the leader read after it committed %d", NodeName(r.Facts.Node.ID), what, held, committed), r, l)
			}
		}
		f := r.Facts
		ahead("table epoch", max(f.Map.Epoch, f.Table.Epoch), k.Table.Epoch)
		ahead("session-table version", f.Map.Sessions, k.Sessions.Version)
		for _, d := range f.Disks {
			ahead(fmt.Sprintf("on disk %d table epoch", d.Disk), d.Epoch, k.Table.Epoch)
			ahead(fmt.Sprintf("on disk %d session-table version", d.Disk), d.Sessions, k.Sessions.Version)
		}
	}
}

// within is t shortened by a margin of ppm parts per million.
func within(t core.Tick, ppm uint64) core.Tick {
	return core.Tick(uint64(t) / 1000 * (lease.PPM - min(ppm, lease.PPM)) / 1000)
}

// Overlap reports whether two read leases surely overlap on the collector's clock: one reported
// left time x by a read sent at xs and got at xg, the other y by one sent at ys and got at yg,
// each answer built up to age before its read was sent, and each lease's time shortened by its
// margin. Each lease runs from some instant of its read to that instant plus its time, so both
// run at once whatever the instants when each ends after the other's latest instant.
func Overlap(xs, xg, x, ys, yg, y, age core.Tick) bool {
	return ys+y > xg+age && xs+x > yg+age
}

// readMargin is the widest margin of the leases m's disk's loop holds, in parts per million, which
// bounds the margin of each lease m's read lease rests on; max_margin when f reports none.
func readMargin(f *Facts, m *Member) uint64 {
	i := slices.IndexFunc(f.Disks, func(d Disk) bool { return d.Disk == m.Disk && d.State == "open" })
	ppm, found := uint64(0), false
	for _, p := range f.Pairs {
		if i >= 0 && p.Loop == f.Disks[i].Loop && p.HeldLeft > 0 {
			ppm, found = max(ppm, p.Margin), true
		}
	}
	if !found {
		return lease.DefaultConfig.MaxMargin
	}
	return ppm
}

// oneReader fires on two leases of one interval that overlap, and on a disk that leads a PG in an
// older interval in a read made after one that found another leading it in a newer: a primary that
// takes a newer table leaves its lease before it runs out, so a lease read before the newer one says
// nothing of later. With one read of each node, an overlap across intervals fires too, for a second
// read to settle.
func (a *auditor) oneReader(c *finding) {
	now := a.readers(a.now)
	all := append(a.readers(a.earlier), now...)
	fire := func(x, y *reader, settle bool) {
		c.fire(fmt.Sprintf("PG %d.%d: disk %d on %s (interval %d) and disk %d on %s (interval %d) both hold read leases at once",
			x.m.Pool, x.m.PG, y.m.Disk, NodeName(y.r.Facts.Node.ID), y.m.Interval, x.m.Disk, NodeName(x.r.Facts.Node.ID), x.m.Interval), y.r, x.r)
		c.settle = settle && (len(c.vs) == 1 || c.settle)
	}
	for i := range now {
		x := &now[i]
		if j := slices.IndexFunc(all, func(y reader) bool {
			return x.rivals(&y) && x.m.Interval < y.m.Interval && x.r.Sent >= y.r.Got+a.age
		}); j >= 0 {
			fire(x, &all[j], false)
			continue
		}
		for j := range now[:i] {
			if y := &now[j]; x.rivals(y) && (x.m.Interval == y.m.Interval || len(a.earlier) == 0) &&
				Overlap(x.r.Sent, x.r.Got, x.left, y.r.Sent, y.r.Got, y.left, a.age) {
				fire(x, y, x.m.Interval != y.m.Interval)
			}
		}
	}
}

// reader is a PG's member that a read found holding a read lease, and the time its lease has left
// at least.
type reader struct {
	m    Member
	left core.Tick
	r    *Read
}

func (x *reader) rivals(y *reader) bool {
	return x.m.Pool == y.m.Pool && x.m.PG == y.m.PG && x.m.Disk != y.m.Disk
}

func (a *auditor) readers(rs []Read) []reader {
	var hs []reader
	for i := range rs {
		r := &rs[i]
		for _, m := range r.Facts.Members {
			if m.ReadLease > 0 {
				hs = append(hs, reader{m, within(m.ReadLease, readMargin(r.Facts, &m)), r})
			}
		}
	}
	return hs
}

func (a *auditor) ackedHeld(c *finding) {
	for i := range a.now {
		r := &a.now[i]
		f := r.Facts
		if !slices.Contains(f.Node.Roles, "storage") {
			continue
		}
		l := a.leaderBefore(r)
		if l == nil {
			c.skip(fmt.Sprintf("no leader read before %s", NodeName(f.Node.ID)))
			continue
		}
		k := l.Facts.Ctl
		if !slices.ContainsFunc(k.Disks, func(d RecordedDisk) bool { return d.Node == f.Node.ID && d.Up && !d.Gone }) {
			continue
		}
		if f.Map.Sessions == 0 {
			c.skip(fmt.Sprintf("%s holds no session table yet", NodeName(f.Node.ID)))
			continue
		}
		if f.Map.Sessions < k.Sessions.Acked {
			c.fire(fmt.Sprintf("%s holds session-table version %d, the leader read before it recorded %d acknowledged with its disks up",
				NodeName(f.Node.ID), f.Map.Sessions, k.Sessions.Acked), r, l)
		}
	}
}

func (a *auditor) fenceWhileLeased(c *finding) {
	for i := range a.now {
		r := &a.now[i]
		s := r.Facts.Session
		if s.ID == 0 || s.LeaseLeftUs == 0 {
			continue
		}
		l := a.leaderBefore(r)
		if l == nil {
			c.skip(fmt.Sprintf("no leader read before %s", NodeName(r.Facts.Node.ID)))
			continue
		}
		j := slices.IndexFunc(l.Facts.Ctl.Sessions.Sessions, func(e SessionEntry) bool { return e.ID == s.ID })
		if j < 0 || l.Facts.Ctl.Sessions.Sessions[j].Fenced == 0 {
			continue
		}
		if r.Sent+within(s.LeaseLeftUs, lease.DefaultConfig.MaxMargin) <= l.Got+a.age {
			c.skip(fmt.Sprintf("session %d's lease on %s may have ended before its fence", s.ID, NodeName(r.Facts.Node.ID)))
			continue
		}
		c.fire(fmt.Sprintf("the leader fenced session %d at version %d while %s reports its lease running %s more",
			s.ID, l.Facts.Ctl.Sessions.Sessions[j].Fenced, NodeName(r.Facts.Node.ID), us(s.LeaseLeftUs)), l, r)
	}
}

// pairs calls f on each two reads of one node and run that the sequence checks compare: x built
// before y, y of now, x of now or earlier, and names the nodes it cannot compare.
func (a *auditor) pairs(c *finding, f func(x, y *Read)) {
	all, compared := append(slices.Clip(a.earlier), a.now...), false
	defer func() {
		if !compared {
			c.skip("no node was read twice within one run" + rereadHint)
		}
	}()
	for i := range a.now {
		y := &a.now[i]
		if y.Facts.Node.Run == 0 {
			c.skip(fmt.Sprintf("%s reports no run ID", NodeName(y.Facts.Node.ID)))
			continue
		}
		for j := range all {
			x := &all[j]
			if x.Facts.Node.ID != y.Facts.Node.ID || !a.before(x, y) {
				continue
			}
			if x.Facts.Node.Run != y.Facts.Node.Run {
				c.skip(fmt.Sprintf("%s restarted between reads", NodeName(y.Facts.Node.ID)))
				continue
			}
			f(x, y)
			compared = true
		}
	}
}

// diskRun is the run of the open disk with ID disk, or on loop, in f, 0 for none.
func diskRun(f *Facts, match func(d *Disk) bool) uint64 {
	for i := range f.Disks {
		if d := &f.Disks[i]; d.State == "open" && match(d) {
			return d.Run
		}
	}
	return 0
}

func (a *auditor) tablesForward(c *finding) {
	a.pairs(c, func(x, y *Read) {
		back := func(what string, was, now uint64) {
			if now < was {
				c.fire(fmt.Sprintf("%s's %s went from %d to %d within run %d", NodeName(y.Facts.Node.ID), what, was, now, y.Facts.Node.Run), x, y)
			}
		}
		back("table epoch", x.Facts.Map.Epoch, y.Facts.Map.Epoch)
		for _, d := range y.Facts.Disks {
			if run := diskRun(x.Facts, func(e *Disk) bool { return e.Loop == d.Loop }); d.State != "open" || run == 0 || run != d.Run {
				continue
			}
			for _, e := range x.Facts.Disks {
				if e.Loop == d.Loop {
					back(fmt.Sprintf("disk %d's table epoch", d.Disk), e.Epoch, d.Epoch)
				}
			}
		}
		for _, m := range y.Facts.Members {
			disk := func(e *Disk) bool { return e.Disk == m.Disk }
			if run := diskRun(y.Facts, disk); run == 0 || run != diskRun(x.Facts, disk) {
				continue
			}
			for _, w := range x.Facts.Members {
				if w.Disk == m.Disk && w.Pool == m.Pool && w.PG == m.PG {
					back(fmt.Sprintf("PG %d.%d interval on disk %d", m.Pool, m.PG, m.Disk), uint64(w.Interval), uint64(m.Interval))
					back(fmt.Sprintf("PG %d.%d last activated interval on disk %d", m.Pool, m.PG, m.Disk), uint64(w.Activated), uint64(m.Activated))
				}
			}
		}
	})
}

func (a *auditor) reportsHold(c *finding) {
	a.replicaPairs(c, func(x, y *Read, w, n *Replica) {
		if n.Term < w.Term || n.Commit < w.Commit {
			c.fire(fmt.Sprintf("group %d replica %d on %s went from term %d commit %d to term %d commit %d within run %d",
				n.Group, n.ID, NodeName(y.Facts.Node.ID), w.Term, w.Commit, n.Term, n.Commit, y.Facts.Node.Run), x, y)
		}
	})
}

func (a *auditor) namedHalted(c *finding) {
	a.replicaPairs(c, func(x, y *Read, w, n *Replica) {
		if w.HaltIndex != 0 && n.Applied != w.Applied {
			c.fire(fmt.Sprintf("group %d replica %d on %s, halted at %d, went from applied index %d to %d within run %d",
				n.Group, n.ID, NodeName(y.Facts.Node.ID), w.HaltIndex, w.Applied, n.Applied, y.Facts.Node.Run), x, y)
		}
	})
}

// replicaPairs calls f with each replica as two reads within one run of its node and of the disk
// under it report it, the earlier first.
func (a *auditor) replicaPairs(c *finding, f func(x, y *Read, w, n *Replica)) {
	a.pairs(c, func(x, y *Read) {
		for i := range y.Facts.Replicas {
			n := &y.Facts.Replicas[i]
			loop := func(e *Disk) bool { return e.Loop == n.Loop }
			if diskRun(y.Facts, loop) != diskRun(x.Facts, loop) {
				continue
			}
			for j := range x.Facts.Replicas {
				if w := &x.Facts.Replicas[j]; w.Group == n.Group && w.ID == n.ID && w.Loop == n.Loop {
					f(x, y, w, n)
				}
			}
		}
	})
}

// LeaderRead is the index of the leading voter's read in reads, -1 for none.
func LeaderRead(reads []Read) int {
	return slices.IndexFunc(reads, func(r Read) bool { return r.Facts != nil && leads(r.Facts) })
}
