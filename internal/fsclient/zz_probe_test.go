package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

func TestZZProbe(t *testing.T) {
	for _, c := range []struct {
		name string
		make func(seed uint64) *fsRun
	}{
		{"writeback", func(s uint64) *fsRun { return newFSRun(t, s, plants{readFromBuffer: true}) }},
		{"mixed", func(s uint64) *fsRun { return newMixRun(t, s, plants{readFromBuffer: true}) }},
	} {
		got := map[string][]uint64{}
		for seed := range uint64(seeds.For(150, 150)) {
			r := c.make(seed)
			r.writeBack = true
			if err := r.run(); err != nil {
				e := err.Error()
				got[e[:min(len(e), 90)]] = append(got[e[:min(len(e), 90)]], seed)
			}
		}
		for e, s := range got {
			t.Logf("%s: %d of 150: %s: %v", c.name, len(s), e, s[:min(len(s), 12)])
		}
	}
}
