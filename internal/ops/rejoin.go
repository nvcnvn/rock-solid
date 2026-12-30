package ops

import (
	"fmt"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// storeFull reports a disk whose store stopped for want of a free segment.
func (d *DiskStatus) storeFull() bool { return d.Error == disklog.ErrNoSpace.Error() }

// rejoinText is the cause and rejoin lines of explain disk for a down disk: why the leader's
// detector holds it down, and what its return waits on. The wait is the longer of flap_window
// when flap damping holds it and slow_disk_window when it failed or was slow, counted from the
// first of the heartbeats that have been normal since; a silent or once-stalled disk waits for the next.
func (d *DiskStatus) rejoinText() string {
	var cause string
	switch d.Cause {
	case "silent":
		cause = "silent: no heartbeat for node_down_after, or no answer to a probe"
	case "full":
		cause = "its log is full: no room for a peering decision even in the reserve segment lent to decisions, or for a recovery copy it kept refusing; held down while its heartbeats say full"
	case "stalled":
		cause = "stalled once: its oldest I/O passed member_timeout, or a probe showed it so; a first stall within flap_window is not counted as failing"
	case "failed":
		cause = "failed: it stalled again within flap_window, past node_down_after or under an earlier leader, its log failed, a probe showed either, or its latency stayed past slow_disk_factor for slow_disk_window"
		if d.storeFull() {
			cause = "its log is full: its store stopped with no free segment left and nothing its cleaner could free (see cleaner)"
		}
	default:
		return "cause    not known: no leader was read, or the one read does not hold the disk down itself (it runs an older release)\n"
	}
	if d.Damped {
		cause += fmt.Sprintf("; flap damping holds it down too, after %d marks within flap_window", d.Flaps)
	}
	if d.Flicker.Out {
		rejoin := "only while a PG it belongs to cannot serve without it: it is out of use for flickering"
		if d.Needed && !(d.Damped && d.Refilled) {
			rejoin = fmt.Sprintf("once its heartbeats have been normal for node_down_after (%s), though it is out of use for flickering: a PG it belongs to cannot serve without it", time.Duration(chunkstore.NodeDownAfter)*time.Microsecond)
		}
		return fmt.Sprintf("cause    %s\nrejoin   %s; take it back with rock-solid disk undrain %d\n", cause, rejoin, d.Disk)
	}
	if d.storeFull() {
		return fmt.Sprintf("cause    %s\nrejoin   %s\n", cause, "once a restart of its node opens its store with room and its heartbeats are normal; nothing frees its log while it is stopped: free space on it or add a disk to the pool")
	}
	if d.Error != "" {
		return fmt.Sprintf("cause    %s\nrejoin   %s\n", cause, "once a restart of its node opens its store and its heartbeats are normal: its store stopped ("+d.Error+") and stays so until then")
	}
	if d.Cause == "full" {
		return fmt.Sprintf("cause    %s\nrejoin   %s\n", cause, "once its heartbeats stop saying full, as a failed disk; nothing frees its log for it: free space on it or add a disk to the pool, and do not declare it lost, as it still serves recovery reads")
	}
	wait, window := time.Duration(0), ""
	switch {
	case d.Damped:
		wait, window = time.Duration(chunkstore.FlapWindow)*time.Microsecond, "flap_window"
	case d.Cause != "silent" && d.Cause != "stalled":
		wait, window = time.Duration(chunkstore.SlowDiskWindow)*time.Microsecond, "slow_disk_window"
	}
	rejoin := "at its next normal heartbeat"
	if window != "" && d.Needed && !(d.Damped && d.Refilled) {
		if d.Normal {
			rejoin = "at the leader's next pass"
		}
		rejoin += ": a PG it belongs to cannot serve without it"
		if d.Damped {
			rejoin += ", and placement cannot refill its member there"
		}
		return fmt.Sprintf("cause    %s\nrejoin   %s\n", cause, rejoin)
	}
	switch normal := time.Duration(d.NormalAgeUs) * time.Microsecond; {
	case window == "" && d.Normal:
		rejoin = "at the leader's next pass: its heartbeats are normal"
	case window == "":
	case !d.Normal:
		rejoin = fmt.Sprintf("after %s (%s) of normal heartbeats, which have not started", window, wait)
	case normal >= wait:
		rejoin = fmt.Sprintf("at the leader's next pass: its heartbeats have been normal for %s, past %s (%s)", normal.Round(time.Second), window, wait)
	default:
		rejoin = fmt.Sprintf("after %s (%s) of normal heartbeats: normal for %s, so in %s", window, wait, normal.Round(time.Second), (wait - normal).Round(time.Second))
	}
	switch {
	case d.Damped && d.Refilled:
		rejoin += "; not lifted early though a PG it belongs to cannot serve without it: placement can refill its member there"
	case d.Damped:
		rejoin += "; sooner while a PG it belongs to cannot serve without it and placement cannot refill its member there"
	case window != "":
		rejoin += "; sooner while a PG it belongs to cannot serve without it"
	}
	return fmt.Sprintf("cause    %s\nrejoin   %s\n", cause, rejoin)
}

// rejoin is what a down disk's return waits for, "" when no leader read says.
func (d *DiskStatus) rejoin() string {
	_, r, _ := strings.Cut(d.rejoinText(), "\nrejoin   ")
	return strings.TrimSuffix(r, "\n")
}
