package node

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
//
// Two runs led by different nodes write it: with one, a fault in what a node shows only while another leads would pass
// whenever that node leads.
func TestOperatorFixture(t *testing.T) {
	var diff []string
	led := uint32(0)
	for seed := uint64(1); seed <= 30; seed++ {
		d, lead := writeFixtures(t, seed)
		switch {
		case len(d) != 0:
			diff = d
			t.Logf("seed %d, led by node %d: %v", seed, lead, d)
		case *operatorFixture != "" || led != 0 && led != lead:
			return
		default:
			led = lead
		}
	}
	t.Errorf("%v differ from what the run writes now: go test ./internal/node -run '^TestOperatorFixture$' -operator-fixture $PWD/cmd/rock-solid/testdata/operator rewrites them", diff)
}

// writeFixtures writes the answers of seed's run and returns where they differ from the saved ones and the node that led last, each state looked at for a few seconds:
// an eviction under way or a new control-plane leader, which the schedule times, shows in the facts.
func writeFixtures(t *testing.T, seed uint64) (diff []string, lead uint32) {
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
		return diff, uint32(r.leader()) + firstVoter
	}
	r.crash(6, 3600*Interval, r.s.Time()+3600*Interval)
	r.until(15*Interval, func() bool { return false })
	return saved("node-down"), uint32(r.leader()) + firstVoter
}

// fixtureDiff is where the files of want and got differ, a JSON file by its shape and the nodes' facts by the set of fields each node
// shows, in any order of the nodes: the schedule says which node leads the control plane, whose facts hold the leader's.
func fixtureDiff(t *testing.T, want, got string) (diff []string) {
	var facts [2][]string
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
			for k, b := range [][]byte{w, g} {
				fields := map[string]bool{}
				if err := jsonFields(b, fields); err != nil {
					return err
				}
				facts[k] = append(facts[k], strings.Join(slices.Sorted(maps.Keys(fields)), " "))
			}
		case filepath.Ext(p) == ".json" && !bytes.Equal(jsonShape(g), jsonShape(w)) || filepath.Ext(p) != ".json" && !bytes.Equal(g, w):
			diff = append(diff, rel)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(facts[0])
	slices.Sort(facts[1])
	for i, w := range facts[0] {
		if g := facts[1][i]; g != w {
			diff = append(diff, fmt.Sprintf("a node's facts, by field: %v where the fixture has %v", less(g, w), less(w, g)))
		}
	}
	return diff
}

// less is the fields of a that b lacks.
func less(a, b string) []string {
	of := strings.Fields(b)
	return slices.DeleteFunc(strings.Fields(a), func(f string) bool { return slices.Contains(of, f) })
}

// Facts that a follower of the control plane shows and only its leader should differ from the saved ones, whichever node leads.
func TestAFieldOnTheWrongNodeDiffersFromTheFixture(t *testing.T) {
	leader, follower := `{"Map":{"Epoch":1},"Lead":{"Disks":2}}`, `{"Map":{"Epoch":1}}`
	write := func(nodes ...string) string {
		dir := t.TempDir()
		for n, s := range nodes {
			at := filepath.Join(dir, fmt.Sprint(n+1))
			if err := os.MkdirAll(at, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(at, "facts.json"), []byte(s), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	want := write(leader, follower)
	if d := fixtureDiff(t, want, write(follower, leader)); len(d) != 0 {
		t.Errorf("another node leads: %v", d)
	}
	if d := fixtureDiff(t, want, write(leader, leader)); len(d) == 0 {
		t.Error("a follower that shows its leader's facts is not told from one that does not")
	}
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
