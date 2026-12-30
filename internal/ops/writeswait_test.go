package ops

import (
	"fmt"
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
	m := &c.node(1).Mounts[0]
	p.UnheardMounts, p.UnheardFrom = 5, []UnheardMount{{Session: c.node(1).Session.ID, Node: 1, RenewedAgeUs: 2_000_000}, {Session: 900, Node: 9}, {Session: 901, Node: 8}, {Session: 902, Node: 7}}
	st = c.status()
	named := fmt.Sprintf("the mount of volume %d on node-1", m.Volume)
	if i = slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "writes_wait" }); i < 0 || !strings.HasSuffix(st.Now[i].Text, " yet: "+named+", session 900 on node-9, session 901 on node-8, 2 more") {
		t.Fatalf("named mounts: items %+v", st.Now)
	}
	if s, err = st.Explain("pool", "1"); err != nil || !strings.Contains(s, "\n         "+named+": its session was renewed 2s ago, with no word yet of what it may write\n") ||
		!strings.Contains(s, "\n         session 902 on node-7: this leader has not renewed its session yet, as in the first seconds of its lead; if it stays so, its daemon is gone") ||
		!strings.Contains(s, "\n         and 1 more\n") {
		t.Fatalf("explain pool of named mounts: %v\n%s", err, s)
	}
}
