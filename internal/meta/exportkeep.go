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

// ExportRecent is how much older than the newest verified export, in nanoseconds, one is kept whatever its day holds.
const ExportRecent = 2 * exportDay

// ExportKeep reports which of runs, oldest first, a target keeps: every verified export less than
// ExportRecent older than the newest verified one, so none made after an accident removes the last
// from before it; the first and the newest verified one of each of the newest dailies UTC days that
// have one; the newest of each of the newest weeklies weeks (Monday to Sunday, UTC); every export
// that failed verification newer than the oldest verified one kept, so a failure never ages out a
// verified copy and stays to be looked at; and the newest export, whatever its verdict.
func ExportKeep(runs []ExportRun, dailies, weeklies int) []bool {
	keep := make([]bool, len(runs))
	if len(runs) == 0 {
		return keep
	}
	keep[len(runs)-1] = true
	day := func(at int64) int64 { return floorDiv(at, exportDay) }
	week := func(at int64) int64 { return floorDiv(day(at)+3, 7) }
	var good []int
	for i := range runs {
		if runs[i].Verified {
			good = append(good, i)
		}
	}
	for _, g := range []struct {
		of    func(int64) int64
		n     int
		first bool
	}{{day, dailies, true}, {week, weeklies, false}} {
		same := func(j, k int) bool {
			return k >= 0 && k < len(good) && g.of(runs[good[j]].At) == g.of(runs[good[k]].At)
		}
		for j, have := len(good)-1, 0; j >= 0; j-- {
			newest := !same(j, j+1)
			if newest {
				have++
			}
			if have > g.n {
				break
			}
			keep[good[j]] = keep[good[j]] || newest || g.first && !same(j, j-1)
		}
	}
	for _, i := range good {
		keep[i] = keep[i] || runs[good[len(good)-1]].At-runs[i].At < ExportRecent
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
