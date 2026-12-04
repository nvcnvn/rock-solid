package meta

// ExportRun is an export in a target: its time in Unix nanoseconds and whether it verified.
type ExportRun struct {
	At       int64
	Verified bool
}

// The generations kept by default.
const (
	ExportDailies  = 7
	ExportWeeklies = 4
)

const exportDay = 24 * 3600 * 1_000_000_000

// ExportKeep reports which of runs, oldest first, a target keeps: the newest verified export of
// each of the newest dailies UTC days that have one, and of each of the newest weeklies weeks
// (Monday to Sunday, UTC); every export that failed verification newer than the oldest verified one
// kept, so a failure never ages out a verified copy and stays to be looked at; and the newest
// export, whatever its verdict.
func ExportKeep(runs []ExportRun, dailies, weeklies int) []bool {
	keep := make([]bool, len(runs))
	if len(runs) == 0 {
		return keep
	}
	keep[len(runs)-1] = true
	day := func(at int64) int64 { return floorDiv(at, exportDay) }
	week := func(at int64) int64 { return floorDiv(day(at)+3, 7) }
	for _, g := range []struct {
		of func(int64) int64
		n  int
	}{{day, dailies}, {week, weeklies}} {
		have, last := 0, int64(0)
		for i := len(runs) - 1; i >= 0 && have < g.n; i-- {
			if !runs[i].Verified || have > 0 && g.of(runs[i].At) == last {
				continue
			}
			keep[i], have, last = true, have+1, g.of(runs[i].At)
		}
	}
	oldest := -1
	for i := range runs {
		if keep[i] && runs[i].Verified {
			oldest = i
			break
		}
	}
	for i := range runs {
		keep[i] = keep[i] || !runs[i].Verified && i > oldest
	}
	return keep
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && a < 0 {
		q--
	}
	return q
}
