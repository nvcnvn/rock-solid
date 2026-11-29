package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Files past recorder_bytes or ended before recorder_keep ago are deleted, oldest first, as the
// next file opens, and the file being written never is.
func TestRecorderRetention(t *testing.T) {
	line := bytes.Repeat([]byte("x"), 299)
	line = append(line, '\n')
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	run := func(keep time.Duration, limit int64) (all, left []string) {
		w := &recWriter{dir: t.TempDir(), keep: keep, bytes: limit}
		defer w.close()
		for i := range 10 {
			at := t0.Add(time.Duration(i) * time.Hour)
			if err := w.write(at, 0, line); err != nil {
				t.Fatal(err)
			}
			if i%2 == 0 {
				if err := w.writeFacts([]byte("{}")); err != nil {
					t.Fatal(err)
				}
			}
			all = append(all, at.Format(stemLayout))
		}
		fs, err := recFiles(w.dir, t0.Add(9*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range fs {
			if left = append(left, f.stem); len(left) > 1 && left[len(left)-2] == f.stem {
				left = left[:len(left)-1]
			}
		}
		return all, left
	}
	all, left := run(24*time.Hour, 1000)
	if !slices.Equal(left, all[6:]) {
		t.Fatalf("over 1,000 bytes of 300-byte files kept %v, want the newest three before the last opened, of %v", left, all)
	}
	all, left = run(5*time.Hour, 1<<30)
	if !slices.Equal(left, all[3:]) {
		t.Fatalf("a 5 h keep kept %v, want those ended since hour 4 of %v", left, all)
	}
	all, left = run(time.Nanosecond, 1)
	if !slices.Equal(left, all[9:]) {
		t.Fatalf("limits nothing meets kept %v, want the file being written", left)
	}
}

// A write the disk refuses part way, here past the file size limit, is cut back off the file, so
// no partial line stays, after a facts snapshot too, and the next write opens with a Gap line
// counting the lines it lost.
func TestRecorderWriteFailureLeavesAGap(t *testing.T) {
	w := &recWriter{dir: t.TempDir(), keep: time.Hour, bytes: 1 << 30}
	defer w.close()
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	head := "0 65535 output pass=0 Clock boot=0 raw=0 wall=1 run=1 stalled=0\n"
	if err := w.write(t0, 5, []byte(head)); err != nil {
		t.Fatal(err)
	}
	if err := w.writeFacts([]byte(`{"node":{"id":2}}`)); err != nil {
		t.Fatal(err)
	}
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: uint64(len(head)) + 30, Max: old.Max}); err != nil {
		t.Fatal(err)
	}
	err := w.write(t0.Add(time.Second), 6, []byte("10 1 event pass=1 Resumed\n11 1 event pass=2 Resumed\n12 1 event pass=3 Resumed\n"))
	if rerr := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old); rerr != nil {
		t.Fatal(rerr)
	}
	if err == nil {
		t.Fatal("a write past the file size limit succeeded")
	}
	if err := w.write(t0.Add(2*time.Second), 7, []byte("13 1 event pass=4 Resumed\n")); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(w.dir, t0.Format(stemLayout)+traceSuffix))
	if want := head + "7 65535 output pass=0 Gap lost=3\n13 1 event pass=4 Resumed\n"; err != nil || string(b) != want {
		t.Fatalf("the file holds %q (%v), want %q", b, err, want)
	}
}

// Two facts documents that differ only in clocks, ages, fill levels, latencies and log indexes
// are one steady state, which the recorder does not write again; any other change is a new one.
func TestRecorderFactsSteady(t *testing.T) {
	a := `{"node":{"id":2,"uptime_us":5,"wall":"10:00"},"disks":[{"state":"up","fill_blocks":7,"oldest_io_age_us":1,"member_ack_p99":[{"disk":3,"us":40}]}],"replicas":[{"leader":4,"commit":9,"applied":9,"followers":[{"id":5,"match":9}]}]}`
	b := `{"node":{"id":2,"uptime_us":6,"wall":"10:01"},"disks":[{"state":"up","fill_blocks":8,"oldest_io_age_us":2,"member_ack_p99":[{"disk":3,"us":41}]}],"replicas":[{"leader":4,"commit":10,"applied":10,"followers":[{"id":5,"match":10}]}]}`
	c := strings.Replace(b, `"leader":4`, `"leader":5`, 1)
	if !bytes.Equal(steady([]byte(a)), steady([]byte(b))) || bytes.Equal(steady([]byte(b)), steady([]byte(c))) {
		t.Fatalf("steady states %s, %s and, with a new leader, %s", steady([]byte(a)), steady([]byte(b)), steady([]byte(c)))
	}
}
