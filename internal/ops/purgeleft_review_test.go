package ops

import (
	"strings"
	"testing"
)

// A file left on a PG that the table shows active: the punch is not answered though every member is up. The text must
// not say that the PG doesn't serve and send the operator to bring back disks that are all there; for a drain the same
// status says that such a PG is active and the fault is on the way there.
func TestReviewAFileLeftOnAnActivePGIsNotBlamedOnItsDisks(t *testing.T) {
	cl := newCluster(3)
	st := cl.status()
	if st.State != Healthy {
		t.Fatalf("the cluster is %v:\n%s", st.State, st.Text())
	}
	if len(st.PGs) == 0 {
		t.Fatal("no PG")
	}
	pg := st.PGs[0]
	if pg.Up < pg.MinLive || pg.Health != Healthy {
		t.Fatalf("PG %+v is not active", pg)
	}
	cl = newCluster(3)
	cl.node(1).Replicas[0].Purge = &PurgeFacts{HasTable: true, Running: true, Pending: 1, Left: &PurgeLeft{Volume: 3, Inode: 0x2a, Chunk: 4, PG: &PGName{Pool: pg.Pool, PG: pg.PG}, ForUs: 90_000_000, Files: 1}}
	text := cl.status().Text()
	if i := strings.Index(text, "it can't free"); i < 0 {
		t.Fatalf("no item for the file:\n%s", text)
	} else if strings.Contains(text[i:], "does not serve; bring its disks back") {
		t.Errorf("PG %d.%d has %d of %d members up and is healthy, but status says\n%s", pg.Pool, pg.PG, pg.Up, len(pg.Members), text)
	}
}
