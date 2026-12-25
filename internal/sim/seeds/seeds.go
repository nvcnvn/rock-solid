// Package seeds picks the seeds a seeded test runs, from its own range or the seed flags, and logs
// the command that replays a failing seed.
package seeds

import (
	"flag"
	"fmt"
	"math"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim/salt"
)

var (
	one   = flag.Int64("seed", -1, "run only this seed, to replay a failure")
	count = flag.Int("seeds", 0, "seeds each seeded test runs, in place of its own count")
	from  = flag.Int64("seeds.first", -1, "the first seed each seeded test runs, in place of its own")
	shard = flag.String("seeds.shard", "", "i/k: run only the i-th of k equal contiguous parts of the seeds")
	rate  = flag.Int("seeds.rate", 0, "have each scan for a planted bug run this many seeds from its first and log how many caught it, to size it by")
	dump  = flag.Uint64("seeds.dump-at", 0, "log the state of a run that dumps it once its scheduler has taken this many steps")
)

// saltFlag is -seeds.salt, which sim.Salted reads through salt.
type saltFlag uint64

func (s *saltFlag) String() string { return strconv.FormatUint(uint64(*s), 10) }

func (s *saltFlag) Set(v string) error {
	n, err := strconv.ParseUint(v, 0, 64)
	if err != nil {
		return err
	}
	*s = saltFlag(n)
	salt.Set(n)
	return nil
}

func init() {
	flag.Var(new(saltFlag), "seeds.salt", "give every simulated run another schedule from its seed; 0 keeps each as it is")
}

// DumpAt is the scheduler step -seeds.dump-at names, 0 for none.
func DumpAt() uint64 { return *dump }

// Default reports whether no seed flag is set, so each test runs its own seeds and a check across them holds.
func Default() bool {
	return *one < 0 && *count == 0 && *from < 0 && *shard == ""
}

// Swept reports whether the seeds start where the flags set them past 0, as a sweep's and a
// fresh range's do, rather than at a test's own seeds, which every commit runs.
func Swept() bool { return *from > 0 }

// Run calls f with each seed of the test's own n from first, as the seed flags change them, and
// once f fails the test logs the command that replays that seed and stops.
func Run(t *testing.T, first uint64, n int, f func(seed uint64)) {
	t.Helper()
	if *from >= 0 {
		first = uint64(*from)
	}
	if *count > 0 {
		n = *count
	}
	lo, hi := first, first+uint64(n)
	if *one >= 0 {
		lo, hi = uint64(*one), uint64(*one)+1
	}
	if *shard != "" {
		var i, k uint64
		if _, err := fmt.Sscanf(*shard, "%d/%d", &i, &k); err != nil || i >= k {
			t.Fatalf("-seeds.shard %q is not i/k with i below k", *shard)
		}
		if *one >= 0 {
			t.Fatalf("-seed %d runs one seed, which -seeds.shard cannot split", *one)
		}
		lo, hi = part(lo, hi, i, k)
		if lo == hi {
			t.Skipf("-seeds.shard %s holds none of the test's %d seeds", *shard, n)
		}
	}
	for seed := lo; seed < hi && !t.Failed(); seed++ {
		runOne(t, seed, f)
	}
}

func runOne(t *testing.T, seed uint64, f func(seed uint64)) {
	defer func() {
		if r := recover(); r != nil {
			t.Logf("replay: %s", Replay(t, seed))
			panic(r)
		}
		if t.Failed() {
			t.Logf("replay: %s", Replay(t, seed))
		}
	}()
	f(seed)
}

// Meet runs f on the seeds from first, past those Run gave it, until met reports that the runs together met what the test
// needs them to, at most n, and returns met's word. A test asks it for what its own seeds meet on nearly every schedule, so that one on
// which they do not costs some seeds more and no failure; n is For the rate at which a seed meets it. It runs none under a seed flag.
func Meet(t *testing.T, first uint64, n int, met func() bool, f func(seed uint64)) bool {
	t.Helper()
	if !Default() {
		return true
	}
	i := 0
	for ; i < n && !met() && !t.Failed(); i++ {
		runOne(t, first+uint64(i), f)
	}
	if i > 0 {
		t.Logf("ran %d seeds more, from %d, to meet what the test needs", i, first)
	}
	return met()
}

// part is the i-th of k contiguous parts of [lo, hi), so the k parts together hold each seed once.
func part(lo, hi, i, k uint64) (uint64, uint64) {
	n := hi - lo
	return lo + n*i/k, lo + n*(i+1)/k
}

// Replay is the go test command that runs t on seed alone, with every other flag this run was given
// -seeds.first, which Swept reads, and -seeds.salt, without which the seed is another run.
func Replay(t testing.TB, seed uint64) string {
	pkg := "."
	if bi, ok := debug.ReadBuildInfo(); ok {
		if p, ok := strings.CutPrefix(strings.TrimSuffix(bi.Path, ".test"), bi.Main.Path); ok {
			pkg += p
		}
	}
	names := strings.Split(t.Name(), "/")
	for i, n := range names {
		names[i] = "^" + regexp.QuoteMeta(n) + "$"
	}
	cmd := fmt.Sprintf("go test %s -run '%s' -seed %d", pkg, strings.Join(names, "/"), seed)
	flag.Visit(func(f *flag.Flag) {
		if !strings.HasPrefix(f.Name, "test.") && (!strings.HasPrefix(f.Name, "seed") || f.Name == "seeds.first" || f.Name == "seeds.salt") {
			cmd += fmt.Sprintf(" -%s=%s", f.Name, f.Value)
		}
	})
	return cmd
}

// Find runs f, a scripted case, at the seeds from first until one gives it the start it needs, such as a file whose chunks lie on
// three nodes, which f reports, and fails t when none of n does. The case checks what follows itself: a failure there ends it, and no seed is
// tried in its place.
func Find(t testing.TB, first uint64, n int, start string, f func(seed uint64) bool) {
	t.Helper()
	for i := range uint64(n) {
		if f(first+i) || t.Failed() {
			return
		}
	}
	t.Fatalf("none of %d seeds from %d starts with %s", n, first, start)
}

// Budget is the seeds the plant scans of one test may run past their first seeds, together, so
// that a change hiding every plant fails each scan after about one run rather than past the
// package's timeout. A test should make its own, so its result does not depend on which tests ran
// before it, as with -run or -count; lease's is still one per package. A scan given none runs all its seeds: use one only
// where the scans' seeds together would not fit the package's time, as it fails when every plant's seed moves at once.
type Budget struct{ Seeds int }

// For is how many seeds a scan takes to miss at only 1 schedule in 100,000 a plant measured catching at
// caught of seeds seeds, few enough for a package of hundreds of scans; the rate is taken as caught of seeds + 1, so a plant that caught at every
// seed measured still gets a seed to spare.
func For(caught, seeds int) int {
	return int(math.Ceil(math.Log(1e-5) / math.Log1p(-float64(caught)/float64(seeds+1))))
}

// Catch reports whether caught, a run with a planted bug, catches it at one of the n seeds from
// first, stopping at the first that does; caught returns the run's error too. A plant's first seed
// is the one that caught it when its test was written; a change to the runs' draws, such as more
// reads at a disk's start, moves the seed that catches it, and the scan follows rather than failing.
// Each seed past first takes one from b, if given, and once b is spent a scan runs first alone. A catch past
// first is logged, to move first there; a scan that catches nothing logs first's error, how many
// seeds it ran and where to move first to scan on. Under -seeds.rate it runs that many seeds and logs how many
// caught the plant, for For.
func Catch(t testing.TB, b *Budget, first uint64, n int, caught func(seed uint64) (bool, error)) bool {
	t.Helper()
	if *rate > 0 {
		k := 0
		for i := range uint64(*rate) {
			if ok, _ := caught(first + i); ok {
				k++
			}
		}
		t.Logf("rate: caught at %d of %d seeds from %d", k, *rate, first)
		return k > 0
	}
	var firstErr error
	for i := range uint64(n) {
		if i > 0 && b != nil && b.Seeds == 0 {
			t.Logf("seed %d %s; the test's scan budget ran out after %d of the scan's %d seeds: move its first seed to %d to scan on from there",
				first, ended(firstErr), i, n, first+i)
			return false
		}
		if i > 0 && b != nil {
			b.Seeds--
		}
		ok, err := caught(first + i)
		if ok {
			if i > 0 {
				t.Logf("caught at seed %d, %d past its first seed %d", first+i, i, first)
			}
			return true
		}
		if i == 0 {
			firstErr = err
		}
	}
	t.Logf("seed %d %s; none of the scan's %d seeds from it caught the plant: move its first seed to one that does", first, ended(firstErr), n)
	return false
}

// ended says how a run that missed its plant ended.
func ended(err error) string {
	if err == nil {
		return "passed"
	}
	return "failed: " + err.Error()
}
