package node

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
	dir := *operatorFixture
	if dir == "" {
		dir = t.TempDir()
	}
	r := newNodesRun(t, 1, loopPlants{})
	if err := r.setup(); err != nil {
		t.Fatal(err)
	}
	r.rep3()
	if err := r.settle(); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(dir, "healthy"), r.ring.take())
	r.crash(6, 3600*Interval, r.s.Time()+3600*Interval)
	r.until(15*Interval, func() bool { return false })
	writeFixture(t, filepath.Join(dir, "node-down"), r.ring.take())
	if *operatorFixture != "" {
		return
	}
	err := filepath.WalkDir(operatorFixtures, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(operatorFixtures, p)
		want, _ := os.ReadFile(p)
		if got, err := os.ReadFile(filepath.Join(dir, rel)); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s differs from what the run writes now (%v): go test ./internal/node -run '^TestOperatorFixture$' -operator-fixture $PWD/cmd/rock-solid/testdata/operator rewrites it", rel, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// rep3 has the leader change the run's pool to three copies, each on another disk: node 5 holds two
// disks, so a pool of one copy a node would strand its capacity.
func (r *nodesRun) rep3() {
	l := r.leader()
	r.s.Node(uint32(l)+firstVoter).Call(core.NodeID{Node: uint32(l) + firstVoter}, func(ctx *core.Context, acts []core.Action) []core.Action {
		c := r.vs[l].h.Control()
		replicas, ds := 3, c.AppendDisks(nil)
		for i := range ds {
			for _, e := range c.Disks() {
				if e.ID == ds[i].ID {
					ds[i].Node, ds[i].Class = e.Node, e.Class
				}
			}
		}
		if err := c.SetPool(runPool, chunkstore.PoolSpec{Replicas: &replicas, FailureDomain: chunkstore.DomainDisk}, ds); err != nil {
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
