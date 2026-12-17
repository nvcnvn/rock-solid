package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A workflow scheduled with no row in scripts/test-health.tsv could stop producing unseen.
func TestEveryScheduleHasAFloor(t *testing.T) {
	f, err := os.Open("../../scripts/test-health.tsv")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	floors, err := readFloors(f)
	if err != nil {
		t.Fatal(err)
	}
	logLanes := 0
	has := map[string]bool{"test-health.yml": true} // its own health is the date in the issue
	for _, f := range floors {
		has[f.workflow] = true
		if f.source != "ledger" {
			logLanes++
		}
		if f.workflow != "-" {
			if _, err := os.Stat("../../.github/workflows/" + f.workflow); err != nil {
				t.Errorf("%s: %v", f.lane, err)
			}
		}
		if f.source == "ledger" {
			if _, err := ledgerYield(f, []row{{date: time.Unix(1, 0), result: "ok", rng: 1}}, time.Unix(1, 0)); err != nil {
				t.Errorf("%s: %v", f.lane, err)
			}
		}
	}
	if logLanes*laneRequests > 1000 {
		t.Errorf("%d tests read from job logs, at %d requests each, pass a token's 1,000 an hour: lower laneRequests", logLanes, laneRequests)
	}
	yml, err := filepath.Glob("../../.github/workflows/*.y*ml")
	if err != nil || len(yml) == 0 {
		t.Fatalf("workflows: %v %v", yml, err)
	}
	cron := regexp.MustCompile(`(?m)^\s*-?\s*['"]?cron['"]?\s*:`)
	for _, w := range yml {
		b, err := os.ReadFile(w)
		if err != nil {
			t.Fatal(err)
		}
		if cron.Match(b) && !has[filepath.Base(w)] {
			t.Errorf("%s has a schedule and no row in scripts/test-health.tsv: say what it must produce", w)
		}
	}
}

// From the ledger of 2026-12-04 to 12-16: the night lane's rows, each incomplete with no seed, are LOW from the
// first check, the hosted sweep's on the mornings after it finished next to nothing, and a comment is made once, at the
// second daily check in a row that is LOW: not for one day, nor for a lane that is back, nor for a check run twice.
func TestALaneThatRecordsNothingIsLowTheNextDay(t *testing.T) {
	at := func(day, hour int) time.Time { return time.Date(2026, 12, day, hour, 43, 0, 0, time.UTC) }
	rows := []row{
		{date: at(4, 7), rng: nightBase, jobs: 3, result: "incomplete"},
		{date: at(4, 9), rng: 30, jobs: 6, seeds: 1e6, cpuMin: 60 * 60, result: "ok"},
		{date: at(5, 9), rng: 31, jobs: 6, seeds: 9e5, cpuMin: 60 * 50, result: "incomplete"},
		{date: at(6, 9), rng: 32, jobs: 6, seeds: 9e5, cpuMin: 60 * 50, result: "fail", failures: []string{"TestA@7"}},
		{date: at(7, 9), rng: 33, jobs: 6, seeds: 9e5, cpuMin: 60 * 50, result: "ok"},
	}
	floors := []floorRow{
		{lane: "hosted", source: "ledger", jobs: "hosted", what: "cpu-hours", unit: "CPU-hours", floor: 24, hours: 26},
		{lane: "night", source: "ledger", jobs: "night", what: "seeds", unit: "seeds", floor: 50000, hours: 26},
	}
	body := ""
	for _, want := range []struct {
		day           int
		hosted, night string
		comment       string
	}{
		{5, "| OK | hosted | 60 CPU-hours | 24 CPU-hours in 26 hours | 2026-12-05 |", "| **LOW** | night | 0 seeds | 50,000 seeds in 26 hours | 2026-12-05 |", ""},
		{6, "| **LOW** | hosted | 0 CPU-hours | 24 CPU-hours in 26 hours | 2026-12-06 |", "| **LOW** | night | 0 seeds | 50,000 seeds in 26 hours | 2026-12-05 |", "@owner these automatic tests did less work than they must, two daily checks in a row (2026-12-06):\n\n- night: 0 seeds; it must be at least 50,000 seeds in 26 hours. Low since 2026-12-05.\n"},
		{7, "| OK | hosted | 50 CPU-hours | 24 CPU-hours in 26 hours | 2026-12-07 |", "| **LOW** | night | 0 seeds | 50,000 seeds in 26 hours | 2026-12-05 |", ""},
		{8, "| OK | hosted | 50 CPU-hours | 24 CPU-hours in 26 hours | 2026-12-07 |", "| **LOW** | night | 0 seeds | 50,000 seeds in 26 hours | 2026-12-05 |", ""},
	} {
		var comment string
		body, comment = health(floors, body, at(want.day, 1), "owner", func(f floorRow) (string, bool, error) {
			n, err := ledgerYield(f, rows, at(want.day, 1))
			return amount(n, f.unit), n >= f.floor, err
		})
		for _, l := range []string{want.hosted, want.night, fmt.Sprintf("Last checked: 2026-12-%02d 01:43 UTC", want.day)} {
			if !strings.Contains(body, l) {
				t.Errorf("12-%02d: the body lacks %q:\n%s", want.day, l, body)
			}
		}
		if comment != want.comment {
			t.Errorf("12-%02d: the comment is %q, want %q", want.day, comment, want.comment)
		}
		if _, again := health(floors, body, at(want.day, 2), "owner", func(floorRow) (string, bool, error) { return "", false, nil }); again != "" {
			t.Errorf("12-%02d: a second check of one day is taken for the next day's: %q", want.day, again)
		}
		if strings.Index(body, "**LOW** | night") > strings.Index(body, "| OK |") && strings.Contains(body, "| OK |") {
			t.Errorf("12-%02d: a lane that is OK comes before one that is LOW", want.day)
		}
	}
	body, _ = health(floors[:1], body, at(9, 1), "owner", func(floorRow) (string, bool, error) { return "", true, fmt.Errorf("HTTP 500 | x") })
	if !strings.Contains(body, "| **LOW** | hosted | could not be read: HTTP 500 / x |") {
		t.Errorf("a lane that cannot be read is not LOW:\n%s", body)
	}
}

// A job's log counts by the results in it: a job that says success with none counts nothing, a failed one counts
// what it passed, and one cancelled before it started has no log.
func TestALogsYieldIsItsResultLines(t *testing.T) {
	at := time.Date(2026, 12, 16, 1, 43, 0, 0, time.UTC)
	jobs := []map[string]any{
		{"id": 1, "name": "deep (a)", "conclusion": "success", "completed_at": at.Add(-time.Hour)},
		{"id": 2, "name": "deep (b)", "conclusion": "failure", "completed_at": at.Add(-time.Hour)},
		{"id": 3, "name": "deep (c)", "conclusion": "cancelled", "completed_at": at.Add(-time.Hour)},
		{"id": 4, "name": "deep (d)", "conclusion": "success", "completed_at": at.Add(-30 * time.Hour)},
		{"id": 5, "name": "plan", "conclusion": "success", "completed_at": at.Add(-time.Hour)},
		{"id": 6, "name": "deep (e)", "conclusion": nil, "completed_at": nil},
	}
	logs := map[string]string{
		"1": "2026-12-16T00:00:00.1Z nothing to check\n",
		"2": "2026-12-16T00:00:00.1Z ok   m/deep.cfg: 5 states\r\n2026-12-16T00:00:01.1Z ok   m/deep.cfg: 5 states\n2026-12-16T00:00:02.1Z ok   m/deep-b.cfg: 5 states\n2026-12-16T00:00:02.1Z FAIL m/deep-c.cfg: x\n",
		"4": "2026-12-16T00:00:00.1Z ok   m/old.cfg: 5 states\n",
		"5": "2026-12-16T00:00:00.1Z ok   m/plan.cfg: 5 states\n",
	}
	failing := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/repos/o/r/actions/")
		switch {
		case failing:
			http.Error(w, "no", 500)
		case p == "workflows/models.yml/runs" && r.URL.Query().Get("event") == "schedule":
			fmt.Fprint(w, `{"workflow_runs":[{"id":9}]}`)
		case p == "runs/9/jobs":
			json.NewEncoder(w).Encode(map[string]any{"jobs": jobs})
		default:
			l, ok := logs[strings.TrimSuffix(strings.TrimPrefix(p, "jobs/"), "/logs")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, l)
		}
	}))
	defer srv.Close()
	h := hub{base: srv.URL, repo: "o/r"}
	f := floorRow{workflow: "models.yml", source: "schedule", jobs: "^deep ", what: `^ok +\S+:`, floor: 5, hours: 26}
	if n, stopped, err := logYield(f, h, at); n != 2 || stopped != "" || err != nil {
		t.Errorf("counted %v (stopped: %q), %v, want 2", n, stopped, err)
	}
	f.floor = 2
	if n, stopped, err := logYield(f, h, at); n != 2 || stopped != stoppedFull || err != nil {
		t.Errorf("counted %v (stopped: %q), %v, want 2 and a stop", n, stopped, err)
	}
	failing = true
	if _, _, err := logYield(f, h, at); err == nil {
		t.Error("a GitHub that answers 500 reads as a lane that produced nothing")
	}
}

// A ledger that cannot be read, in a line or whole, shows no lane producing: its lanes read LOW and say why, the report is
// still written, and the second day notifies. A lane whose readable rows reach its floor is OK.
func TestALedgerThatCannotBeReadIsReportedLow(t *testing.T) {
	dir := t.TempDir()
	file := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := row{date: time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC), commit: "c", rng: 100, seeds: 1000, jobs: 1, cpuMin: 6000, result: "ok"}.String()
	floors := file("floors.tsv", "hosted lane\tsweep.yml\tledger\thosted\tcpu-hours\t24\t26\tCPU-hours\n")
	body, comment := file("body.md", ""), filepath.Join(dir, "comment.md")
	check := func(at, ledger string) error {
		return run([]string{"health", "-comment", comment, "-at", at, "-owner", "o", floors, file("ledger.tsv", ledger), body}, nil, &bytes.Buffer{})
	}
	if err := check("2026-12-17T01:43:00Z", good+"\n"); err != nil {
		t.Fatal(err)
	}
	cut := "2026-12-17T09:00:00Z\tc\t53687"
	if err := check("2026-12-17T02:43:00Z", cut+"\n"+good+"\n"); err != nil {
		t.Fatal(err)
	} else if b, _ := os.ReadFile(body); !strings.Contains(string(b), "| OK | hosted lane | 100 CPU-hours |") {
		t.Errorf("a line cut short hides the rows that can be read:\n%s", b)
	}
	if err := check("2026-12-18T01:43:00Z", good+"\n"+cut); err != nil {
		t.Errorf("the check stops at a truncated ledger: %v", err)
	}
	if b, _ := os.ReadFile(body); !strings.Contains(string(b), "| **LOW** | hosted lane | could not be read: ledger line 2 has 3 fields") {
		t.Errorf("with a truncated ledger the issue reads\n%s", b)
	}
	if err := run([]string{"health", "-comment", comment, "-at", "2026-12-19T01:43:00Z", "-owner", "o", floors, filepath.Join(dir, "none.tsv"), body}, nil, &bytes.Buffer{}); err != nil {
		t.Errorf("the check stops without a ledger: %v", err)
	}
	b, _ := os.ReadFile(body)
	c, _ := os.ReadFile(comment)
	if !strings.Contains(string(b), "| **LOW** | hosted lane | could not be read: the branch") || !strings.Contains(string(c), "hosted lane") {
		t.Errorf("without a ledger the issue reads\n%s\nand the comment is %q", b, c)
	}
}

// A workflow's token has 1,000 requests an hour. The 122 gates of the 4.5 days to 2026-12-17 ran 1,203 seeds jobs: had they
// passed no fresh seeds, that lane alone is LOW, and the lanes read after it still read what they produced.
func TestOneSilentLaneLeavesTheOthersReadable(t *testing.T) {
	at := time.Date(2026, 12, 17, 1, 43, 0, 0, time.UTC)
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests++; requests > 1000 {
			http.Error(w, "API rate limit exceeded", http.StatusForbidden)
			return
		}
		job := func(id, name string) string {
			return fmt.Sprintf(`{"id":%s,"name":%q,"completed_at":%q}`, id, name, at.Add(-time.Hour).Format(time.RFC3339))
		}
		p := strings.Split(strings.TrimPrefix(r.URL.Path, "/repos/o/r/actions/"), "/")
		switch {
		case p[0] == "workflows" && p[1] == "gate.yml":
			var rs []string
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
			for i := (page - 1) * per; i < min(page*per, 122); i++ {
				rs = append(rs, fmt.Sprintf(`{"id":%d}`, 1000+i))
			}
			fmt.Fprintf(w, `{"workflow_runs":[%s]}`, strings.Join(rs, ","))
		case p[0] == "workflows":
			fmt.Fprint(w, `{"workflow_runs":[{"id":1}]}`)
		case p[0] == "runs" && p[1] == "1":
			fmt.Fprintf(w, `{"jobs":[%s]}`, job("1", "posix"))
		case p[0] == "runs":
			var js []string
			for i := range 10 {
				js = append(js, job(fmt.Sprintf("%s%d", p[1], i), fmt.Sprintf("seeds (%d)", i)))
			}
			fmt.Fprintf(w, `{"jobs":[%s]}`, strings.Join(js, ","))
		case p[1] == "1":
			fmt.Fprint(w, "2026-12-17T00:00:00.1Z == posix suites passed: a\n")
		default:
			fmt.Fprint(w, "2026-12-17T00:00:00.1Z units in 3 s\n")
		}
	}))
	defer srv.Close()
	h := hub{base: srv.URL, repo: "o/r"}
	body, _ := health([]floorRow{
		{lane: "gate", workflow: "gate.yml", source: "push", jobs: "^seeds ", what: "^ok .* fresh seeds", unit: "batches", floor: 100, hours: 72},
		{lane: "posix", workflow: "posix.yml", source: "schedule", jobs: "^posix$", what: "^== posix suites passed", unit: "suites", floor: 1, hours: 26},
	}, "", at, "o", func(f floorRow) (string, bool, error) {
		n, stopped, err := logYield(f, h, at)
		return strings.ReplaceAll(stopped, "%s", amount(n, f.unit)), n >= f.floor, err
	})
	if !strings.Contains(body, "| **LOW** | gate | 0 batches in its newest jobs, as many as one check reads |") || !strings.Contains(body, "| OK | posix |") {
		t.Errorf("after %d requests the issue reads\n%s", requests, body)
	}
}

// A lane whose finished parts ran no seed produced nothing, whatever time they took.
func TestFinishedPartsWithNoSeedsAreNoYield(t *testing.T) {
	at := time.Date(2026, 12, 17, 1, 43, 0, 0, time.UTC)
	f := floorRow{source: "ledger", jobs: "hosted", what: "cpu-hours", floor: 24, hours: 26}
	var rows []row
	for i := range 48 {
		rows = append(rows, row{date: at.Add(-time.Hour), rng: 100 + i, jobs: 1, cpuMin: 32, result: "ok"})
	}
	if n, err := ledgerYield(f, rows, at); n >= f.floor || err != nil {
		t.Errorf("48 parts that ran 0 seeds read as %v CPU-hours (%v), at or over the floor of %v", n, err, f.floor)
	}
}

// The check itself, not only health, holds a lane to its floor: at it OK, just under it LOW, and a floor of 0, which
// nothing can miss, is refused.
func TestTheCheckHoldsALaneToItsFloor(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 12, 17, 1, 43, 0, 0, time.UTC)
	for _, c := range []struct {
		seeds  int64
		floor  string
		status string
	}{{50000, "50000", "| OK |"}, {49999, "50000", "| **LOW** |"}, {0, "0", ""}} {
		file := func(name, body string) string {
			p := filepath.Join(dir, name)
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			return p
		}
		var out bytes.Buffer
		err := run([]string{"health", "-comment", filepath.Join(dir, "c.md"), "-at", at.Format(time.RFC3339),
			file("f.tsv", "lane\t-\tledger\tnight\tseeds\t"+c.floor+"\t26\tseeds\n"),
			file("l.tsv", row{date: at.Add(-time.Hour), commit: "c", rng: nightBase, seeds: c.seeds, jobs: 1, cpuMin: 1, result: "ok"}.String()+"\n"),
			file("b.md", "")}, nil, &out)
		if (c.status == "") != (err != nil) || !strings.Contains(out.String(), c.status) {
			t.Errorf("%d seeds against a floor of %s: %v\n%s", c.seeds, c.floor, err, out.String())
		}
	}
}

// GitHub answers 502 after 10 s, at every try, to 100 jobs a page of some gate runs (47496621731 has 128), and answers
// 30 a page: a lane whose results are all there is not LOW for it.
func TestAJobListingTooLongForGitHubIsStillRead(t *testing.T) {
	at := time.Date(2026, 12, 6, 1, 43, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		switch {
		case strings.HasSuffix(r.URL.Path, "/runs"):
			fmt.Fprint(w, `{"workflow_runs":[{"id":9}]}`)
		case strings.HasSuffix(r.URL.Path, "/jobs") && per > 50:
			http.Error(w, "Server Error", http.StatusBadGateway)
		case strings.HasSuffix(r.URL.Path, "/jobs"):
			var js []string
			for i := (page - 1) * per; i < min(page*per, 128); i++ {
				js = append(js, fmt.Sprintf(`{"id":%d,"name":"seeds (%d)","completed_at":%q}`, i+1, i, at.Add(-time.Hour).Format(time.RFC3339)))
			}
			fmt.Fprintf(w, `{"jobs":[%s]}`, strings.Join(js, ","))
		default:
			fmt.Fprint(w, "2026-12-05T08:00:00.1Z ok internal/x TestX: part 0/1 of 30 fresh seeds from 7 in 1 s\n2026-12-05T08:00:01.1Z ok internal/x TestY: part 0/1 of 30 fresh seeds from 7 in 1 s\n")
		}
	}))
	defer srv.Close()
	f := floorRow{workflow: "gate.yml", source: "push", jobs: "^seeds ", what: `^ok .* fresh seeds from \d+`, floor: 100, hours: 72}
	if n, _, err := logYield(f, hub{base: srv.URL, repo: "o/r"}, at); n < f.floor || err != nil {
		t.Errorf("a run of 128 jobs that each passed two batches reads as %v (%v)", n, err)
	}
}
