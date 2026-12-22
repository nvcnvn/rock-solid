package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// mutUnits is how many units a spec mutation run's mutants are cut into: unit u holds every mutant
// whose index is u modulo mutUnits, so a slice of w units is specmut's -part k/(mutUnits/w).
const mutUnits = 64

// mutRun is a queued mutation run, d/mutate/<ID>/run.json: of a spec, Model, on its Cfgs, or of a
// Go package, Model its directory, on its tests Cfgs (if none, its unit tests then its seeded ones)
// at the sites Sites matches.
type mutRun struct {
	ID, Model, Commit string
	Cfgs              []string
	Sites             string `json:",omitempty"`
}

// mutPart is a slice of a mutation run: specmut's or gomut's -part Part/Parts.
type mutPart struct {
	Run, Model  string
	Cfgs        []string
	Sites       string `json:",omitempty"`
	Part, Parts int
}

// isGo reports whether a run's Model is a Go package rather than a spec.
func isGo(model string) bool { return strings.Contains(model, "/") }

func partUnits(part, parts int) []int {
	var us []int
	for u := part - 1; u < mutUnits; u += parts {
		us = append(us, u)
	}
	return us
}

// pickPart is the part at most w units wide, w a power of two, that a host takes next in a run: the
// part it holds, if none of its units is done or running; else the widest, first part with no unit
// done, running or held by another host; else one held by another host that does not run it, so a
// run finishes while a host is away.
func pickPart(done, running, heldElse *[mutUnits]bool, held *mutPart, w int) (part, parts int, ok bool) {
	free := func(us []int, busy ...*[mutUnits]bool) bool {
		for _, u := range us {
			for _, b := range busy {
				if b[u] {
					return false
				}
			}
		}
		return true
	}
	if held != nil && free(partUnits(held.Part, held.Parts), done, running) {
		return held.Part, held.Parts, true
	}
	for _, avoid := range []*[mutUnits]bool{heldElse, {}} {
		for width := w; width >= 1; width /= 2 {
			n := mutUnits / width
			for k := 1; k <= n; k++ {
				if free(partUnits(k, n), done, running, avoid) {
					return k, n, true
				}
			}
		}
	}
	return 0, 0, false
}

// mutWidth is the units of a slice on jobs TLC runs at once: the most, a power of two, that gives
// each run a unit's mutants.
func mutWidth(jobs int) int {
	w := 1
	for 2*w <= min(jobs, mutUnits) {
		w *= 2
	}
	return w
}

var (
	modelName = regexp.MustCompile(`^([a-z0-9_-]+|(internal|cmd)(/[a-z0-9_-]+)+)$`)
	cfgName   = regexp.MustCompile(`^[A-Za-z0-9_.-]+\.cfg$`)
	testName  = regexp.MustCompile(`^Test\w+$`)
)

// argOK reports whether a is one of model's run arguments: a configuration of a spec, a test of a
// Go package.
func argOK(model, a string) bool {
	if isGo(model) {
		return testName.MatchString(a)
	}
	return cfgName.MatchString(a)
}

// queueMut queues a mutation run at the ref: of a spec, model, on cfgs or its ci configurations, or
// of a Go package, model its directory, on the tests cfgs or else its unit tests then its seeded
// ones, at the sites sites matches.
func (f *fleet) queueMut(ctx context.Context, model string, cfgs []string, sites string) error {
	model = strings.TrimPrefix(strings.TrimSuffix(model, "/"), "models/")
	if !modelName.MatchString(model) {
		return fmt.Errorf("no model or package %q", model)
	}
	if _, err := regexp.Compile(sites); err != nil || strings.Contains(sites, "'") || sites != "" && !isGo(model) {
		return fmt.Errorf("-sites %q is not a regexp without a quote, for a Go package", sites)
	}
	if f.ref == "origin/main" {
		if _, err := f.git(ctx, f.repo, nil, "fetch", "-q", "origin", "main"); err != nil {
			return err
		}
	}
	b, err := f.git(ctx, f.repo, nil, "rev-parse", f.ref+"^{commit}")
	if err != nil {
		return err
	}
	r := mutRun{ID: strings.ReplaceAll(model, "/", "-") + "-" + time.Now().Format("20060102-150405"), Model: model,
		Commit: strings.TrimSpace(string(b)), Cfgs: cfgs, Sites: sites}
	need, part := []string{"models/" + model + "/" + model + ".tla"}, "scripts/mutate-part.sh"
	if isGo(model) {
		need, part = []string{model}, "scripts/gomut-part.sh"
	}
	for _, c := range cfgs {
		if !argOK(model, c) {
			return fmt.Errorf("no configuration or test %q", c)
		}
		if !isGo(model) {
			need = append(need, "models/"+model+"/"+c)
		}
	}
	for _, file := range need {
		if _, err := f.git(ctx, f.repo, nil, "cat-file", "-e", r.Commit+":"+file); err != nil {
			return err
		}
	}
	if _, err := f.git(ctx, f.repo, nil, "cat-file", "-e", r.Commit+":"+part); err != nil {
		return fmt.Errorf("%s predates the fleet's mutation slices: %v", r.Commit[:12], err)
	}
	dir := filepath.Join(f.dir, "mutate", r.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, _ = json.Marshal(r)
	if err := os.WriteFile(filepath.Join(dir, "run.json.tmp"), b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(dir, "run.json.tmp"), filepath.Join(dir, "run.json")); err != nil {
		return err
	}
	fmt.Printf("queued %s at %s; its report will be %s\n", r.ID, r.Commit[:12], filepath.Join(dir, "report.md"))
	return nil
}

// mutRuns is every run in d/mutate that reads, oldest first, and whether each is over: reported or
// failed. One that does not read is logged and left out, so it stops no other run nor the sweep.
func (f *fleet) mutRuns() (runs []mutRun, over []string) {
	files, _ := filepath.Glob(filepath.Join(f.dir, "mutate", "*", "run.json"))
	// An ID ends in the time it was queued, 15 characters.
	queued := func(file string) string { id := filepath.Base(filepath.Dir(file)); return id[max(0, len(id)-15):] + id }
	slices.SortFunc(files, func(a, b string) int { return strings.Compare(queued(a), queued(b)) })
	for _, file := range files {
		var r mutRun
		b, err := os.ReadFile(file)
		if err == nil {
			err = json.Unmarshal(b, &r)
		}
		if err == nil && (r.ID != filepath.Base(filepath.Dir(file)) || !modelName.MatchString(r.Model) || len(r.Commit) < 12 ||
			strings.Contains(r.Sites, "'")) {
			err = errors.New("not a run")
		}
		for _, c := range r.Cfgs {
			if err == nil && !argOK(r.Model, c) {
				err = fmt.Errorf("no configuration or test %q", c)
			}
		}
		if err != nil {
			logf("mutation run %s: %v", file, err)
			continue
		}
		runs = append(runs, r)
		why := ""
		if _, err := os.Stat(filepath.Join(filepath.Dir(file), "report.md")); err == nil {
			why = "done, its report " + filepath.Join(filepath.Dir(file), "report.md")
		} else if b, err := os.ReadFile(filepath.Join(filepath.Dir(file), "failed")); err == nil {
			why = "failed: " + strings.TrimSpace(string(b))
		}
		over = append(over, why)
	}
	return runs, over
}

// mutDone marks the units of every slice of run that finished, d/mutate/<run>/p<k>of<n>.md.
func (f *fleet) mutDone(run string) (done [mutUnits]bool, n int) {
	files, _ := filepath.Glob(filepath.Join(f.dir, "mutate", run, "p*of*.md"))
	for _, file := range files {
		var k, parts int
		if _, err := fmt.Sscanf(filepath.Base(file), "p%dof%d.md", &k, &parts); err == nil {
			for _, u := range partUnits(k, parts) {
				done[u] = true
			}
		}
	}
	for _, d := range done {
		if d {
			n++
		}
	}
	return done, n
}

// A slice's TLC run may take mutLimit seconds (LIMIT, pinned in the slice's command), and a slice
// mutStartup more to build and run its baselines from the cache: a slice cut sooner never caches
// such a run, and is retaken for ever.
const mutLimit, mutStartup = 600, 120

// mutMinutesOK reports whether slices of minutes can finish a TLC run of mutLimit.
func mutMinutesOK(minutes float64) bool { return minutes*60 >= mutLimit+mutStartup }

// startMut starts on h a slice of the oldest queued mutation run that has one to give, and reports
// whether it did. A run whose slice failed on h by a fault of its own is left to the other hosts.
func (f *fleet) startMut(ctx context.Context, h host, st *hostState, cores int, mem float64) (bool, error) {
	// Each TLC run takes a 2 GB heap (HEAP, pinned in the slice's command) and the JVM around it.
	n, memPer := min(cores, int((mem-1)/2.5)), 2.5
	if n < 1 || !mutMinutesOK(f.minutes) {
		return false, nil
	}
	// The loop cuts a slice after its minutes; one listed longer, on a host that stopped answering or
	// left the list of machines, runs nowhere the fleet sees, and is only held by that host.
	lost := time.Duration(f.minutes*float64(time.Minute)) + 3*time.Minute
	runs, over := f.mutRuns()
	for i, r := range runs {
		if _, err := os.Stat(filepath.Join(f.dir, "mutate", r.ID, "fault-"+h.name)); over[i] != "" || err == nil {
			continue
		}
		done, _ := f.mutDone(r.ID)
		var running, heldElse [mutUnits]bool
		for name, s := range f.state {
			if c := s.Chunk; c != nil && c.Mut != nil && c.Mut.Run == r.ID {
				mark := &running
				if time.Since(c.Started) > lost {
					mark = &heldElse
				}
				for _, u := range partUnits(c.Mut.Part, c.Mut.Parts) {
					mark[u] = true
				}
			}
			if name != h.name && s.Held != nil && s.Held.Run == r.ID {
				for _, u := range partUnits(s.Held.Part, s.Held.Parts) {
					heldElse[u] = true
				}
			}
		}
		held := st.Held
		if held != nil && held.Run != r.ID {
			held = nil
		}
		// A Go run takes one mutant at a time, its tests split across the host's cores as a sweep's are.
		procs, width := n, mutWidth(n)
		if isGo(r.Model) {
			procs, width, memPer = max(1, jobs(cores, mem)), 1, 1.5
		}
		k, parts, ok := pickPart(&done, &running, &heldElse, held, width)
		if !ok {
			continue
		}
		c := &chunk{Commit: r.Commit, Jobs: procs, MemGB: memPer * float64(procs), Started: time.Now(),
			Mut: &mutPart{Run: r.ID, Model: r.Model, Cfgs: r.Cfgs, Sites: r.Sites, Part: k, Parts: parts}}
		c.ID = fmt.Sprintf("%s-%s-p%dof%d-%d", h.name, r.ID, k, parts, c.Started.Unix())
		if err := f.launch(ctx, h, st, c, mutCommand(c.Mut, procs)); err != nil {
			return false, err
		}
		st.Swept, st.Held = false, nil
		logf("%s: started chunk %s: mutation run %s part %d/%d at %s on %d cores", h.name, c.ID, r.ID, k, parts, r.Commit[:12], n)
		return true, nil
	}
	return false, nil
}

// mutCommand is the command of slice p on procs cores: a spec's runs procs TLC runs at once, a Go
// package's splits each test across procs processes.
func mutCommand(p *mutPart, procs int) string {
	args := strings.Join(append([]string{p.Model}, p.Cfgs...), " ")
	if isGo(p.Model) {
		return fmt.Sprintf("env PART=%d/%d JOBS=%d LIMIT=%d SITES='%s' scripts/gomut-part.sh %s", p.Part, p.Parts, procs, mutLimit, p.Sites, args)
	}
	return fmt.Sprintf("env PART=%d/%d JOBS=%d WORKERS=1 HEAP=2g LIMIT=%d scripts/mutate-part.sh %s", p.Part, p.Parts, procs, mutLimit, args)
}

// finishMut keeps the table of a slice that ran to its end in its run's directory, and writes the
// run's report once every unit has run. A slice whose units another host ran meanwhile is dropped. A
// slice that failed leaves its run to the other hosts (fault-<host>); a second host's failure, which a
// fault of the spec would give on every host, fails the run.
func (f *fleet) finishMut(hostName string, c *chunk, local string) (string, error) {
	dir := filepath.Join(f.dir, "mutate", c.Mut.Run)
	meta, _ := os.ReadFile(filepath.Join(local, "meta"))
	if m := strings.Fields(string(meta)); len(m) != 3 || m[2] != "0" {
		why := fmt.Sprintf("slice %s exited %q, kept in %s (its log)", c.ID, m, local)
		os.WriteFile(filepath.Join(dir, "fault-"+hostName), []byte(why+"\n"), 0o644)
		if faults, _ := filepath.Glob(filepath.Join(dir, "fault-*")); len(faults) >= 2 {
			os.WriteFile(filepath.Join(dir, "failed"), []byte(why+"\n"), 0o644)
		}
		return "mut-fail", errors.New(why)
	}
	done, _ := f.mutDone(c.Mut.Run)
	for _, u := range partUnits(c.Mut.Part, c.Mut.Parts) {
		if done[u] {
			return "mut-dup", os.RemoveAll(local)
		}
	}
	name := "specmut.md"
	if isGo(c.Mut.Model) {
		name = "gomut.md"
	}
	table, err := os.ReadFile(filepath.Join(local, name))
	if err != nil {
		return "mut-fail", err
	}
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("p%dof%d.md", c.Mut.Part, c.Mut.Parts)), table, 0o644); err != nil {
		return "mut-fail", err
	}
	if _, n := f.mutDone(c.Mut.Run); n == mutUnits {
		files, _ := filepath.Glob(filepath.Join(dir, "p*of*.md"))
		var tables []partTable
		for _, file := range files {
			var t partTable
			fmt.Sscanf(filepath.Base(file), "p%dof%d.md", &t.part, &t.parts)
			b, err := os.ReadFile(file)
			if err != nil {
				return "mut-fail", err
			}
			t.text = string(b)
			tables = append(tables, t)
		}
		report := filepath.Join(dir, "report.md")
		if err := os.WriteFile(report, []byte(mergeTables(tables)), 0o644); err != nil {
			return "mut-fail", err
		}
		logf("mutation run %s done: %s", c.Mut.Run, report)
	}
	return "mut-ok", os.RemoveAll(local)
}

// cells splits a Markdown table row, keeping an escaped \| in its cell.
func cells(row string) []string {
	row = strings.ReplaceAll(strings.Trim(row, " |"), `\|`, "\x00")
	var out []string
	for _, c := range strings.Split(row, "|") {
		out = append(out, strings.ReplaceAll(strings.TrimSpace(c), "\x00", `\|`))
	}
	return out
}

// leadingInt is the number a string such as "epoch.tla:120" or "120 KILLED" ends or starts with.
func leadingInt(s string) int {
	if _, after, ok := strings.Cut(s, ":"); ok {
		s = after
	}
	n, _ := strconv.Atoi(strings.Fields(s + " 0")[0])
	return n
}

// partTable is the table specmut printed for part part/parts of a run.
type partTable struct {
	part, parts int
	text        string
}

// mergeTables joins the tables of every part of one run into the table one run over every mutant
// prints, but for the order of its configurations or tests, the first part's: mutants in the tool's
// order (the j-th of part k/n is mutant k-1+j*n), the verdicts counted, and each negative
// configuration's guard mutants of a spec gathered from every part, by line.
func mergeTables(tables []partTable) string {
	var head, columns, countsLine string
	var muts [][]string
	var index []int
	negs := map[[2]string][]string{}
	var negOrder [][2]string
	hasNegs := false
	for _, t := range tables {
		inNegs, j := false, 0
		for _, l := range strings.Split(t.text, "\n") {
			switch {
			case strings.HasPrefix(l, "## ") && head == "":
				head = l
			case strings.HasPrefix(l, "| Negative "):
				inNegs, hasNegs = true, true
			case !strings.HasPrefix(l, "| "):
				if countsLine == "" && strings.HasPrefix(l, "KILLED ") {
					countsLine = l
				}
			case strings.HasPrefix(l, "| --- ") || l == columns:
			case columns == "" && !inNegs:
				columns = l
			case inNegs:
				c := cells(l)
				if len(c) != 3 {
					continue
				}
				key := [2]string{c[0], c[1]}
				if _, ok := negs[key]; !ok {
					negOrder = append(negOrder, key)
					negs[key] = nil
				}
				for _, hit := range strings.Split(c[2], ", ") {
					if hit != "none" {
						negs[key] = append(negs[key], hit)
					}
				}
			default:
				if c := cells(l); len(c) == len(cells(columns)) {
					muts = append(muts, c)
					index = append(index, t.part-1+j*t.parts)
					j++
				}
			}
		}
	}
	order := make([]int, len(muts))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int { return index[a] - index[b] })
	module, cfgs, _ := strings.Cut(strings.TrimPrefix(head, "## "), ": ")
	if _, on, ok := strings.Cut(cfgs, " mutants on "); ok {
		cfgs = on
	}
	verdict := slices.Index(cells(columns), "Verdict")
	var b strings.Builder
	fmt.Fprintf(&b, "## %s: %d mutants on %s\n\n%s\n|%s\n", module, len(muts), cfgs, columns, strings.Repeat(" --- |", len(cells(columns))))
	counts := map[string]int{}
	for _, i := range order {
		c := muts[i]
		counts[c[verdict]]++
		fmt.Fprintf(&b, "| %s |\n", strings.Join(c, " | "))
	}
	var tally []string
	for _, kv := range strings.Split(countsLine, ", ") {
		v, _, _ := strings.Cut(kv, " ")
		tally = append(tally, fmt.Sprintf("%s %d", v, counts[v]))
	}
	fmt.Fprintf(&b, "\n%s\n", strings.Join(tally, ", "))
	if !hasNegs {
		return b.String()
	}
	b.WriteString("\n| Negative | Constant off | Guard mutants (line verdict) |\n| --- | --- | --- |\n")
	for _, key := range negOrder {
		hits := negs[key]
		slices.SortStableFunc(hits, func(a, b string) int { return leadingInt(a) - leadingInt(b) })
		if len(hits) == 0 {
			hits = []string{"none"}
		}
		fmt.Fprintf(&b, "| %s | %s | %s |\n", key[0], key[1], strings.Join(hits, ", "))
	}
	return b.String()
}

// mutStatus prints each mutation run: its units run, or how it ended.
func (f *fleet) mutStatus(w io.Writer) error {
	runs, over := f.mutRuns()
	if len(runs) == 0 {
		return nil
	}
	fmt.Fprintln(w, "\nmutation runs:")
	for i, r := range runs {
		_, n := f.mutDone(r.ID)
		why := over[i]
		if why == "" {
			why = fmt.Sprintf("%d of %d units run", n, mutUnits)
			faults, _ := filepath.Glob(filepath.Join(f.dir, "mutate", r.ID, "fault-*"))
			for _, file := range faults {
				b, _ := os.ReadFile(file)
				why += fmt.Sprintf("; left to other hosts than %s: %s", strings.TrimPrefix(filepath.Base(file), "fault-"), strings.TrimSpace(string(b)))
			}
		}
		fmt.Fprintf(w, "  %s at %s: %s\n", r.ID, r.Commit[:8], why)
	}
	return nil
}
