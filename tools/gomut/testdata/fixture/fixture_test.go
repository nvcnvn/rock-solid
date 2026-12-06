package fixture

import (
	"math/rand/v2"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

func TestMaxIsTheLarger(t *testing.T) {
	seeds.Run(t, 1, 20, func(seed uint64) {
		r := rand.New(rand.NewPCG(seed, 0))
		a, b := r.IntN(10), r.IntN(10)
		if m := Max(a, b); m < a || m < b {
			t.Fatalf("Max(%d, %d) = %d", a, b, m)
		}
	})
}
