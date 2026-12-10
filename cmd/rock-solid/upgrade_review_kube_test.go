package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

func healthyOneNode(t *testing.T) *httptest.Server {
	tb := ops.Table{Epoch: 3, Pools: []ops.PoolTable{{Pool: 1, Replicas: 1, MinLive: 1, PGs: []ops.PG{{Interval: 2, Activated: 2, Recovered: true, Members: []ops.TableMember{{Disk: 1, Mark: "up"}}}}}}}
	k := &ops.Ctl{Format: 1, Pools: []ops.Pool{{Pool: 1, Replicas: 1, MinLive: 1, PGCount: 1}}, MapV: 1, Table: tb,
		Groups: []ops.Group{{Group: 1, Voters: []ops.Voter{{ID: 1, Node: 1}}}},
		Disks:  []ops.RecordedDisk{{Disk: 1, Log: 101, Node: 1, Device: 1, Up: true, Class: "ssd"}}}
	l := &ops.Leader{Pools: []ops.PoolState{{Pool: 1, Ready: true, Capacity: 3 << 20, Held: 1 << 20, Available: 2 << 20, Raw: 3 << 20, Balanced: 3 << 20}},
		PGs: []ops.LeadPG{{Pool: 1, PG: 0, Interval: 2, Active: true}}, Disks: []ops.LeaderDisk{{Disk: 1, Mark: "up", HeardAgeUs: 400_000}}}
	f := ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: 1, Release: release, Roles: []string{"control-plane", "storage"}},
		Replicas: []ops.Replica{{Group: 1, ID: 1, Term: 2, Leader: 1, Lease: true, Applied: 10}}, Ctl: k, Leader: l, Table: tb,
		Disks:   []ops.Disk{{Disk: 1, State: "open", Path: "/dev/disk/by-id/nvme-1"}},
		Map:     ops.Map{Epoch: 3, Format: 1, ReportsTo: 1},
		Members: []ops.Member{{Disk: 1, Pool: 1, PG: 0, Interval: 2, Role: "primary", Active: true, State: "recovered"}}}
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(b) }))
	t.Cleanup(srv.Close)
	return srv
}

// Review upgradewalk, blocker 3: outside Kubernetes the walk restarts nodes with --restart, as the
// upgrade page's command does without --kubectl none, yet it lists client pods through kubectl
// first and refuses when the host has none, where the walk on main started.
func TestUpgradeOffKubernetesNeedsNoKubectl(t *testing.T) {
	srv := healthyOneNode(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	var out, errs strings.Builder
	code := runUpgrade([]string{"--dry-run", "--restart", "true", "--nodes", srv.Listener.Addr().String(), "--timeout", "1s"}, &out, &errs)
	if code != 0 || !strings.Contains(out.String(), "1. node-1") {
		t.Fatalf("a dry run off Kubernetes, kubectl not installed, exits %d: %s%s", code, out.String(), errs.String())
	}
}
