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

## Disk health

A disk is *failing*, and `status` says so, while any of these holds: its NVMe critical warning is set
(other than temperature alone), its media errors grew in the last day, its store counted an I/O or
checksum error in the last hour, or the cluster marked it stalled or slow recently. Reading SMART needs
`CAP_SYS_ADMIN`; `explain disk` says when a read failed and why. A failing disk raises an alert and a
recommended [drain](disks.md#drain-and-remove-a-disk), never an automatic one. `status`'s **coming up**
also warns a year ahead of a disk reaching its rated wear at its current writes per day.
