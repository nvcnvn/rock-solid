package node

import (
	"bytes"
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

var operatorFixture = flag.String("operator-fixture", "", "write the operator docs' saved answers to this directory (cmd/rock-solid/testdata/operator)")

// fixtureEpoch dates the fixture's simulated time zero, so the pages it feeds print a plausible date.
var fixtureEpoch = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// operatorFixtures is where the operator pages' runnable examples read the fixture from.
const operatorFixtures = "../../cmd/rock-solid/testdata/operator"

// The saved answers the operator pages' runnable examples read are what this run writes now: every
// node's facts once the run, its pool at three copies, settled (healthy), then with storage node 6
// stopped past node_down_after (node-down), each a support bundle's layout, dated by its manifest.
// -operator-fixture <dir> writes them there in place of checking them, so a change to the facts
// rewrites the fixture, and the pages then show the change (TestOperatorDocs -update).
func TestOperatorFixture(t *testing.T) {
	var diff []string
	for seed := uint64(1); seed <= 10; seed++ {
		if diff = writeFixtures(t, seed); len(diff) == 0 {
			return
		}
		t.Logf("seed %d: %v", seed, diff)
	}
	t.Errorf("%v differ from what the run writes now: go test ./internal/node -run '^TestOperatorFixture$' -operator-fixture $PWD/cmd/rock-solid/testdata/operator rewrites them", diff)
}

// writeFixtures writes the answers of seed's run and returns where they differ from the saved ones, each state looked at for a few seconds:
// an eviction under way or a new control-plane leader, which the schedule times, shows in the facts.
func writeFixtures(t *testing.T, seed uint64) []string {
	dir := *operatorFixture
	if dir == "" {
		dir = t.TempDir()
	}
	r := newNodesRun(t, seed, loopPlants{})
	if err := r.setup(); err != nil {
		t.Fatal(err)
	}
	r.rep3()
	if err := r.settle(); err != nil {
		t.Fatal(err)
	}
	saved := func(state string) (diff []string) {
		for range 10 {
			writeFixture(t, filepath.Join(dir, state), r.ring.take())
			if *operatorFixture != "" {
				return nil
			}
			if diff = fixtureDiff(t, filepath.Join(operatorFixtures, state), filepath.Join(dir, state)); len(diff) == 0 {
				return nil
			}
			r.until(Interval, func() bool { return false })
		}
		return diff
	}
	if diff := saved("healthy"); len(diff) != 0 {
		return diff
	}
	r.crash(6, 3600*Interval, r.s.Time()+3600*Interval)
	r.until(15*Interval, func() bool { return false })
	return saved("node-down")
}

// fixtureDiff is where the files of want and got differ, a JSON file by its shape and the nodes' facts by the fields they have
// together: the schedule says which node leads the control plane, whose facts hold the leader's, and which seconds an eviction is under way.
func fixtureDiff(t *testing.T, want, got string) (diff []string) {
	facts := [2]map[string]bool{{}, {}}
	if err := filepath.WalkDir(want, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(want, p)
		w, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		g, err := os.ReadFile(filepath.Join(got, rel))
		switch {
		case err != nil:
			diff = append(diff, rel)
		case filepath.Base(p) == "facts.json":
			return cmp.Or(jsonFields(w, facts[0]), jsonFields(g, facts[1]))
		case filepath.Ext(p) == ".json" && !bytes.Equal(jsonShape(g), jsonShape(w)) || filepath.Ext(p) != ".json" && !bytes.Equal(g, w):
			diff = append(diff, rel)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for k := range facts {
		for f := range facts[k] {
			if !facts[1-k][f] {
				diff = append(diff, "the facts' "+f)
			}
		}
	}
	slices.Sort(diff)
	return diff
}

// jsonFields adds the path and value kind of each field of the JSON document b to fields.
func jsonFields(b []byte, fields map[string]bool) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	var add func(string, any)
	add = func(at string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, e := range v {
				add(at+"."+k, e)
			}
		case []any:
			for _, e := range v {
				add(at+"[]", e)
			}
		default:
			fields[fmt.Sprintf("%s %T", at, v)] = true
		}
	}
	add("", v)
	return nil
}

// jsonShape is a JSON document's fields and value kinds without their values: a schedule change moves
// every time and index in the fixture, while a field added, renamed or dropped is what makes the pages'
// saved answers stale.
func jsonShape(b []byte) []byte {
	var v any
	if json.Unmarshal(b, &v) != nil {
		return b
	}
	var shape func(any) any
	shape = func(v any) any {
		switch v := v.(type) {
		case map[string]any:
			m := map[string]any{}
			for k, e := range v {
				m[k] = shape(e)
			}
			return m
		case []any:
			seen := map[string]any{}
			for _, e := range v {
				s := shape(e)
				k, _ := json.Marshal(s)
				seen[string(k)] = s
			}
			return seen
		default:
			return fmt.Sprintf("%T", v)
		}
	}
	out, _ := json.Marshal(shape(v))
	return out
}

// rep3 has the leader change the run's pool to three copies, each on another disk: node 5 holds two
// disks, so a pool of one copy a node would strand its capacity.
func (r *nodesRun) rep3() { r.copies(3) }

func (r *nodesRun) copies(replicas int) {
	l := r.leader()
	r.s.Node(uint32(l)+firstVoter).Call(core.NodeID{Node: uint32(l) + firstVoter}, func(ctx *core.Context, acts []core.Action) []core.Action {
		c := r.vs[l].h.Control()
		ds := c.AppendDisks(nil)
		for i := range ds {
			for _, e := range c.Disks() {
				if e.ID == ds[i].ID {
					ds[i].Node, ds[i].Class = e.Node, e.Class
				}
			}
		}
		minLive := replicas/2 + 1
		if err := c.SetPool(runPool, chunkstore.PoolSpec{Replicas: &replicas, MinLive: &minLive, FailureDomain: chunkstore.DomainDisk}, ds); err != nil {
			r.t.Fatal(err)
		}
		return acts
	})
}

func writeFixture(t *testing.T, dir string, s snapshot) {
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	man := ops.BundleManifest{Schema: ops.BundleV1, Made: fixtureEpoch.Add(time.Duration(s.at) * time.Microsecond).Format(time.RFC3339)}
	man.Since = man.Made
	for _, n := range s.nodes {
		bn := ops.BundleNode{Addr: fmt.Sprintf("10.0.0.%d:9400", n.id), Node: n.id}
		if n.down {
			bn.Error = "dial tcp " + bn.Addr + ": connect: connection refused"
		} else {
			bn.Dir = fmt.Sprintf("nodes/%d/", n.id)
			var v any
			if err := json.Unmarshal(n.body, &v); err != nil {
				t.Fatal(err)
			}
			b, _ := json.MarshalIndent(v, "", " ")
			writeFile(t, filepath.Join(dir, bn.Dir, "facts.json"), b)
		}
		man.Nodes = append(man.Nodes, bn)
	}
	b, _ := json.MarshalIndent(&man, "", " ")
	writeFile(t, filepath.Join(dir, "manifest.json"), b)
}

func writeFile(t *testing.T, p string, b []byte) {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}
