# Set up monitoring

## Prometheus and alerts

**When:** at install, on a cluster with the Prometheus Operator.

The chart runs `rock-solid exporter`, which reads every node's admin port every 15 s, as `status` does,
and serves the verdict on `/metrics` (port 9410). With `monitoring.enabled: true` the chart also installs
a ServiceMonitor and alert rules. Prometheus loads them only if they carry its selector, which the chart
can't know, so set the labels it selects on; for kube-prometheus-stack:

```yaml
monitoring:
  enabled: true
  labels: {release: <your kube-prometheus-stack release>}
```

The series:

| Series | Value |
| --- | --- |
| `rock_solid_state` | The [health state](../reference/health.md): 0 Healthy to 5 Not enough read |
| `rock_solid_rule{id, raises}` | 1 for each rule firing, 0 for the rest; `id` is the name `status` prints after each item |
| `rock_solid_exporter_last_read_age_seconds` | Age of the read behind them |

The alerts: `RockSolidDegraded` (after 5 minutes), `RockSolidAtRisk`, `RockSolidUnavailable` and
`RockSolidSafetyCheckFailed` (at once, critical), `RockSolidNotEnoughRead` (after 5 minutes),
`RockSolidRule` per rule (info, after 5 minutes), and `RockSolidExporterAbsent` when the exporter's series
are missing for `monitoring.absentFor` (5 minutes). The exporter stops serving once its last read is three
reads old, so an exporter that hangs shows as silence, which that alert catches, rather than as an old
state. Routine events (a peer restarting, a leader election, a rolling restart) raise nothing.

Off Kubernetes, run the exporter yourself and scrape it:

```console
$ rock-solid exporter --nodes 10.0.0.1:9401,10.0.0.1:9400 --kubectl none --listen :9410
```

**Check:** in Prometheus, `rock_solid_state` reads 0, and `rock_solid_exporter_last_read_age_seconds` stays
under 45.

## From a script or a terminal

`rock-solid status` exits with the state, so a script can act on it:

```sh
rock-solid status > /dev/null || echo "rock-solid is not healthy: $?"
```

`rock-solid status --watch` redraws every 2 s and prints a line per change; `-o json` gives the same
verdict as a document (with `--watch`, one per line). Each command reads the nodes from `--nodes`, else
`ROCK_SOLID_NODES`, else the list it saved after its last full read, else the voter and storage pods
`kubectl` finds. `--kubectl none` skips Kubernetes, for a cluster that runs without it.

## In a browser

`rock-solid ui` serves what `status` reads as a web page, refreshed every 2 s. It finds the nodes with the
same flags as `status`, so it runs wherever `status` does, a laptop included:

```sh
rock-solid ui --nodes 10.0.0.1:9400 --kubectl none
```

It prints the URL to open, `http://127.0.0.1:9411/?token=...`, with a token drawn at each start: the page
answers only with it, and only at its own address (`127.0.0.1` or `localhost` and its port). Opened, the
page keeps the token in a cookie and drops it from the address bar, so a link you copy holds none. From
another machine, forward the port (`ssh -L 9411:127.0.0.1:9411 <host>`) and open the printed URL.
`--listen host:port` serves on another address, the one the browser will open (not `0.0.0.0`), and then
serves no node action unless `--actions` is given: see [Security](../concepts/security.md). Node actions go
to the voters `--ctl` names, and are off without it. `--from` shows saved answers or a support bundle, a
directory every 2 s; the timeline then reads the bundle's own recorder files and Kubernetes events.

What it shows:

- **Overview:** what `status -o json` holds: the state with its margin, next deadline and action, Now and
  Coming up, nodes, disks, PGs, metadata groups and mounts by state, capacity, each pool's latency (the
  slowest acknowledgement p99 a PG primary reports of its disks) beside its bytes read and written a second
  over the last minute, rebuilds, and the cluster map beside each node's own report. Throughput is what the
  pool's disks did, so a write counts once per copy, recovery included, and a disk two pools share counts
  in both. Any item or node opens `explain`'s answer for it.
- **A PG** (from `explain -o json`, as are a disk and a group): its copies, each up to date or behind, the
  mounts it serves and what happens next.
- **A disk:** its state, never worse than the overview's on the same facts, with each concern: down,
  failing, near or at its write limit, past its rated endurance, outside its temperature thresholds, its
  merges or cleaner stopped, or writes waiting 30 seconds for room in its log (`disk_work_stuck`), in maintenance, or a PG its loss would leave with fewer clean copies than its pool keeps; and, only
  informing, not reported by its node (shown grey, healthy as far as reported), wearing fast, reaching its
  rated endurance within a year, or draining. Then the status items behind those concerns, the PGs left
  with one copy if it fails (while it is down, the PGs short now and when the rebuild starts), its fill,
  segments, write amplification and wear, and its drain command.
- **A metadata group:** its voters, each up to date, catching up or cut off from the leader, and whether
  it can lose one more node. The groups tile opens every group, worst first.
- **Nodes and disks** (both tiles): each node's cluster map mark, Kubernetes status and whether the UI
  read it, apart, since they can disagree, its release and errors, and its node actions; each disk's
  state, fill, acknowledgment latency, errors, SMART wear and temperature; and the audit log's newest
  entries.
- **Volumes** (the mounts and volumes tiles): each volume's claim, size, its pool's free bytes and its
  state, the worst of its pool's PGs and of its mounts; then each mount with the pods on its node that use
  the claim, its state, p99 answer time and requests a second over its last 10 s, open handles, bytes in
  write-back buffers, the file handles whose next request fails and the files that lost writes after
  their last close, which the daemon's log names. Pods, claims, sizes and volumes no
  node mounts come from Kubernetes, so without it only mounted volumes show.
- **Timeline:** the last hour, day or week on one UTC axis, with your local time beside: what each node's
  flight recorder kept (links lost, PGs peering again, new placement tables, restarts and stand-stills),
  the operators' commands from the audit log and Kubernetes' events, each with what it means, and bursts
  of them told as incidents step by step. It says how far back each node's recorder reaches and gives the
  `support-bundle` command that saves the window, with what its redaction hides.
- **Actions:** each says what it does, shows its command line, previews what the leader would change (or
  why it refuses), and runs only the previewed command; with no control-plane leader read, they are
  disabled.

## Disk health

A disk is *failing*, and `status` says so, while any of these holds: its NVMe critical warning is set
(other than temperature alone), its media errors grew in the last day, its store counted an I/O or
checksum error in the last hour, or within the last 10 minutes (`flap_window`) the cluster found it
failed or slow; `status` says which and why. Reading SMART needs `CAP_SYS_ADMIN`; `explain disk` says when a
read failed and why. A failing disk raises an alert and a recommended
[drain](disks.md#drain-and-remove-a-disk), never an automatic one. `status`'s **coming up** also warns a
year ahead of a disk reaching its rated wear at its current writes per day.

*Stalled* means an I/O on the disk has not finished after 1 s (`member_timeout`). The cluster marks the
disk down at once, so the writes waiting on it go on without it, and `explain disk` gives the cause as
`stalled`; its `heard` line keeps the last stall's time and how old the I/O was. The disk comes back at its
next normal heartbeat, about a second later, and is not failing: that is what a slow virtual or network
disk (a VM image on a shared drive, a cloud volume past its burst credits) does under a burst of writes,
often on every node at once. A second stall within 10 minutes that most of the pool's other disks did not
share, or one lasting 5 s, makes it failing, with cause `failed`, and it then stays down until its I/O has
been quick for a minute; drain such a disk.

A block that fails its checksum or its read is fetched from another copy whenever anything reads it, and
rewritten on the disk. Each disk's scrub reads every block it holds once a week, so rot in data nobody
reads is found too. The scrub reads about 14 MB/s on a full 8 TiB disk, one chunk at a time, and pauses
while the disk is short of free segments. `explain disk` gives the blocks repaired since the daemon
started, the scrub's whole passes, when the last one ended and how far the current one has read. A
repaired block still counts as a checksum or I/O error, so the disk shows as failing for the hour after.
A block no copy holds clean is lost: [A read fails with EIO and status names lost
blocks](troubleshoot.md#a-read-fails-with-eio-and-status-names-lost-blocks).
