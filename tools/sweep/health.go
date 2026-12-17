package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// floorRow is a row of scripts/test-health.tsv: a test lane, where what it produces is read, and the least
// it must produce in a window. Read from the ledger, source is the ledger's lane and what the column summed;
// read from job logs, source is the event of the runs to read and what the regexp whose distinct matches
// count, in the jobs that match jobs.
type floorRow struct {
	lane, workflow, source, jobs, what, unit string
	floor                                    float64
	hours                                    int
}

func readFloors(r io.Reader) ([]floorRow, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var fs []floorRow
	for i, l := range strings.Split(string(b), "\n") {
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		c := strings.Split(l, "\t")
		if len(c) != 8 {
			return nil, fmt.Errorf("line %d has %d fields, not 8", i+1, len(c))
		}
		f := floorRow{lane: c[0], workflow: c[1], source: c[2], jobs: c[3], what: c[4], unit: c[7]}
		var err error
		if f.floor, err = strconv.ParseFloat(c[5], 64); err == nil {
			f.hours, err = strconv.Atoi(c[6])
		}
		if err == nil && f.source != "ledger" {
			if _, err = regexp.Compile(f.jobs); err == nil {
				_, err = regexp.Compile(f.what)
			}
		}
		if err != nil || f.floor <= 0 || f.hours <= 0 || strings.Contains(f.lane, "|") {
			return nil, fmt.Errorf("line %d: its name, floor, window or a pattern is malformed (%v)", i+1, err)
		}
		fs = append(fs, f)
	}
	return fs, nil
}

// laneNames are the ledger's lanes as scripts/test-health.tsv names them.
var laneNames = []string{"hosted", "night", "fleet", "main", "canary"}

// ledgerYield is what f's lane recorded in the window that ends at at. A range with a part that did not
// finish counts nothing: it is swept again whole. Nor does one that ran no seed, whatever time it took.
func ledgerYield(f floorRow, rows []row, at time.Time) (float64, error) {
	sum, known := 0.0, false
	for _, n := range laneNames {
		known = known || n == f.jobs
	}
	if !known {
		return 0, fmt.Errorf("no ledger lane %q", f.jobs)
	}
	for _, r := range rows {
		if laneNames[lane(r.rng)] != f.jobs || r.date.After(at) || !r.date.After(at.Add(-time.Duration(f.hours)*time.Hour)) {
			continue
		}
		if f.what == "caught" {
			if r.result == "caught" {
				sum++
			}
			continue
		}
		if !finished(r) || r.seeds == 0 {
			continue
		}
		switch f.what {
		case "seeds":
			sum += float64(r.seeds)
		case "cpu-hours":
			sum += r.cpuMin / 60
		default:
			return 0, fmt.Errorf("the ledger has no %q to sum", f.what)
		}
	}
	return sum, nil
}

// laneRequests is the most requests one lane's check makes, retries included, so that a lane with nothing to find
// leaves the others their share of the 1,000 an hour a workflow's token has. A lane that produces needed at most 50
// on 2026-12-17.
const laneRequests = 80

// hub reads GitHub's REST API, with at most left requests when left is set.
type hub struct {
	base, repo, token string
	wait              time.Duration
	left              *int
}

var (
	errGone  = errors.New("not found")
	errSpent = errors.New("the lane's requests are spent")
)

func (h hub) get(path string) ([]byte, error) {
	var last error
	for try := range 3 {
		time.Sleep(time.Duration(try) * h.wait)
		if h.left != nil {
			if *h.left == 0 {
				return nil, errSpent
			}
			*h.left--
		}
		req, err := http.NewRequest("GET", h.base+"/repos/"+h.repo+path, nil)
		if err != nil {
			return nil, err
		}
		if h.token != "" {
			req.Header.Set("Authorization", "Bearer "+h.token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			last = err
			continue
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusNotFound:
			return nil, errGone
		case err == nil && resp.StatusCode == http.StatusOK:
			return b, nil
		}
		last = fmt.Errorf("GET %s: HTTP %d", path, resp.StatusCode)
	}
	return nil, last
}

// pageSize is under the 100 GitHub allows: it answers 502, at every try, to 100 jobs of some long gate runs.
const pageSize = 30

// pages calls f with each page of a listing until a page is short.
func (h hub) pages(path string, f func([]byte) (int, error)) error {
	for p := 1; ; p++ {
		b, err := h.get(fmt.Sprintf("%s&per_page=%d&page=%d", path, pageSize, p))
		if err != nil {
			return err
		}
		if n, err := f(b); err != nil || n < pageSize {
			return err
		}
	}
}

// queuedFor is how long before the window a run that ended a job inside it may have been created.
const queuedFor = 36 * time.Hour

// logYield counts the distinct lines, per job, that f's pattern matches in the logs of the jobs that ended in
// the window, whatever any job's conclusion, newest run first. It stops once it has the floor, so a lane with many
// jobs costs few requests, or has made laneRequests; stopped says which, "" when it read every job.
func logYield(f floorRow, h hub, at time.Time) (n float64, stopped string, err error) {
	seen := map[string]bool{}
	left := laneRequests
	h.left = &left
	defer func() {
		if n = float64(len(seen)); errors.Is(err, errSpent) {
			stopped, err = stoppedSpent, nil
		}
	}()
	jobs, line := regexp.MustCompile(f.jobs), regexp.MustCompile(f.what)
	from := at.Add(-time.Duration(f.hours) * time.Hour)
	var runs []int64
	err = h.pages(fmt.Sprintf("/actions/workflows/%s/runs?event=%s&created=%s", f.workflow, f.source,
		url.QueryEscape(from.Add(-queuedFor).UTC().Format(time.RFC3339)+".."+at.UTC().Format(time.RFC3339))), func(b []byte) (int, error) {
		var l struct {
			Runs []struct{ ID int64 } `json:"workflow_runs"`
		}
		err := json.Unmarshal(b, &l)
		for _, r := range l.Runs {
			runs = append(runs, r.ID)
		}
		return len(l.Runs), err
	})
	if err != nil {
		return 0, "", err
	}
	type job struct {
		ID        int64
		Name      string
		Completed *time.Time `json:"completed_at"`
	}
	for _, id := range runs {
		var js []job
		err := h.pages(fmt.Sprintf("/actions/runs/%d/jobs?filter=all", id), func(b []byte) (int, error) {
			var l struct{ Jobs []job }
			err := json.Unmarshal(b, &l)
			js = append(js, l.Jobs...)
			return len(l.Jobs), err
		})
		if err != nil {
			return 0, "", err
		}
		for _, j := range js {
			if j.Completed == nil || !j.Completed.After(from) || j.Completed.After(at) || !jobs.MatchString(j.Name) {
				continue
			}
			b, err := h.get(fmt.Sprintf("/actions/jobs/%d/logs", j.ID))
			if errors.Is(err, errGone) { // cancelled or skipped before it started
				continue
			}
			if err != nil {
				return 0, "", err
			}
			for _, l := range strings.Split(string(b), "\n") {
				// A log line starts with its timestamp.
				if _, text, ok := strings.Cut(strings.TrimRight(l, "\r"), "Z "); ok {
					if m := line.FindString(text); m != "" {
						seen[j.Name+"\n"+m] = true
					}
				}
			}
			if float64(len(seen)) >= f.floor {
				return 0, stoppedFull, nil
			}
		}
	}
	return 0, "", nil
}

// What logYield's count is when it stopped early.
const (
	stoppedFull  = "at least %s"
	stoppedSpent = "%s in its newest jobs, as many as one check reads"
)

func amount(n float64, unit string) string {
	if n < 100 && n != float64(int64(n)) {
		return fmt.Sprintf("%.1f %s", n, unit)
	}
	s := strconv.FormatInt(int64(n), 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s + " " + unit
}

func window(hours int) string {
	if hours > 48 {
		return fmt.Sprintf("in %d days", (hours+12)/24)
	}
	return fmt.Sprintf("in %d hours", hours)
}

var (
	checkedRow = regexp.MustCompile(`(?m)^\| (OK|\*\*LOW\*\*) \| (.+?) \| .+ \| .+ \| (\S+) \|\r?$`)
	checkedOn  = regexp.MustCompile(`^\*\*Last checked: (\d{4}-\d\d-\d\d) `)
)

// health is the body of the Test health issue at at, and the comment to add to it when a lane is below its floor at
// the second daily check in a row, so that one bad day notifies nobody. prev is the body before: its own date and
// table are all that is kept of the last check.
// produced reads a lane; one it cannot read is LOW, since nothing shows that it produced.
func health(floors []floorRow, prev string, at time.Time, owner string, produced func(floorRow) (string, bool, error)) (body, comment string) {
	type was struct{ status, since string }
	before := map[string]was{}
	for _, m := range checkedRow.FindAllStringSubmatch(prev, -1) {
		before[m[2]] = was{m[1], m[3]}
	}
	today, lastDay := at.UTC().Format(time.DateOnly), ""
	if m := checkedOn.FindStringSubmatch(prev); m != nil {
		lastDay = m[1]
	}
	var low, ok, fell []string
	for _, f := range floors {
		got, enough, err := produced(f)
		if err != nil {
			got, enough = "could not be read: "+strings.NewReplacer("|", "/", "\n", " ").Replace(err.Error()), false
		}
		w, status := before[f.lane], "OK"
		if !enough {
			status = "**LOW**"
		}
		since := w.since
		if w.status != status {
			since = today
		}
		least := amount(f.floor, f.unit) + " " + window(f.hours)
		line := fmt.Sprintf("| %s | %s | %s | %s | %s |", status, f.lane, got, least, since)
		if enough {
			ok = append(ok, line)
			continue
		}
		low = append(low, line)
		if since == lastDay && since != today {
			fell = append(fell, fmt.Sprintf("- %s: %s; it must be at least %s. Low since %s.", f.lane, got, least, since))
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**Last checked: %s UTC.** If the date above is more than 2 days old, the watch itself is broken.\n\n", at.UTC().Format("2006-01-02 15:04"))
	if len(low) == 0 {
		fmt.Fprintf(&b, "All %d kinds of automatic test did their usual amount of work.\n", len(floors))
	} else {
		fmt.Fprintf(&b, "**%d of %d kinds of automatic test did less work than they must, or could not be read**, listed first. Until they are back, a bug only they can find goes unnoticed.\n", len(low), len(floors))
	}
	b.WriteString("\n| Status | Test | What it produced | It must produce at least | Since |\n| --- | --- | --- | --- | --- |\n")
	for _, l := range append(low, ok...) {
		b.WriteString(l + "\n")
	}
	b.WriteString("\nWhat a test produced is counted from the results it left (recorded runs, log lines of checks that passed), never from whether its job says \"success\": a job can succeed having tested nothing. LOW means too few results: the job did not run, was cut off, or its checks failed. This text is rewritten every day; a comment here means a test was LOW two days in a row.\n\nThe list and its limits: `scripts/test-health.tsv`.\n")
	if len(fell) > 0 {
		comment = fmt.Sprintf("@%s these automatic tests did less work than they must, two daily checks in a row (%s):\n\n%s\n", owner, today, strings.Join(fell, "\n"))
	}
	return b.String(), comment
}

func runHealth(args []string, stdout io.Writer) error {
	fl := flag.NewFlagSet("health", flag.ContinueOnError)
	atArg := fl.String("at", "", "the time to check at, RFC 3339 (default now)")
	owner := fl.String("owner", os.Getenv("GITHUB_REPOSITORY_OWNER"), "the login a comment mentions")
	commentFile := fl.String("comment", "", "the file to write the comment to, empty when there is none to make")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if fl.NArg() != 3 || *commentFile == "" {
		return errors.New("usage: sweep health -comment file [-at time] [-owner login] floors.tsv ledger.tsv body.md")
	}
	at := time.Now()
	if *atArg != "" {
		var err error
		if at, err = time.Parse(time.RFC3339, *atArg); err != nil {
			return err
		}
	}
	ff, err := os.Open(fl.Arg(0))
	if err != nil {
		return err
	}
	defer ff.Close()
	floors, err := readFloors(ff)
	if err != nil {
		return fmt.Errorf("%s: %v", fl.Arg(0), err)
	}
	// A ledger that cannot be read, whole or in a line, stops no check: its lanes are judged by the rows that can be.
	var rows []row
	ledger, ledgerErr := os.Open(fl.Arg(1))
	if ledgerErr != nil {
		ledgerErr = errors.New("the branch sweep-ledger did not arrive")
	} else {
		defer ledger.Close()
		rows, ledgerErr = readLedger(ledger)
	}
	prev, err := os.ReadFile(fl.Arg(2))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	h := hub{base: os.Getenv("GITHUB_API_URL"), repo: os.Getenv("GITHUB_REPOSITORY"), token: os.Getenv("GH_TOKEN"), wait: 5 * time.Second}
	if h.base == "" {
		h.base = "https://api.github.com"
	}
	body, comment := health(floors, string(prev), at, *owner, func(f floorRow) (string, bool, error) {
		var n float64
		var stopped string
		var err error
		if f.source != "ledger" {
			n, stopped, err = logYield(f, h, at)
		} else if n, err = ledgerYield(f, rows, at); err == nil && n < f.floor {
			err = ledgerErr
		}
		s := amount(n, f.unit)
		if stopped != "" {
			s = fmt.Sprintf(stopped, s)
		}
		return s, n >= f.floor, err
	})
	if err := os.WriteFile(fl.Arg(2), []byte(body), 0o644); err != nil {
		return err
	}
	fmt.Fprint(stdout, body)
	return os.WriteFile(*commentFile, []byte(comment), 0o644)
}
