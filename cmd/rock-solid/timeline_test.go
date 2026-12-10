package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// timelineOf is the UI's timeline document for window over the saved answers at dir, and its status code.
func timelineOf(t *testing.T, dir, window string) (ops.Timeline, int) {
	t.Helper()
	u := testUI(t, "--from", dir, "--kubectl", "none")
	c := &u.poll.c
	u.poll.last = c.collect()
	u.poll.at, u.poll.dir = c.now(), c.fromDir
	w := u.get("GET", "/api/timeline?window="+window)
	var tl ops.Timeline
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &tl); err != nil {
			t.Fatal(err)
		}
	}
	return tl, w.Code
}

// The timeline screen over a support bundle, unpacked or as its tar.gz, puts three nodes'
// recorder events, the audit entries and Kubernetes' events on one UTC axis, oldest first, each
// with its meaning, and tells the incidents in steps; 1 h holds only that hour, a window it does
// not serve is refused, each node's retention is stated, and the support bundle with its redaction.
func TestTimelineScreen(t *testing.T) {
	const dir = "testdata/timeline"
	day, code := timelineOf(t, dir, "24h")
	if code != http.StatusOK {
		t.Fatalf("24h answers %d", code)
	}
	nodes, sources := map[uint32]bool{}, map[string]bool{}
	for i, e := range day.Events {
		if i > 0 && e.At < day.Events[i-1].At || e.Meaning == "" || !strings.HasSuffix(e.At, "Z") {
			t.Fatalf("event %d out of order, in no UTC or with no meaning: %+v", i, e)
		}
		nodes[e.Node], sources[e.Source] = true, true
	}
	if len(nodes) < 4 || len(sources) != 3 || len(day.Incidents) < 2 || !strings.Contains(day.Redaction, "token") || day.Bundle != "rock-solid support-bundle --since 24h" {
		t.Fatalf("nodes %v, sources %v, incidents %+v, bundle %q", nodes, sources, day.Incidents, day.Bundle)
	}
	for _, inc := range day.Incidents {
		if steps := slices.IndexFunc(day.Events, func(e ops.TimelineEvent) bool { return e.Incident == inc.Number }); steps < 0 {
			t.Errorf("incident %d has no steps", inc.Number)
		}
	}
	reach := ""
	for _, r := range day.Recorders {
		reach += r.Text + "\n"
	}
	for _, want := range []string{"node-1's records here start at 2026-12-07 14:00:00 UTC; it keeps 7 days or 2.0 GiB", "node-3 runs with no recorder"} {
		if !strings.Contains(reach, want) {
			t.Errorf("the recorders' reach lacks %q:\n%s", want, reach)
		}
	}
	hour, _ := timelineOf(t, dir, "1h")
	if len(hour.Events) == 0 || len(hour.Events) >= len(day.Events) || hour.Events[0].At < hour.From {
		t.Errorf("1h holds %d of the day's %d events, the first at %s, from %s", len(hour.Events), len(day.Events), hour.Events[0].At, hour.From)
	}
	if _, code := timelineOf(t, dir, "2h"); code != http.StatusBadRequest {
		t.Errorf("a window the UI does not serve answers %d", code)
	}
	tgz := filepath.Join(t.TempDir(), "b.tar.gz")
	if packed, _ := timelineOf(t, packBundle(t, dir, tgz), "24h"); !reflect.DeepEqual(packed, day) {
		t.Errorf("the tar.gz's timeline differs:\n%+v\nnot\n%+v", packed, day)
	}
	body := screenFunc(t, "timelineScreen") + screenFunc(t, "timelineAxis") + screenFunc(t, "evRow")
	for _, want := range []string{"tl.events", "tl.incidents", "inc.text", "ev.meaning", "ev.text", "rr.text", "rr.since", "tl.audit", "tl.kubernetes",
		"tl.bundle", "tl.redaction", "tl.older", "local(ev.at)", "utc(ev.at)", "#timeline/"} {
		if !strings.Contains(body, want) {
			t.Errorf("the timeline screen lacks %s", want)
		}
	}
}

// packBundle writes the unpacked support bundle at dir as the tar.gz at out, as support-bundle writes it.
func packBundle(t *testing.T, dir, out string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	var man ops.BundleManifest
	if err == nil {
		err = json.Unmarshal(b, &man)
	}
	var files []bundleFile
	if err == nil {
		err = fs.WalkDir(os.DirFS(dir), ".", func(p string, e fs.DirEntry, err error) error {
			if err == nil && !e.IsDir() && p != "manifest.json" {
				var data []byte
				data, err = os.ReadFile(filepath.Join(dir, p))
				files = append(files, bundleFile{path: p, data: data})
			}
			return err
		})
	}
	f, ferr := os.Create(out)
	if err == nil {
		err = ferr
	}
	if err == nil {
		_, err = writeBundle(f, &man, files, nil, time.Now())
	}
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	return out
}

// Over a cluster the timeline reads a node's recorder files newest first, as far back as the
// window and ops.MaxRecorderRead bytes reach: the file the limit falls in is read from its end, from
// its first clock line past the cut, and none before it is fetched; a torn last line is left out,
// and the reach says the read was cut and starts at that clock line.
func TestTimelineReadsANodesNewestRecorderFilesWithinItsLimit(t *testing.T) {
	now := time.Date(2026, 12, 8, 9, 30, 0, 0, time.UTC)
	file := func(ago time.Duration, ends time.Time) (recFile, string) {
		from := now.Add(-ago)
		clock := fmt.Sprintf("1 65535 output pass=0 Clock boot=1 raw=1 wall=%d run=1 stalled=0\n", from.UnixMicro())
		text := strings.Repeat(clock, ops.MaxRecorderRead/2/len(clock)+1) + "1001 1 event pass=1 Resumed\n"
		return recFile{Name: from.Format(stemLayout) + traceSuffix, Bytes: int64(len(text)), From: from, Until: ends}, text
	}
	old, oldText := file(3*time.Hour, now.Add(-2*time.Hour))
	mid, midText := file(2*time.Hour, now.Add(-30*time.Minute))
	cur, curText := file(30*time.Minute, now)
	served := map[string]string{"/recorder/" + old.Name: oldText, "/recorder/" + mid.Name: midText, "/recorder/" + cur.Name: curText + "2002 1 ev"}
	list, _ := json.Marshal([]recFile{old, mid, cur, {Name: cur.Name[:len(cur.Name)-len(traceSuffix)] + factsSuffix, From: cur.From, Until: now}})
	served["/recorder"] = string(list)
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(served[r.URL.Path]))
	}))
	defer srv.Close()
	rd, placed := recorderTimeline(t.Context(), srv.Listener.Addr().String(), 2, now.Add(-24*time.Hour))
	if rd.Err != "" || !rd.Cut || !rd.Since.Equal(mid.From) || len(placed) != 2 || placed[0].Record.Name != trace.EvResumed || placed[1].Record.Name != trace.EvResumed {
		t.Fatalf("read %+v, placed %+v", rd, placed)
	}
	if !slices.Equal(asked, []string{"/recorder", "/recorder/" + cur.Name, "/recorder/" + mid.Name}) {
		t.Fatalf("asked for %v", asked)
	}
}

// Review webui5 B4: a node slow to serve its recorder files holds the timeline no longer than its
// deadline, and the requests for a window that come while it is read share that read: the node is
// asked for its files once, and the reach says why they were not read.
func TestTimelineSlowNodeSharesOneBoundedRead(t *testing.T) {
	defer func(d time.Duration) { timelineDeadline = d }(timelineDeadline)
	timelineDeadline = time.Second
	now := time.Now()
	list, _ := json.Marshal([]recFile{{Name: now.Format(stemLayout) + traceSuffix, From: now.Add(-time.Minute), Until: now}})
	var mu sync.Mutex
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.URL.Path)
		mu.Unlock()
		if r.URL.Path == "/recorder" {
			_, _ = w.Write(list)
			return
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	u := testUI(t, "--from", "testdata/timeline", "--kubectl", "none")
	u.poll.c.kubectl = "none"
	u.poll.last, u.poll.at = &ops.Status{Nodes: []ops.NodeStatus{{Node: 1, Addr: srv.Listener.Addr().String(), Read: true, Recorder: ops.Recorder{Dir: "/r"}}}}, now
	start := time.Now()
	answers := make([]*httptest.ResponseRecorder, 3)
	var wg sync.WaitGroup
	for i := range answers {
		wg.Go(func() { answers[i] = u.get("GET", "/api/timeline?window=24h") })
	}
	wg.Wait()
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("the timeline took %s", took)
	}
	for _, a := range answers {
		var tl ops.Timeline
		if err := json.Unmarshal(a.Body.Bytes(), &tl); err != nil || a.Code != http.StatusOK || len(tl.Recorders) != 1 || !strings.Contains(tl.Recorders[0].Text, "took past the 1s") {
			t.Fatalf("answered %d: %s", a.Code, a.Body)
		}
	}
	if len(asked) != 2 {
		t.Fatalf("the node was asked for %v", asked)
	}
}

// A daemon that restarts after its wall clock stepped back an hour opens a file that still sorts
// after the one it wrote before, so the timeline reads the newest file first.
func TestTimelineReadsNewestFileAfterClockStep(t *testing.T) {
	dir := t.TempDir()
	t0 := time.Date(2026, 12, 8, 9, 30, 0, 0, time.UTC)
	for run, at := range []time.Time{t0, t0.Add(-time.Hour)} {
		w := &recWriter{dir: dir, keep: 7 * 24 * time.Hour, bytes: 1 << 30}
		if err := w.write(at, 1, fmt.Appendf(nil, "1 65535 output pass=0 Clock boot=1 raw=1 wall=%d run=%d stalled=0\n", at.UnixMicro(), run+1)); err != nil {
			t.Fatal(err)
		}
		w.close()
	}
	fs, err := recFiles(dir, t0)
	if err != nil {
		t.Fatal(err)
	}
	list, _ := json.Marshal(fs)
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		if r.URL.Path == "/recorder" {
			_, _ = w.Write(list)
			return
		}
		http.ServeFile(w, r, filepath.Join(dir, filepath.Base(r.URL.Path)))
	}))
	defer srv.Close()
	recorderTimeline(t.Context(), srv.Listener.Addr().String(), 1, t0.Add(-24*time.Hour))
	if len(asked) < 2 {
		t.Fatalf("asked for %v", asked)
	}
	first, err := os.ReadFile(filepath.Join(dir, filepath.Base(asked[1])))
	if err != nil || !strings.Contains(string(first), " run=2 ") {
		t.Fatalf("read %v first, holding %q", asked, first)
	}
}

// A node whose older recorder file takes past the deadline still shows its newest file's records,
// and its reach says older files were left unread and why.
func TestTimelineKeepsWhatWasReadBeforeAFailure(t *testing.T) {
	defer func(d time.Duration) { timelineDeadline = d }(timelineDeadline)
	timelineDeadline = time.Second
	now := time.Now().UTC()
	old, cur := now.Add(-2*time.Hour), now.Add(-time.Minute)
	list, _ := json.Marshal([]recFile{
		{Name: old.Format(stemLayout) + traceSuffix, From: old, Until: cur},
		{Name: cur.Format(stemLayout) + traceSuffix, From: cur, Until: now},
	})
	curText := fmt.Sprintf("1 65535 output pass=0 Clock boot=1 raw=1 wall=%d run=1 stalled=0\n1001 1 event pass=1 Resumed\n", cur.UnixMicro())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/recorder":
			_, _ = w.Write(list)
		case "/recorder/" + cur.Format(stemLayout) + traceSuffix:
			http.ServeContent(w, r, "", time.Time{}, strings.NewReader(curText))
		default:
			<-r.Context().Done()
		}
	}))
	defer srv.Close()
	u := testUI(t, "--from", "testdata/timeline", "--kubectl", "none")
	u.poll.c.kubectl = "none"
	u.poll.last, u.poll.at = &ops.Status{Nodes: []ops.NodeStatus{{Node: 1, Addr: srv.Listener.Addr().String(), Read: true, Recorder: ops.Recorder{Dir: "/r"}}}}, now
	a := u.get("GET", "/api/timeline?window=24h")
	var tl ops.Timeline
	if err := json.Unmarshal(a.Body.Bytes(), &tl); err != nil || len(tl.Events) != 1 || len(tl.Recorders) != 1 ||
		!strings.Contains(tl.Recorders[0].Text, "Older files were left unread: they took past the 1s") {
		t.Fatalf("answered %d: %s", a.Code, a.Body)
	}
}

// A file the node deleted between listing and sending it is passed over, not a failure, and an
// older file whose connection drops cuts the read with plain words, not Go's error.
func TestTimelinePassesOverADeletedFile(t *testing.T) {
	now := time.Date(2026, 12, 8, 9, 30, 0, 0, time.UTC)
	name := func(at time.Time) string { return at.Format(stemLayout) + traceSuffix }
	old, mid, cur := now.Add(-3*time.Hour), now.Add(-2*time.Hour), now.Add(-time.Hour)
	list, _ := json.Marshal([]recFile{{Name: name(old), From: old, Until: mid}, {Name: name(mid), From: mid, Until: cur}, {Name: name(cur), From: cur, Until: now}})
	curText := fmt.Sprintf("1 65535 output pass=0 Clock boot=1 raw=1 wall=%d run=1 stalled=0\n1001 1 event pass=1 Resumed\n", cur.UnixMicro())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/recorder":
			_, _ = w.Write(list)
		case "/recorder/" + name(cur):
			http.ServeContent(w, r, "", time.Time{}, strings.NewReader(curText))
		case "/recorder/" + name(mid):
			http.NotFound(w, r)
		default:
			panic(http.ErrAbortHandler)
		}
	}))
	defer srv.Close()
	rd, placed := recorderTimeline(t.Context(), srv.Listener.Addr().String(), 1, now.Add(-24*time.Hour))
	if rd.Err != "" || !rd.Cut || rd.CutBy != "the node stopped answering" || !rd.Since.Equal(cur) || len(placed) != 1 {
		t.Fatalf("read %+v, placed %d", rd, len(placed))
	}
}

// Saved answers' recorder files are the trace files whose names parse, not macOS tar's ._ copies.
func TestTimelineFileSkipsAppleDouble(t *testing.T) {
	if !timelineFile("nodes/1/recorder/20261208T090000.000000Z.trace") || timelineFile("nodes/1/recorder/._20261208T090000.000000Z.trace") {
		t.Fatal("timelineFile takes the wrong files")
	}
}

// Review webui5 B1: the support-bundle command the screen gives for each window runs: its --since parses.
func TestTimelineBundleCommandParsesForEveryWindow(t *testing.T) {
	for w := range timelineWindows {
		tl := (&ops.Status{}).Timeline(ops.TimelineInput{Window: w})
		args := strings.Fields(tl.Bundle)
		i := slices.Index(args, "--since")
		if i < 0 || i+1 >= len(args) {
			t.Errorf("%s: %q names no --since", w, tl.Bundle)
			continue
		}
		if _, err := parseSince(args[i+1], time.Now()); err != nil {
			t.Errorf("%s: %q: %v", w, tl.Bundle, err)
		}
	}
}

// reviewTimeline is the timeline of one node's recorder text over the hour from 09:00 UTC on 2026-12-08.
func reviewTimeline(t *testing.T, text string) ops.Timeline {
	t.Helper()
	p, err := placeRecords(1, map[string][]byte{"20261208T090000.000000Z.trace": []byte(text)})
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	return (&ops.Status{}).Timeline(ops.TimelineInput{Window: "1h", From: from, Until: from.Add(time.Hour), Placed: p})
}

// Review webui5 B2: a restart (the clock line's run changes) and a stall (its stalled field) are
// recorder events, as debug replay reads them, and show on the timeline at their times.
func TestTimelineShowsRestartsAndStalls(t *testing.T) {
	tl := reviewTimeline(t, "1000000000 65535 output pass=0 Clock boot=1000000000 raw=1000000000 wall=1796720400000000 run=1 stalled=0\n"+
		"1000500000 1 event pass=1 PeerLost peer=2.1\n"+
		"2000000000 65535 output pass=0 Clock boot=2000000000 raw=2000000000 wall=1796720460000000 run=2 stalled=0\n"+
		"2100000000 65535 output pass=0 Clock boot=2100000000 raw=2100000000 wall=1796720560000000 run=2 stalled=5000000\n")
	at := map[string]bool{}
	for _, e := range tl.Events {
		at[e.At] = true
	}
	if !at["2026-12-08T09:01:00.000Z"] || !at["2026-12-08T09:02:35.000Z"] && !at["2026-12-08T09:02:40.000Z"] {
		t.Fatalf("the restart at 09:01:00 or the 5 s stall before 09:02:40 is missing: %+v", tl.Events)
	}
}

// Review webui5 B3: a Gap the recorder writes after its own failed disk writes is not records
// overwritten in a ring; its meaning must not say so.
func TestTimelineGapOfFailedRecorderWrites(t *testing.T) {
	tl := reviewTimeline(t, "1000000000 65535 output pass=0 Clock boot=1000000000 raw=1000000000 wall=1796720400000000 run=1 stalled=0\n"+
		"1000500000 65535 output pass=0 Gap lost=12\n")
	if len(tl.Events) != 1 || strings.Contains(tl.Events[0].Meaning, "overwritten") {
		t.Fatalf("the recorder's own Gap reads %+v", tl.Events)
	}
}

// Check webui5: the limit falls in an older file whose read tail holds no clock line; the newest
// file was read whole, so its records show and the reach starts at it, not "the newest file alone
// is past the limit".
func TestTimelineCutInAnOlderFileTailWithNoClockLine(t *testing.T) {
	now := time.Date(2026, 12, 8, 9, 30, 0, 0, time.UTC)
	const resumed = "1001 1 event pass=1 Resumed\n"
	file := func(ago time.Duration, ends time.Time, records int) (recFile, string) {
		from := now.Add(-ago)
		text := fmt.Sprintf("1 65535 output pass=0 Clock boot=1 raw=1 wall=%d run=1 stalled=0\n", from.UnixMicro()) + strings.Repeat(resumed, records)
		return recFile{Name: from.Format(stemLayout) + traceSuffix, Bytes: int64(len(text)), From: from, Until: ends}, text
	}
	mid, midText := file(2*time.Hour, now.Add(-30*time.Minute), 100)
	cur, curText := file(30*time.Minute, now, (ops.MaxRecorderRead-200)/len(resumed))
	list, _ := json.Marshal([]recFile{mid, cur})
	served := map[string]string{"/recorder": string(list), "/recorder/" + mid.Name: midText, "/recorder/" + cur.Name: curText}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(served[r.URL.Path]))
	}))
	defer srv.Close()
	rd, placed := recorderTimeline(t.Context(), srv.Listener.Addr().String(), 2, now.Add(-24*time.Hour))
	if rd.Err != "" || !rd.Cut || !rd.Since.Equal(cur.From) || len(placed) < (ops.MaxRecorderRead-200)/len(resumed) {
		t.Fatalf("read %+v with %d records placed", rd, len(placed))
	}
}
