package seeds

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestShardsTogetherRunEachSeedOnce(t *testing.T) {
	for _, c := range []struct{ lo, hi, k uint64 }{{0, 10000, 14}, {1, 101, 3}, {5, 8, 8}, {7, 7, 2}} {
		var got []uint64
		for i := range c.k {
			lo, hi := part(c.lo, c.hi, i, c.k)
			for s := lo; s < hi; s++ {
				got = append(got, s)
			}
		}
		var want []uint64
		for s := c.lo; s < c.hi; s++ {
			want = append(want, s)
		}
		if !slices.Equal(got, want) {
			t.Errorf("[%d, %d) in %d shards: %v", c.lo, c.hi, c.k, got)
		}
	}
}

func TestRunTakesTheTestsOwnSeedsByDefault(t *testing.T) {
	if !Default() {
		t.Skip("a seed flag is set")
	}
	var got []uint64
	Run(t, 5, 3, func(seed uint64) { got = append(got, seed) })
	if !slices.Equal(got, []uint64{5, 6, 7}) {
		t.Fatalf("ran %v", got)
	}
}

// A seed that panics logs its replay line before the panic ends the test binary, so the run is
// checked from a second process of this binary.
func TestAPanickingSeedLogsItsReplay(t *testing.T) {
	if os.Getenv("SEEDS_TEST_PANIC") != "" {
		Run(t, 1, 5, func(seed uint64) {
			if seed == 3 {
				panic("broken invariant")
			}
		})
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run", "^TestAPanickingSeedLogsItsReplay$")
	cmd.Env = append(os.Environ(), "SEEDS_TEST_PANIC=1")
	out, err := cmd.CombinedOutput()
	const want = "replay: go test ./internal/sim/seeds -run '^TestAPanickingSeedLogsItsReplay$' -seed 3"
	if err == nil || !strings.Contains(string(out), want) || !strings.Contains(string(out), "broken invariant") {
		t.Fatalf("exit %v, output:\n%s", err, out)
	}
}

// Replay names the salt, without which the seed is another run.
func TestReplayNamesTheSalt(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run", "^TestAPanickingSeedLogsItsReplay$", "-seeds.salt", "9")
	cmd.Env = append(os.Environ(), "SEEDS_TEST_PANIC=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "-seed 3 -seeds.salt=9") {
		t.Fatalf("exit %v, output:\n%s", err, out)
	}
}

func TestReplayNamesThePackageTestAndSeed(t *testing.T) {
	t.Run("a sub test", func(t *testing.T) {
		const want = "go test ./internal/sim/seeds -run '^TestReplayNamesThePackageTestAndSeed$/^a_sub_test$' -seed 42"
		if got := Replay(t, 42); got != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
	})
}

// A shard finer than a test's seeds holds none, and a check across the seeds it ran would fail on
// none: the test skips instead.
func TestAShardWithNoSeedSkipsTheTest(t *testing.T) {
	if os.Getenv("SEEDS_TEST_EMPTY") != "" {
		ran := 0
		Run(t, 0, 4, func(uint64) { ran++ })
		if ran == 0 {
			t.Fatal("the check across seeds saw none")
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run", "^TestAShardWithNoSeedSkipsTheTest$", "-test.v", "-seeds.shard", "0/8")
	cmd.Env = append(os.Environ(), "SEEDS_TEST_EMPTY=1")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- SKIP") {
		t.Fatalf("exit %v, output:\n%s", err, out)
	}
}

func TestFindStopsAtTheFirstSeedThatStartsTheCase(t *testing.T) {
	var ran []uint64
	Find(t, 4, 9, "a 6", func(seed uint64) bool { ran = append(ran, seed); return seed == 6 })
	if !slices.Equal(ran, []uint64{4, 5, 6}) {
		t.Fatalf("ran %v, want 4 to 6", ran)
	}
}

func TestMeetRunsSeedsUntilTheyMetWhatIsNeeded(t *testing.T) {
	if !Default() {
		t.Skip("a seed flag is set")
	}
	var ran []uint64
	f := func(seed uint64) { ran = append(ran, seed) }
	if !Meet(t, 10, 5, func() bool { return len(ran) == 3 }, f) || !slices.Equal(ran, []uint64{10, 11, 12}) {
		t.Fatalf("ran %v, want 10 to 12", ran)
	}
	if !Meet(t, 10, 5, func() bool { return true }, f) || len(ran) != 3 {
		t.Fatalf("ran %v though nothing was missing", ran)
	}
	if Meet(t, 10, 2, func() bool { return false }, f) || len(ran) != 5 {
		t.Fatalf("ran %v, want 2 seeds more and a miss", ran)
	}
}

func TestCatchStopsAtTheFirstSeedThatCatches(t *testing.T) {
	var ran []uint64
	at := func(want uint64) func(uint64) (bool, error) {
		return func(seed uint64) (bool, error) { ran = append(ran, seed); return seed == want, nil }
	}
	b := Budget{Seeds: 100}
	if !Catch(t, &b, 3, 10, at(5)) || !slices.Equal(ran, []uint64{3, 4, 5}) || b.Seeds != 98 {
		t.Fatalf("ran %v, budget left %d", ran, b.Seeds)
	}
	ran = nil
	if !Catch(t, nil, 3, 10, at(5)) || !slices.Equal(ran, []uint64{3, 4, 5}) {
		t.Fatalf("ran %v with no budget", ran)
	}
	ran = nil
	if Catch(t, &b, 3, 4, at(7)) || !slices.Equal(ran, []uint64{3, 4, 5, 6}) {
		t.Fatalf("ran %v past the range, or caught", ran)
	}
}

// Once the budget is spent, a scan runs its first seed alone: a plant still caught there passes,
// and one that is not fails without scanning on.
func TestASpentBudgetLeavesEachScanItsFirstSeed(t *testing.T) {
	var ran []uint64
	at := func(want uint64) func(uint64) (bool, error) {
		return func(seed uint64) (bool, error) { ran = append(ran, seed); return seed == want, nil }
	}
	b := Budget{Seeds: 2}
	if Catch(t, &b, 0, 10, at(5)) || !slices.Equal(ran, []uint64{0, 1, 2}) || b.Seeds != 0 {
		t.Fatalf("ran %v, budget left %d", ran, b.Seeds)
	}
	ran = nil
	if !Catch(t, &b, 7, 10, at(7)) || Catch(t, &b, 7, 10, at(8)) || !slices.Equal(ran, []uint64{7, 7}) {
		t.Fatalf("ran %v with the budget spent", ran)
	}
}

func TestForCatchesNineHundredNinetyNineTimesInAThousand(t *testing.T) {
	for _, c := range []struct{ caught, seeds, want int }{{60, 60, 2}, {1, 2, 18}, {1, 100, 695}, {3, 5000, 11512}} {
		if got := For(c.caught, c.seeds); got != c.want {
			t.Errorf("For(%d, %d) = %d, want %d", c.caught, c.seeds, got, c.want)
		}
	}
}
