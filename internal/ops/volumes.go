package ops

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// VolumeStatus is a volume a node mounts or a persistent volume of this cluster's driver names:
// its pool (0 when neither a mount nor its persistent volume names one), its claim as
// namespace/name, the persistent volume's name and its size from it ("" and 0 without one), the pool's free
// bytes (FreeKnown false when no pool figure was read), its mounts with a session, the slowest of their
// LatencyP99Us and the sum of their answers a second, and its verdict: the worst of its pool's PGs
// and of its mounts, with a concern for each.
type VolumeStatus struct {
	Volume       uint32    `json:"volume"`
	Pool         uint32    `json:"pool"`
	Claim        string    `json:"claim" name:"yes"`
	PV           string    `json:"pv,omitempty" name:"yes"`
	Size         uint64    `json:"size_bytes"`
	Free         uint64    `json:"pool_free_bytes"`
	FreeKnown    bool      `json:"pool_free_known"`
	Mounts       uint32    `json:"mounts"`
	LatencyP99Us core.Tick `json:"latency_p99_us"`
	PerSec       uint64    `json:"answered_per_s"`
	State        State     `json:"state"`
	Name         string    `json:"state_name" name:"no"`
	Concerns     []string  `json:"concerns" name:"yes"`
}

func volumes(st *Status, k *Kube) []VolumeStatus {
	out := []VolumeStatus{}
	at := func(id uint32) *VolumeStatus {
		i := slices.IndexFunc(out, func(v VolumeStatus) bool { return v.Volume == id })
		if i < 0 {
			out, i = append(out, VolumeStatus{Volume: id, Concerns: []string{}}), len(out)
		}
		return &out[i]
	}
	if k != nil {
		for _, pv := range k.Volumes {
			if pv.Volume != 0 {
				v := at(pv.Volume)
				v.Claim, v.PV, v.Size, v.Pool = pv.Claim, pv.Name, pv.Size, cmp.Or(v.Pool, pv.Pool)
			}
		}
	}
	for _, m := range st.Mounts {
		if m.Volume == 0 {
			continue
		}
		v := at(m.Volume)
		who := "the mount on " + mountNode(m)
		if pods := cmp.Or(m.Pod, strings.Join(m.Pods, ", ")); pods != "" {
			who = pods + "'s mount on " + mountNode(m)
		}
		if m.State == "no session" {
			v.concern(m.Health, who+" has no session yet: "+m.Why)
			continue
		}
		v.Pool, v.Mounts, v.PerSec = cmp.Or(m.Pool, v.Pool), v.Mounts+1, v.PerSec+m.AnsweredPerSec
		v.LatencyP99Us = max(v.LatencyP99Us, m.LatencyP99Us)
		for _, f := range mountRules(m) {
			v.concern(RuleByID(f.id).Raises, who+" "+f.what)
		}
		if m.PendingErrors > 0 {
			v.concern(Degraded, fmt.Sprintf("%s has %s whose next request fails: its writes were lost or its session fenced", who, count(int(m.PendingErrors), "file handle")))
		}
	}
	for i := range out {
		v := &out[i]
		if j := slices.IndexFunc(st.Capacity, func(c Capacity) bool { return c.Pool == v.Pool }); j >= 0 {
			v.Free, v.FreeKnown = st.Capacity[j].Free, true
		}
		v.poolVerdict(st)
		v.Name = StateName(v.State)
	}
	slices.SortFunc(out, func(a, b VolumeStatus) int { return cmp.Compare(a.Volume, b.Volume) })
	return out
}

// host is n's host as this collector reached it, or, read from saved answers, as the nodes read
// list it among their hosts.
func (v *view) host(n NodeStatus) string {
	if host, _, ok := splitPort(n.Addr); ok {
		return host
	}
	for _, f := range v.read {
		for _, h := range f.Node.Hosts {
			if host, _, ok := splitPort(h.Addr); ok && h.Node == n.Node && !h.Ctl {
				return host
			}
		}
	}
	return ""
}

func (v *VolumeStatus) concern(s State, text string) {
	v.State = max(v.State, s)
	v.Concerns = append(v.Concerns, text)
}

// pgRules are the rules a PG raises, with what an item says of the PGs, in the order status lists them.
var pgRules = []struct{ id, what string }{
	{"pg_unavailable", "below min_live: their writes stop"},
	{"pg_unavailable", "stopped: no active primary serves their current interval"},
	{"unfound", "with unfound chunks"},
	{"one_clean_copy", "with one clean copy of some chunk"},
	{"one_clean_copy", "with one member up, their copies unknown"},
	{"pg_short", "with fewer clean copies than they should have"},
	{"pg_peering", "peering"},
	{"pg_unknown", "unknown: neither their primary nor the leader was read"},
}

// pgRule is the rule p raises, the zero value for none.
func pgRule(p *PGStatus) struct{ id, what string } {
	i := -1
	switch {
	case p.Up < p.MinLive:
		i = 0
	case p.State == "stopped":
		i = 1
	case p.Known && p.Unfound > 0:
		i = 2
	case p.Health == AtRisk && !p.Known:
		i = 4
	case p.State == "unknown":
		i = 7
	case p.State == "peering":
		i = 6
	case p.Health == AtRisk:
		i = 3
	case p.Health == Degraded:
		i = 5
	}
	if i < 0 {
		return struct{ id, what string }{}
	}
	return pgRules[i]
}

// poolVerdict weighs v's pool, its conditions and its PGs, each at the severity of the rule status
// raises for it, in status's words.
func (v *VolumeStatus) poolVerdict(st *Status) {
	if v.Pool == 0 {
		v.concern(NotEnoughRead, "its pool is not known: no node mounts it and its persistent volume names none")
		return
	}
	if i := slices.IndexFunc(st.Pools, func(p PoolState) bool { return p.Pool == v.Pool }); i >= 0 {
		p := &st.Pools[i]
		for _, c := range []struct {
			on       bool
			id, what string
		}{{p.Full, "pool_full", poolFullWhat}, {p.WritesWait, "writes_wait", p.writesWaitText()}, {p.NearFull, "near_full", nearFullWhat}, {st.stuckNow(p.Pool), "stuck", "has PGs that copy nothing: explain pool says why"}} {
			if c.on {
				v.concern(RuleByID(c.id).Raises, fmt.Sprintf("pool %d %s", v.Pool, c.what))
			}
		}
	}
	var all int
	for _, r := range pgRules {
		n := 0
		for i := range st.PGs {
			if p := &st.PGs[i]; p.Pool == v.Pool && pgRule(p) == r {
				n++
			}
		}
		if n > 0 {
			v.concern(RuleByID(r.id).Raises, fmt.Sprintf("%s of pool %d %s", count(n, "PG"), v.Pool, r.what))
		}
	}
	for _, p := range st.PGs {
		if p.Pool == v.Pool {
			all++
		}
	}
	if all == 0 {
		v.concern(NotEnoughRead, fmt.Sprintf("no PG of pool %d was read", v.Pool))
	}
}
