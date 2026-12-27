package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Kinds of failure.
const (
	broken = "BROKEN" // a seed's run failed, or panicked: a real bug, until its replay shows otherwise
	missed = "scan"   // a scan's seeds caught its plant at none
	short  = "check"  // the test's own check: a floor, a pinned seed or a scan it wrote itself; its line says which
	late   = "late"   // no end within the timeout
)

type failure struct{ kind, line, replay string }

var logLine = regexp.MustCompile(`^\s+(\w+\.go:\d+: .*)$`)

// judge tells from a failed test's output what failed: the kind, the last line the test logged and,
// for a seed's run, the command that replays it.
func judge(out string) failure {
	f := failure{kind: short}
	for l := range strings.Lines(out) {
		l = strings.TrimRight(l, "\n")
		if strings.HasPrefix(l, "panic: ") || strings.HasPrefix(l, "fatal error: ") {
			f.kind, f.line = broken, l
			break
		}
		m := logLine.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		_, replay, isReplay := strings.Cut(m[1], ": replay: ")
		switch {
		case isReplay:
			f.kind, f.replay = broken, replay
		case strings.Contains(m[1], ": caught at seed "):
		case strings.Contains(m[1], "the test's scan budget ran out after") || strings.Contains(m[1], "caught the plant: move its first seed"):
			f.line = m[1]
			if f.kind == short {
				f.kind = missed
			}
		default:
			f.line = m[1]
		}
	}
	return f
}

type row struct {
	unit
	runs, fails int
	took        time.Duration
	kinds       []string
	lines       []result
}

// table is a line for each test that failed at a salt, the broken ones first, with one of its failures of each kind below it,
// and a last one that says how many of the asked salts ran.
func table(all []result, first, ran, asked int, took time.Duration) string {
	rows := map[[2]string]*row{}
	var order []*row
	kinds := map[string]int{}
	for _, r := range all {
		k := [2]string{r.pkg, r.test}
		if rows[k] == nil {
			rows[k] = &row{unit: r.unit}
			order = append(order, rows[k])
		}
		w := rows[k]
		w.runs++
		w.took += r.took
		if r.kind == "" {
			continue
		}
		kinds[r.kind]++
		w.fails++
		if !slices.Contains(w.kinds, r.kind) {
			w.kinds = append(w.kinds, r.kind)
			w.lines = append(w.lines, r)
		}
	}
	slices.SortStableFunc(order, func(a, b *row) int {
		ab, bb := slices.Contains(a.kinds, broken), slices.Contains(b.kinds, broken)
		switch {
		case ab && !bb:
			return -1
		case bb && !ab:
			return 1
		case a.fails != b.fails:
			return b.fails - a.fails
		}
		return strings.Compare(a.pkg+a.test, b.pkg+b.test)
	})
	var sb strings.Builder
	failed := 0
	for _, w := range order {
		if w.fails == 0 {
			continue
		}
		failed++
		slices.Sort(w.kinds)
		fmt.Fprintf(&sb, "%2d/%d %s %s [%s]\n", w.fails, w.runs, w.pkg, w.test, strings.Join(w.kinds, ", "))
		for _, r := range w.lines {
			fmt.Fprintf(&sb, "      salt %d, %s: %.300s\n", r.salt, r.kind, r.line)
			if r.replay != "" {
				fmt.Fprintf(&sb, "      %s\n", r.replay)
			}
		}
	}
	early := ""
	if ran < asked {
		early = fmt.Sprintf(" (%d of the %d asked for: WITHIN ended it)", ran, asked)
	}
	fmt.Fprintf(&sb, "salts: %d tests at salts %d to %d%s in %v: %d failed at some salt; runs failed: %d BROKEN, %d scan, %d check, %d late\n",
		len(order), first, first+ran-1, early, took.Round(time.Second), failed, kinds[broken], kinds[missed], kinds[short], kinds[late])
	return sb.String()
}

// times is a line for each test, the slowest first: its seconds over all its runs, how many it ran, its package and name.
func times(all []result) string {
	rows := map[[2]string]*row{}
	var order []*row
	for _, r := range all {
		k := [2]string{r.pkg, r.test}
		if rows[k] == nil {
			rows[k] = &row{unit: r.unit}
			order = append(order, rows[k])
		}
		rows[k].runs++
		rows[k].took += r.took
	}
	slices.SortStableFunc(order, func(a, b *row) int { return int(b.took - a.took) })
	var sb strings.Builder
	for _, w := range order {
		fmt.Fprintf(&sb, "%.1f %d %s %s\n", w.took.Seconds(), w.runs, w.pkg, w.test)
	}
	return sb.String()
}
