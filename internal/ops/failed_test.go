package ops

import (
	"strings"
	"testing"
	"time"
)

// explain mount says why calls failed with an error, the newest first, that the host was suspended, and what a restarted daemon dropped.
func TestExplainMountSaysWhyCallsFailed(t *testing.T) {
	c := newCluster(1)
	m := &c.node(1).Mounts[0]
	m.Failed = []MountFailed{{Why: FailedUnfound, Count: 3, AgeUs: 60_000_000, Op: "READ", Inode: 0x2a}, {Why: FailedSuspend, Count: 1, AgeUs: 5_000_000, Op: "GETATTR", Inode: 0x2b},
		{Why: "a later release's", Count: 1, AgeUs: 70_000_000, Op: "READ", Inode: 1}}
	m.Resume = &MountResume{AgeUs: 6_000_000, SleptUs: 35_000_000, DroppedFiles: 2}
	m.Takeover = &MountTakeover{Host: MountResume{AgeUs: 90_000_000, SleptUs: 1}, SavedSleptUs: 500, ReadSleptUs: 501}
	c.node(1).Node.Wall = "2026-11-28T14:04:30.25Z"
	text, err := c.status().Explain("mount", "3")
	want := "failed   1 call with an error, the last 5s ago, at 2026-11-28 14:04:25.250 UTC (GETATTR of inode 0x2b): " + FailedText(FailedSuspend) + "\n" +
		"failed   3 calls with an error, the last 1m0s ago, at 2026-11-28 14:03:30.250 UTC (READ of inode 0x2a): " + FailedText(FailedUnfound) + "\n" +
		"failed   1 call with an error, the last 1m10s ago, at 2026-11-28 14:03:20.250 UTC (READ of inode 0x1): a later release's\n" +
		"resumed  6s ago, at 2026-11-28 14:04:24.250 UTC: its host was suspended for 35s, so the kernel dropped its cached attributes of 2 files\n" +
		"restart  its daemon took the mount over from the one before 1m30s ago, at 2026-11-28 14:03:00.250 UTC; it dropped nothing the kernel had cached\n"
	if err != nil || !strings.Contains(text, want) {
		t.Errorf("explain mount lacks\n%s\n%v in\n%s", want, err, text)
	}
	if got := FailedLines(nil, &MountResume{Moved: true}, &MountTakeover{Host: MountResume{SleptUs: 2_000_000, DroppedFiles: 1}}, time.Time{}); !strings.Contains(got, "its virtual machine was restored or moved") ||
		!strings.Contains(got, "its host was suspended for 2s meanwhile, so the kernel dropped its cached attributes of 1 file\n") {
		t.Errorf("a moved machine and a take after a suspend read %q", got)
	}
}
