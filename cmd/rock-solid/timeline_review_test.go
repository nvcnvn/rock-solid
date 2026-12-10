package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// After the wall clock steps back an hour and the daemon restarts, the node's reach starts no later
// than the oldest record the timeline places: the file opened after the step is named after the
// one before it, but its records are an hour older.
func TestTimelineReachStartsAtTheOldestRecordAfterClockStep(t *testing.T) {
	dir := t.TempDir()
	t0 := time.Date(2026, 12, 8, 9, 30, 0, 0, time.UTC)
	for run, at := range []time.Time{t0, t0.Add(-time.Hour)} {
		w := &recWriter{dir: dir, keep: 7 * 24 * time.Hour, bytes: 1 << 30}
		text := fmt.Appendf(nil, "1 65535 output pass=0 Clock boot=1 raw=1 wall=%d run=%d stalled=0\n1001 1 event pass=1 Resumed\n", at.UnixMicro(), run+1)
		if err := w.write(at, 1, text); err != nil {
			t.Fatal(err)
		}
		w.close()
	}
	fs, err := recFiles(dir, t0)
	if err != nil {
		t.Fatal(err)
	}
	list, _ := json.Marshal(fs)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/recorder" {
			_, _ = w.Write(list)
			return
		}
		http.ServeFile(w, r, filepath.Join(dir, filepath.Base(r.URL.Path)))
	}))
	defer srv.Close()
	rd, placed := recorderTimeline(t.Context(), srv.Listener.Addr().String(), 1, t0.Add(-24*time.Hour))
	if rd.Err != "" || len(placed) == 0 {
		t.Fatalf("read %+v, placed %d", rd, len(placed))
	}
	for _, p := range placed {
		if at := time.UnixMicro(p.Wall).UTC(); at.Before(rd.Since) {
			t.Fatalf("the reach starts at %s, after a record placed at %s", rd.Since, at)
		}
	}
}

// A read cut inside a busy node's file starts at the first clock line past the cut, a newer
// release's clock line with a field this release does not know too, as Merge places it.
func TestFromClockReadsANewerReleasesClockLine(t *testing.T) {
	b := []byte("ent pass=1 Resumed\n" +
		"1000 65535 output pass=0 Clock boot=1000 raw=1000 wall=1764410000000000 run=7 stalled=0 zone=3\n" +
		"1500 2 event pass=1 Resumed\n")
	if got, at := fromClock(b); got == nil || at.UnixMicro() != 1764410000000000 {
		t.Fatalf("read from %q at %s", got, at)
	}
}
