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
	// Daily exports at 03:00 for 42 days, and a second one on the last day at 15:00.
	var runs []ExportRun
	for d := range int64(42) {
		runs = append(runs, ExportRun{At: monday + d*exportDay + 3*exportDay/24, Verified: true})
	}
	runs = append(runs, ExportRun{At: monday + 41*exportDay + 15*exportDay/24, Verified: true})
	// Hours since the first Monday: the last 7 days' newest, and the newest of the 4 newest weeks
	// (day 35 to 41 is a week, the dailies already keep its newest).
	want := []int64{20*24 + 3, 27*24 + 3, 34*24 + 3, 35*24 + 3, 36*24 + 3, 37*24 + 3, 38*24 + 3, 39*24 + 3, 40*24 + 3, 41*24 + 15}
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
	if keep = ExportKeep(runs, 1, 0); !slices.Equal(keep, []bool{false, false, true, true}) {
		t.Fatalf("kept %v, want the newest verified and the failed one after it", keep)
	}
}
