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

`rock-solid ui` reads the cluster every 2 s, as `status --watch` does, and serves what `status -o json` holds
as one page: the state with its margin, next deadline and action, Now and Coming up, nodes, disks, PGs,
metadata groups and mounts by state, capacity, rebuilds, and the cluster map beside each node's own report.
A PG, a disk or a metadata group named opens its own screen, drawn from `explain -o json`'s document for
it: a PG's copies, each up to date or behind, the mounts it serves and what happens next; a disk's state,
never worse than the overview's on the same facts, with each concern: down, failing, near or at its
write limit, past its rated endurance, outside its temperature thresholds, in maintenance, or a PG its loss
would leave with fewer clean copies than its pool keeps, and, only informing, not reported by its node,
wearing fast, reaching its rated endurance within a year, or draining (a healthy disk its node did not
report shows grey, healthy as far as reported), the status items behind those concerns, the PGs left with
one copy if it fails (while it is down, the PGs short now and when the rebuild starts), its fill, segments, write amplification and wear, and
its drain command; a group's voters, each up to date, catching up or cut off from the leader, and whether it
can lose one more node. The metadata groups tile opens every group, worst first, with whether metadata can
lose one more node. The nodes and disks tiles open a screen of both: each node's cluster map mark,
Kubernetes status and whether the UI read it, apart, since they can disagree, its release and errors, and
its node actions; each disk's state, fill, acknowledgment latency, errors, SMART wear and temperature, and
the audit log's newest entries. The mounts and volumes tiles open the volumes screen: each volume's
claim, size, its pool's free bytes and its state, the worst of its pool's PGs and of its mounts, then each
mount with the pods on its node that use the claim, its state, p99 answer time and requests a second over its
last 10 s, open handles, bytes in write-back buffers and the file handles whose next request fails. Pods,
claims, sizes and volumes no node mounts come from Kubernetes' pods and persistent volumes, so without
Kubernetes only mounted volumes show. A volume created before this release names no pool in its
persistent volume, so until a node mounts it the screen says its pool is not known. The Timeline link
opens the last hour, day or week on one UTC axis, with your local time beside: what each node's flight
recorder kept (links lost, PGs peering again, new placement tables, restarts and stand-stills), the
operators' commands from the audit log and Kubernetes' events, each with what it means, and the bursts of
them told as incidents step by step. It says how far back each node's recorder reaches and gives the
`support-bundle` command that saves the window, with what its redaction hides. An action says what it does, shows its command line, previews what the leader would change
(or why it refuses), and runs only the previewed command; with no control-plane leader read the actions
are disabled. Any other item or node opens `explain`'s answer for it. It finds the nodes with the same
flags as `status`, so it runs wherever `status` does, a laptop included:

```sh
rock-solid ui --nodes 10.0.0.1:9400 --kubectl none
```

It prints the URL to open, `http://127.0.0.1:9411/?token=...`, with a token drawn at each start: the page
answers only with it, and only at its own address (`127.0.0.1` or `localhost` and its port). Opened, the
page keeps the token in a cookie and drops it from the address bar, so a link you copy holds none. From another
machine, forward the port (`ssh -L 9411:127.0.0.1:9411 <host>`) and open the printed URL. `--listen
host:port` serves on another address, the one the browser will open (not `0.0.0.0`), and then serves no
node action unless `--actions` is given: see [Security](../concepts/security.md). Node actions go to the voters
`--ctl` names, and are off without it. `--from` shows saved
answers or a support bundle, a directory every 2 s; the timeline then reads the bundle's own recorder files
and Kubernetes events.

## Disk health

A disk is *failing*, and `status` says so, while any of these holds: its NVMe critical warning is set
(other than temperature alone), its media errors grew in the last day, its store counted an I/O or
checksum error in the last hour, or the cluster marked it stalled or slow recently. Reading SMART needs
`CAP_SYS_ADMIN`; `explain disk` says when a read failed and why. A failing disk raises an alert and a
recommended [drain](disks.md#drain-and-remove-a-disk), never an automatic one. `status`'s **coming up**
also warns a year ahead of a disk reaching its rated wear at its current writes per day.

A block that fails its checksum or its read is fetched from another copy whenever anything reads it, and
rewritten on the disk, except a block of a whole-chunk write kept in a chunk slot, which stays bad on the
disk until it is overwritten. Each disk's scrub reads every block it holds once a week, so rot in data
nobody reads is found too. The scrub reads about 14 MB/s on a full 8 TiB disk, one chunk at a time, and
pauses while the disk is short of free segments. `explain disk` gives the blocks repaired since the daemon
started, the scrub's whole passes, when the last one ended and how far the current one has read. A
repaired block still counts as a checksum or I/O error, so the disk shows as failing for the hour after.

A block whose every other copy was read and found bad too, or holding other data, is lost: `status` shows
its disk as at risk and names the chunks (volume, inode and chunk index) that hold such blocks, and a read
of one fails with `EIO`. Restore the files of those inodes from a backup, or write the data again; a
write over a lost block clears it. A block whose other copies sit on disks that are down or unreachable
is not counted lost: the next read or scrub pass tries it again. The daemon forgets lost blocks when it
restarts, and the scrub's next pass finds them again
([Read repair and scrub](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/chunkstore.md#read-repair-and-scrub)).
