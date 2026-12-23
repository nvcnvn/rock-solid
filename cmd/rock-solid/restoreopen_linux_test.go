package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A cluster's first data group serves while it is empty, as a restored one does on a storage node
// of a build that does not close it: a load of it stops before it puts any of the export.
func TestALoadStopsWhereAnEmptyGroupServesClients(t *testing.T) {
	t.Parallel()
	dir := testDir(t)
	base := freeBase(t, 3)
	pc, _ := runCtlOn(t, dir, base, true)
	dev := filepath.Join(dir, "open-dev")
	device(t, dev, false)
	var out output
	startNode(t, fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -device %s", base, ctlGroup, base+1, dev), &out)
	if !settles(pc, func() bool {
		return onCtl(t, pc, func(_ *core.Context, c *meta.Control) bool { return hosts(c, 2, 1, 1) })
	}) {
		t.Fatalf("the node never hosted the first data group's voter; the node said:\n%s", out.String())
	}
	cfg, err := parseMeta([]string{"meta", "restore", "-from", filepath.Join(dir, "none"), "-ctl", fmt.Sprintf("1=127.0.0.1:%d", base), "-group", fmt.Sprint(ctlGroup),
		"-peers", fmt.Sprintf("2=127.0.0.1:%d", base+1)})
	if err != nil {
		t.Fatal(err)
	}
	var m meta.Membership
	if _, err := sendAdmin(cfg.adminConfig, &meta.Admin{Op: meta.AdminMembership}, &m); err != nil {
		t.Fatal(err)
	}
	// The load takes the groups for a first restore's.
	m.Plans[0].ID = m.Plans[1].ID - 2
	end := time.Now().Add(30 * time.Second)
	if err := loadExport(cfg, &m, end, &out); !errors.Is(err, errOpenGroup) {
		t.Fatalf("a load of a group that serves clients ended with %v", err)
	}
	kvs, err := scanVolumes(cfg.Peers, &m, []byte{meta.SpaceVolume}, end)
	if err != nil || len(kvs) != 1 || !meta.IsGroupKey(kvs[0].Key) {
		t.Fatalf("the group holds %+v, %v; want the load's record alone", kvs, err)
	}
}
