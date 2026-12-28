package disklog_test

import "testing"

// TestGoneRate counts the seeds of the gone run that fail.
func TestGoneRate(t *testing.T) {
	first, n := rvEnv("RV_FIRST", 1), rvEnv("RV_SEEDS", 200)
	var seen goneSeen
	bad := 0
	for s := first; s < first+n; s++ {
		if err := runGone(t, uint64(s), &seen); err != nil {
			if bad++; bad <= rvEnv("RV_SHOW", 1) {
				t.Logf("RATE seed %d: %.1500s", s, err)
			}
		}
	}
	t.Logf("RATE failed %d of %d, seen %+v", bad, n, seen)
}
