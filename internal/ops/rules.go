package ops

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// Rule is one rule behind a state: the state it raises, Healthy for one that only informs or
// forecasts, the facts it reads, the design.md section that says why it matters and its action.
type Rule struct {
	ID     string
	Raises State
	Facts  string
	Reason string
	Action string
}

// Rules is the one rule set: `status`, the UI and the exporter all read it.
var Rules = []Rule{
	{"pg_unavailable", Unavailable, "each PG's members up in the cluster map against min_live; the leader's Blocked PGs no active primary serves", "#pools-and-redundancy", "bring a member's node back"},
	{"unfound", Unavailable, "the unfound chunks a PG's primary or the leader's Blocked condition reports", "#epoch-changes-and-failure-detection", "bring a candidate member back, or give the chunks up"},
	{"group_no_majority", Unavailable, "each group's voters up and halted", "#metadata-layer-metastore", "bring a voter's node back"},
	{"group_lost", Unavailable, "each group's voters up, halted and empty, against the disk record's gone disks and the drives other disks report from", "#metadata-exports", "confirm the voter's drive was wiped, then rock-solid meta restore -from the newest verified export, with every storage node and client stopped"},
	{"restore_loading", Unavailable, "whether each group's leader waits for the load of the metadata restore that made it, and when it last took a part of it", "#metadata-exports", "wait for rock-solid meta restore to end: clients wait with it"},
	{"restore_unfinished", Unavailable, "the same, nothing loaded for 30 s", "#metadata-exports", "run rock-solid meta restore again, from the same export: it starts over, with every storage node and client stopped"},
	{"sessions_behind", Unavailable, "whether each group's leader holds clients' requests for a newer session table than its node has, for longer than 3 s", "#how-a-session-ends", "bring the control plane back, or fix the leader's node's network to it: the requests go on once the node has the table"},
	{"no_leader", Unavailable, "the control-plane voters that answered, none a leader under its lease, or a metadata group's voters read with a majority up, none naming a leader, for longer than a failover", "#health-states", "bring a voter's node back, or check the voters' clocks and network if a majority is up"},
	{"pool_full", Unavailable, "the pool's Full condition", "#volume-size-and-capacity", "delete data or add disks"},
	{"one_clean_copy", AtRisk, "each PG's clean copies, from its primary or the leader's last heartbeat from it", "#epoch-changes-and-failure-detection", "bring the down members back before anything else fails"},
	{"export_failed", AtRisk, "the newest metadata export's verdict, which the control plane records", "#metadata-exports", "read the findings in the export's .failed file; if they name damage, rock-solid meta restore -from the newest verified export, losing every change since it; a later verified export clears this"},
	{"export_overdue", AtRisk, "the newest metadata export's time and how often its exporter runs, which the control plane records", "#metadata-exports", "see why the export job fails: its last Job's log, or run rock-solid meta export by hand"},
	{"unrepaired_block", AtRisk, "the blocks a disk's node reports bad on it that every other member of their PG was asked for and answered with a bad copy too, or another content", "#read-repair-and-scrub", "the blocks' data is lost: restore the files of the inodes named from a backup, or write them again, which clears this"},
	{"failing_needed", AtRisk, "the failing predicate over the disks of degraded PGs' up members and degraded groups' voters", "#alerts-and-capacity", "bring the down members back, then drain the failing disk"},
	{"member_down", Degraded, "the disk record's down marks", "#epoch-changes-and-failure-detection", "bring the node back before its refill starts"},
	{"pg_short", Degraded, "each PG's clean copies, from its primary or the leader's last heartbeat from it", "#epoch-changes-and-failure-detection", "wait for recovery"},
	{"pg_peering", Degraded, "each PG's primary state", "#epoch-changes-and-failure-detection", "wait for peering to finish"},
	{"write_stuck", Degraded, "each PG primary's oldest client write it has not answered, and the disks that write waits on", "#epoch-changes-and-failure-detection", "check the disks explain pg names the write waiting on and the links to their nodes: a member silent past member_timeout should have been marked down"},
	{"pg_unknown", Degraded, "which PGs neither their primary nor the leader reports", "#health-states", "reach the PG's primary or a control-plane voter"},
	{"group_short", Degraded, "each group's voters up and placed", "#metadata-layer-metastore", "bring a voter's node back"},
	{"leader_cut_off", Degraded, "when the control-plane leader last had no majority of the voters in touch, or heard fewer than half of the storage nodes, since when that comes back, and the disks silent since", "#failure-detection", "wait until it hears them or marks them down; if it comes again and again, check the network and the load of the leader's machine"},
	{"electing", Degraded, "the control-plane voters that answered, none a leader under its lease, or a metadata group's voters read with a majority up, none naming a leader, for less than a failover", "#health-states", "wait for the election, then reach a voter if it lasts"},
	{"maintenance", Degraded, "the table's maintenance marks, and the leader's of voters with no disk", "#pools-and-redundancy", "none if the node is still to stop or away: the mark ends once it is back; end it by hand if the node is up and no longer to stop"},
	{"halted_replica", Degraded, "each replica's halt index", "#daemon-restart-and-upgrade", "do what it says for its cause, but delete no copy yet: one a comparison halted can be the good one (\"Two copies differ\" in the upgrade guide)"},
	{"failed_device", Degraded, "each storage node's devices that failed to open, recover or format", "#node-facts", "if the reason is unsupported format version, start the newer release that wrote the disk and never zero it; if the drive is meant for the cluster and nothing on it is needed, zero its first 64 MiB (dd if=/dev/zero of=<drive> bs=1M count=64 oflag=direct), and restart the node, or, for a RAID superblock near its end, stop the node, run wipefs -a <drive>, which a running node keeps out, and start it; if it held this cluster's data or may have, treat it as a dead disk, clearing it only once no PG needs it; otherwise take it off the node's -device list"},
	{"drive_busy", Healthy, "each storage node's drives something else holds as the node starts, and for how long", "#node-facts", "wait: the kernel holds a killed daemon's drives until it ended their I/O"},
	{"drive_held", Degraded, "the same, held for 30 s", "#node-facts", "find what holds the drive on that node, with sudo fuser -v <path> and lsblk <path>: a second daemon, a mount, a RAID or LVM volume; stop it if the drive is the node's, or take the drive off the node's devices; the node opens it once it is free, with no restart"},
	{"drive_formatting", Healthy, "each storage node's drives under format, and for how long", "#node-facts", "wait: the drive joins the cluster once its format is on it; until then its node starts the format over when it restarts"},
	{"drive_start_stuck", Degraded, "each storage node's drives recovering or under format that left I/O unanswered for a minute", "#node-facts", "look at the drive on that node, with sudo dmesg and smartctl: it answers no I/O; if it stays so, take it off the node's devices and replace it"},
	{"failing_disk", Degraded, "SMART critical warning, media errors, the store's I/O errors and checksum failures, and the detector's stalled and slow marks", "#alerts-and-capacity", "drain the disk"},
	{"floor_held", Degraded, "each disk's replay floor: the write holding it, the log written past it against max_replay_bytes, whether its record failed to read, and the log's last refusal for room", "#the-replay-floor", "see why the PG explain disk names has not decided the write (explain pg); if it is below min_live, bring a member back"},
	{"disk_work_stuck", Degraded, "each disk's oldest merge step or cleaner job out with a worker, and how long its index has held more runs than it keeps with no merge step installed, and how long items have waited for room in its log with nothing written", "#runtime-in-go", "collect a support bundle, whose goroutines show the worker, then restart the node, and report it: a disk whose cleaner stops takes no writes once its free segments run out"},
	{"over_temperature", Degraded, "the temperature bit of each disk's NVMe critical warning", "#alerts-and-capacity", "check the drive's cooling and airflow"},
	{"writes_wait", Degraded, "the mounts the control-plane leader has not heard from since it took the lead, and whether the pool reaches its write limit only with what they may still write", "#write-limit", "none: it ends once each mount is heard from, or, for one that is gone, once its session is fenced, within 35 s of the leader's change; if it lasts longer, the leader changed again or lost its lease meanwhile, which starts the 35 s over (explain group control-plane), or a storage node that is up does not take the session table: check that each reaches the leader"},
	{"near_full", Degraded, "the pool's NearFull condition", "#volume-size-and-capacity", "delete data or add disks"},
	{"stuck", Degraded, "the pool's Stuck condition", "#volume-size-and-capacity", "find why the PG copies nothing"},
	{"cannot_reprotect", Degraded, "the pool's held and reprotectable figures", "#volume-size-and-capacity", "add capacity to the largest failure domain's peers"},
	{"unbalanced", Degraded, "the pool's Unbalanced condition", "#volume-size-and-capacity", "add capacity where the failure-domain rule is short"},
	{"stranded", Degraded, "the pool's Stranded condition", "#volume-size-and-capacity", "even out the failure domains' capacity"},
	{"pool_not_ready", Degraded, "whether the leader has a fill of every disk of the pool", "#volume-size-and-capacity", "reach the disks' nodes"},
	{"disk_unsized", Degraded, "the disks the pool's figures leave out", "#volume-size-and-capacity", "reach the disk's node"},
	{"mount_no_session", Degraded, "each pod's PodScheduled time from kubectl, and the sessions of the mounts on its node", "#kubernetes-integration-for-rwx", "see why with explain mount: CSI has not published the volume on the pod's node, or its mount daemon has not mounted it; read that node's CSI plugin log"},
	{"mount_cut_off", Degraded, "each mount's session in the session table", "#sessions-and-fencing", "restart the pod, so its application reopens its files"},
	{"mount_stuck_starting", Degraded, "each mount's state in its node's facts", "#file-frontend-rwx-filesystem", "see why: reach the control plane's leader for a session or shard map, or a majority of the voters of the volume record's metadata group"},
	{"mount_waiting", Degraded, "each mount's state in its node's facts", "#file-frontend-rwx-filesystem", "see why: the volume's record cannot be read, or the volume is deleting or was never made; reach its shard, or stop what mounts it, or create the volume"},
	{"mount_attach_failed", Degraded, "each mount's attach error in its node's facts", "#file-frontend-rwx-filesystem", "see why, fix it on the node, then run rock-solid mount again"},
	{"mount_refusing_changes", Degraded, "the locks each mount's processes took under a session it left", "#sessions-and-fencing", "have the process named unlock or close the file, or restart its pod: its lock was lost to the fence, and another node may hold it"},
	{"mount_stopped", Degraded, "each mount's state in its node's facts", "#daemon-restart-and-upgrade", "upgrade the node to a release at or above the cluster's format level, with rock-solid upgrade"},
	{"mount_unreadable", Degraded, "the files each mount failed reads of in the last 10 minutes, for writes it lost that no fsync has failed with", "#lost-writes", "let the program that wrote the file recover, or run sync -d on it: the input/output error it prints is the report, and what opens the file after it reads it as it is"},
	{"mount_locks_local", Degraded, "the lock flags each mount's INIT negotiated", "#cache-coherence-tiers", "mount the volume again: stop every pod that mounts it on that node, or run rock-solid mount again"},
	{"mixed_releases", Degraded, "each node's build, outside an upgrade", "#daemon-restart-and-upgrade", "finish the upgrade with rock-solid upgrade"},
	{"older_spec", Healthy, "each daemon pod's controller-revision-hash against the newest ControllerRevision its DaemonSet owns", "#daemon-restart-and-upgrade", "delete the pod when its node may restart, or run rock-solid upgrade"},
	{"buffer_pool_full", Degraded, "each loop's buffer pool use and its links' closes for want of a buffer", "#node-facts", "see whether it ends once the clients send less: writes that wait in line for a slow disk need no restart, which would only have them sent again; if it stays, collect a support bundle, whose rings.trace shows what the loop took buffers for, then restart the node to free them; a mount node's restart fails the write-back it buffers"},
	{"lossy_link", Degraded, "each node's broken connections to its peers in the last hour, when each last broke, and why each last closed", "#roadmap-and-open-questions", "check the network between the two nodes"},
	{"over_message_limit", Degraded, "each node's links closed with more to send than a link holds, and the messages its loops did not send for their length", "#node-facts", "if it lasts for minutes, collect a support bundle and report it: what these messages carry does not get through, and a restart sends the same again"},
	{"safety_check_failed", SafetyFailed, "the auditor's violations", "#the-auditor", "collect a support bundle before changing anything"},
	{"not_enough_read", NotEnoughRead, "no control-plane voter read, and the disks of the newest table the nodes read hold", "#health-states", "reach a control-plane voter or more nodes"},
	{"no_control_plane_read", Degraded, "whether a control-plane voter that can read the control record answered", "#the-collector", "reach a control-plane voter"},
	{"node_silent", Degraded, "which nodes that should be up gave this collector no answer, and whether the control-plane leader heard from each since", "#the-collector", "wait a few seconds and run status again: by then the leader hears the node or counts it down"},
	{"node_unreached", Healthy, "which nodes this collector read, and their ports", "#the-collector", "check the node's admin port"},
	{"disk_formatting", Healthy, "a control-plane voter's answer while -format writes its disk file", "#node-facts", "wait for the format to finish"},
	{"voter_asking", Healthy, "a control-plane voter's answer while it has no log and asks the voters", "#node-facts", "start the voters it waits on"},
	{"voter_waits_replace", Degraded, "a control-plane voter's answer while it has no log and a voter holding one recorded a voter that answered with none", "#node-facts", "Replace a control-plane voter, for each voter named with no log"},
	{"voter_format_failed", Degraded, "a control-plane voter's answer once its -format failed after its ask cleared it", "#node-facts", "fix what the error names, its flags or its disk file, then restart it"},
	{"voter_cannot_read", Degraded, "a control-plane voter's answer that holds its replica but no control record; informs only during an upgrade, of a voter on another build than one that reads it", "#node-facts", "run the build that reads the record on that voter; if it runs it already, its copy is damaged: Replace a control-plane voter"},
	{"voter_fenced", Degraded, "a control-plane voter's answer once a voter recorded its lost log", "#node-facts", "Replace a control-plane voter"},
	{"voter_replaced", Healthy, "a fenced control-plane voter's answer once the applied configuration replaced it", "#node-facts", "stop it: it never starts under its node ID again"},
	{"loops_unanswered", Healthy, "the loops a node's answer names as late", "#node-facts", "look for a stuck loop on the node"},
	{"recorder_not_writing", Healthy, "the flight recorder's last write", "#flight-recorder-and-support-bundle", "free the recorder's directory"},
	{"session_evicting", Healthy, "the sessions the control-plane leader evicts and the time left before each is fenced", "#sessions-and-fencing", "nothing if a lock's owner asked for it rightly; once fenced, restart the pods of the node's mounts"},
	{"disk_rebuilding", Degraded, "each disk's store phase in its node's facts", "#node-facts", "wait: the store serves again once it has replayed its log; if it stays, collect a support bundle"},
	{"disk_lost_record", Degraded, "the PGs a disk's store answers peering of as lost, past a record its last replay could not read", "#peering", "nothing while another member of each interval the disk was up in is up; bring such a member back, or run pg give-up if none will return or every one is past a lost record; never declare lost a disk that is up"},
	{"disk_out", Degraded, "the disk record's mark that a disk is out of use for its flickers", "#failure-detection", "replace the drive, or take it back with rock-solid disk undrain if it is good again"},
	{"rebuild_pending", Degraded, "the disk record's down ages against refill_after", "#epoch-changes-and-failure-detection", "bring the disk back before its rebuild starts"},
	{"purge_stalled", Degraded, "each led metadata group's purger: whether it runs and how long it has held entries without finishing one", "#freeing-space", "find why the purger's leader finishes none: a node whose writes of the file wait for a PG short of disks, a mount that does not answer its drain, or no purger; for a chunk that can't be freed, do what the item says of its PG: bring its disks back, make room on them, or check the network to its primary; or, for a purge entry that can't be read, upgrade the group's leader if it runs an older version than other nodes, else take a support bundle and open an issue"},
	{"sweep_stalled", Degraded, "each disk's sweeps of deleted volumes: the chunk it could not free for the longest, for a minute or more", "#volume-deletion", "do what the item says of the chunk's PG: bring its disks back, make room on them, or check the network to its primary"},
	{"worn_out", Degraded, "each disk's wear against its rating, as the drive reports it", "#volume-size-and-capacity", "replace the disk: drain it, then remove it"},
	{"flickering_disk", Healthy, "the times within flicker_window the detector marked a disk down for its own stall, failed log or slowness, against its pool's flicker_limit", "#failure-detection", "plan the drive's replacement, or fix what makes it stall, before it is taken out of use"},
	{"wear", Healthy, "each disk's wear and what was written to it in the last day", "#volume-size-and-capacity", "plan the disk's replacement"},
}

// RuleByID is the rule named id; it panics on an ID no rule has, which is a bug in this package.
func RuleByID(id string) *Rule {
	i := slices.IndexFunc(Rules, func(r Rule) bool { return r.ID == id })
	if i < 0 {
		panic("ops: no rule " + id)
	}
	return &Rules[i]
}

// item is an item of rule id.
func item(id, text, explain string) Item {
	r := RuleByID(id)
	return Item{State: r.Raises, Name: StateName(r.Raises), Rule: id, Text: text, Explain: explain, Action: r.Action}
}

// temperatureWarning is the critical warning's temperature bit: a drive too hot or too cold, which
// says nothing of its media, so draining it would not help.
const temperatureWarning = 0x02

// heldTooLong is how long a drive is held before it is taken for more than a killed daemon's last I/O.
const heldTooLong = core.Tick(30_000_000)

// startStuck is how long a drive may leave I/O of its recovery or format unanswered: longer than the 30 s the kernel gives an
// NVMe command before it resets the drive.
const startStuck = core.Tick(60_000_000)

// errorWindow is how recent a store's I/O error or checksum failure makes its disk failing.
const errorWindow = core.Tick(3_600_000_000)

// Failing is why disk d is failing, "" while it is not: a fact, never a score, since a healthy
// drive has none of them. l is the leader's view of it, nil when no leader was read.
func Failing(h *DiskHealth, l *LeaderDisk) string {
	switch {
	case h.CriticalWarning&^temperatureWarning != 0:
		return fmt.Sprintf("NVMe critical warning %#x", h.CriticalWarning)
	case h.MediaErrorsDay > 0:
		return fmt.Sprintf("%d media errors in the last day", h.MediaErrorsDay)
	case h.IOErrors > 0 && h.IOErrorAgeUs < errorWindow:
		return fmt.Sprintf("an I/O error %s ago", time.Duration(h.IOErrorAgeUs)*time.Microsecond)
	case h.ChecksumErrors > 0 && h.ChecksumErrorAgeUs < errorWindow:
		return fmt.Sprintf("a checksum failure %s ago", time.Duration(h.ChecksumErrorAgeUs)*time.Microsecond)
	case l != nil && l.Failed != "":
		return "found failed within flap_window: " + l.Failed
	case l != nil && l.Slow:
		return markedSlow
	}
	return ""
}

// markedSlow is why a disk the leader judged slow is failing, linkSuspect what it adds when every disk of the node is: the latency is
// its members' acknowledgments', taken over the network.
const (
	markedSlow  = "marked slow within flap_window"
	linkSuspect = ", as every disk of its node is: check the node's network link before the drive"
)

// allSlow reports whether the leader judged every disk of node slow.
func (v *view) allSlow(node uint32) bool {
	return !slices.ContainsFunc(v.ctl.Disks, func(d RecordedDisk) bool {
		return d.Node == node && !d.Gone && !slices.ContainsFunc(v.leader.Disks, func(l LeaderDisk) bool { return l.Disk == d.Disk && l.Slow })
	})
}

// WearDays is how many days disk h has before its wear reaches its rating at the rate it was
// written in the last day, and false when that cannot be told: no wear reported yet, or nothing written.
func WearDays(h *DiskHealth) (uint64, bool) {
	if h.WearPercent == 0 || h.WrittenBytes == 0 || h.WrittenDayBytes == 0 {
		return 0, false
	}
	if h.WearPercent >= 100 {
		return 0, true
	}
	perPercent := float64(h.WrittenBytes) / float64(h.WearPercent)
	return uint64(float64(100-h.WearPercent) * perPercent / float64(h.WrittenDayBytes)), true
}

// PoolFigures sets ps to pool's PoolState from its own figures and conditions, as the leader holds
// them, reusing ps's arrays.
func PoolFigures(ps *PoolState, pool uint32, f *chunkstore.Figures, c *chunkstore.Conditions) {
	blocked := slices.Grow(ps.Blocked[:0], len(c.Blocked))[:len(c.Blocked)]
	for i, b := range c.Blocked {
		blocked[i] = Blocked{PG: b.PG, Unfound: b.Unfound, Stopped: b.Stopped, Candidates: append(blocked[i].Candidates[:0], b.Candidates...)}
	}
	*ps = PoolState{Pool: pool, Ready: true, Full: c.Full, NearFull: c.NearFull, Stuck: append(ps.Stuck[:0], c.Stuck...),
		Capacity: f.Capacity, Held: f.Held, Available: f.Available, Balanced: f.Balanced, Reprotectable: f.Reprotectable,
		Stranded: c.Stranded, Unbalanced: c.Unbalanced, CannotReprotect: c.CannotReprotect, ReprotectCopying: uint32(c.Copying), Blocked: blocked,
		Unsized: ps.Unsized[:0], Disks: ps.Disks[:0], Domains: ps.Domains[:0], Stalls: ps.Stalls[:0], UnheardFrom: ps.UnheardFrom[:0]}
	for _, d := range f.Disks {
		ps.Raw += d.Blocks
		if ps.WriteLimit == 0 || d.Percent < ps.WriteLimit {
			ps.WriteLimit = d.Percent
		}
		ps.Disks = append(ps.Disks, PoolDisk{Disk: d.ID, Data: d.Own, Members: d.Slots})
	}
	for _, d := range f.Domains {
		ps.Domains = append(ps.Domains, PoolDomain{Domain: d.ID, Data: d.Own})
	}
}

// Item is one thing behind the state, the rule it comes from with its action, and the command that explains it.
type Item struct {
	State   State  `json:"state"`
	Name    string `json:"state_name" name:"no"`
	Rule    string `json:"rule" name:"no"`
	Text    string `json:"text" name:"yes"`
	Explain string `json:"explain" name:"yes"`
	Action  string `json:"action" name:"no"`
}

// Capacity is a pool's capacity under operators' names, in bytes: raw is its disks' sizes, usable
// its balanced figure, stored what it holds, free what it can still take, and whether what it holds
// fits after losing its largest node or domain; writes that add data stop at WriteLimit percent of
// a disk's size, and NearFull is raised 10 points below it. Unknown is set when the leader read
// gives no raw size, as one of a release before these figures does: raw, usable, the fit and the
// limits are then 0 and false, not figures.
type Capacity struct {
	Pool             uint32 `json:"pool"`
	Raw              uint64 `json:"raw_bytes"`
	Usable           uint64 `json:"usable_bytes"`
	Stored           uint64 `json:"stored_bytes"`
	Free             uint64 `json:"free_bytes"`
	FitsAfterLargest bool   `json:"fits_after_losing_largest"`
	WriteLimit       uint8  `json:"write_limit_percent"`
	NearFull         uint8  `json:"near_full_percent"`
	Unknown          bool   `json:"figures_unknown"`
}

func capacities(pools []PoolState) []Capacity {
	var out []Capacity
	for _, p := range pools {
		if !p.Ready {
			continue
		}
		c := Capacity{Pool: p.Pool, Raw: p.Raw * core.BlockSize, Usable: p.Balanced * core.BlockSize, Stored: p.Held * core.BlockSize,
			Free: p.Available * core.BlockSize, FitsAfterLargest: !p.CannotReprotect, WriteLimit: p.WriteLimit, NearFull: p.WriteLimit - min(10, p.WriteLimit)}
		if p.Raw == 0 {
			c.FitsAfterLargest, c.Unknown = false, true
		}
		out = append(out, c)
	}
	return out
}

// Rebuild is a PG recovery fills: the member it reads, the primary or the first up member that
// lists nothing, the members it fills, the PG's estimated size, and the time that takes at the
// slowest destination's rate over the last minute, or until every destination has one, the
// slowest of their last rebuilds' rates, "" while no rate was measured.
type Rebuild struct {
	Pool        uint32   `json:"pool"`
	PG          uint32   `json:"pg"`
	Source      uint32   `json:"source_disk"`
	Destination []uint32 `json:"destination_disks"`
	Bytes       uint64   `json:"estimated_bytes"`
	Estimate    string   `json:"estimate" name:"no"`
}

// ponytail: a PG's size is its pool's data on the source divided by the source's members of
// the pool, until the chunk index counts bytes per PG (an open question in docs/design/operating.md).
func (v *view) rebuilds(st *Status) []Rebuild {
	var out []Rebuild
	for _, p := range st.PGs {
		if !p.Known {
			continue
		}
		r := Rebuild{Pool: p.Pool, PG: p.PG}
		src := -1
		for i, m := range p.Members {
			switch {
			case m.Mark != "up":
			case m.Short:
				r.Destination = append(r.Destination, m.Disk)
			case m.Rebuilding:
			case src < 0:
				src = i
			}
		}
		if src < 0 || len(r.Destination) == 0 {
			continue
		}
		r.Source = p.Members[src].Disk
		for _, ps := range st.Pools {
			if ps.Pool != p.Pool {
				continue
			}
			for _, d := range ps.Disks {
				if d.Disk == r.Source && d.Members > 0 {
					r.Bytes = d.Data / uint64(d.Members) * core.BlockSize
				}
			}
		}
		minute, last := uint64(math.MaxUint64), uint64(math.MaxUint64)
		for _, d := range r.Destination {
			h := v.health(d)
			minute, last = min(minute, h.RecoveryRate), min(last, h.LastRebuildRate)
		}
		if rate := cmp.Or(minute, last); rate > 0 {
			r.Estimate = (time.Duration(r.Bytes/rate) * time.Second).String()
		}
		out = append(out, r)
	}
	return out
}

// health is disk d's health as its node reported it, zero when its node was not read.
func (v *view) health(d uint32) DiskHealth {
	if f := v.facts(v.diskNode(d)); f != nil {
		for _, k := range f.Disks {
			if k.Disk == d {
				return k.Health
			}
		}
	}
	return DiskHealth{}
}

// ruleItems adds the items of the rules that read disks, nodes' releases and links, and pools'
// conditions: the rest are added by items.
func (v *view) ruleItems(st *Status) {
	if e := v.ctl; e != nil && e.Export.At != 0 && !e.Export.Verified {
		last := "no export has verified"
		if e.Export.LastVerified != 0 {
			last = "the newest verified one was taken " + unixTime(e.Export.LastVerified)
		}
		st.Now = append(st.Now, item("export_failed", fmt.Sprintf("the newest metadata export, taken %s, failed verification; %s", unixTime(e.Export.At), last), ""))
	}
	if e := v.ctl; e != nil && e.Export.Every != 0 {
		if now := uint64(max(v.in.At.Unix(), 0)); now > e.Export.At && (now-e.Export.At)/2 > e.Export.Every {
			st.Now = append(st.Now, item("export_overdue", fmt.Sprintf("no metadata export recorded since %s, though one is due every %s", unixTime(e.Export.At), time.Duration(e.Export.Every)*time.Second), ""))
		}
	}
	for _, n := range st.Nodes {
		for _, d := range n.Devices {
			if d.State == "held" {
				rule := "drive_busy"
				if d.HeldUs >= heldTooLong {
					rule = "drive_held"
				}
				st.Now = append(st.Now, item(rule, fmt.Sprintf("%s waits for drive %s, which something else has held for %s: %s", NodeName(n.Node), d.name(), us(d.HeldUs).Round(time.Second), d.Error), explainNode(n.Node)))
			}
			switch starting := d.State == "recovering" || d.State == "formatting"; {
			case starting && d.StartIdleUs >= startStuck:
				st.Now = append(st.Now, item("drive_start_stuck", fmt.Sprintf("%s has been %s drive %s for %s, its I/O unanswered for %s", NodeName(n.Node), d.State, d.name(), us(d.StartUs).Round(time.Second), us(d.StartIdleUs).Round(time.Second)), explainNode(n.Node)))
			case d.State == "formatting":
				st.Now = append(st.Now, item("drive_formatting", fmt.Sprintf("%s has been formatting drive %s for %s; it is no disk of the cluster until that is done", NodeName(n.Node), d.name(), us(d.StartUs).Round(time.Second)), explainNode(n.Node)))
			}
			if d.State == "failed" {
				st.Now = append(st.Now, item("failed_device", fmt.Sprintf("%s: device %s failed: %s%s", NodeName(n.Node), d.name(), cmp.Or(d.Error, "no reason reported"), heldData[cmp.Or(d.HeldData, "unknown")]), explainNode(n.Node)))
			}
		}
	}
	failing := map[uint32]bool{}
	for _, d := range st.Disks {
		if d.Health.Unrepaired > 0 {
			st.Now = append(st.Now, item("unrepaired_block", fmt.Sprintf("disk %d (%s) %s", d.Disk, NodeName(d.Node), unrepaired(&d.Health)), explainDisk(d.Disk)))
		}
		if why := d.floorHeld(); why != "" {
			st.Now = append(st.Now, item("floor_held", fmt.Sprintf("disk %d (%s) %s", d.Disk, NodeName(d.Node), why), explainDisk(d.Disk)))
		}
		if why := d.workStuck(); why != "" {
			st.Now = append(st.Now, item("disk_work_stuck", fmt.Sprintf("disk %d (%s) %s", d.Disk, NodeName(d.Node), why), explainDisk(d.Disk)))
		}
		if d.OverTemperature {
			st.Now = append(st.Now, item("over_temperature", fmt.Sprintf("disk %d (%s) is outside its temperature thresholds, by the drive's own warning", d.Disk, NodeName(d.Node)), explainDisk(d.Disk)))
		}
		if d.Failing == "" {
			continue
		}
		failing[d.Disk] = d.Mark == "up"
		it := item("failing_disk", fmt.Sprintf("disk %d (%s) is failing: %s", d.Disk, NodeName(d.Node), d.Failing), explainDisk(d.Disk))
		if strings.HasSuffix(d.Failing, linkSuspect) {
			it.Action = "check the node's network link; drain the disk if the link is good"
		}
		st.Now = append(st.Now, it)
	}
	st.flickers()
	for _, p := range st.PGs {
		for _, m := range p.Members {
			if failing[m.Disk] && p.needsCopyOn(m) {
				st.Now = append(st.Now, item("failing_needed", fmt.Sprintf("PG %d.%d, short of copies, keeps one on failing disk %d", p.Pool, p.PG, m.Disk), fmt.Sprintf("rock-solid explain pg %d.%d", p.Pool, p.PG)))
				break
			}
		}
	}
	for _, g := range st.Groups {
		if g.Health != Degraded {
			continue
		}
		for _, vt := range g.Voters {
			if failing[vt.Disk] {
				st.Now = append(st.Now, item("failing_needed", fmt.Sprintf("%s, short of voters, keeps one on failing disk %d", groupName(g), vt.Disk), "rock-solid explain group "+groupArg(g)))
				break
			}
		}
	}
	for _, g := range st.Groups {
		if g.purgeBad {
			st.Now = append(st.Now, item("purge_stalled", groupName(g)+": "+g.Purge, "rock-solid explain group "+groupArg(g)))
		}
	}
	st.Now = append(st.Now, v.sweepsLeft()...)
	for _, n := range st.Nodes {
		if n.Mark == "maintenance" {
			what := "its PGs write to fewer copies"
			if v.leader != nil {
				if i := slices.IndexFunc(v.leader.VoterMarks, func(m VoterMark) bool { return m.Node == n.Node }); i >= 0 {
					what = fmt.Sprintf("its control-plane voter leads nothing; the mark ends in %s at the latest", us(v.leader.VoterMarks[i].LeftUs).Round(time.Second))
				}
			}
			st.Now = append(st.Now, item("maintenance", NodeName(n.Node)+" is in maintenance: "+what, explainNode(n.Node)))
		}
	}
	if names, nodes := builds(st); len(names) > 1 && !st.UpgradeInProgress {
		var on []string
		for i, b := range names {
			on = append(on, b+" on "+strings.Join(nodes[i], ", "))
		}
		st.Now = append(st.Now, item("mixed_releases", "nodes run different builds with no upgrade in progress: "+strings.Join(on, "; "), ""))
	}
	olderSpecs(v.in.Kube, st)
	// linkHeld is how long a link that broke must hold to be taken as healed: long past failover
	// (Failover) and a reconnect's longest backoff.
	const linkHeld = core.Tick(60_000_000)
	for _, f := range v.read {
		for _, l := range f.Links {
			// ponytail: lossy is two breaks in an hour, so a peer's one restart does not fire it, the
			// newest within linkHeld, so one partition's breaks clear once the link holds. A link
			// breaking less often than that is raised only for linkHeld after each break, which a
			// slower status poll can miss; explain node still gives the hour's breaks. A measured
			// loss rate replaces both once links report one.
			if l.LostHour >= 2 && l.LastBreakAgeUs < linkHeld {
				text := fmt.Sprintf("the link from %s to %s broke %d times in the last hour", NodeName(f.Node.ID), NodeName(l.Node), l.LostHour)
				if c := l.Closed(); c != "" {
					text += ", " + c
				}
				st.Now = append(st.Now, item("lossy_link", text, explainNode(f.Node.ID)))
			}
			if l.OverLimit >= 2 && l.OverLimitAgeUs < linkHeld {
				st.Now = append(st.Now, item("over_message_limit", fmt.Sprintf("%s's link to %s %s", NodeName(f.Node.ID), NodeName(l.Node), l.OverLimitText()), explainNode(f.Node.ID)))
			}
		}
	}
	for _, f := range v.read {
		for _, l := range f.Loops {
			// ponytail: one read past nine tenths fires it, so a burst can; a duration once a loop
			// tracks how long its pool has been that full.
			if l.Full() || l.Starved(linkHeld) || l.StarvedBatches > 0 {
				st.Now = append(st.Now, item("buffer_pool_full", fmt.Sprintf("loop %d on %s: %s", l.Loop, NodeName(f.Node.ID), l.Text()), explainNode(f.Node.ID)))
			}
			if l.TooLong > 0 {
				st.Now = append(st.Now, item("over_message_limit", fmt.Sprintf("loop %d on %s: %s", l.Loop, NodeName(f.Node.ID), l.TooLongText()), explainNode(f.Node.ID)))
			}
		}
	}
	for _, p := range st.Pools {
		cond := func(on bool, id, what string) {
			if on {
				st.Now = append(st.Now, item(id, fmt.Sprintf("pool %d %s", p.Pool, what), fmt.Sprintf("rock-solid explain pool %d", p.Pool)))
			}
		}
		cond(p.WritesWait, "writes_wait", p.writesWaitText()+st.unheardNames(&p))
		cond(p.NearFull, "near_full", nearFullWhat)
		if pgs, _, _ := st.stuckOf(p.Pool, "stuck"); len(pgs) > 0 {
			cond(true, "stuck", stuckWhat(pgs))
		}
		if pgs, why, node := st.stuckOf(p.Pool, "nowhere"); len(pgs) > 0 {
			it := item("stuck", fmt.Sprintf("pool %d cannot rebuild PGs %v: %s", p.Pool, pgs, why), fmt.Sprintf("rock-solid explain pool %d", p.Pool))
			it.Action = fmt.Sprintf("bring %s back, or add a node with a disk in the pool for placement to rebuild on", NodeName(node))
			st.Now = append(st.Now, it)
		}
		cond(p.CannotReprotect, "cannot_reprotect", "cannot reprotect: what it holds does not fit after losing its largest node"+p.reprotectHeld())
		cond(p.Unbalanced, "unbalanced", "is unbalanced: a disk fills before the pool holds 90% of its usable capacity")
		cond(p.Stranded, "stranded", "strands capacity its failure-domain rule cannot use")
	}
	for _, d := range st.Disks {
		if d.Health.WearPercent >= 100 {
			st.Now = append(st.Now, item("worn_out", fmt.Sprintf("disk %d (%s) is past its rated endurance: %d%% used", d.Disk, NodeName(d.Node), d.Health.WearPercent), explainDisk(d.Disk)))
		} else if days, ok := WearDays(&d.Health); ok && days < 365 {
			st.Coming = append(st.Coming, item("wear", fmt.Sprintf("disk %d (%s) reaches its wear rating in %d days at its writes of the last day", d.Disk, NodeName(d.Node), days), explainDisk(d.Disk)))
		}
	}
}

// What status and a volume's verdict say of a pool, after its number, for pool_full, near_full and stuck.
const (
	poolFullWhat = "is full: its writes stop"
	nearFullWhat = "is near full: writes that add data stop 10 points above"
)

// writesWaitText says of a pool, after its number, what its writes wait for.
func (p *PoolState) writesWaitText() string {
	return "has room; its writes wait for " + count(int(p.UnheardMounts), "mount") + " the control plane has not heard from yet"
}

// unheardNames names the first three of p's mounts not heard from, after a colon, "" when its leader does not name them.
func (st *Status) unheardNames(p *PoolState) string {
	var names []string
	for _, u := range p.UnheardFrom[:min(len(p.UnheardFrom), 3)] {
		names = append(names, st.unheardName(&u))
	}
	if len(names) == 0 {
		return ""
	}
	if n := int(p.UnheardMounts) - len(names); n > 0 {
		names = append(names, fmt.Sprintf("%d more", n))
	}
	return ": " + strings.Join(names, ", ")
}

// unheardName names u by its mount as the status has it, else by its node.
func (st *Status) unheardName(u *UnheardMount) string {
	if i := slices.IndexFunc(st.Mounts, func(m MountStatus) bool { return m.Session == u.Session }); i >= 0 && st.Mounts[i].Volume != 0 {
		return mountName(st.Mounts[i]) + " on " + mountNode(st.Mounts[i])
	}
	return fmt.Sprintf("session %d on %s", u.Session, NodeName(u.Node))
}

func stuckWhat(pgs []uint32) string {
	return fmt.Sprintf("is stuck: PGs %v copied nothing for %s", pgs, time.Duration(chunkstore.StuckAfter)*time.Microsecond)
}

// unrepaired says how many blocks no copy can give the disk holds, and in which chunks.
func unrepaired(h *DiskHealth) string {
	names := make([]string, len(h.UnrepairedChunks))
	for i, c := range h.UnrepairedChunks {
		names[i] = fmt.Sprintf("chunk %d of inode %#x of volume %d", c.Index, c.Inode, c.Volume)
	}
	more, orMore := "", ""
	if len(names) == MaxUnrepairedChunks {
		more = ", and maybe more"
	}
	if h.Unrepaired >= chunkstore.MaxUnrepaired {
		orMore = " or more"
	}
	return fmt.Sprintf("holds %d%s blocks no copy can give, in %s%s", h.Unrepaired, orMore, strings.Join(names, ", "), more)
}

// floorHeld says why d's replay floor is stuck, "" while it is not: held past two replay windows,
// which relogs keep a held write under while they can, so its cleaner frees nothing written since.
func (d *DiskStatus) floorHeld() string {
	f := &d.Floor
	if !f.Held || f.WindowBytes == 0 || f.LagBytes < 2*f.WindowBytes {
		return ""
	}
	s := fmt.Sprintf("has its replay floor held by a write of PG %d.%d, %s of log past it against a %s window", f.Pool, f.PG, mib(f.LagBytes), mib(f.WindowBytes))
	if f.Unreadable {
		s += ", the write's record failing to read"
	}
	if d.LogFill.Refused == chunkstore.RefusedRoom {
		s += fmt.Sprintf("; its log last refused writes for room %s ago", us(d.LogFill.RefusedAgeUs))
	}
	return s
}

// StuckWork is how long a disk's merge step or cleaner job may stay out with a worker, or its
// index hold more runs than it keeps with no merge step installed, before status names the disk:
// a step or a job takes well under a second.
const StuckWork = core.Tick(60_000_000)

// StuckLog is how long a disk's log may write nothing while items wait for room in it before status names the disk: a write takes
// milliseconds, and the cleaner frees a segment within seconds.
const StuckLog = core.Tick(30_000_000)

// workStuck is why the disk's merges or cleaner look stopped, "" while they do not.
func (d *DiskStatus) workStuck() string {
	switch {
	case d.OldestJobUs >= StuckWork:
		return fmt.Sprintf("has had a merge step or cleaner job out with a worker for %s", us(d.OldestJobUs).Round(time.Second))
	case d.Space.StalledUs >= StuckLog:
		return fmt.Sprintf("has had %s waiting for room in its log for %s with nothing written, so calls that need it wait", count(int(d.Space.Queued), "item"), us(d.Space.StalledUs).Round(time.Second))
	case d.IndexOverUs >= StuckWork:
		return fmt.Sprintf("has held %d index runs, over the %d it keeps, with no merge step for %s", d.IndexRuns, d.IndexRunLimit, us(d.IndexOverUs).Round(time.Second))
	}
	return ""
}

// PoolIO is a pool's latency and throughput: the slowest member_ack_p99 of its disks, and the
// bytes a second its disks' stores read and wrote over the last minute, copies and recovery
// included. A disk holding members of several pools counts in each.
type PoolIO struct {
	Pool          uint32    `json:"pool"`
	AckP99Us      core.Tick `json:"member_ack_p99_us"`
	ReadPerSec    uint64    `json:"read_bytes_per_s"`
	WrittenPerSec uint64    `json:"written_bytes_per_s"`
}

func (st *Status) poolIO() []PoolIO {
	var out []PoolIO
	counted := map[[2]uint32]bool{}
	for _, p := range st.PGs {
		i := slices.IndexFunc(out, func(o PoolIO) bool { return o.Pool == p.Pool })
		if i < 0 {
			out, i = append(out, PoolIO{Pool: p.Pool}), len(out)
		}
		for _, m := range p.Members {
			if counted[[2]uint32{p.Pool, m.Disk}] {
				continue
			}
			counted[[2]uint32{p.Pool, m.Disk}] = true
			if j := slices.IndexFunc(st.Disks, func(d DiskStatus) bool { return d.Disk == m.Disk }); j >= 0 {
				d, o := &st.Disks[j], &out[i]
				o.AckP99Us, o.ReadPerSec, o.WrittenPerSec = max(o.AckP99Us, d.AckP99Us), o.ReadPerSec+d.ReadPerSec, o.WrittenPerSec+d.WrittenPerSec
			}
		}
	}
	return out
}

func explainDisk(d uint32) string {
	return "rock-solid explain disk " + strconv.FormatUint(uint64(d), 10)
}

func groupName(g GroupStatus) string {
	if g.Control {
		return "control-plane group"
	}
	return fmt.Sprintf("metadata group %d", g.Group)
}

func groupArg(g GroupStatus) string {
	if g.Control {
		return "control-plane"
	}
	return strconv.FormatUint(g.Group, 10)
}

func unixTime(s uint64) string { return time.Unix(int64(s), 0).UTC().Format(time.RFC3339) }
