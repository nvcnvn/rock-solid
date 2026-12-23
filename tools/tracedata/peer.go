package main

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/trace"
)

// repliedLater reports whether node n, PG f's primary of iv, took its own disk's peering reply, or its disk answered a later primary, listing chunk c, or one whose decision listed c on that disk, for an interval after iv and after every interval n decided that some primary activated since: a recovery write of c in iv that lands now changes no list that decision reads, as a demoted primary's gated write lands only at the next decision its disk persists. A reply of an interval a later activated decision of n passed over is no longer read, nor is one of an interval not yet decided whose PG's next decision in rest is of a later interval: that decision reads a later reply, taken after the write landed.
func (g *gen) repliedLater(n int, f, c, iv uint64, rest []trace.Record) bool {
	own, ok := g.nodeDisk[n]
	if !ok {
		own = uint64(n)
	}
	after := iv
	for k := range g.decisions {
		if k[0] == uint64(n) && k[1] == f && k[2] <= g.activated[f] {
			after = max(after, k[2])
		}
	}
	for k, got := range g.replies {
		if k[1] != f || k[2] <= after || !g.decisions[k] && decidedNext(rest, f) > k[2] {
			continue
		}
		for d, x := range got {
			if g.disk(d) == own && (x.chunks[c][2] != 0 || g.listedBy[[4]uint64{f, k[2], d, c}]) {
				return true
			}
		}
	}
	return false
}

// decidedNext returns the interval of PG f's first decision in rest, or 0 for none.
func decidedNext(rest []trace.Record, f uint64) uint64 {
	for _, x := range rest {
		if x.Name == trace.OutDecide && x.Fields[0] == f {
			return x.Fields[1]
		}
	}
	return 0
}

// decide writes the peer line of decision r. Peer reads each reply from the state of the disk that sent it, and Format
// gives a node a new spec disk, so the line goes before the format of any disk that answered. A restart gates again what
// the store had mapped, and which member holds a version's image decides what peering keeps, so the line goes before the
// first crash of a node after its disk answered, if that is past the adoption or restart each other answer followed.
func (g *gen) decide(n int, r *trace.Record, kept, listed []string) {
	key := [3]uint64{uint64(n), r.Fields[0], r.Fields[1]}
	g.decisions[key] = true
	got := g.replies[key]
	at := len(g.lines)
	answered, crashed := 0, at
	for d, x := range got {
		if p, ok := g.formatAt[g.disk(d)]; ok {
			at = min(at, p)
		}
		if x.from != 0 {
			answered = max(answered, g.turnAt[x.from]+1)
		}
		if x.until != 0 {
			crashed = min(crashed, g.turnAt[x.until])
		}
	}
	if answered <= crashed {
		at = min(at, crashed)
	}
	text := g.peerText(key, kept, listed)
	g.lineAt(at, "%s", text)
	at = g.countedBefore(at, got)
	for _, d := range sortedKeys(got) {
		for _, l := range got[d].late {
			if i := slices.Index(g.lines, l); i >= 0 && i < at {
				g.moveLine(i, at)
				at--
			}
		}
	}
}

func sortedKeys(m map[uint64]*reply) []uint64 {
	var ds []uint64
	for d := range m {
		ds = append(ds, d)
	}
	slices.Sort(ds)
	return ds
}

// peerText is the peer line of decision key, from the replies taken so far.
func (g *gen) peerText(key [3]uint64, kept, listed []string) string {
	got := g.replies[key]
	var rep, j []string
	for _, d := range sortedKeys(got) {
		j = append(j, strconv.FormatUint(g.disk(d), 10))
		x := got[d]
		for _, h := range g.chunks {
			cv, ok := x.chunks[h]
			if !ok && g.chunkPG[g.chunk(h)-1] != g.pg(key[1]) {
				continue
			}
			list := "-1"
			if cv[2] != 0 {
				list = ver(cv[2] - 1)
			}
			mapped, ok := g.mapped[[3]uint64{d, h, key[2]}]
			if !ok {
				mapped = cv[1]
			}
			rep = append(rep, fmt.Sprintf("[d |-> %d, c |-> %d, whole |-> %s, logged |-> %s, mapped |-> %s, list |-> %s, decided |-> %d, doubt |-> %s, lost |-> %s]", g.disk(d), g.chunk(h), ver(cv[0]), ver(cv[1]), ver(mapped), list, x.decided, ver(cv[3]), strings.ToUpper(strconv.FormatBool(x.lost))))
		}
	}
	return fmt.Sprintf(`k |-> "peer", n |-> %d, p |-> %d, iv |-> %d, j |-> {%s}, kept |-> <<%s>>, listed |-> {%s}, rep |-> {%s}`,
		key[0], g.pg(key[1]), key[2], strings.Join(j, ", "), strings.Join(kept, ", "), strings.Join(listed, ", "), strings.Join(rep, ", "))
}

// persistedUnrecorded writes a persisted line for each member of decision r whose list became durable with no Persisted record, as when its node crashed before the store's answer: a later reply of its disk reports r's interval as its decision. It writes none for an interval activated later, since the primary activates only on answers it heard.
func (g *gen) persistedUnrecorded(n int, r *trace.Record, rest []trace.Record) {
	pg, iv := r.Fields[0], r.Fields[1]
	if slices.ContainsFunc(rest, func(x trace.Record) bool {
		return x.Name == trace.OutActivate && x.Fields[0] == pg && x.Fields[1] == iv
	}) {
		return
	}
	var ds []uint64
	for d := range g.replies[[3]uint64{uint64(n), pg, iv}] {
		ds = append(ds, d)
	}
	slices.Sort(ds)
	for _, d := range ds {
		recorded, durable := false, false
		for k := range rest {
			x := &rest[k]
			switch {
			case x.Name == trace.OutPersisted && x.Fields[0] == pg && x.Fields[1] == iv && x.Fields[2] == d:
				recorded = true
			case x.Name == trace.OutReply && x.Fields[0] == pg && x.Fields[2] == d && x.Fields[3] == iv:
				durable = true
			}
		}
		if durable && !recorded {
			key := [3]uint64{d, pg, iv}
			g.line(`k |-> "persisted", d |-> %d, p |-> %d, iv |-> %d, again |-> FALSE`, g.disk(d), g.pg(pg), iv)
			g.lists[key] = true
		}
	}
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
