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

// mutRun is a queued spec mutation run, d/mutate/<ID>/run.json.
type mutRun struct {
	ID, Model, Commit string
	Cfgs              []string
}

// mutPart is a slice of a spec mutation run: specmut -part Part/Parts of its model.
type mutPart struct {
	Run, Model  string
	Cfgs        []string
	Part, Parts int
}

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
	modelName = regexp.MustCompile(`^[a-z0-9_-]+$`)
	cfgName   = regexp.MustCompile(`^[A-Za-z0-9_.-]+\.cfg$`)
)

// queueMut queues a spec mutation run of model at the ref, on cfgs or its ci configurations.
func (f *fleet) queueMut(ctx context.Context, model string, cfgs []string) error {
	model = strings.TrimPrefix(strings.TrimSuffix(model, "/"), "models/")
	if !modelName.MatchString(model) {
		return fmt.Errorf("no model %q", model)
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
	r := mutRun{ID: model + "-" + time.Now().Format("20060102-150405"), Model: model, Commit: strings.TrimSpace(string(b)), Cfgs: cfgs}
	for _, file := range append([]string{model + ".tla"}, cfgs...) {
		if file != model+".tla" && !cfgName.MatchString(file) {
			return fmt.Errorf("no configuration %q", file)
		}
		if _, err := f.git(ctx, f.repo, nil, "cat-file", "-e", r.Commit+":models/"+model+"/"+file); err != nil {
			return err
		}
	}
	if _, err := f.git(ctx, f.repo, nil, "cat-file", "-e", r.Commit+":scripts/mutate-part.sh"); err != nil {
		return fmt.Errorf("%s predates the fleet's mutation slices: %v", r.Commit[:12], err)
	}
	dir := filepath.Join(f.dir, "mutate", r.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, _ = json.Marshal(r)
	if err := os.WriteFile(filepath.Join(dir, "run.json"), b, 0o644); err != nil {
		return err
	}
	fmt.Printf("queued %s at %s; its report will be %s\n", r.ID, r.Commit[:12], filepath.Join(dir, "report.md"))
	return nil
}

// mutRuns is every run in d/mutate, oldest first, and whether each is over: reported or failed.
func (f *fleet) mutRuns() (runs []mutRun, over []string, err error) {
	files, _ := filepath.Glob(filepath.Join(f.dir, "mutate", "*", "run.json"))
	slices.Sort(files)
	for _, file := range files {
		var r mutRun
		b, err := os.ReadFile(file)
		if err == nil {
			err = json.Unmarshal(b, &r)
		}
		if err != nil {
			return nil, nil, err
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
	return runs, over, nil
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

// startMut starts on h a slice of the oldest queued mutation run that has one to give, and reports
// whether it did.
func (f *fleet) startMut(ctx context.Context, h host, st *hostState, cores int, mem float64) (bool, error) {
	// Each TLC run takes a 2 GB heap (scripts/specmut.sh) and the JVM around it.
	n := min(cores, int((mem-1)/2.5))
	if n < 1 {
		return false, nil
	}
	runs, over, err := f.mutRuns()
	if err != nil {
		return false, err
	}
	for i, r := range runs {
		if over[i] != "" {
			continue
		}
		done, _ := f.mutDone(r.ID)
		var running, heldElse [mutUnits]bool
		for name, s := range f.state {
			if c := s.Chunk; c != nil && c.Mut != nil && c.Mut.Run == r.ID {
				for _, u := range partUnits(c.Mut.Part, c.Mut.Parts) {
					running[u] = true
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
		k, parts, ok := pickPart(&done, &running, &heldElse, held, mutWidth(n))
		if !ok {
			continue
		}
		c := &chunk{Commit: r.Commit, Jobs: n, MemGB: 2.5 * float64(n), Started: time.Now(),
			Mut: &mutPart{Run: r.ID, Model: r.Model, Cfgs: r.Cfgs, Part: k, Parts: parts}}
		c.ID = fmt.Sprintf("%s-%s-p%dof%d-%d", h.name, r.ID, k, parts, c.Started.Unix())
		name := fmt.Sprintf("mutate %s part %d/%d", r.Model, k, parts)
		command := fmt.Sprintf("env PART=%d/%d JOBS=%d WORKERS=1 scripts/mutate-part.sh %s", k, parts, n,
			strings.Join(append([]string{r.Model}, r.Cfgs...), " "))
		if err := f.launch(ctx, h, st, c, name, command); err != nil {
			return false, err
		}
		st.Swept, st.Held = false, nil
		logf("%s: started chunk %s: mutation run %s part %d/%d at %s on %d cores", h.name, c.ID, r.ID, k, parts, r.Commit[:12], n)
		return true, nil
	}
	return false, nil
}

// finishMut keeps the table of a slice that ran to its end in its run's directory, and writes the
// run's report once every unit has run. A slice that failed fails its run, as every slice would.
func (f *fleet) finishMut(c *chunk, local string) (string, error) {
	dir := filepath.Join(f.dir, "mutate", c.Mut.Run)
	meta, _ := os.ReadFile(filepath.Join(local, "meta"))
	if m := strings.Fields(string(meta)); len(m) != 3 || m[2] != "0" {
		why := fmt.Sprintf("slice %s exited %q, kept in %s (specmut.log)", c.ID, m, local)
		os.WriteFile(filepath.Join(dir, "failed"), []byte(why+"\n"), 0o644)
		return "mut-fail", errors.New(why)
	}
	table, err := os.ReadFile(filepath.Join(local, "specmut.md"))
	if err != nil {
		return "mut-fail", err
	}
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("p%dof%d.md", c.Mut.Part, c.Mut.Parts)), table, 0o644); err != nil {
		return "mut-fail", err
	}
	if _, n := f.mutDone(c.Mut.Run); n == mutUnits {
		files, _ := filepath.Glob(filepath.Join(dir, "p*of*.md"))
		var tables []string
		for _, file := range files {
			b, err := os.ReadFile(file)
			if err != nil {
				return "mut-fail", err
			}
			tables = append(tables, string(b))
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

// mergeTables joins the tables specmut printed for each part of one run into the table one run
// over every mutant prints: mutants by line, the verdicts counted, and each negative configuration's
// guard mutants gathered from every part.
func mergeTables(tables []string) string {
	var head string
	var muts [][]string
	negs := map[[2]string][]string{}
	var negOrder [][2]string
	for _, t := range tables {
		inNegs := false
		for _, l := range strings.Split(t, "\n") {
			switch {
			case strings.HasPrefix(l, "## ") && head == "":
				head = l
			case strings.HasPrefix(l, "| Negative "):
				inNegs = true
			case !strings.HasPrefix(l, "| ") || strings.HasPrefix(l, "| --- ") || strings.HasPrefix(l, "| Action "):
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
				if c := cells(l); len(c) == 7 {
					muts = append(muts, c)
				}
			}
		}
	}
	slices.SortStableFunc(muts, func(a, b []string) int { return leadingInt(a[1]) - leadingInt(b[1]) })
	module, cfgs, _ := strings.Cut(strings.TrimPrefix(head, "## "), ": ")
	if _, on, ok := strings.Cut(cfgs, " mutants on "); ok {
		cfgs = on
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## %s: %d mutants on %s\n\n", module, len(muts), cfgs)
	b.WriteString("| Action | Guard | Mutant | Verdict | By | Configuration | s |\n| --- | --- | --- | --- | --- | --- | --- |\n")
	counts := map[string]int{}
	for _, c := range muts {
		counts[c[3]]++
		fmt.Fprintf(&b, "| %s |\n", strings.Join(c, " | "))
	}
	fmt.Fprintf(&b, "\nKILLED %d, ERROR %d, SURVIVED %d, TIMEOUT %d\n", counts["KILLED"], counts["ERROR"], counts["SURVIVED"], counts["TIMEOUT"])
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
	runs, over, err := f.mutRuns()
	if err != nil || len(runs) == 0 {
		return err
	}
	fmt.Fprintln(w, "\nmutation runs:")
	for i, r := range runs {
		_, n := f.mutDone(r.ID)
		why := over[i]
		if why == "" {
			why = fmt.Sprintf("%d of %d units run", n, mutUnits)
		}
		fmt.Fprintf(w, "  %s at %s: %s\n", r.ID, r.Commit[:8], why)
	}
	return nil
}
