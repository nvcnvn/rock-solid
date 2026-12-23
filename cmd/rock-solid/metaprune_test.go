package main

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func writeExports(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, f := range names {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// The nightly export of 03:17, one by hand before a risky change, an accident at 10:00 and two more by hand: all
// of them stay, as do an export another run is writing or still checking, one a clock that was ahead
// named, and what is no export; one from 2 days before goes.
func TestRetentionLeavesTheExportFromBeforeAnAccident(t *testing.T) {
	dir := t.TempDir()
	writeExports(t, dir, "20261221T031700Z.rsx", "20261221T031700Z.rsx.verified",
		"20261223T031700Z.rsx", "20261223T031700Z.rsx.verified",
		"20261223T095500Z.rsx", "20261223T095500Z.rsx.verified",
		"20261223T100500Z.rsx", "20261223T100500Z.rsx.verified",
		"20261223T101000Z.rsx",
		"20261223T102000Z.rsx", "20261223T102000Z.rsx.verified",
		"20261223T102001Z.rsx", "20270101T000000Z.rsx", "20270101T000000Z.rsx.verified",
		"20261223T102001Z.rsx.tmp", "notes.rsx")
	now := time.Date(2026, 12, 23, 10, 20, 0, 500, time.UTC)
	removed, err := pruneExports(dir, now, 1, 1)
	if want := []string{"20261221T031700Z.rsx"}; err != nil || !slices.Equal(removed, want) {
		t.Fatalf("removed %v (%v), want %v", removed, err, want)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "20261221T031700Z*")); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
	// Alone, an export no other verified one stands beside is not removed while it is being checked.
	dir = t.TempDir()
	writeExports(t, dir, "20261223T101000Z.rsx", "20261223T102000Z.rsx", "20261223T102000Z.rsx.verified")
	if removed, err := pruneExports(dir, now, 1, 1); err != nil || len(removed) != 0 {
		t.Fatalf("removed %v (%v), which another run is checking", removed, err)
	}
}

// What backup.md promises, checked against every export ever made and not only those left: the verified ones of
// the last 2 days, the first and the newest of each of the last -daily dates and the newest of each of the last
// -weekly weeks are there, no more than the bound stay, a failed export removes no verified one, and a
// foreign file is not touched. Runs overlap and end in any order.
func TestRetentionKeepsWhatTheGuidePromises(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	foreign := []string{"notes.rsx", "20261223T031700Z copy.rsx", "20261223T031700Z.rsx.bak", "20261223.rsx"}
	type run struct {
		at time.Time
		ok bool
	}
	name := func(at time.Time) string { return at.Format(exportNameLayout) + ".rsx" }
	for seed := range uint64(40) {
		rng := rand.New(rand.NewPCG(seed, 1))
		dir := t.TempDir()
		writeExports(t, dir, foreign...)
		daily, weekly := 1+rng.IntN(8), rng.IntN(6)
		verified := func() []string {
			names, _ := filepath.Glob(filepath.Join(dir, "*Z.rsx.verified"))
			for i, p := range names {
				names[i] = filepath.Base(p[:len(p)-len(".verified")])
			}
			return names
		}
		var open []run
		var good []time.Time
		var last time.Time
		end := func(i int) {
			r := open[i]
			open = slices.Delete(open, i, i+1)
			mark := ".failed"
			if r.ok {
				mark = ".verified"
				good = append(good, r.at)
				slices.SortFunc(good, func(a, b time.Time) int { return b.Compare(a) })
			}
			// What runs that ended out of order left for the next one to remove is not this one's doing.
			if _, err := pruneExports(dir, r.at, daily, weekly); err != nil {
				t.Fatal(err)
			}
			before := verified()
			writeExports(t, dir, name(r.at)+mark)
			if _, err := pruneExports(dir, r.at, daily, weekly); err != nil {
				t.Fatal(err)
			}
			left := verified()
			if !r.ok {
				for _, n := range before {
					if !slices.Contains(left, n) {
						t.Fatalf("seed %d: failed export %s removed verified %s", seed, name(r.at), n)
					}
				}
			}
			if r.at.After(last) {
				last = r.at
			}
			must := func(at time.Time, why string) {
				if !slices.Contains(left, name(at)) {
					t.Fatalf("seed %d: %s, %s, is gone after %s (daily %d weekly %d)", seed, name(at), why, name(r.at), daily, weekly)
				}
			}
			var dates, weeks []string
			for j, at := range good {
				date := at.Format(time.DateOnly)
				y, w := at.ISOWeek()
				week := fmt.Sprint(y, "-", w)
				if good[0].Sub(at) < 2*day {
					must(at, "of the last 2 days")
				}
				if !slices.Contains(dates, date) && len(dates) < daily {
					dates = append(dates, date)
					must(at, "the newest of a date kept")
				}
				if slices.Contains(dates, date) && (j == len(good)-1 || good[j+1].Format(time.DateOnly) != date) {
					must(at, "the first of a date kept")
				}
				if !slices.Contains(weeks, week) && len(weeks) < weekly {
					weeks = append(weeks, week)
					must(at, "the newest of a week kept")
				}
			}
			old := 0
			for _, n := range left {
				if n <= name(good[0].Add(-2*day)) {
					old++
				}
			}
			if bound := 2*(daily-1) + max(weekly-1, 0); r.at.Equal(last) && old > bound {
				t.Fatalf("seed %d: %d verified ones older than 2 days, more than %d (daily %d weekly %d)", seed, old, bound, daily, weekly)
			}
		}
		now := time.Date(2026, 11, 1+rng.IntN(40), rng.IntN(24), rng.IntN(60), 0, 0, time.UTC)
		for range 90 {
			now = now.Add(time.Duration(1+rng.Int64N([]int64{60, 7200, 86400, 3 * 86400}[rng.IntN(4)])) * time.Second)
			for len(open) > 0 && now.Sub(open[0].at) > 20*time.Hour {
				end(0)
			}
			if len(open) == 0 || rng.IntN(3) > 0 {
				writeExports(t, dir, name(now))
				open = append(open, run{now, rng.IntN(4) > 0})
			}
			if rng.IntN(3) > 0 {
				end(rng.IntN(len(open)))
			}
		}
		for _, f := range foreign {
			if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
				t.Fatal(err)
			}
		}
	}
}
