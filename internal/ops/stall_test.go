package ops

import (
	"strings"
	"testing"
)

// A disk the detector found stalled once, not failed, is not failing: status gives no drain advice,
// and explain disk says when it last stalled and how old its oldest I/O was then (#197).
func TestAStallNotFoundFailedIsNotFailing(t *testing.T) {
	c := newCluster(1)
	l := &c.node(10).Leader.Disks[0]
	l.Stalled, l.StallAgeUs, l.StallIOUs = true, 30_000_000, 1_200_000
	st := c.status()
	if text := st.Text(); strings.Contains(text, "failing_disk") || strings.Contains(text, "drain the disk") {
		t.Fatalf("a disk stalled once reads failing:\n%s", text)
	}
	out, err := st.Explain("disk", "1")
	if err != nil || !strings.Contains(out, "; last stalled ") || !strings.Contains(out, ", its oldest I/O 1.2s old\n") {
		t.Fatalf("explain disk: %v\n%s", err, out)
	}
	l.Failed = "stalled twice, not with its pool"
	if text := c.status().Text(); !strings.Contains(text, "is failing: found failed within flap_window: stalled twice, not with its pool · failing_disk") {
		t.Fatalf("a disk found failed:\n%s", text)
	}
}
