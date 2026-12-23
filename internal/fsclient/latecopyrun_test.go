package fsclient

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const (
	invGone      = "a file its process unlinked does not come back"
	invForgotten = "no call a daemon waits for is taken for a late copy, nor the kernel's requests for out of order"
)

func (r *fsRun) noneForgotten() error {
	for _, d := range r.ds {
		if d == nil || !d.n.Up() || d.g.m == nil {
			continue
		}
		if m := d.g.m; m.forgottenCalls != 0 || m.unordered {
			return fmt.Errorf("daemon %d failed %d calls as forgotten and took requests for out of order: %v", d.k, m.forgottenCalls, m.unordered)
		}
	}
	return nil
}

// lateRun is the adoption run with processes that make and unlink names of their own, one Txn in eight
// reaching its replica again within lateBy, whatever was sent and answered since.
func lateRun(t testing.TB, seed uint64, p plants) *fsRun {
	const lateBy = core.Tick(3_000_000)
	r := newFSRun(t, seed, p)
	r.adopting, r.makers, r.writeBack = true, 4, seed%2 == 0
	r.makeRng, r.made, r.gone = core.NewRand(seed), map[string]int{}, map[string]bool{}
	r.s.LateCopies(8, lateBy, func(m *core.Msg) bool {
		_, kind, _, ok := meta.Peek(m)
		return ok && kind == meta.KindTxn
	})
	r.inv.Register(invGone, func() error {
		return r.each(func(k *meta.Key, _ []byte) error {
			if k.Tag == meta.InodeEntry && r.gone[string(k.Name)] {
				return fmt.Errorf("%q is back after its unlink was answered", k.Name)
			}
			return nil
		})
	})
	return r
}

// A Txn that reaches its shard again after its answer was heard and its replay record dropped, from an old
// connection read late or a request held unread, changes nothing.
func TestALateCopyOfATxnChangesNothing(t *testing.T) {
	seeds.Run(t, 1, 10, func(seed uint64) {
		if err := lateRun(t, seed, plants{}).run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

func TestTheLateCopyRunCatchesAShardThatKeepsNoMark(t *testing.T) {
	for seed := uint64(1); seed <= 5; seed++ {
		if lateRun(t, seed, plants{noMark: true}).run() != nil {
			return
		}
	}
	t.Fatal("a shard that keeps no mark passed 5 seeds")
}
