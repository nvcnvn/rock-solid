# Configuration

rock-solid has no configuration file. Daemons take flags ([command line](cli.md)), the Helm chart takes
values, and pools hold their settings in the cluster map.

## Helm values

The chart's [`values.yaml`](https://github.com/nvcnvn/rock-solid/blob/main/charts/rock-solid/values.yaml) documents every value beside its default.
The ones you set:

| Value | What it is |
| --- | --- |
| `mode` | `incluster`: the chart runs the voters and storage nodes on Kubernetes nodes. `external`: you run them on hosts and the chart connects |
| `voters` | (incluster) 1 or 3 voters, each `{name, node, address}`, `join: true` for one added by `meta replace-voter` |
| `storage.nodes` | Storage nodes, each `{name, node, listen, devices, role, memory}`; `role: meta` holds metadata and no data |
| `cluster.ctl`, `cluster.admin` | (external) the voters and their admin ports, as the command lines name them |
| `cluster.peers` | storage nodes the other daemons must dial at another address than the one they listen on, as `-peers` names them; empty for none. The chart names the others of `storage.nodes` itself |
| `pool` | (incluster) the pool the chart creates: `{id: 1, preset: rep3}` |
| `storageClasses` | One StorageClass each, its volumes in the pool `pool` names, which must exist: the chart creates pool 1 only, `rock-solid pool 2` makes another; `caseIndex: true` for volumes shared over SMB |
| `csi.mounter`, `csi.controller` | The pods' network, for [storage that only some pods reach](../how-to/external-cluster.md#storage-on-a-network-only-some-pods-have): `hostNetwork`, pod `annotations`, device `resources`; for the controller also `nodeSelector` and `tolerations` |
| `labels` | Labels for every object and pod of the chart, the cluster-wide ones too |
| `csi.nodeSelector` | The nodes whose pods mount volumes; each needs `/dev/fuse` |
| `monitoring.enabled`, `monitoring.labels` | The ServiceMonitor and alert rules, and the labels your Prometheus selects on |
| `metaExport.*` | The daily metadata export: schedule, retention, the claim's size and class |
| `exporter.enabled` | `false` leaves out the exporter, and the ServiceMonitor and alerts with it |
| `exporter.nodes` | (external) admin addresses the exporter starts reading from |
| `tolerations` | For voters and storage nodes on tainted nodes |

## Addresses

Every setting that takes an address takes IPv4 (`10.0.0.1:7000`) or IPv6 in brackets (`[fd00::1]:7000`). An IPv6
link-local address needs its network interface, as in `[fe80::1%eth0]:7000`, and works only if every node and
Kubernetes node calls its interface on that link by the same name, since all of them read the same address. Where
the names differ, use other addresses.

## Pool settings

Set with `rock-solid pool <id> -ctl $CTL [settings]`, which creates the pool or changes the settings
named. A preset sets the copies and `min_live` together.

| Setting | Flag | Default | Meaning |
| --- | --- | --- | --- |
| preset | `-preset` | | `rep3`: 3 copies on 3 nodes, `min_live` 2. `rep2`: 2 copies, `min_live` 2. `none`: 1 copy |
| replicas | `-replicas` | 3 | Copies of each chunk |
| min_live | `-min-live` | copies, at most 2 | Fewest up copies a PG takes writes and reads with |
| failure_domain | `-failure-domain` | `node` | Copies of a chunk go to different nodes, or with `disk` only different disks |
| max_per_domain | `-max-per-domain` | 1 | Copies of a chunk one failure domain may hold |
| write_limit | `-write-limit` | by disk size | Percent fill past which writes that add data are refused, above 10; `NearFull` warns 10 points below |
| flicker_limit | `-flicker-limit` | 10 | A disk of the pool that stalls, loses its log or turns slow this many times within `flicker_window` is taken out of use until you [take it back](../how-to/disks.md#a-disk-that-keeps-flickering); 0 for never, at most 20. A disk in several pools goes by the pool that puts up with the most |
| flicker_window | `-flicker-window` | 24h | How far back a disk's flickers count, 10 minutes to 30 days |
| pg_count | `-pg-count` | by disk count | Placement groups the pool's data is spread over, a power of two. On an existing pool it can only be doubled, and not taken back. From then on, a mount started after the change may stop all its writes to the pool while one PG is [stopped](../how-to/troubleshoot.md#other-states) |
| overcommit | `-overcommit` | true | Admit volumes whose sizes add up past the pool's capacity |
| disk_class | `-disk-class` | | Use only disks of this class (a storage node's `-class`, `ssd` by default). Changed on a pool holding data, the disks of other classes drain: their members move off, copy first, and `disk remove` then takes an emptied one with no `disk drain` while no pool uses its class |
| locality | `-locality` | `node` for 1 copy, else `spread` | `node` keeps a one-copy pool's data on the writing node |
| sealed | `-sealed` | `replicated` | How idle data is kept; `ec` is refused: erasure coding is not built yet |
| data, parity | `-data`, `-parity` | | Erasure coding's shards; refused, not built yet |
| encode_on_write | `-encode-on-write` | | Erasure coding at write time; refused, not built yet |

Why each setting exists, and the rules a pool must meet: [Pools and
redundancy](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/pools.md#pools-and-redundancy).

## Environment

| Variable | Read by | Meaning |
| --- | --- | --- |
| `ROCK_SOLID_NODES` | `status`, `explain`, `facts`, `audit`, `exporter`, `support-bundle` | Admin addresses to start reading from, in place of `--nodes` |
| `XDG_CONFIG_HOME` | the same | Where the saved node list lives: `$XDG_CONFIG_HOME/rock-solid/<cluster>.json`, else `~/.config` |
