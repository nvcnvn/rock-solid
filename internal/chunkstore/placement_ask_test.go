package chunkstore

import "testing"

// An ask holds off the recovered report of its own PG, and of no other.
func TestAnAskHoldsOffTheReportOfItsOwnPGAlone(t *testing.T) {
	for asker := range 2 {
		l := placed(t, nodesOf(rep(3, 2048), 4, 3, 2))
		l.grow(0, 2, 0)
		moved := l.raised(t, l.inputs(2))
		if len(moved) != 2 {
			t.Fatalf("two moves raised %v", moved)
		}
		in := l.inputs(0)
		for i, g := range moved {
			x := PGInterval{pg(g), l.pools().PGs[g].Interval}
			in.Recovered = append(in.Recovered, x)
			if i == asker {
				in.Asks = append(in.Asks, x)
			}
		}
		l.raised(t, in)
		for i, g := range moved {
			if e := l.pools().PGs[g]; (e.leaving() >= 0) != (i == asker) {
				t.Errorf("PG %d asked, PG %d after both reports: %v", moved[asker], g, e.Members)
			}
		}
	}
}
