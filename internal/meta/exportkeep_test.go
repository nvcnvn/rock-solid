package meta

import (
	"slices"
	"testing"
)

// 2026-11-02 00:00 UTC, a Monday.
const monday = int64(1_793_577_600) * 1_000_000_000

func kept(runs []ExportRun, keep []bool) []int64 {
	var at []int64
	for i, k := range keep {
		if k {
			at = append(at, (runs[i].At-monday)/(exportDay/24))
		}
	}
	return at
}

func TestExportRetentionKeepsGenerations(t *testing.T) {
	// Daily exports at 03:00 for 42 days, and three more on the last day from 15:00 on.
	var runs []ExportRun
	for d := range int64(42) {
		runs = append(runs, ExportRun{At: monday + d*exportDay + 3*exportDay/24, Verified: true})
	}
	for h := range int64(3) {
		runs = append(runs, ExportRun{At: monday + 41*exportDay + (15+h)*exportDay/24, Verified: true})
	}
	// Hours since the first Monday: all of the last 2 days, the last 7 days' first and newest, and the newest of the 4 newest weeks
	// (day 35 to 41 is a week, the dailies already keep its newest).
	want := []int64{20*24 + 3, 27*24 + 3, 34*24 + 3, 35*24 + 3, 36*24 + 3, 37*24 + 3, 38*24 + 3, 39*24 + 3, 40*24 + 3, 41*24 + 3, 41*24 + 15, 41*24 + 16, 41*24 + 17}
	if got := kept(runs, ExportKeep(runs, ExportDailies, ExportWeeklies)); !slices.Equal(got, want) {
		t.Fatalf("kept hours %v, want %v", got, want)
	}
}

func TestFailedExportAgesOutNoVerifiedOne(t *testing.T) {
	// Ten days of exports, verified for the first three, failed after: the metadata went wrong.
	var runs []ExportRun
	for d := range int64(10) {
		runs = append(runs, ExportRun{At: monday + d*exportDay, Verified: d < 3})
	}
	keep := ExportKeep(runs, ExportDailies, ExportWeeklies)
	if !slices.Equal(keep, []bool{true, true, true, true, true, true, true, true, true, true}) {
		t.Fatalf("kept %v, want every export: the verified ones are the only good copies", keep)
	}
	// Once exports verify again, the failed ones age out with the verified ones before them.
	for d := int64(10); d < 30; d++ {
		runs = append(runs, ExportRun{At: monday + d*exportDay, Verified: true})
	}
	keep = ExportKeep(runs, ExportDailies, ExportWeeklies)
	if slices.ContainsFunc(runs, func(r ExportRun) bool { return !r.Verified && keep[slices.Index(runs, r)] }) {
		t.Fatalf("kept %v: a failed export older than every verified one kept", kept(runs, keep))
	}
	// The newest export stays whatever its verdict.
	runs = append(runs[:3:3], ExportRun{At: monday + 3*exportDay})
	if keep = ExportKeep(runs, 1, 0); !slices.Equal(keep, []bool{false, true, true, true}) {
		t.Fatalf("kept %v, want the verified ones less than 2 days older than the newest verified, and the failed one after it", keep)
	}
}

// Each export runs the retention, as the command does. Of several on the day of an accident, the last
// from before it stays for 2 days whatever is exported after it, and the day's first while its day is
// among those kept; the number kept has the bound the operator's guide gives.
func TestAnExportAfterAnAccidentKeepsTheOneFromBefore(t *testing.T) {
	var runs []ExportRun
	export := func(hour int64, verified bool) {
		runs = append(runs, ExportRun{At: monday + hour*exportDay/24, Verified: verified})
		keep, left := ExportKeep(runs, ExportDailies, ExportWeeklies), []ExportRun(nil)
		for i, r := range runs {
			if keep[i] {
				left = append(left, r)
			}
		}
		runs = left
	}
	has := func(hour int64) bool {
		return slices.ContainsFunc(runs, func(r ExportRun) bool { return r.At == monday+hour*exportDay/24 })
	}
	for d := range int64(60) {
		if export(d*24+3, true); len(runs) > 10 {
			t.Fatalf("%d exports kept of one a night", len(runs))
		}
	}
	const first, before = 59*24 + 3, 59*24 + 9
	export(before, true)
	export(before+1, false)
	for h := int64(before + 2); h < before+48; h++ {
		if export(h, true); !has(before) || !has(first) {
			t.Fatalf("the export of hour %d removed the last from before the accident, or its day's first", h)
		}
	}
	for d := int64(62); d < 66; d++ {
		if export(d*24+3, true); !has(first) {
			t.Fatalf("day %d's export removed the first of the accident's day", d)
		}
	}
	for h := int64(66 * 24); h < 90*24; h++ {
		if export(h, true); len(runs) > 48+15 {
			t.Fatalf("%d exports kept of one an hour", len(runs))
		}
	}
}
