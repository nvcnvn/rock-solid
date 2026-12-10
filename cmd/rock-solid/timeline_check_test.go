package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

// recAt opens one file per restart at each of ats in dir, a line each.
func recAt(t *testing.T, dir string, keep time.Duration, limit int64, ats ...time.Time) {
	t.Helper()
	for _, at := range ats {
		w := &recWriter{dir: dir, keep: keep, bytes: limit}
		if err := w.write(at, 0, []byte(strings.Repeat("x", 99)+"\n")); err != nil {
			t.Fatal(err)
		}
		w.close()
	}
}

func traceFiles(t *testing.T, dir string, now time.Time) []recFile {
	t.Helper()
	fs, err := recFiles(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(fs, func(f recFile) bool { return !strings.HasSuffix(f.Name, traceSuffix) })
}

// Repeated steps back, a step forward and a step back again: names never nest, sort in write
// order, and each reads back its opening time; each file ends where the next opened.
func TestCheckRepeatedStepsKeepOrderAndOpeningTimes(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	h := func(n float64) time.Time { return t0.Add(time.Duration(n * float64(time.Hour))) }
	ats := []time.Time{h(0), h(-1), h(-2), h(-1.5), h(1), h(0.5), h(0.5), h(3)}
	dir := t.TempDir()
	recAt(t, dir, 365*24*time.Hour, 1<<30, ats...)
	fs := traceFiles(t, dir, h(3))
	if len(fs) != len(ats) {
		t.Fatalf("%d files for %d opens: %v", len(fs), len(ats), fs)
	}
	for i, f := range fs {
		if strings.Count(f.stem, "-") > 1 || !f.From.Equal(ats[i]) {
			t.Fatalf("file %d %s from %s, want opened %s", i, f.Name, f.From, ats[i])
		}
		if i+1 < len(fs) && !f.Until.Equal(ats[i+1]) {
			t.Fatalf("file %d %s until %s, want %s", i, f.Name, f.Until, ats[i+1])
		}
		if !timelineFile("nodes/1/recorder/" + f.Name) {
			t.Fatalf("a bundle's %s is not a timeline file", f.Name)
		}
	}
	if strings.Contains(fs[len(fs)-1].stem, "-") || !strings.Contains(fs[len(fs)-2].stem, "-") {
		t.Fatalf("after the forward step the name is ordinary: %v", fs[len(fs)-2:])
	}
}

// Past -recorder-bytes after a step back, the oldest written files go first, not the oldest by
// opening time.
func TestCheckBytesPruneOldestWrittenAfterStepBack(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	ats := []time.Time{t0, t0.Add(time.Hour), t0.Add(-3 * time.Hour), t0.Add(-2 * time.Hour), t0.Add(-time.Hour)}
	dir := t.TempDir()
	recAt(t, dir, 365*24*time.Hour, 300, ats...)
	fs := traceFiles(t, dir, t0)
	var got []time.Time
	for _, f := range fs {
		got = append(got, f.From)
	}
	if !slices.EqualFunc(got, ats[1:], time.Time.Equal) {
		t.Fatalf("300 bytes of 100-byte files kept those opened %v, want the last four written %v", got, ats[1:])
	}
}

// After a one-hour step back -recorder-keep ages files by where the next one opened, and a support
// bundle's window (a file ending before from is left out) takes only the files that reach it.
func TestCheckKeepAndBundleWindowAfterStepBack(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	var ats []time.Time
	for i := range 6 {
		ats = append(ats, t0.Add(time.Duration(i)*time.Hour))
	}
	back := t0.Add(5*time.Hour - 30*time.Minute)
	for i := range 6 {
		ats = append(ats, back.Add(time.Duration(i)*time.Hour))
	}
	dir := t.TempDir()
	recAt(t, dir, 3*time.Hour, 1<<30, ats...)
	now := ats[len(ats)-1]
	fs := traceFiles(t, dir, now)
	for _, f := range fs {
		if f.Until.Before(now.Add(-3 * time.Hour)) {
			t.Fatalf("%s ended %s, before the 3 h keep, still held", f.Name, f.Until)
		}
	}
	if len(fs) != 5 {
		t.Fatalf("a 3 h keep holds %d files: %v", len(fs), fs)
	}
	var window []string
	for _, f := range fs {
		if !f.Until.Before(now.Add(-time.Hour)) {
			window = append(window, f.Name)
		}
	}
	if len(window) != 3 {
		t.Fatalf("a last-hour bundle takes %v", window)
	}
}

// Files written while the wall clock ran a year ahead are retired after it is set right, one more
// each time a file opens: the newest of them ends where the first file after the step opened.
func TestCheckFilesWrittenAheadAgeAfterTheStepBack(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	ahead := t0.Add(365 * 24 * time.Hour)
	var ats []time.Time
	for i := range 5 {
		ats = append(ats, ahead.Add(time.Duration(i)*time.Hour))
	}
	for i := range 24 {
		ats = append(ats, t0.Add(time.Duration(i)*time.Hour))
	}
	dir := t.TempDir()
	recAt(t, dir, 5*time.Hour, 1<<30, ats...)
	if fs := traceFiles(t, dir, ats[len(ats)-1]); len(fs) > 7 {
		t.Fatalf("a 5 h keep holds %d hourly files a day after the clock was set right", len(fs))
	}
}

// Old-format names read as before: each its own opening time, ends where the next opened.
func TestCheckOldNamesReadAsBefore(t *testing.T) {
	for _, s := range []string{"20261208T090000.000000Z", "20261208T100000.123456Z"} {
		at, err := stemFrom(s)
		want, _ := time.Parse(stemLayout, s)
		if err != nil || !at.Equal(want) || !timelineFile("nodes/2/recorder/"+s+traceSuffix) {
			t.Fatalf("%s reads %s, %v", s, at, err)
		}
	}
	for _, s := range []string{"20261208T090000.000000Z-x", "x-20261208T090000.000000Z", "20261208T090000.000000Z-20261208T090000.000000Z-20261208T090000.000000Z", ""} {
		if _, err := stemFrom(s); err == nil {
			t.Fatalf("%q parses", s)
		}
	}
}

// serveFiles serves list and texts by name as a node's admin port serves its recorder.
func serveFiles(t *testing.T, list []recFile, texts map[string]string) string {
	t.Helper()
	b, _ := json.Marshal(list)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/recorder" {
			_, _ = w.Write(b)
			return
		}
		text, ok := texts[strings.TrimPrefix(r.URL.Path, "/recorder/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(text))
	}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

func clockText(at time.Time, run int) string {
	return fmt.Sprintf("1 65535 output pass=0 Clock boot=1 raw=1 wall=%d run=%d stalled=0\n1001 1 event pass=1 Resumed\n", at.UnixMicro(), run)
}

// After a step back, a file that ended before the window by its name's successor does not stop the
// walk: an older file still reaching into the window is read.
func TestCheckWalkPassesOverAFileEndedBeforeTheWindow(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	z, a, b := t0, t0.Add(30*time.Minute), t0.Add(-30*time.Minute)
	bName := a.Add(time.Microsecond).Format(stemLayout) + "-" + b.Format(stemLayout) + traceSuffix
	now := t0.Add(45 * time.Minute)
	list := []recFile{
		{Name: z.Format(stemLayout) + traceSuffix, From: z, Until: a},
		{Name: a.Format(stemLayout) + traceSuffix, From: a, Until: b},
		{Name: bName, From: b, Until: now},
	}
	addr := serveFiles(t, list, map[string]string{list[0].Name: clockText(z.Add(time.Minute), 1), list[1].Name: clockText(a.Add(time.Minute), 2), bName: clockText(b.Add(time.Minute), 3)})
	rd, placed := recorderTimeline(t.Context(), addr, 1, t0.Add(15*time.Minute))
	var walls []time.Time
	for _, p := range placed {
		walls = append(walls, time.UnixMicro(p.Wall).UTC())
	}
	if rd.Err != "" || !slices.ContainsFunc(walls, func(w time.Time) bool { return !w.Before(z) && w.Before(a) }) {
		t.Fatalf("read %+v placed %v, want the file opened %s, which ran to %s", rd, walls, z, a)
	}
}

// A read cut in an older-named file after a step back reaches back to the newer-named file's
// opening, which is earlier than the cut point.
func TestCheckCutReachAfterStepBack(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 9, 30, 0, 0, time.UTC)
	a, b := t0, t0.Add(-time.Hour)
	bName := a.Add(time.Microsecond).Format(stemLayout) + "-" + b.Format(stemLayout) + traceSuffix
	var big strings.Builder
	for i := 0; big.Len() < ops.MaxRecorderRead; i++ {
		big.WriteString(clockText(a.Add(time.Duration(i)*time.Millisecond), 1))
	}
	list := []recFile{
		{Name: a.Format(stemLayout) + traceSuffix, From: a, Until: b},
		{Name: bName, From: b, Until: t0},
	}
	addr := serveFiles(t, list, map[string]string{list[0].Name: big.String(), bName: clockText(b.Add(time.Minute), 2)})
	rd, placed := recorderTimeline(t.Context(), addr, 1, t0.Add(-24*time.Hour))
	if rd.Err != "" || !rd.Cut || len(placed) == 0 {
		t.Fatalf("read %+v, placed %d", rd, len(placed))
	}
	for _, p := range placed {
		if at := time.UnixMicro(p.Wall).UTC(); at.Before(rd.Since) {
			t.Fatalf("the reach starts at %s, after a record placed at %s", rd.Since, at)
		}
	}
}
