package ops

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// A disk stays out of use after its flickers leave the window, and after its pool's limit changes: status does not then say that
// it flickered 0 times, past its limit of 10, or past a limit it never reached.
func TestADiskOutForLongerThanTheWindowReadsTrue(t *testing.T) {
	for _, f := range []Flicker{{Count: 0, Limit: 10}, {Count: 4, Limit: 10}, {Count: 10, Limit: 20}, {Count: 10, Limit: 0}} {
		cl := newCluster(1)
		f.Out, f.WindowUs, f.OutAgeUs = true, 86_400_000_000, 72*3_600_000_000
		cl.node(10).Leader.Disks[0].Flicker = f
		text := cl.status().Text()
		if !strings.Contains(text, fmt.Sprintf("is out of use: it was taken out 72h ago, after it stalled, failed or turned slow %d times", f.Count)) {
			t.Fatalf("status does not say when the disk went out and why:\n%s", text)
		}
		for line := range strings.Lines(text) {
			if strings.Contains(line, "disk_out") && strings.Contains(line, "past its limit") {
				t.Errorf("%d flickers in the window, the limit %d: %s", f.Count, f.Limit, strings.TrimSpace(line))
			}
		}
	}
}

// A warned disk's item names the disk, its count, the limit and what happens at it; one out of use says what to do, and with
// nowhere to refill how many copies are left. Two flickers warn of nothing.
func TestFlickersAreNamedBeforeAndAfterTheLimit(t *testing.T) {
	for _, c := range []struct {
		f    Flicker
		want []string
	}{
		{Flicker{Count: 2, Limit: 10}, nil},
		{Flicker{Count: 3, Limit: 10}, []string{"flickering_disk", "disk 1 (node-1) stalled, failed or turned slow 3 times in 24h", "at 10 it is taken out of use until rock-solid disk undrain 1"}},
		{Flicker{Count: 12}, []string{"never taken out of use"}},
		{Flicker{Count: 10, Limit: 10, Kept: "min_live"}, []string{"stays in use while a PG would go below min_live"}},
		{Flicker{Count: 10, Limit: 10, Kept: "pool"}, []string{"more than half its pool's disks flicker"}},
		{Flicker{Count: 10, Limit: 10, Out: true, Nowhere: true}, []string{"disk_out", "out of use", "has 2 copies until it is replaced or taken back", "Replace the drive", "rock-solid disk undrain 1"}},
	} {
		cl := newCluster(1)
		c.f.WindowUs = 86_400_000_000
		cl.node(10).Leader.Disks[0].Flicker = c.f
		st := cl.status()
		text := st.Text()
		for _, w := range c.want {
			if !strings.Contains(text, w) {
				t.Errorf("%+v: status lacks %q:\n%s", c.f, w, text)
			}
		}
		if c.want == nil && (st.Fires("flickering_disk") || st.Fires("disk_out")) {
			t.Errorf("%+v is warned of", c.f)
		}
	}
}

// A slow disk may be its node's link: when every disk of the node is slow, status says to check the link first.
func TestASlowNodeNamesItsLink(t *testing.T) {
	for _, c := range []struct {
		slow []uint32
		link bool
	}{{[]uint32{1}, false}, {[]uint32{1, 2}, true}} {
		cl := newCluster(1)
		k := cl.node(10)
		k.Ctl.Disks[1].Node = k.Ctl.Disks[0].Node
		for _, d := range c.slow {
			k.Leader.Disks[d-1].Slow = true
		}
		st := cl.status()
		i := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "failing_disk" })
		if i < 0 {
			t.Fatalf("slow %v: no disk is failing", c.slow)
		}
		if it := st.Now[i]; strings.Contains(it.Text, "network link") != c.link || strings.Contains(it.Action, "network link") != c.link {
			t.Errorf("slow %v: %+v, want the link named %v", c.slow, it, c.link)
		}
	}
}
