package ops

import (
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/meta"
)

// #508: after the control plane's leader changed, a pool that is at its write limit only with what mounts not heard from may
// still write has room. status says that its writes wait and for how many mounts, not that it is full, a volume of it has the
// same verdict, and explain pool says how much is held back; with room for that too, no rule fires and explain alone tells it.
func TestAPoolWhoseWritesWaitForMountsIsNotCalledFull(t *testing.T) {
	c := newCluster(1)
	p := &c.node(10).Leader.Pools[0]
	p.UnheardMounts, p.Unheard = 1, meta.WritebackBuffer
	st := c.status()
	s, err := st.Explain("pool", "1")
	if err != nil || st.Fires("writes_wait") || !strings.Contains(s, "\nunheard  256.0 MiB held back for 1 mount the control plane has not heard from yet\n") {
		t.Fatalf("a mount not heard from, with room for it: %v, items %+v\n%s", err, st.Now, s)
	}
	p.WritesWait, p.UnheardMounts, p.Unheard = true, 2, 2*meta.WritebackBuffer
	st = c.status()
	const want = "has room; its writes wait for 2 mounts the control plane has not heard from yet"
	i := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "writes_wait" })
	if i < 0 || st.Now[i].Text != "pool 1 "+want || st.Now[i].Explain != "rock-solid explain pool 1" || st.Fires("pool_full") {
		t.Fatalf("items %+v", st.Now)
	}
	if s, err = st.Explain("pool", "1"); err != nil || !strings.HasPrefix(s, "pool 1  writes_wait\n") ||
		!strings.Contains(s, "\nunheard  512.0 MiB held back for 2 mounts the control plane has not heard from yet: the pool has room, its writes wait for them\n") {
		t.Fatalf("explain pool: %v\n%s", err, s)
	}
	v := VolumeStatus{Pool: 1}
	v.poolVerdict(st)
	if !strings.Contains(strings.Join(v.Concerns, "\n"), want) {
		t.Fatalf("the volume's verdict: %+v", v)
	}
}
