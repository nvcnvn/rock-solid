// Command tracedata turns a simulator trace into the data module the epoch model's trace spec reads: the run's constants and one line per protocol step. It decides no protocol step, and holds the mapping's judgement in two places: classify names the spec's changes for a table, and landOpen and crash name the versions a node may have made durable unrecorded.
//
//	tracedata [-module trace_data] run.trace > trace_data.tla
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/trace"
)

// verBase is the spec's version packing, TVer in models/epoch/trace_epoch.tla.
const verBase = 1 << 20

type member struct {
	disk, mark uint64
	leaving    bool
}

type past struct {
	interval, minLive uint64
	members           []member
}

type entry struct {
	interval, activated, minLive uint64
	members                      []member
	left                         []uint64
	past                         []past
}

type refusal struct {
	line string
	node int
}

type write struct {
	chunk, block, inc int
	whole             bool
	identity, request uint64
}

// reply is a member's answer to peering. late holds the lines of its disk's own late copies to version 0 that landed after
// it, before its decision: they punch the chunk the reply named whole, so they go after the decision's peer line.
type reply struct {
	decided uint64
	lost    bool
	chunks  map[uint64][4]uint64
	late    []string
	// from and until are the turns of its disk's node (turnAt) the reply was taken between, 0 for none.
	from, until int
}

type gen struct {
	pgs     []uint64
	chunks  []uint64
	chunkPG []int
	blocks  []int
	entries map[uint64]*entry
	initial map[uint64]entry
	// nodes counts the replicas' nodes: the client, which records the tables, is numbered after them,
	// though a run may add a node of its own later, such as the real control plane's.
	nodes  int
	writes []write
	// wid is each write's spec number by its identity, the session and incarnation as OutSend packs them, and its request ID; byID by its request ID alone, 0 for one two identities share.
	wid  map[[2]uint64]int
	byID map[uint64]int
	// verWrite is the write each ordered [chunk, version] took.
	verWrite map[[2]uint64]int
	// answer is each write's newest answer line's token, which its client hearing an answer marks heard; a token not marked is a lost answer.
	answer  map[int]string
	heardOK map[string]bool
	// unanswered counts each write's sends since its last order, reanswer or stale line: the spec's sends of a write the
	// primary holds are one, so a later answer with none since repeats the last.
	unanswered map[int]int
	// mergedAt is the line of each write's newest send while the primary held an attempt, which the spec's pin, a set,
	// merges with it, and takenAt the line of its newest order, reanswer or stale.
	mergedAt, takenAt map[int]int
	// turnAt is the line of each turn of a node by its number: an adoption, a crash's first line, its restart or a
	// format. lastTurn is the newest turn of each spec disk's node.
	turnAt   map[int]int
	lastTurn map[uint64]int
	// down holds, for each spec disk whose node crashed and has adopted no table since, its newest turn before that crash
	// and the crash's: a reply of the disk that comes meanwhile was on its way at the crash, as only a node with a table answers.
	down map[uint64][2]int
	// watermark is each [spec disk, pg, identity]'s newest oldest outstanding request ID a trim named.
	watermark map[[3]uint64]uint64
	plan      []string
	tables    int
	epochs    map[uint64]int
	lines     []string
	replies   map[[3]uint64]map[uint64]*reply
	// mapped is the newest version a disk's index mapped of a chunk as it answered an interval's peering, by disk, chunk
	// and interval, where it held later ones.
	mapped map[[3]uint64]uint64
	// full holds the spec disks whose store turned Full.
	full map[uint64]bool
	// copyFull is those whose store logs still, full for refusing recovery copies, each with the first epoch
	// that marks it down since, 0 until one does. The spec's full disk logs nothing (Deliver), so its fill waits
	// for its node to adopt that epoch: until then it logs writes of the interval it is up in.
	copyFull map[uint64]uint64
	// decisions holds each [node, pg, interval] an OutDecide named.
	decisions map[[3]uint64]bool
	// listedBy holds each [pg, interval, disk, chunk] a decision listed.
	listedBy map[[4]uint64]bool
	// disks maps a disk ID to the spec's: one formatted again takes the next past the nodes.
	diskIDs map[uint64]uint64
	fmts    int
	// primary is each PG's newest activated node; ownOpen a node's versions it ordered and has not logged, memberOpen those a member has not.
	// A version a primary drops right after OutOrder stays in ownOpen and becomes a mayfail at a later crash. That path needs a lead
	// that is asking or has left the interval, which Order's guards refuse first, so it loosens no passing trace.
	primary    map[uint64]int
	ownOpen    map[int][][2]uint64
	memberOpen map[int][][2]uint64
	// landAt is the line of the first maydeliver of each [node, chunk, version] a member has open.
	landAt map[[3]uint64]int
	// lists holds each [disk, pg, interval] a Persisted record named.
	lists map[[3]uint64]bool
	// operatorAsk holds each PG the harness, no primary, asked a new interval of: its next table is an Edit that changes nothing.
	operatorAsk map[uint64]bool
	// restarted holds each [node, pg] whose node restarted and has not activated the PG since.
	restarted map[[2]uint64]bool
	// activated is each PG's newest activated interval, tableIv the interval of each PG at each epoch.
	activated map[uint64]uint64
	tableIv   map[uint64]map[uint64]uint64
	// left is the line where a [node, pg] stopped being in the PG's activated interval, formatAt the line where a spec disk's node formatted it, and nodeDisk a node's spec disk once formatted.
	left     map[[2]uint64]int
	formatAt map[uint64]int
	// outOfPool is the spec disks formatted or declared lost.
	outOfPool map[uint64]bool
	// refused holds each member's refusal the primary has not heard, by chunk: its line, and the node that refused.
	refused map[uint64][]refusal
	// past holds the lines of members' refusals of a version of an interval they left, by chunk and version, until the primary fails that version; one it never fails changed nothing there.
	past map[[2]uint64][]string
	// orderAt is the line of each recovery a primary ordered, by chunk and interval, and served each [spec disk, chunk, interval] a member read for a recovery.
	orderAt  map[[2]uint64]int
	served   map[[3]uint64]bool
	nodeDisk map[int]uint64
	// recovering holds each node's recovery writes its store took and has not reported: chunk, spec source, interval, version.
	recovering map[int][][4]uint64
}

func ver(v uint64) string { return strconv.FormatUint((v>>32)*verBase+v&(1<<32-1), 10) }

func (g *gen) pg(f uint64) int {
	i := slices.Index(g.pgs, f)
	if i < 0 {
		fatal("unknown PG %d", f)
	}
	return i + 1
}

func (g *gen) chunk(hash uint64) int {
	i := slices.Index(g.chunks, hash)
	if i < 0 {
		fatal("chunk %d was never written", hash)
	}
	return i + 1
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "tracedata: "+format+"\n", args...)
	os.Exit(1)
}

// chunkField is the PG of a chunk, by its trace field.
func (g *gen) chunkField(hash uint64) uint64 { return g.pgs[g.chunkPG[g.chunk(hash)-1]-1] }

func (g *gen) disk(id uint64) uint64 {
	if d, ok := g.diskIDs[id]; ok {
		return d
	}
	return id
}

// source is the spec's disk for a Recovered record's source, 0 for none.
func (g *gen) source(id uint64) uint64 {
	if id == 0 {
		return 0
	}
	return g.disk(id)
}

func dropVersion(l [][2]uint64, c, v uint64) [][2]uint64 {
	return slices.DeleteFunc(l, func(x [2]uint64) bool { return x[0] == c && x[1] == v })
}

// landOpen lets the versions node n's store took and has not reported durable land now: the spec logs a version as a member takes it, and a table or a crash may come before the record.
func (g *gen) landOpen(n int) {
	for _, x := range g.memberOpen[n] {
		if k := [3]uint64{uint64(n), x[0], x[1]}; g.landAt[k] == 0 {
			g.landAt[k] = len(g.lines) + 1
		}
		g.line(`k |-> "maydeliver", n |-> %d, c |-> %d, v |-> %s`, n, g.chunk(x[0]), ver(x[1]))
	}
}

// crash writes a process crash: a write in flight may have reached the disk, so the lines before the restart let the versions a member had not reported durable land, and those the node's own log had not lose their record. The restart line names the versions its replay left in doubt and the PGs it answers lost (replayed).
func (g *gen) crash(n int, rest []trace.Record) {
	d := g.specDisk(n)
	before := g.lastTurn[d]
	g.turn(n)
	if _, ok := g.down[d]; !ok {
		g.down[d] = [2]int{before, g.lastTurn[d]}
	}
	for _, got := range g.replies {
		for d, x := range got {
			if x.until == 0 && g.disk(d) == g.specDisk(n) {
				x.until = g.lastTurn[g.specDisk(n)]
			}
		}
	}
	g.landOpen(n)
	for _, x := range g.recovering[n] {
		f := g.chunkField(x[0])
		if x[2] == g.activated[f] {
			g.lineAt(g.recoveredAt(f, x[0], x[2], n, x[1], x[3]), `k |-> "mayrecover", n |-> %d, l |-> %d, c |-> %d, v |-> %s, s |-> %d, iv |-> %d`, n, g.primary[f], g.chunk(x[0]), ver(x[3]), x[1], x[2])
		} else if g.decisions[[3]uint64{uint64(n), f, x[2]}] {
			// The primary's own copy of an interval it left is still gated, and replay maps it.
			g.line(`k |-> "mayreplay", n |-> %d, l |-> %d, c |-> %d, v |-> %s, s |-> %d, iv |-> %d`, n, n, g.chunk(x[0]), ver(x[3]), x[1], x[2])
		}
	}
	g.recovering[n] = nil
	own := g.ownOpen[n]
	for j := len(own) - 1; j >= 0; j-- {
		g.line(`k |-> "mayfail", n |-> %d, c |-> %d, v |-> %s`, n, g.chunk(own[j][0]), ver(own[j][1]))
	}
	g.memberOpen[n], g.ownOpen[n] = nil, nil
	delete(g.copyFull, g.specDisk(n))
	for k := range g.landAt {
		if k[0] == uint64(n) {
			delete(g.landAt, k)
		}
	}
	g.turn(n)
	dbt, lost := g.replayed(n, rest)
	g.line(`k |-> "restart", n |-> %d, dbt |-> <<%s>>, lost |-> <<%s>>`, n, strings.Join(dbt, ", "), strings.Join(lost, ", "))
}

// replayed is, for each chunk, the version node n's replay leaves in doubt, and for each PG whether its disk answers
// lost, 1 or 0, as the first reply of its disk for the PG in rest once it adopted a table reports it (down), or -1 when none comes before the node
// crashes again or formats its disk, or the disk persists a decision of the PG, which ends both.
func (g *gen) replayed(n int, rest []trace.Record) (dbt, lost []string) {
	d := g.specDisk(n)
	dbt, lost = slices.Repeat([]string{"-1"}, len(g.chunks)), slices.Repeat([]string{"-1"}, len(g.pgs))
	ended, adopted := map[uint64]bool{}, false
	for j := 0; j < len(rest); j++ {
		r := &rest[j]
		switch {
		case int(r.Node)+1 == n && (r.Name == trace.EvCrash || r.Name == trace.OutFormat):
			return dbt, lost
		case int(r.Node)+1 == n && r.Name == trace.OutAdopt:
			adopted = true
		case r.Name == trace.OutPersisted && g.disk(r.Fields[2]) == d:
			ended[r.Fields[0]] = true
		case r.Name == trace.OutReply && adopted && g.disk(r.Fields[2]) == d && !ended[r.Fields[0]]:
			ended[r.Fields[0]] = true
			lost[g.pg(r.Fields[0])-1] = strconv.FormatUint(r.Fields[4], 10)
			doubt := map[uint64]uint64{}
			for k := j + 1; k < len(rest) && rest[k].Node == r.Node && (rest[k].Name == trace.OutReplyChunk || rest[k].Name == trace.OutReplyDoubt); k++ {
				if rest[k].Name == trace.OutReplyDoubt {
					doubt[rest[k].Fields[1]] = rest[k].Fields[2]
				}
			}
			for c, h := range g.chunks {
				if dbt[c] == "-1" && g.chunkPG[c] == g.pg(r.Fields[0]) {
					dbt[c] = ver(doubt[h])
				}
			}
		}
	}
	return dbt, lost
}

// leave marks that node n leaves PG f's activated interval at the next line.
func (g *gen) leave(n int, f uint64) {
	k := [2]uint64{uint64(n), f}
	if _, ok := g.left[k]; !ok {
		g.left[k] = len(g.lines)
	}
}

func marks(m uint64) string { return [...]string{"up", "down", "maint"}[m] }

// classify appends the spec's table changes for one committed table: its folds, of activated and of recovered reports, then its membership changes.
// A fold is a line of its own since the spec's folds are tables that start no interval, which a membership change always does. An
// activated report the table of a new interval takes is folded after it, as that interval keeps every disk the table before named.
// A reorder of a PG with at most one mark changed is one Edit, as the placement's Next makes it. Any other table of several of a
// PG's changes is one Refill, which keeps members, marks and leaving members as they were: the harness's final ask on a PG with a
// leaving member maps there since Edit needs x.lv = 0, a table of several marks since Edit allows one, and a leaving disk's return
// that marks it up and takes a missing member's place in one interval, where the spec's mark and Stay start two.
func (g *gen) classify(epoch uint64, changed []uint64, next map[uint64]*entry) {
	fold := func(f uint64) {
		if e := next[f]; e.activated > g.entries[f].activated && e.activated > 1 {
			g.tables++
			g.line(`k |-> "fold", p |-> %d, iv |-> %d`, g.pg(f), e.activated)
		}
	}
	for _, f := range changed {
		old, e := g.entries[f], next[f]
		if e.interval == old.interval {
			fold(f)
		}
		if !slices.Equal(e.left, leftOf(old, e)) {
			g.tables++
			g.line(`k |-> "foldrec", p |-> %d`, g.pg(f))
		}
	}
	marked := map[[2]uint64]bool{}
	var rest []uint64
	for _, f := range changed {
		old, e := g.entries[f], next[f]
		if e.interval == old.interval {
			continue
		}
		d, to, ok := oneMark(old, e)
		if ok {
			marked[[2]uint64{d, to}] = true
			continue
		}
		rest = append(rest, f)
	}
	for _, f := range rest {
		old, e := g.entries[f], next[f]
		p := g.pg(f)
		a, b := disks(old.members), disks(e.members)
		asked := g.operatorAsk[f]
		delete(g.operatorAsk, f)
		la, lb := leavingOf(old), leavingOf(e)
		added, removed, newly, ended := minus(b, a), minus(a, b), minus(lb, la), minus(la, lb)
		kept := keptMarks(old, e)
		switch {
		case kept && len(added) == 0 && len(ended) == 1 && len(newly) == 1 && slices.Equal(b, append(minus(a, newly), newly...)):
			g.planned(fmt.Sprintf(`[k |-> "stay", p |-> %d, l |-> %d, out |-> %d]`, p, g.disk(ended[0]), g.disk(newly[0])))
		case kept && len(added) == 0 && len(ended) == 1 && len(newly) == 0 && len(removed) == 1 && slices.Contains(b, ended[0]) && slices.Equal(b, minus(a, removed)):
			g.planned(fmt.Sprintf(`[k |-> "stay", p |-> %d, l |-> %d, out |-> %d]`, p, g.disk(ended[0]), g.disk(removed[0])))
		case slices.Equal(a, b) && sameMembers(old, e) && e.minLive == old.minLive && !asked:
			g.tables++
			g.line(`k |-> "renew", p |-> %d`, p)
		case kept && len(added) == 1 && len(removed) == 0 && len(ended) == 0 && len(newly) == 1 &&
			(slices.Equal(b, append(slices.Clone(a), added...)) || slices.Equal(b, append(append(minus(a, newly), added...), newly...))):
			g.planned(fmt.Sprintf(`[k |-> "add", p |-> %d, old |-> %d, new |-> %d]`, p, g.disk(newly[0]), g.disk(added[0])))
		case kept && len(added) == 0 && len(newly) == 0 && len(removed) > 0 && slices.Equal(removed, ended) && slices.Equal(b, minus(a, removed)):
			if slices.ContainsFunc(removed, func(d uint64) bool { return !g.outOfPool[g.disk(d)] }) {
				g.planned(fmt.Sprintf(`[k |-> "remove", p |-> %d]`, p))
			} else {
				g.planned(fmt.Sprintf(`[k |-> "drop", p |-> %d]`, p))
			}
		// A one-slot change is a replace only of a member whose disk left the pool, with every other
		// mark kept; one of a disk still in it, up or down, falls to refill, whose rule refuses a member
		// gone while its disk is, and so does one that also marks another member.
		case kept && slices.Equal(la, lb) && len(a) == len(b) && differs(a, b) == 1 && g.outOfPool[g.disk(a[slices.IndexFunc(a, func(d uint64) bool { return !slices.Contains(b, d) })])]:
			j := slices.IndexFunc(a, func(d uint64) bool { return !slices.Contains(b, d) })
			g.planned(fmt.Sprintf(`[k |-> "replace", p |-> %d, old |-> %d, new |-> %d]`, p, g.disk(a[j]), g.disk(b[j])))
		case len(a) >= 2 && len(a) == len(b) && a[0] == b[1] && a[1] == b[0] && slices.Equal(a[2:], b[2:]) && kept:
			g.planned(fmt.Sprintf(`[k |-> "rotate", p |-> %d]`, p))
		case len(la) == 0 && len(lb) == 0 && len(a) == len(b) && differs(sortedCopy(a), sortedCopy(b)) == 0 && marksChanged(old, e) <= 1:
			mem, ms := g.memberList(e.members)
			g.planned(fmt.Sprintf(`[k |-> "edit", p |-> %d, mem |-> %s, marks |-> %s]`, p, mem, ms))
		default:
			mem, ms := g.memberList(e.members)
			g.planned(fmt.Sprintf(`[k |-> "refill", p |-> %d, mem |-> %s, marks |-> %s, lv |-> %s]`, p, mem, ms, g.diskSet(lb)))
		}
	}
	for _, k := range sortedPairs(marked) {
		// The detector marks a full disk down as stalled the moment its heartbeat says full: FailFull, no planned mark.
		if k[1] == 1 && g.full[g.disk(k[0])] {
			g.tables++
			g.line(`k |-> "failfull", d |-> %d`, g.disk(k[0]))
			continue
		}
		g.planned(fmt.Sprintf(`[k |-> "mark", d |-> %d, to |-> "%s"]`, g.disk(k[0]), marks(k[1])))
	}
	for _, f := range changed {
		if next[f].interval != g.entries[f].interval {
			fold(f)
		}
		g.entries[f] = next[f]
		for _, m := range next[f].members {
			if at, ok := g.copyFull[g.disk(m.disk)]; ok && at == 0 && m.mark == 1 {
				g.copyFull[g.disk(m.disk)] = epoch
			}
		}
	}
	g.tableIv[epoch] = map[uint64]uint64{}
	for f, e := range g.entries {
		g.tableIv[epoch][f] = e.interval
	}
	g.epochs[epoch] = g.tables
	g.tableLine(changed)
}

func (g *gen) memberList(ms []member) (mem, ms2 string) {
	var d, k []string
	for _, m := range ms {
		d = append(d, strconv.FormatUint(g.disk(m.disk), 10))
		k = append(k, `"`+marks(m.mark)+`"`)
	}
	return "<<" + strings.Join(d, ", ") + ">>", "<<" + strings.Join(k, ", ") + ">>"
}

func leavingOf(e *entry) []uint64 {
	var ds []uint64
	for _, m := range e.members {
		if m.leaving {
			ds = append(ds, m.disk)
		}
	}
	return ds
}

// diskSet writes disks as a spec set.
func (g *gen) diskSet(ds []uint64) string {
	var d []string
	for _, x := range ds {
		d = append(d, strconv.FormatUint(g.disk(x), 10))
	}
	return "{" + strings.Join(d, ", ") + "}"
}

// minus is a's disks that are not in b.
func minus(a, b []uint64) []uint64 {
	return slices.DeleteFunc(slices.Clone(a), func(d uint64) bool { return slices.Contains(b, d) })
}

func sortedCopy(a []uint64) []uint64 {
	a = slices.Clone(a)
	slices.Sort(a)
	return a
}

func differs(a, b []uint64) int {
	n := 0
	for i := range a {
		if a[i] != b[i] {
			n++
		}
	}
	return n
}

func sortedPairs(m map[[2]uint64]bool) [][2]uint64 {
	var out [][2]uint64
	for k := range m {
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b [2]uint64) int {
		if a[0] != b[0] {
			return int(a[0]) - int(b[0])
		}
		return int(a[1]) - int(b[1])
	})
	return out
}

func sameMembers(a, b *entry) bool { return slices.Equal(a.members, b.members) }

// keptMarks reports whether every disk in both a and b has one mark, and b's others are up.
func keptMarks(a, b *entry) bool {
	for _, m := range b.members {
		j := slices.IndexFunc(a.members, func(o member) bool { return o.disk == m.disk })
		if j >= 0 && a.members[j].mark != m.mark || j < 0 && m.mark != 0 {
			return false
		}
	}
	return true
}

// marksChanged counts the disks of a whose mark differs in b.
func marksChanged(a, b *entry) int {
	n := 0
	for _, m := range a.members {
		if j := slices.IndexFunc(b.members, func(o member) bool { return o.disk == m.disk }); j >= 0 && b.members[j].mark != m.mark {
			n++
		}
	}
	return n
}

// oneMark reports the one disk whose mark alone changes between a and b, no leaving flag changing.
func oneMark(a, b *entry) (disk, to uint64, ok bool) {
	if !slices.Equal(disks(a.members), disks(b.members)) {
		return 0, 0, false
	}
	n := 0
	for i := range a.members {
		if a.members[i].leaving != b.members[i].leaving {
			return 0, 0, false
		}
		if a.members[i].mark != b.members[i].mark {
			disk, to = a.members[i].disk, b.members[i].mark
			n++
		}
	}
	return disk, to, n == 1
}

// load reads the records from the first table on: that table is the spec's Init, which starts interval 1 activated, so the bootstrap peering of interval 1 has no line.
func (g *gen) load(path string) []trace.Record {
	f, err := os.Open(path)
	if err != nil {
		fatal("%v", err)
	}
	defer f.Close()
	var recs []trace.Record
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	started := false
	for sc.Scan() {
		r, err := trace.Parse(sc.Bytes())
		if err != nil {
			fatal("%v", err)
		}
		if !started && r.Name == trace.OutTable {
			started, g.nodes = true, int(r.Node)
		}
		if started {
			recs = append(recs, r)
		}
	}
	if err := sc.Err(); err != nil {
		fatal("%v", err)
	}
	return recs
}

func (g *gen) tableAt(recs []trace.Record, i int) (epoch uint64, changed []uint64, next map[uint64]*entry, end int) {
	epoch = recs[i].Fields[0]
	next = map[uint64]*entry{}
	var cur *entry
	var members *[]member
	for i++; i < len(recs); i++ {
		r := &recs[i]
		switch r.Name {
		case trace.OutEntry:
			cur = &entry{interval: r.Fields[1], activated: r.Fields[2], minLive: r.Fields[3]}
			next[r.Fields[0]] = cur
			changed = append(changed, r.Fields[0])
			members = &cur.members
		case trace.OutLeft:
			cur.left = append(cur.left, r.Fields[1])
		case trace.OutPast:
			cur.past = append(cur.past, past{interval: r.Fields[1], minLive: r.Fields[2]})
			members = &cur.past[len(cur.past)-1].members
		case trace.OutMember:
			*members = append(*members, member{r.Fields[1], r.Fields[2], r.Fields[3] != 0})
		default:
			return epoch, changed, next, i
		}
	}
	return epoch, changed, next, i
}

func (g *gen) scan(recs []trace.Record) {
	for i := range recs {
		r := &recs[i]
		if r.Name != trace.OutSend {
			continue
		}
		c := r.Fields[1]
		j := slices.Index(g.chunks, c)
		if j < 0 {
			g.chunks = append(g.chunks, c)
			g.chunkPG = append(g.chunkPG, g.pg(r.Fields[2]))
			g.blocks = append(g.blocks, 1)
			j = len(g.chunks) - 1
		}
		key := [2]uint64{r.Fields[4], r.Fields[0]}
		if g.wid[key] != 0 {
			continue
		}
		off, n := r.Fields[3]>>32, r.Fields[3]&(1<<32-1)
		blk := int(off/4096) + 1
		g.blocks[j] = max(g.blocks[j], blk)
		g.writes = append(g.writes, write{chunk: j + 1, block: blk, inc: int(r.Fields[4] & (1<<32 - 1)), whole: off%4096 == 0 && n%4096 == 0, identity: r.Fields[4], request: r.Fields[0]})
		g.wid[key] = len(g.writes)
		if _, ok := g.byID[r.Fields[0]]; ok {
			g.byID[r.Fields[0]] = 0
		} else {
			g.byID[r.Fields[0]] = len(g.writes)
		}
	}
}

// heard writes the refusals held for the primary's fail that match: the spec's refusal ends the version at the primary in one step, so its line waits for the primary to hear it, or for the member to move on or the primary to leave, past which MemberFail or GoneRefuses has no step.
func (g *gen) heard(match func(chunk uint64, x refusal) bool) {
	var cs []uint64
	for c := range g.refused {
		cs = append(cs, c)
	}
	slices.Sort(cs)
	for _, c := range cs {
		g.refused[c] = slices.DeleteFunc(g.refused[c], func(x refusal) bool {
			if !match(c, x) {
				return false
			}
			g.line("%s", x.line)
			return true
		})
	}
}

// heardPast writes the refusals of version v of chunk c by members that left its interval, as the primary fails v.
func (g *gen) heardPast(c, v uint64) {
	for _, l := range g.past[[2]uint64{c, v}] {
		g.line("%s", l)
	}
	delete(g.past, [2]uint64{c, v})
}

func (g *gen) run(recs []trace.Record) {
	epoch, changed, first, i := g.tableAt(recs, 0)
	g.pgs = slices.Clone(changed)
	for f, e := range first {
		g.entries[f], g.initial[f] = e, *e
	}
	g.tables = 1
	g.epochs[epoch] = 1
	g.scan(recs)
	for i < len(recs) {
		r := &recs[i]
		n := int(r.Node) + 1
		i++
		switch r.Name {
		case trace.OutTable:
			epoch, changed, next, end := g.tableAt(recs, i-1)
			g.classify(epoch, changed, next)
			i = end
		case trace.OutAdopt:
			for _, f := range g.pgs {
				if iv := g.tableIv[r.Fields[0]][f]; iv > g.activated[f] && g.activated[f] != 0 {
					g.leave(n, f)
				}
			}
			g.heard(func(_ uint64, x refusal) bool { return x.node == n })
			g.landOpen(n)
			if d := g.specDisk(n); g.copyFull[d] != 0 && g.copyFull[d] <= r.Fields[0] {
				delete(g.copyFull, d)
				if !g.full[d] {
					g.full[d] = true
					g.line(`k |-> "fill", d |-> %d`, d)
				}
			}
			e, ok := g.epochs[r.Fields[0]]
			if !ok {
				fatal("node %d adopts epoch %d, which no table named", n, r.Fields[0])
			}
			g.turn(n)
			delete(g.down, g.specDisk(n))
			g.line(`k |-> "adopt", n |-> %d, e |-> %d`, n, e)
		case trace.OutSend:
			w := g.wid[[2]uint64{r.Fields[4], r.Fields[0]}]
			if g.unanswered[w] > 0 {
				g.mergedAt[w] = len(g.lines)
			}
			g.unanswered[w]++
			g.line(`k |-> "send", w |-> %d`, w)
		case trace.OutOrder:
			w := g.wid[[2]uint64{r.Fields[3], r.Fields[0]}]
			g.verWrite[[2]uint64{r.Fields[1], r.Fields[2]}] = w
			g.takeMerged(w)
			g.unanswered[w] = 0
			g.takenAt[w] = len(g.lines)
			g.line(`k |-> "order", n |-> %d, w |-> %d, c |-> %d, v |-> %s`, n, w, g.chunk(r.Fields[1]), ver(r.Fields[2]))
			cv := [2]uint64{r.Fields[1], r.Fields[2]}
			g.ownOpen[n] = append(g.ownOpen[n], cv)
		case trace.OutAccepted:
			g.memberOpen[n] = append(g.memberOpen[n], [2]uint64{r.Fields[0], r.Fields[1]})
		case trace.OutMemberFail:
			g.recovering[n] = slices.DeleteFunc(g.recovering[n], func(x [4]uint64) bool { return x[0] == r.Fields[0] })
			kind := "mfail"
			if r.Fields[2] != 0 {
				kind = "gone"
			} else if r.Fields[4] != 0 {
				kind = "unready"
			} else if g.full[g.specDisk(n)] {
				// The spec's full is for good, so a full disk's refusal is FullRefuses, no fault.
				kind = "full"
			}
			if r.Fields[3] != 0 {
				kind += "recover"
			}
			// A duplicated send refused twice is one message of the spec's, which one refusal takes.
			if x := (refusal{fmt.Sprintf(`k |-> "%s", n |-> %d, c |-> %d, v |-> %s`, kind, n, g.chunk(r.Fields[0]), ver(r.Fields[1])), n}); !slices.Contains(g.refused[r.Fields[0]], x) {
				g.refused[r.Fields[0]] = append(g.refused[r.Fields[0]], x)
			}
		case trace.OutPastRefused:
			k := [2]uint64{r.Fields[0], r.Fields[1]}
			g.past[k] = append(g.past[k], fmt.Sprintf(`k |-> "pastrefused", n |-> %d, c |-> %d, v |-> %s`, n, g.chunk(r.Fields[0]), ver(r.Fields[1])))
		case trace.OutFail:
			g.heard(func(c uint64, _ refusal) bool { return c == r.Fields[0] })
			// A primary that activated a later interval than the version's fails a recovery write logged under it, not its client.
			if f := g.chunkField(r.Fields[0]); g.primary[f] != n || g.activated[f] <= r.Fields[1]>>32 {
				g.heardPast(r.Fields[0], r.Fields[1])
			}
		case trace.OutLogged:
			kind := "logged"
			if slices.Contains(g.ownOpen[n], [2]uint64{r.Fields[0], r.Fields[1]}) {
				kind = "ownlogged"
			}
			g.ownOpen[n] = dropVersion(g.ownOpen[n], r.Fields[0], r.Fields[1])
			g.memberOpen[n] = dropVersion(g.memberOpen[n], r.Fields[0], r.Fields[1])
			// A version the member logs after a table that came while it was open landed before that table: its first maydeliver delivers it.
			if k := [3]uint64{uint64(n), r.Fields[0], r.Fields[1]}; g.landAt[k] != 0 {
				g.lines[g.landAt[k]-1] = strings.Replace(g.lines[g.landAt[k]-1], `"maydeliver"`, `"logged"`, 1)
				delete(g.landAt, k)
			}
			g.line(`k |-> "%s", n |-> %d, c |-> %d, v |-> %s`, kind, n, g.chunk(r.Fields[0]), ver(r.Fields[1]))
		case trace.OutRecoverOrder:
			s, at := g.source(r.Fields[1]), len(g.lines)
			// A source formatted since that answered the read before its format: the spec's Recover takes the read with the write.
			if p, ok := g.formatAt[s]; ok && g.served[[3]uint64{s, r.Fields[0], r.Fields[2]}] {
				at = p
			}
			g.lineAt(at, `k |-> "recoverorder", n |-> %d, c |-> %d, s |-> %d, iv |-> %d`, n, g.chunk(r.Fields[0]), s, r.Fields[2])
			g.orderAt[[2]uint64{r.Fields[0], r.Fields[2]}] = at
		case trace.OutRecovering:
			g.recovering[n] = append(g.recovering[n], [4]uint64{r.Fields[0], g.source(r.Fields[1]), r.Fields[2], r.Fields[3]})
		case trace.OutRecovered:
			g.recovering[n] = slices.DeleteFunc(g.recovering[n], func(x [4]uint64) bool { return x[0] == r.Fields[0] && x[2] == r.Fields[3] })
			f, s := g.chunkField(r.Fields[0]), g.source(r.Fields[2])
			at, kind := len(g.lines), "recovered"
			if g.decisions[[3]uint64{uint64(n), f, r.Fields[3]}] && g.repliedLater(n, f, r.Fields[0], r.Fields[3], recs[i:]) {
				kind = "recoveredlate"
			} else if r.Fields[3] == g.activated[f] {
				at = g.recoveredAt(f, r.Fields[0], r.Fields[3], n, s, r.Fields[1])
			}
			l := fmt.Sprintf(`k |-> "%s", n |-> %d, l |-> %d, c |-> %d, v |-> %s, s |-> %d, iv |-> %d`, kind, n, g.primary[f], g.chunk(r.Fields[0]), ver(r.Fields[1]), s, r.Fields[3])
			g.lineAt(at, "%s", l)
			for k, got := range g.replies {
				for d, x := range got {
					if kind == "recoveredlate" && r.Fields[1] == 0 && k[1] == f && !g.decisions[k] && g.disk(d) == g.specDisk(n) {
						x.late = append(x.late, "["+l+"]")
					}
				}
			}
		case trace.OutReported:
			// No traced run splits a PG, so the line leaves out the report's split count.
			g.line(`k |-> "reported", n |-> %d, p |-> %d, iv |-> %d`, n, g.pg(r.Fields[0]), r.Fields[1])
		case trace.OutAsk:
			if n > g.nodes {
				g.operatorAsk[r.Fields[0]] = true
				break
			}
			kind := "ask"
			if g.restarted[[2]uint64{uint64(n), r.Fields[0]}] {
				kind = "restartask"
			}
			g.line(`k |-> "%s", n |-> %d, p |-> %d, iv |-> %d`, kind, n, g.pg(r.Fields[0]), r.Fields[1])
		case trace.OutRecoverRead:
			g.served[[3]uint64{g.specDisk(n), r.Fields[0], r.Fields[1]}] = true
		case trace.OutFormat:
			old, ok := g.nodeDisk[n]
			if !ok {
				old = uint64(n)
			}
			g.formatAt[old] = len(g.lines)
			g.outOfPool[old] = true
			g.fmts++
			g.diskIDs[r.Fields[0]] = uint64(g.nodes + g.fmts)
			g.nodeDisk[n] = g.diskIDs[r.Fields[0]]
			g.turn(n)
			g.line(`k |-> "format", n |-> %d`, n)
		case trace.OutLost:
			g.outOfPool[g.disk(r.Fields[0])] = true
			g.line(`k |-> "lost", d |-> %d`, g.disk(r.Fields[0]))
		case trace.OutCommitted:
			g.line(`k |-> "committed", c |-> %d, v |-> %s, heard |-> %s`, g.chunk(r.Fields[0]), ver(r.Fields[1]), g.answered(g.verWrite[[2]uint64{r.Fields[0], r.Fields[1]}]))
		case trace.OutReanswer:
			w := g.verWrite[[2]uint64{r.Fields[0], r.Fields[1]}]
			if g.unanswered[w] == 0 && g.answer[w] != "" {
				g.line(`k |-> "reanswered", c |-> %d, v |-> %s`, g.chunk(r.Fields[0]), ver(r.Fields[1]))
				break
			}
			g.takeMerged(w)
			g.unanswered[w] = 0
			g.takenAt[w] = len(g.lines)
			g.line(`k |-> "reanswer", n |-> %d, w |-> %d, c |-> %d, v |-> %s, heard |-> %s`, n, w, g.chunk(r.Fields[0]), ver(r.Fields[1]), g.answered(w))
		case trace.OutHeard:
			if w := g.byID[r.Fields[0]]; w == 0 || g.answer[w] == "" {
				fatal("request %d heard with no answer line", r.Fields[0])
			} else {
				g.heardOK[g.answer[w]] = true
				g.sentBefore(w)
			}
		case trace.OutStale:
			w := g.wid[[2]uint64{r.Fields[2], r.Fields[0]}]
			kind := "stale"
			if g.unanswered[w] == 0 {
				kind = "staled"
			}
			g.unanswered[w] = 0
			g.takenAt[w] = len(g.lines)
			g.line(`k |-> "%s", n |-> %d, w |-> %d`, kind, n, w)
		case trace.OutTrim:
			d, f := g.specDisk(n), g.chunkField(r.Fields[0])
			key := [3]uint64{d, f, r.Fields[1]}
			for i, x := range g.writes {
				if x.identity == r.Fields[1] && g.pgs[g.chunkPG[x.chunk-1]-1] == f && x.request > g.watermark[key] && x.request < r.Fields[2] {
					g.line(`k |-> "trim", d |-> %d, w |-> %d`, d, i+1)
				}
			}
			g.watermark[key] = max(g.watermark[key], r.Fields[2]-1)
		case trace.OutResends:
			var es []string
			for i < len(recs) && recs[i].Name == trace.OutResendEntry && recs[i].Fields[0] == r.Fields[0] {
				e := &recs[i]
				es = append(es, fmt.Sprintf("[c |-> %d, v |-> %s, w |-> %d]", g.chunk(e.Fields[1]), ver(e.Fields[2]), g.wid[[2]uint64{e.Fields[3], e.Fields[4]}]))
				i++
			}
			g.line(`k |-> "resends", d |-> %d, e |-> {%s}`, g.disk(r.Fields[0]), strings.Join(es, ", "))
		case trace.OutReply:
			key := [3]uint64{uint64(n), r.Fields[0], r.Fields[1]}
			if g.replies[key] == nil {
				g.replies[key] = map[uint64]*reply{}
			}
			x := &reply{decided: r.Fields[3], lost: r.Fields[4] != 0, chunks: map[uint64][4]uint64{}, from: g.lastTurn[g.disk(r.Fields[2])]}
			for ; i < len(recs) && (recs[i].Name == trace.OutReplyChunk || recs[i].Name == trace.OutReplyDoubt) && recs[i].Node == r.Node; i++ {
				f := &recs[i].Fields
				if recs[i].Name == trace.OutReplyDoubt {
					cv := x.chunks[f[1]]
					cv[3] = f[2]
					x.chunks[f[1]] = cv
					continue
				}
				x.chunks[f[1]] = [4]uint64{f[2], f[3], f[4]}
			}
			if t, ok := g.down[g.disk(r.Fields[2])]; ok {
				x.from, x.until = t[0], t[1]
			}
			g.replies[key][r.Fields[2]] = x
		case trace.OutMapped:
			g.mapped[[3]uint64{r.Fields[0], r.Fields[1], r.Fields[2]}] = r.Fields[3]
		case trace.OutOwnFail:
			// The own log failing a version for room before the store counts as full is the spec's ownfail fault.
			g.ownOpen[n] = dropVersion(g.ownOpen[n], r.Fields[0], r.Fields[1])
			g.line(`k |-> "ownfail", n |-> %d, c |-> %d, v |-> %s`, n, g.chunk(r.Fields[0]), ver(r.Fields[1]))
		case trace.OutFullRead:
			// A recovery read from a full member finding a chunk the primary left unfound is the spec's FullLate.
			g.line(`k |-> "fullread", n |-> %d, c |-> %d, d |-> %d`, n, g.chunk(r.Fields[0]), g.disk(r.Fields[1]))
		case trace.OutRepaired:
			// A read repair's copy is a stutter: it holds the bytes of the version the map stores the block at.
			g.line(`k |-> "repaired", n |-> %d, c |-> %d, v |-> %s, at |-> %s`, n, g.chunk(r.Fields[0]), ver(r.Fields[2]), ver(r.Fields[3]))
		case trace.OutRot:
			g.line(`k |-> "rot", d |-> %d, c |-> %d, v |-> %s, need |-> %s`, g.disk(r.Fields[0]), g.chunk(r.Fields[1]), ver(r.Fields[3]),
				strings.ToUpper(strconv.FormatBool(g.rotDoubted(r, recs[i:]))))
		case trace.OutFull:
			// The store turning Full is the disk's log filling, the spec's Fill.
			if r.Fields[0] == 1 {
				g.copyFull[g.specDisk(n)] = 0
				continue
			}
			delete(g.copyFull, g.specDisk(n))
			g.full[g.specDisk(n)] = true
			g.line(`k |-> "fill", d |-> %d`, g.specDisk(n))
		case trace.OutDecide:
			kept := make([]string, len(g.chunks))
			for j := range kept {
				kept[j] = "0"
			}
			for ; i < len(recs) && recs[i].Name == trace.OutKept && recs[i].Node == r.Node; i++ {
				kept[g.chunk(recs[i].Fields[0])-1] = ver(recs[i].Fields[1])
			}
			var listed []string
			for ; i < len(recs) && recs[i].Name == trace.OutListed && recs[i].Node == r.Node; i++ {
				listed = append(listed, fmt.Sprintf("[d |-> %d, c |-> %d, v |-> %s]", g.disk(recs[i].Fields[0]), g.chunk(recs[i].Fields[1]), ver(recs[i].Fields[2])))
				g.listedBy[[4]uint64{r.Fields[0], r.Fields[1], recs[i].Fields[0], recs[i].Fields[1]}] = true
			}
			g.decide(n, r, kept, listed)
			g.persistedUnrecorded(n, r, recs[i:])
		case trace.OutPersisted:
			key := [3]uint64{r.Fields[2], r.Fields[0], r.Fields[1]}
			g.line(`k |-> "persisted", d |-> %d, p |-> %d, iv |-> %d, again |-> %s`, g.disk(r.Fields[2]), g.pg(r.Fields[0]), r.Fields[1], strings.ToUpper(strconv.FormatBool(g.lists[key])))
			g.lists[key] = true
		case trace.OutActivate:
			g.primary[r.Fields[0]] = n
			g.activated[r.Fields[0]] = r.Fields[1]
			delete(g.restarted, [2]uint64{uint64(n), r.Fields[0]})
			for k := range g.left {
				if k[1] == r.Fields[0] {
					delete(g.left, k)
				}
			}
			g.line(`k |-> "activate", n |-> %d, p |-> %d, iv |-> %d`, n, g.pg(r.Fields[0]), r.Fields[1])
		case trace.EvCrash:
			for _, f := range g.pgs {
				g.restarted[[2]uint64{uint64(n), f}] = true
				if g.primary[f] == n {
					g.leave(n, f)
				}
			}
			g.heard(func(c uint64, x refusal) bool { return x.node == n || g.primary[g.chunkField(c)] == n })
			g.crash(n, recs[i:])
		default:
			if !slices.Contains(belowProtocol, r.Name) {
				fatal("record %v at node %d has no mapping", r.Name, n)
			}
		}
	}
	g.heard(func(uint64, refusal) bool { return true })
}

// belowProtocol are the records with no spec action, the machine's steps below the protocol's and the other records of a run.
var belowProtocol = []trace.Name{
	trace.EvNetRecv, trace.EvPeerLost, trace.EvDiskDone, trace.EvTimer, trace.EvResumed, trace.EvRestart, trace.EvDrop, trace.EvPause, trace.EvResume,
	trace.ActNetSend, trace.ActDiskRead, trace.ActDiskWrite, trace.ActDiskFsync, trace.ActDiskTrim, trace.ActSetTimer, trace.ActEntry,
	trace.SysEpollWait, trace.SysRead, trace.SysWritev, trace.SysIOUringEnter, trace.SysTimerfdSettime, trace.SysEventfdWrite,
	trace.OutDurable, trace.OutFailed, trace.OutCheckpointDone, trace.OutBaseAsk, trace.OutBaseAnswer, trace.OutBaseEnd,
}

// turn marks the next line as a turn of node n.
func (g *gen) turn(n int) {
	t := len(g.turnAt) + 1
	g.turnAt[t] = len(g.lines)
	g.lastTurn[g.specDisk(n)] = t
}

// specDisk is the spec's disk of node n.
func (g *gen) specDisk(n int) uint64 {
	if d, ok := g.nodeDisk[n]; ok {
		return d
	}
	return uint64(n)
}

func (g *gen) write(w *bufio.Writer, module string) {
	fmt.Fprintf(w, "---- MODULE %s ----\n", module)
	fmt.Fprintln(w, "EXTENDS Integers")
	nodes := g.nodes
	fmt.Fprintf(w, "TNode == 1..%d\n", nodes)
	fmt.Fprintf(w, "TPG == 1..%d\n", len(g.pgs))
	fmt.Fprintf(w, "TChunk == 1..%d\n", max(len(g.chunks), 1))
	var a []string
	if len(g.chunks) == 0 {
		a = []string{"1"}
	}
	for _, p := range g.chunkPG {
		a = append(a, strconv.Itoa(p))
	}
	fmt.Fprintf(w, "TChunkPG == <<%s>>\n", strings.Join(a, ", "))
	a = nil
	if len(g.chunks) == 0 {
		a = []string{"1"}
	}
	for _, b := range g.blocks {
		a = append(a, strconv.Itoa(b))
	}
	fmt.Fprintf(w, "TBlocks == <<%s>>\n", strings.Join(a, ", "))
	var mem, ml []string
	for _, f := range g.pgs {
		e := g.initial[f]
		var d []string
		for _, m := range e.members {
			d = append(d, strconv.FormatUint(m.disk, 10))
		}
		mem = append(mem, "<<"+strings.Join(d, ", ")+">>")
		ml = append(ml, strconv.FormatUint(e.minLive, 10))
	}
	fmt.Fprintf(w, "TInitMem == <<%s>>\n", strings.Join(mem, ", "))
	fmt.Fprintf(w, "TMinLive == <<%s>>\n", strings.Join(ml, ", "))
	fmt.Fprintf(w, "TPlan == <<%s>>\n", strings.Join(g.plan, ",\n  "))
	var ws []string
	for _, x := range g.writes {
		ws = append(ws, fmt.Sprintf("[c |-> %d, blk |-> %d, whole |-> %s, inc |-> %d, re |-> 0, after |-> 0]", x.chunk, x.block, strings.ToUpper(strconv.FormatBool(x.whole)), x.inc))
	}
	fmt.Fprintf(w, "TWrites == <<%s>>\n", strings.Join(ws, ",\n  "))
	fmt.Fprintf(w, "TTables == %d\n", g.tables)
	fmt.Fprintf(w, "TMaxFormat == %d\n", max(g.fmts, 1))
	lines := strings.Join(g.lines, ",\n  ")
	lines = heardToken.ReplaceAllStringFunc(lines, func(t string) string { return strings.ToUpper(strconv.FormatBool(g.heardOK[t])) })
	fmt.Fprintf(w, "Trace == <<\n  %s\n>>\n", lines)
	fmt.Fprintln(w, "====")
}

var heardToken = regexp.MustCompile(`@heard[0-9]+@`)

func newGen() *gen {
	return &gen{entries: map[uint64]*entry{}, initial: map[uint64]entry{}, wid: map[[2]uint64]int{}, byID: map[uint64]int{}, verWrite: map[[2]uint64]int{}, answer: map[int]string{}, unanswered: map[int]int{}, mergedAt: map[int]int{}, takenAt: map[int]int{}, turnAt: map[int]int{}, lastTurn: map[uint64]int{}, down: map[uint64][2]int{}, heardOK: map[string]bool{}, watermark: map[[3]uint64]uint64{}, epochs: map[uint64]int{}, replies: map[[3]uint64]map[uint64]*reply{}, decisions: map[[3]uint64]bool{},
		lists: map[[3]uint64]bool{}, operatorAsk: map[uint64]bool{}, restarted: map[[2]uint64]bool{}, diskIDs: map[uint64]uint64{}, primary: map[uint64]int{}, ownOpen: map[int][][2]uint64{}, memberOpen: map[int][][2]uint64{},
		activated: map[uint64]uint64{}, tableIv: map[uint64]map[uint64]uint64{}, left: map[[2]uint64]int{}, formatAt: map[uint64]int{}, outOfPool: map[uint64]bool{}, nodeDisk: map[int]uint64{}, recovering: map[int][][4]uint64{}, orderAt: map[[2]uint64]int{}, served: map[[3]uint64]bool{}, landAt: map[[3]uint64]int{}, refused: map[uint64][]refusal{}, past: map[[2]uint64][]string{}, listedBy: map[[4]uint64]bool{}, full: map[uint64]bool{}, copyFull: map[uint64]uint64{}, mapped: map[[3]uint64]uint64{}}
}

func main() {
	module := flag.String("module", "trace_data", "module name")
	flag.Parse()
	if flag.NArg() != 1 {
		fatal("usage: tracedata [-module name] run.trace")
	}
	g := newGen()
	recs := g.load(flag.Arg(0))
	if len(recs) == 0 {
		fatal("no table in the trace")
	}
	g.run(recs)
	if !slices.ContainsFunc(g.lines, func(l string) bool {
		return !strings.HasPrefix(l, `[k |-> "table"`) && !strings.HasPrefix(l, `[k |-> "plan"`) && !strings.HasPrefix(l, `[k |-> "fold"`) && !strings.HasPrefix(l, `[k |-> "renew"`)
	}) {
		fatal("the trace has no protocol step")
	}
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	g.write(w, *module)
}
