package main

import (
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// As TestAKilledDaemonsAnsweredWritesAreAllThere, of files of six chunks written through in large pieces.
func TestAKilledDaemonLosesNoChunkOnItsWay(t *testing.T) {
	const kills = 20
	mnts, restart, _ := heldMounts(t, "")
	warm(t, mnts[1])
	files := []*keptFile{newKeptFile(t, mnts[1], "a"), newKeptFile(t, mnts[1], "b")}
	seed := uint64(time.Now().UnixNano())
	rng, stop := rand.New(rand.NewPCG(seed, 1)), make(chan struct{})
	var writes atomic.Int64
	var done sync.WaitGroup
	done.Go(func() {
		at := [2]int{}
		for {
			select {
			case <-stop:
				return
			default:
			}
			i := rng.IntN(20) / 19
			k := files[i]
			b := make([]byte, 64<<10+rng.IntN(960<<10))
			x := rng.Uint64()
			for j := range b {
				x ^= x << 13
				x ^= x >> 7
				x ^= x << 17
				b[j] = byte(x)
			}
			if at[i] > 24<<20 || rng.IntN(50) == 0 {
				at[i] = rng.IntN(len(k.want) + 1)
			}
			off := at[i]
			at[i] += len(b)
			if n, err := k.f.WriteAt(b, int64(off)); err != nil || n != len(b) {
				t.Errorf("seed %d: write of %d at %d: %d, %v", seed, len(b), off, n, err)
				return
			}
			k.want = append(k.want, make([]byte, max(0, off+len(b)-len(k.want)))...)
			copy(k.want[off:], b)
			if writes.Add(1); rng.IntN(100) == 0 {
				if err := k.f.Sync(); err != nil {
					t.Errorf("seed %d: fsync: %v", seed, err)
					return
				}
			}
		}
	})
	kill := rand.New(rand.NewPCG(seed, 2))
	for i := range kills {
		before := writes.Load()
		if !within(time.Minute, func() bool { return t.Failed() || writes.Load() >= before+int64(5+kill.IntN(60)) }) {
			t.Errorf("seed %d: before kill %d only %d writes in a minute", seed, i, writes.Load()-before)
			break
		}
		restart("")
	}
	close(stop)
	done.Wait()
	t.Logf("seed %d: %d writes across %d kills", seed, writes.Load(), kills)
	if t.Failed() {
		return
	}
	for _, k := range files {
		k.check(t, mnts[1], "before an fsync")
		if err := k.f.Sync(); err != nil {
			t.Fatal(err)
		}
		k.check(t, mnts[0], "on the other node")
	}
}
