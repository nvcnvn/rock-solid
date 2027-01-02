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

## Command line or browser

Both read the same facts and give the same verdict, so use the one you like. The browser is better for looking around, the
command line for scripts and for changes.

| You want to | Command line | Browser (`rock-solid ui`) |
| --- | --- | --- |
| See if all is well | `rock-solid status` | Overview |
| Keep watching | `rock-solid status --watch` | refreshes by itself |
| Know why something is wrong | `rock-solid explain disk 4`, or `pg`, `pool`, `mount`, `node`, `group`, `volume` | click on it |
| See what happened last night | no | Timeline |
| Put a node in maintenance, refill it, hold its refill or take it out of service | `rock-solid node maintenance`, `refill`, `hold`, `out-of-service` | Nodes and disks, when started with `--ctl` |
| Empty or remove a disk | `rock-solid disk drain`, `disk remove` | shows the drain command to run |
| Create or grow a pool or a volume | `rock-solid pool`, `volume create`, `volume resize` | no |
| Upgrade, back up, restore | `rock-solid upgrade`, `meta export`, `meta restore` | no |
| Use it in a script | exit code, `-o json` | no |

On Kubernetes, volumes come from claims, so you need neither to create one. Every command and flag:
[command line reference](../reference/cli.md).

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

**When:** you want to see the cluster at a glance, or follow a problem by clicking.

`rock-solid ui` shows in a web page what `status` prints, refreshed every 2 seconds. Nothing is installed on the cluster: run it
where you run `status`, such as your laptop.

```sh
rock-solid ui --nodes 10.0.0.1:9400
```

Open the URL it prints. It holds a key that changes at each start, and the page works only with it. For a cluster without Kubernetes add
`--kubectl none`. From another machine, forward the port first: `ssh -L 9411:127.0.0.1:9411 <host>`.

![The web page of a cluster with one machine down: degraded, data safe, and when the rebuild starts](../images/ui.png)

Here a machine is down. The page says that the data is safe, what is short, and when the cluster starts to rebuild if it stays away.

| Your question | Where to look |
| --- | --- |
| Is my data safe, and what should I do now? | **Overview:** the state in one sentence, what is wrong now, what is coming up, free space, speed. A click on any item explains it |
| Which machine or drive has a problem? | **Nodes and disks:** state, fill, speed, errors, wear and temperature, and the newest entries of the audit log |
| Can I lose this drive? | **A disk:** what depends on it, how full and worn it is, and the command that empties it |
| Which pods use a volume, and is it slow? | **Volumes:** claim, size and pods, and each mount's state, answer time and files that lost writes |
| Is this piece of data fully copied? | **A PG:** each copy, up to date or behind, and what happens next |
| Would the file metadata survive one more loss? | **A metadata group:** its voters and whether one more may go |
| What happened last night? | **Timeline:** restarts, lost links, operator commands and Kubernetes events of the last hour, day or week, and the command that saves them for a bug report |

**Without Kubernetes,** only mounted volumes show, and no claims or pods.

**To act from the page,** such as putting a node in maintenance, name the voters with `--ctl`. Each action shows its command and what it
would change before you run it. Without `--ctl` the page only reads.

**On another address,** `--listen host:port` serves the page to others, without actions unless you add `--actions`. Whoever has the URL
can then read the cluster's state: see [Security](../concepts/security.md).

**To look at a support bundle,** give it with `--from` in place of `--nodes`.

Two figures are easy to misread. Throughput counts what the drives did: a write counts once per copy, and repairs count too. And a node can be
up for the cluster but unreadable for the page, or the other way round, so both are shown.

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
A block that turns out to belong to other data, which a damaged log record can leave behind, is never
handed out: it counts as a checksum failure and is repaired the same way.
A block no copy holds clean is lost: [A read fails with EIO and status names lost
blocks](troubleshoot.md#a-read-fails-with-eio-and-status-names-lost-blocks).
