package ops

import (
	"fmt"
	"slices"
	"strings"
)

// Metrics is st's verdicts in the Prometheus text format: rock_solid_state, the state, and
// rock_solid_rule, 1 for each rule an item now or coming up comes from and 0 for every other; and each disk's flickers.
func (st *Status) Metrics() string {
	var b strings.Builder
	b.WriteString("# HELP rock_solid_state The cluster's health state, rock-solid status's exit code: 0 healthy, 1 degraded, 2 at risk, 3 unavailable, 4 safety check failed, 5 not enough read.\n")
	b.WriteString("# TYPE rock_solid_state gauge\n")
	b.WriteString(fmt.Sprintf("rock_solid_state %d\n", st.State))
	b.WriteString("# HELP rock_solid_rule 1 while the rule fires, now or coming up; raises is the state it raises.\n")
	b.WriteString("# TYPE rock_solid_rule gauge\n")
	for _, r := range Rules {
		on := 0
		if st.Fires(r.ID) {
			on = 1
		}
		b.WriteString(fmt.Sprintf("rock_solid_rule{id=%q,raises=%q} %d\n", r.ID, StateName(r.Raises), on))
	}
	st.flickerMetrics(&b)
	return b.String()
}

// Fires reports whether an item now or coming up comes from rule id.
func (st *Status) Fires(id string) bool {
	is := func(it Item) bool { return it.Rule == id }
	return slices.ContainsFunc(st.Now, is) || slices.ContainsFunc(st.Coming, is)
}
