package sim_test

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/salt"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
	"github.com/nvcnvn/rock-solid/internal/sim/toy"
)

// A salt gives a seed another run, the same one each time, and none leaves the seed as it is.
func TestASaltGivesASeedAnotherRunThatReplays(t *testing.T) {
	if !seeds.Default() || sim.Salted(1) != 1 {
		t.Skip("a seed flag is set")
	}
	defer salt.Set(0)
	run := func(n uint64) []byte {
		salt.Set(n)
		set := sim.DefaultSettings()
		set.DropNum, set.DropDen = 1, 8
		c := toy.NewCluster(3, set, 40, toy.NoBug)
		if err := c.Run(3000); err != nil {
			t.Fatal(err)
		}
		return bytes.Clone(c.Scheduler().Trace())
	}
	plain, one, two := run(0), run(1), run(2)
	if bytes.Equal(plain, one) || bytes.Equal(one, two) {
		t.Fatal("two salts gave one run")
	}
	if !bytes.Equal(plain, run(0)) || !bytes.Equal(one, run(1)) {
		t.Fatal("a salt's run does not replay")
	}
	salt.Set(1)
	if sim.Salted(1) == 1 || sim.Salted(1) == sim.Salted(2) {
		t.Fatal("salted seeds are not each their own")
	}
}
