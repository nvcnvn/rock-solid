package main

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/trace"
)

func (g *gen) line(format string, args ...any) {
	g.lines = append(g.lines, "["+fmt.Sprintf(format, args...)+"]")
}

func (g *gen) planned(item string) {
	g.plan = append(g.plan, item)
	g.tables++
	g.line(`k |-> "plan"`)
}

// lineAt writes a line at position at, before the lines already there, and keeps the marked positions on the lines they name.
func (g *gen) lineAt(at int, format string, args ...any) {
	if at == len(g.lines) {
		g.line(format, args...)
		return
	}
	g.lines = slices.Insert(g.lines, at, "["+fmt.Sprintf(format, args...)+"]")
	for k, p := range g.left {
		if p >= at {
			g.left[k] = p + 1
		}
	}
	for k, p := range g.formatAt {
		if p >= at {
			g.formatAt[k] = p + 1
		}
	}
	for k, p := range g.orderAt {
		if p >= at {
			g.orderAt[k] = p + 1
		}
	}
	for k, p := range g.landAt {
		if p > at {
			g.landAt[k] = p + 1
		}
	}
	for _, m := range []map[int]int{g.mergedAt, g.takenAt, g.turnAt} {
		for k, p := range m {
			if p >= at {
				m[k] = p + 1
			}
		}
	}
}

// moveBack moves line from to just before line to, an earlier one, and keeps the marked positions on the lines they name.
func (g *gen) moveBack(from, to int) {
	l := g.lines[from]
	g.lines = slices.Delete(g.lines, from, from+1)
	type mark struct {
		m map[int]int
		k int
	}
	var named []mark
	for _, m := range []map[int]int{g.mergedAt, g.takenAt, g.turnAt} {
		for k, p := range m {
			if p == from {
				named = append(named, mark{m, k})
			} else if p > from {
				m[k] = p - 1
			}
		}
	}
	for _, m := range []map[[2]uint64]int{g.left, g.orderAt} {
		for k, p := range m {
			if p > from {
				m[k] = p - 1
			}
		}
	}
	for k, p := range g.formatAt {
		if p > from {
			g.formatAt[k] = p - 1
		}
	}
	for k, p := range g.landAt {
		if p > from+1 {
			g.landAt[k] = p - 1
		}
	}
	g.lineAt(to, "%s", l[1:len(l)-1])
	for _, x := range named {
		x.m[x.k] = to
	}
}

// takeMerged moves the newest send of write w the spec's pin merged with an attempt already taken to just after that
// take, as an order or reanswer with no send since it takes another attempt the primary held beside that one.
func (g *gen) takeMerged(w int) {
	if m, ok := g.mergedAt[w]; ok && g.unanswered[w] == 0 && m < g.takenAt[w] {
		g.moveLine(m, g.takenAt[w])
		delete(g.mergedAt, w)
	}
}

// moveLine moves line from to just after line to, a later one, and keeps the marked positions on the lines they name.
func (g *gen) moveLine(from, to int) {
	l := g.lines[from]
	copy(g.lines[from:to], g.lines[from+1:to+1])
	g.lines[to] = l
	for _, m := range []map[int]int{g.mergedAt, g.takenAt, g.turnAt} {
		for k, p := range m {
			if p > from && p <= to {
				m[k] = p - 1
			}
		}
	}
	for _, m := range []map[[2]uint64]int{g.left, g.orderAt} {
		for k, p := range m {
			if p > from && p <= to {
				m[k] = p - 1
			}
		}
	}
	for k, p := range g.formatAt {
		if p > from && p <= to {
			g.formatAt[k] = p - 1
		}
	}
	for k, p := range g.landAt {
		if p > from+1 && p <= to+1 {
			g.landAt[k] = p - 1
		}
	}
}

// sentBefore moves the sends of write w after its newest answer line, which its client just heard, to before that line, which
// answers them: the client sent them before it heard, and the spec's client hears in the step that answers, then sends no more.
func (g *gen) sentBefore(w int) {
	at := slices.IndexFunc(g.lines, func(l string) bool { return strings.Contains(l, g.answer[w]) })
	send := fmt.Sprintf(`[k |-> "send", w |-> %d]`, w)
	for i := at + 1; i < len(g.lines); i++ {
		if g.lines[i] == send {
			g.moveBack(i, at)
			at, g.unanswered[w] = at+1, g.unanswered[w]-1
		}
	}
}

// answered is the heard field of an answer line of write w: a token its client hearing it marks TRUE, FALSE once written.
func (g *gen) answered(w int) string {
	g.answer[w] = fmt.Sprintf("@heard%d@", len(g.lines))
	return g.answer[w]
}

// recoveredAt is where a recovery write of chunk c in interval iv of PG f to node n read from spec disk s, logged under version rv, lands: the spec takes its read and its write as one step while its primary leads, so a record from after the primary, the target or the source left the interval goes before the first of those steps, across lines that keep what Recover reads. The store took the write in time, as maydeliver lets an open version land, but only one the primary ordered before that step moves; any other stays where the check refuses it. The target's store logged the versions of iv up to rv before the recovery, so their lines after that step are copied before it, and the originals stutter.
func (g *gen) recoveredAt(f, c, iv uint64, n int, s, rv uint64) int {
	at := len(g.lines)
	for _, x := range []int{g.primary[f], n} {
		if p, ok := g.left[[2]uint64{uint64(x), f}]; ok {
			at = min(at, p)
		}
	}
	if p, ok := g.formatAt[s]; ok {
		at = min(at, p)
	}
	if p, ok := g.orderAt[[2]uint64{c, iv}]; !ok || p >= at {
		return len(g.lines)
	}
	var landed []string
	for _, l := range g.lines[at:] {
		for _, kind := range []string{"logged", "maydeliver"} {
			v, ok := strings.CutPrefix(l, fmt.Sprintf(`[k |-> "%s", n |-> %d, c |-> %d, v |-> `, kind, n, g.chunk(c)))
			if x, err := strconv.ParseUint(strings.TrimSuffix(v, "]"), 10, 64); ok && err == nil && !slices.Contains(landed, l) && x/verBase == iv && x <= (rv>>32)*verBase+rv&(1<<32-1) {
				landed = append(landed, l)
			}
		}
	}
	for _, l := range landed {
		g.lineAt(at, "%s", strings.TrimSuffix(strings.TrimPrefix(l, "["), "]"))
		at++
	}
	return at
}

var loggedLine = regexp.MustCompile(`^\[k \|-> "(?:own)?logged", n \|-> (\d+), c \|-> (\d+), v \|-> (\d+)\]$`)

// countedBefore moves the log lines after the peer line at that a reply in got counts to before it, and returns where the
// peer line ends up: the peer line went back before a replying disk's format, past logs that came before their disk's reply.
// It scans to the end of the lines, bounded only by the reply's version: a reply counts only durable records, so a log on
// that disk at or below its version came before it.
func (g *gen) countedBefore(at int, got map[uint64]*reply) int {
	for i := at + 1; i < len(g.lines); i++ {
		m := loggedLine.FindStringSubmatch(g.lines[i])
		if m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[1])
		c, _ := strconv.Atoi(m[2])
		v, _ := strconv.ParseUint(m[3], 10, 64)
		for d, x := range got {
			if cv, ok := x.chunks[g.chunks[c-1]]; ok && g.disk(d) == g.specDisk(n) && cv[1] != 0 && v <= (cv[1]>>32)*verBase+cv[1]&(1<<32-1) {
				g.moveBack(i, at)
				at++
				break
			}
		}
	}
	return at
}

// rotDoubted reports whether a disk later reports in doubt the version whose blocks the Rot record r made bad, which
// the spec's RotBlock must then have rotted for its replay to drop it (Doubtful). Only then is the rot line RotBlock:
// the trace takes a write as its first block, so the spec's rotted block is not the code's, and a rot no doubt needs
// can block a later Order or Fetch the code took on a block it rewrote or a member held whole; a rot taken by choice
// on every line doubles the states the check keeps for each. A repair of that version on that disk first ends it:
// the repair's copy, logged past the bad record, vouches for it, so a later doubt has no rot behind it, and the
// trace takes the repair as a stutter that leaves the spec's rot.
func (g *gen) rotDoubted(r *trace.Record, rest []trace.Record) bool {
	d := g.disk(r.Fields[0])
	for j := range rest {
		x := &rest[j]
		switch {
		case x.Name == trace.OutRepaired && g.specDisk(int(x.Node)+1) == d && x.Fields[0] == r.Fields[1] && x.Fields[2] == r.Fields[3]:
			return false
		case x.Name == trace.OutReplyDoubt && x.Fields[0] == r.Fields[0] && x.Fields[1] == r.Fields[1] && x.Fields[2] == r.Fields[3]:
			return true
		}
	}
	return false
}

func disks(ms []member) []uint64 {
	var d []uint64
	for _, m := range ms {
		d = append(d, m.disk)
	}
	return d
}

// leftOf is the disks the PG of e, an entry committed after old, has left if no recovered report was recorded with it.
func leftOf(old, e *entry) []uint64 {
	if e.interval == old.interval {
		return old.left
	}
	left := append(slices.Clone(old.left), disks(old.members)...)
	for _, x := range old.past {
		left = append(left, disks(x.members)...)
	}
	slices.Sort(left)
	return minus(slices.Compact(left), disks(e.members))
}

// tableLine has the check compare the entries of the code's table with the spec's after the changes classify named.
func (g *gen) tableLine(changed []uint64) {
	var rows []string
	for _, f := range changed {
		e := g.entries[f]
		mem, ms := g.memberList(e.members)
		var ps []string
		for _, x := range e.past {
			pm, pk := g.memberList(x.members)
			ps = append(ps, fmt.Sprintf("[iv |-> %d, ml |-> %d, mem |-> %s, marks |-> %s]", x.interval, x.minLive, pm, pk))
		}
		rows = append(rows, fmt.Sprintf("[p |-> %d, iv |-> %d, la |-> %d, ml |-> %d, lv |-> %s, left |-> %s, mem |-> %s, marks |-> %s, past |-> <<%s>>]",
			g.pg(f), e.interval, e.activated, e.minLive, g.diskSet(leavingOf(e)), g.diskSet(e.left), mem, ms, strings.Join(ps, ", ")))
	}
	g.line(`k |-> "table", rows |-> <<%s>>`, strings.Join(rows, ", "))
}
