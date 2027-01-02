# Command line

<!-- Generated from cmd/rock-solid by TestCLIReference: edit the commands and their flags there, then
     go test ./cmd/rock-solid -run TestCLIReference -update -->

Every command, the flags its parser takes and their defaults. `rock-solid` alone lists the commands, and
`rock-solid <command> -h` its flags. Commands under one heading share a parser: each takes only the flags
its own usage names, and refuses the others. A command line that does not parse, an unknown command
included, exits 64 (`EX_USAGE`), a code no command gives for anything else ([Health states](health.md)).

## ctl

- `rock-solid ctl`: run a control-plane voter

| Flag | Default | Meaning |
| --- | --- | --- |
| `-admin` |  | the address of the admin port, which answers GET /facts, /rings and /recorder from this daemon's own state, and /debug/pprof/profile, its CPU profile; empty for none |
| `-disk` |  | the file the group's log lives in |
| `-disk-bytes` | `1073741824` | the size of the disk file -format creates, 512 MiB or more |
| `-format` |  | create the disk file and format it, as at a voter's first start; a file already holding a log is opened, one whose first 64 MiB read as zeros made again, any other refused |
| `-group` | `1` | the control-plane group's ID |
| `-join` |  | with -format, make the log with no configuration, as a voter `rock-solid meta replace-voter` added to a running group, whose leader brings it in |
| `-listen` |  | the address to take connections on (default: this voter's address in -voters) |
| `-max-replay-bytes` | `67108864` | the bytes of log records after the last checkpoint that begin the next, at most what the disk holds (111 MiB of 512 MiB, 239 MiB of 1 GiB, none under 512 MiB; a refusal names the most); a restart replays at most twice this |
| `-memory` |  | the daemon's memory budget in MiB, which GOMEMLIMIT is held at less the slabs mapped outside the Go heap; 0 leaves GOMEMLIMIT alone |
| `-node` |  | this voter's node ID, one of -voters |
| `-recorder` | `/var/lib/rock-solid/recorder/<node>` | the directory the flight recorder writes its files in, <node> standing for -node; empty for none, the memory rings staying on |
| `-recorder-bytes` | `2147483648` | the most bytes the recorder's files hold; the oldest are deleted past it or -recorder-keep |
| `-recorder-keep` | `168h0m0s` | how long the recorder keeps its files |
| `-trace-records` | `65536` | the records each loop's memory ring holds, 64 bytes each, counted in -memory |
| `-voters` |  | the group's voters as node=host:port, comma-separated: their addresses, and the group's configuration at the voter's first start alone |

## node

- `rock-solid node`: run a storage node (-role storage), a metadata-only node (-role meta) or a client daemon that mounts a volume (-role client)

| Flag | Default | Meaning |
| --- | --- | --- |
| `-admin` |  | the address of the admin port, which answers GET /facts, /rings and /recorder from this daemon's own state, and /debug/pprof/profile, its CPU profile; empty for none |
| `-adopt-older-state` |  | on a rollback, adopt a mount whose newest state is a later release's from the copy before it, losing what that release's last write recorded (revalidations a resume dropped, files opened); where that write changed a lock there is no such copy and it changes nothing, but a release from before 2026-12-28 can leave one that lacks the lock; give it once, then remove it |
| `-class` | `ssd` | the class of the node's devices |
| `-ctl` |  | the control-plane group's voters as node=host:port, comma-separated |
| `-device` |  | a device of the node, by a path that names the drive at every start, such as its /dev/disk/by-id link; given once per device |
| `-group` | `1` | the control-plane group's ID |
| `-holder` |  | the socket of the descriptor holder (rock-solid holder) that keeps the mount's descriptors across restarts; empty for none |
| `-listen` |  | the address of the node's first loop; device k's loop listens on its port plus k; port 0 on role client, which nothing dials, takes any |
| `-memory` |  | the daemon's memory budget in MiB, which GOMEMLIMIT is held at less the slabs mapped outside the Go heap; 0 leaves GOMEMLIMIT alone |
| `-mount` |  | a volume to mount through FUSE as volume:path, such as 1:/mnt/vol1 |
| `-node` |  | this node's ID, above 0 and no voter's |
| `-peers` |  | storage nodes to dial at another address than the -listen they report, as node=host:port of their first loop, comma-separated; this node's own entry, if named, is for the others |
| `-recorder` | `/var/lib/rock-solid/recorder/<node>` | the directory the flight recorder writes its files in, <node> standing for -node; empty for none, the memory rings staying on |
| `-recorder-bytes` | `2147483648` | the most bytes the recorder's files hold; the oldest are deleted past it or -recorder-keep |
| `-recorder-keep` | `168h0m0s` | how long the recorder keeps its files |
| `-role` | `storage` | storage, holding PG members and metadata, meta, holding metadata alone, or client, holding a client session and no device |
| `-trace-records` | `65536` | the records each loop's memory ring holds, 64 bytes each, counted in -memory |

## holder

- `rock-solid holder`: keep each mount's /dev/fuse descriptor across its daemon's restart (Linux)

| Flag | Default | Meaning |
| --- | --- | --- |
| `-socket` |  | the Unix socket daemons hand descriptors to |

## csi controller, csi node, csi mounter

- `rock-solid csi controller`: serve the CSI controller
- `rock-solid csi node`: serve the CSI node plugin
- `rock-solid csi mounter`: run a node's mounts for the CSI node plugin, each a client daemon of its own

| Flag | Default | Meaning |
| --- | --- | --- |
| `-admin` |  | the control-plane voters' admin ports as host:port, comma-separated |
| `-adopt-older-state` |  | mounter: pass -adopt-older-state to each daemon it starts (rock-solid node) |
| `-ctl` |  | the control-plane group's voters as node=host:port, comma-separated |
| `-endpoint` | `unix:///csi/csi.sock` | the CSI socket, unix:///path |
| `-group` | `1` | the control-plane group's ID |
| `-holder` |  | the descriptor holder's socket, which each daemon hands its mount to; empty for none |
| `-mounter` | `/var/lib/rock-solid/mounter.sock` | the mounter's socket |
| `-node-id` |  | the Kubernetes node's name |
| `-node-name` |  | the Kubernetes node's name |
| `-peers` |  | storage nodes to dial at another address than the -listen they report, as node=host:port of their first loop, comma-separated |
| `-socket` | `/var/lib/rock-solid/mounter.sock` | the mounter's socket |
| `-state` |  | the file that names the staged volumes, so a restarted mounter starts their daemons again; empty for none |
| `-timeout` | `30s` | how long a call keeps trying |

## status

- `rock-solid status [mounts]`: the cluster's health, worst first; its exit code is the state

| Flag | Default | Meaning |
| --- | --- | --- |
| `-admin-port` | `9400` | the admin port of a seed given without one |
| `-cluster` | `default` | the cluster's name, which names its saved node list |
| `-from` |  | read the node answers saved in these comma-separated `dirs` in place of a cluster, each file one node's GET /facts answer, read at the newest file's modification time, a node-<id>.down file saying why that node has none, or support bundles, unpacked or as their .tar.gz, read at the time their manifest says they were made; each read takes the next directory by that time, the last read again once they run out |
| `-kubectl` | `kubectl` | the kubectl to run, with the operator's own context; none for a cluster not on Kubernetes |
| `-nodes` |  | comma-separated admin addresses to start from, in place of ROCK_SOLID_NODES, the saved list and Kubernetes |
| `-o` | `text` | the output: text or json |
| `-timeout` | `3s` | how long to wait for each node |
| `-watch` |  | redraw every 2 s, with a line per change of state; with -o json, a document per line |

## explain

- `rock-solid explain pg|pool|mount|node|disk|group|volume <name>`: why one thing is in the state status gives it

| Flag | Default | Meaning |
| --- | --- | --- |
| `-admin-port` | `9400` | the admin port of a seed given without one |
| `-cluster` | `default` | the cluster's name, which names its saved node list |
| `-from` |  | read the node answers saved in these comma-separated `dirs` in place of a cluster, each file one node's GET /facts answer, read at the newest file's modification time, a node-<id>.down file saying why that node has none, or support bundles, unpacked or as their .tar.gz, read at the time their manifest says they were made; each read takes the next directory by that time, the last read again once they run out |
| `-kubectl` | `kubectl` | the kubectl to run, with the operator's own context; none for a cluster not on Kubernetes |
| `-nodes` |  | comma-separated admin addresses to start from, in place of ROCK_SOLID_NODES, the saved list and Kubernetes |
| `-o` | `text` | the output: text, or json, a rock-solid.io/explain/v1 document with the text's lines and the status object behind them |
| `-timeout` | `3s` | how long to wait for each node |

## facts

- `rock-solid facts [<node>]`: the disagreements between the node reports and the cluster map, or one node's report

| Flag | Default | Meaning |
| --- | --- | --- |
| `-add` |  | a file `rock-solid inspect` printed, shown below the diff beside the cluster map; repeatable |
| `-admin-port` | `9400` | the admin port of a seed given without one |
| `-cluster` | `default` | the cluster's name, which names its saved node list |
| `-diff` |  | print the disagreements between the node reports and the cluster map |
| `-from` |  | read the node answers saved in these comma-separated `dirs` in place of a cluster, each file one node's GET /facts answer, read at the newest file's modification time, a node-<id>.down file saying why that node has none, or support bundles, unpacked or as their .tar.gz, read at the time their manifest says they were made; each read takes the next directory by that time, the last read again once they run out |
| `-kubectl` | `kubectl` | the kubectl to run, with the operator's own context; none for a cluster not on Kubernetes |
| `-nodes` |  | comma-separated admin addresses to start from, in place of ROCK_SOLID_NODES, the saved list and Kubernetes |
| `-o` | `text` | the output of --diff: text or json |
| `-timeout` | `3s` | how long to wait for each node |
| `-watch` |  | with --diff, read every 2 s for good and print a line per change |

## audit

- `rock-solid audit`: check the node reports against the rules the protocol keeps

| Flag | Default | Meaning |
| --- | --- | --- |
| `-admin-port` | `9400` | the admin port of a seed given without one |
| `-cluster` | `default` | the cluster's name, which names its saved node list |
| `-explain` |  | a check to explain: what it holds, its property, when it reads unknown and what it found |
| `-from` |  | read the node answers saved in these comma-separated `dirs` in place of a cluster, each file one node's GET /facts answer, read at the newest file's modification time, a node-<id>.down file saying why that node has none, or support bundles, unpacked or as their .tar.gz, read at the time their manifest says they were made; each read takes the next directory by that time, the last read again once they run out |
| `-kubectl` | `kubectl` | the kubectl to run, with the operator's own context; none for a cluster not on Kubernetes |
| `-nodes` |  | comma-separated admin addresses to start from, in place of ROCK_SOLID_NODES, the saved list and Kubernetes |
| `-o` | `text` | the output: text or json |
| `-timeout` | `3s` | how long to wait for each node |
| `-watch` |  | audit every 2 s, comparing each read with the last, with a line per change of a check's result |

## exporter

- `rock-solid exporter`: serve the health state and rules as Prometheus metrics

| Flag | Default | Meaning |
| --- | --- | --- |
| `-admin-port` | `9400` | the admin port of a seed given without one |
| `-cluster` | `default` | the cluster's name, which names its saved node list |
| `-from` |  | read the node answers saved in these comma-separated `dirs` in place of a cluster, each file one node's GET /facts answer, read at the newest file's modification time, a node-<id>.down file saying why that node has none, or support bundles, unpacked or as their .tar.gz, read at the time their manifest says they were made; each read takes the next directory by that time, the last read again once they run out |
| `-interval` | `15s` | how often to read the cluster |
| `-kubectl` | `kubectl` | the kubectl to run, with the operator's own context; none for a cluster not on Kubernetes |
| `-listen` | `:9410` | the address /metrics is served on |
| `-nodes` |  | comma-separated admin addresses to start from, in place of ROCK_SOLID_NODES, the saved list and Kubernetes |
| `-timeout` | `3s` | how long to wait for each node |

## ui

- `rock-solid ui`: serve the overview to the operator's browser, at the URL it prints

| Flag | Default | Meaning |
| --- | --- | --- |
| `-actions` |  | serve the node actions on the --listen address, to anyone there who holds the URL |
| `-admin-port` | `9400` | the admin port of a seed given without one |
| `-cluster` | `default` | the cluster's name, which names its saved node list |
| `-ctl` |  | the control-plane group's voters the node actions go to, as node=host:port, comma-separated; without it the actions are off |
| `-from` |  | read the node answers saved in these comma-separated `dirs` in place of a cluster, each file one node's GET /facts answer, read at the newest file's modification time, a node-<id>.down file saying why that node has none, or support bundles, unpacked or as their .tar.gz, read at the time their manifest says they were made; each read takes the next directory by that time, the last read again once they run out |
| `-group` | `1` | the control-plane group's ID |
| `-kubectl` | `kubectl` | the kubectl to run, with the operator's own context; none for a cluster not on Kubernetes |
| `-listen` | `127.0.0.1:9411` | the address to serve on, the host:port the browser names; given, the node actions are off unless --actions |
| `-nodes` |  | comma-separated admin addresses to start from, in place of ROCK_SOLID_NODES, the saved list and Kubernetes |
| `-timeout` | `3s` | how long to wait for each node |

## support-bundle

- `rock-solid support-bundle`: write one tar.gz of every node's facts, rings and recorder files, names redacted

| Flag | Default | Meaning |
| --- | --- | --- |
| `-admin-port` | `9400` | the admin port of a seed given without one |
| `-cluster` | `default` | the cluster's name, which names its saved node list |
| `-from` |  | read the node answers saved in these comma-separated `dirs` in place of a cluster, each file one node's GET /facts answer, read at the newest file's modification time, a node-<id>.down file saying why that node has none, or support bundles, unpacked or as their .tar.gz, read at the time their manifest says they were made; each read takes the next directory by that time, the last read again once they run out |
| `-kubectl` | `kubectl` | the kubectl to run, with the operator's own context; none for a cluster not on Kubernetes |
| `-no-redact` |  | keep names, for a private report |
| `-nodes` |  | comma-separated admin addresses to start from, in place of ROCK_SOLID_NODES, the saved list and Kubernetes |
| `-o` |  | the bundle's path (default rock-solid-bundle-<UTC time>.tar.gz) |
| `-since` | `24h` | the window's start: an RFC 3339 time, or a duration back from now |
| `-timeout` | `3s` | how long to wait for each node |

## support-bundle token

- `rock-solid support-bundle token <name>`: print the token that replaced a name under a bundle's key

| Flag | Default | Meaning |
| --- | --- | --- |
| `-key` |  | the bundle's key file, <path>.key |

## debug check, debug replay

- `rock-solid debug check <bundle>`: check a bundle's trace files against the rules a daemon's lines keep
- `rock-solid debug replay <bundle>`: rebuild a bundle's nodes and faults as a simulator scenario

| Flag | Default | Meaning |
| --- | --- | --- |
| `-o` |  | replay: the scenario's file (default <bundle>.scenario.json) |
| `-seeds` | `20` | replay: the seeds to run |

## inspect

- `rock-solid inspect /dev/disk/by-id/<id>`: read a stopped node's disk offline

| Flag | Default | Meaning |
| --- | --- | --- |
| `-pool` | `1` | the pool whose PGs on the disk to list |

## node safe-to-stop

- `rock-solid node safe-to-stop <node>`: whether a node may stop, from the facts

| Flag | Default | Meaning |
| --- | --- | --- |
| `-admin-port` | `9400` | the admin port of a seed given without one |
| `-cluster` | `default` | the cluster's name, which names its saved node list |
| `-from` |  | read the node answers saved in these comma-separated `dirs` in place of a cluster, each file one node's GET /facts answer, read at the newest file's modification time, a node-<id>.down file saying why that node has none, or support bundles, unpacked or as their .tar.gz, read at the time their manifest says they were made; each read takes the next directory by that time, the last read again once they run out |
| `-kubectl` | `kubectl` | the kubectl to run, with the operator's own context; none for a cluster not on Kubernetes |
| `-nodes` |  | comma-separated admin addresses to start from, in place of ROCK_SOLID_NODES, the saved list and Kubernetes |
| `-o` | `text` | the output: text or json |
| `-timeout` | `3s` | how long to wait for each node |

## node maintenance, node refill, node hold, node out-of-service

- `rock-solid node maintenance <node>`: mark a node's disks in maintenance for a while, or end it
- `rock-solid node refill <node>`: refill a down node's members now
- `rock-solid node hold <node>`: hold a down node's refills for a while, or end the hold
- `rock-solid node out-of-service <node>`: let Kubernetes move a down node's pods

| Flag | Default | Meaning |
| --- | --- | --- |
| `-admin-port` | `9400` | the admin port of a seed given without one |
| `-cluster` | `default` | the cluster's name, which names its saved node list |
| `-ctl` |  | the control-plane group's voters as node=host:port, comma-separated |
| `-dry-run` |  | print the preview alone |
| `-end` |  | end the mark, the hold or the out-of-service fact |
| `-for` |  | how long the maintenance mark or the hold lasts |
| `-force` |  | take the maintenance mark although safe-to-stop answers no for a last clean copy or a fact not read; a group left without a majority is refused still |
| `-from` |  | read the node answers saved in these comma-separated `dirs` in place of a cluster, each file one node's GET /facts answer, read at the newest file's modification time, a node-<id>.down file saying why that node has none, or support bundles, unpacked or as their .tar.gz, read at the time their manifest says they were made; each read takes the next directory by that time, the last read again once they run out |
| `-group` | `1` | the control-plane group's ID |
| `-kube-node` |  | the node's Kubernetes name, where status shows none |
| `-kubectl` | `kubectl` | the kubectl to run, with the operator's own context; none for a cluster not on Kubernetes |
| `-nodes` |  | comma-separated admin addresses to start from, in place of ROCK_SOLID_NODES, the saved list and Kubernetes |
| `-timeout` | `3s` | how long to wait for each node |
| `-yes` |  | skip the confirm |

## disk drain, disk undrain, disk remove, disk lost, disk failed

- `rock-solid disk drain <disk>`: move every PG member off a disk
- `rock-solid disk undrain <disk>`: end a disk's drain, take it back if it is out of use, and reset its flicker count
- `rock-solid disk remove <disk>`: remove a drained disk, or an empty one no pool takes
- `rock-solid disk lost <disk>`: declare a down disk lost for good
- `rock-solid disk failed`: list the devices nodes left failed at start, with each one's path and reason

| Flag | Default | Meaning |
| --- | --- | --- |
| `-admin-port` | `9400` | disk failed: the admin port of the voters' hosts and of a -nodes address given without one |
| `-ctl` |  | the control-plane group's voters as node=host:port, comma-separated |
| `-data` |  | data: erasure coding's data shards; refused, not built yet |
| `-disk-class` |  | disk_class: use only disks of this class, a storage node's -class |
| `-dry-run` |  | disk undrain: print what it would do alone |
| `-encode-on-write` |  | encode_on_write: erasure coding at write time; refused, not built yet |
| `-failure-domain` |  | failure_domain: node puts a chunk's copies on different nodes, disk only on different disks (default node) |
| `-flicker-limit` | `10` | flicker_limit: a disk of the pool that stalls, fails or turns slow this many times within -flicker-window is taken out of use until disk undrain takes it back; 0 for never, at most 20 |
| `-flicker-window` | `24h0m0s` | flicker_window: how far back a disk's flickers count, 10m to 720h |
| `-group` | `1` | the control-plane group's ID |
| `-locality` |  | locality: node keeps a one-copy pool's data on the writing node, spread places it anywhere (default node for 1 copy, else spread) |
| `-max-per-domain` |  | max_per_domain: copies of a chunk one failure domain may hold (default 1) |
| `-min-live` |  | min_live: fewest up copies a PG takes writes and reads with (default the copies, at most 2) |
| `-nodes` |  | disk failed: comma-separated admin addresses to read the nodes' facts from, in place of ROCK_SOLID_NODES and the saved list |
| `-o` | `text` | disk failed's output: text or json |
| `-overcommit` | `true` | overcommit: admit volumes whose sizes add up past the pool's capacity |
| `-parity` |  | parity: erasure coding's parity shards; refused, not built yet |
| `-pg-count` |  | pg_count: placement groups the pool's data is spread over (default by disk count) |
| `-preset` |  | start from a preset pool: none, rep2 or rep3 |
| `-replicas` |  | replicas: copies of each chunk (default 3) |
| `-sealed` |  | sealed: how idle data is kept, replicated; ec is refused, not built yet |
| `-timeout` | `30s` | how long to keep trying the voters |
| `-write-limit` |  | write_limit: percent fill past which writes that add data are refused, above 10 (default by disk size) |
| `-yes` |  | disk lost and pg give-up: skip the confirm |

## pool

- `rock-solid pool <pool>`: create or change a pool

| Flag | Default | Meaning |
| --- | --- | --- |
| `-admin-port` | `9400` | disk failed: the admin port of the voters' hosts and of a -nodes address given without one |
| `-ctl` |  | the control-plane group's voters as node=host:port, comma-separated |
| `-data` |  | data: erasure coding's data shards; refused, not built yet |
| `-disk-class` |  | disk_class: use only disks of this class, a storage node's -class |
| `-dry-run` |  | disk undrain: print what it would do alone |
| `-encode-on-write` |  | encode_on_write: erasure coding at write time; refused, not built yet |
| `-failure-domain` |  | failure_domain: node puts a chunk's copies on different nodes, disk only on different disks (default node) |
| `-flicker-limit` | `10` | flicker_limit: a disk of the pool that stalls, fails or turns slow this many times within -flicker-window is taken out of use until disk undrain takes it back; 0 for never, at most 20 |
| `-flicker-window` | `24h0m0s` | flicker_window: how far back a disk's flickers count, 10m to 720h |
| `-group` | `1` | the control-plane group's ID |
| `-locality` |  | locality: node keeps a one-copy pool's data on the writing node, spread places it anywhere (default node for 1 copy, else spread) |
| `-max-per-domain` |  | max_per_domain: copies of a chunk one failure domain may hold (default 1) |
| `-min-live` |  | min_live: fewest up copies a PG takes writes and reads with (default the copies, at most 2) |
| `-nodes` |  | disk failed: comma-separated admin addresses to read the nodes' facts from, in place of ROCK_SOLID_NODES and the saved list |
| `-o` | `text` | disk failed's output: text or json |
| `-overcommit` | `true` | overcommit: admit volumes whose sizes add up past the pool's capacity |
| `-parity` |  | parity: erasure coding's parity shards; refused, not built yet |
| `-pg-count` |  | pg_count: placement groups the pool's data is spread over (default by disk count) |
| `-preset` |  | start from a preset pool: none, rep2 or rep3 |
| `-replicas` |  | replicas: copies of each chunk (default 3) |
| `-sealed` |  | sealed: how idle data is kept, replicated; ec is refused, not built yet |
| `-timeout` | `30s` | how long to keep trying the voters |
| `-write-limit` |  | write_limit: percent fill past which writes that add data are refused, above 10 (default by disk size) |
| `-yes` |  | disk lost and pg give-up: skip the confirm |

## pg give-up, pg edit, pg pin, pg unpin

- `rock-solid pg give-up <pool> <pg>`: give up what a PG's lost disks alone held
- `rock-solid pg edit <pool> <pg> <disk,...>`: reorder a PG's members, primary first, unpinned, so that placement may order them again
- `rock-solid pg pin <pool> <pg> [<disk,...>]`: pin a PG, in that order if given
- `rock-solid pg unpin <pool> <pg>`: unpin a PG

| Flag | Default | Meaning |
| --- | --- | --- |
| `-admin-port` | `9400` | disk failed: the admin port of the voters' hosts and of a -nodes address given without one |
| `-ctl` |  | the control-plane group's voters as node=host:port, comma-separated |
| `-data` |  | data: erasure coding's data shards; refused, not built yet |
| `-disk-class` |  | disk_class: use only disks of this class, a storage node's -class |
| `-dry-run` |  | disk undrain: print what it would do alone |
| `-encode-on-write` |  | encode_on_write: erasure coding at write time; refused, not built yet |
| `-failure-domain` |  | failure_domain: node puts a chunk's copies on different nodes, disk only on different disks (default node) |
| `-flicker-limit` | `10` | flicker_limit: a disk of the pool that stalls, fails or turns slow this many times within -flicker-window is taken out of use until disk undrain takes it back; 0 for never, at most 20 |
| `-flicker-window` | `24h0m0s` | flicker_window: how far back a disk's flickers count, 10m to 720h |
| `-group` | `1` | the control-plane group's ID |
| `-locality` |  | locality: node keeps a one-copy pool's data on the writing node, spread places it anywhere (default node for 1 copy, else spread) |
| `-max-per-domain` |  | max_per_domain: copies of a chunk one failure domain may hold (default 1) |
| `-min-live` |  | min_live: fewest up copies a PG takes writes and reads with (default the copies, at most 2) |
| `-nodes` |  | disk failed: comma-separated admin addresses to read the nodes' facts from, in place of ROCK_SOLID_NODES and the saved list |
| `-o` | `text` | disk failed's output: text or json |
| `-overcommit` | `true` | overcommit: admit volumes whose sizes add up past the pool's capacity |
| `-parity` |  | parity: erasure coding's parity shards; refused, not built yet |
| `-pg-count` |  | pg_count: placement groups the pool's data is spread over (default by disk count) |
| `-preset` |  | start from a preset pool: none, rep2 or rep3 |
| `-replicas` |  | replicas: copies of each chunk (default 3) |
| `-sealed` |  | sealed: how idle data is kept, replicated; ec is refused, not built yet |
| `-timeout` | `30s` | how long to keep trying the voters |
| `-write-limit` |  | write_limit: percent fill past which writes that add data are refused, above 10 (default by disk size) |
| `-yes` |  | disk lost and pg give-up: skip the confirm |

## volume create, volume show, volume list, volume resize

- `rock-solid volume create`: make a filesystem volume
- `rock-solid volume show <volume>|<CSI name>`: print a volume's record and the client nodes CSI claimed for its mounts
- `rock-solid volume list`: print every volume's record
- `rock-solid volume resize <volume>|<CSI name>`: grow a volume to -size bytes; a volume never shrinks

| Flag | Default | Meaning |
| --- | --- | --- |
| `-case-index` |  | keep case-folded names, for volumes shared over SMB |
| `-ctl` |  | the control-plane group's voters as node=host:port, comma-separated |
| `-group` | `1` | the control-plane group's ID |
| `-peers` |  | storage nodes to dial at another address than the -listen they report, as node=host:port of their first loop, comma-separated |
| `-pool` |  | the pool the volume's data goes to |
| `-size` |  | the volume's size in bytes |
| `-timeout` | `30s` | how long to keep trying |

## meta export, meta restore, meta free-lost, meta replace-voter, meta voter-addr

- `rock-solid meta export`: write a verified export of all metadata
- `rock-solid meta restore`: load every metadata group from an export, with the storage nodes and clients stopped
- `rock-solid meta free-lost`: free the chunks of files and volumes a restore lost, from the lists its -disks printed
- `rock-solid meta replace-voter`: replace a control-plane voter whose disk was lost
- `rock-solid meta voter-addr`: correct the address the voters dial a voter at

| Flag | Default | Meaning |
| --- | --- | --- |
| `-ctl` |  | the control-plane group's voters as node=host:port, comma-separated |
| `-daily` | `7` | how many days (UTC) to keep the first and the newest verified export of, beside all of the last 2 days |
| `-disks` |  | the stopped disks to list the lost files and unnamed chunks of, comma-separated |
| `-every` | `24h0m0s` | how often the export runs |
| `-from` |  | the export a restore loads |
| `-group` | `1` | the control-plane group's ID |
| `-lists` |  | the files free-lost reads, each the saved output of restore's -disks on one host, comma-separated |
| `-node` |  | the fenced voter replace-voter replaces |
| `-peers` |  | storage nodes to dial at another address than the -listen they report, as node=host:port of their first loop, comma-separated |
| `-timeout` | `30s` | how long to keep trying each group; for restore, how long to wait for the nodes, and then for the load, 10m unless given |
| `-to` |  | the directory exports go to |
| `-voter` |  | the voter voter-addr corrects, at its new address, as node=host:port |
| `-weekly` | `4` | how many weeks to keep the newest verified export of |
| `-with` |  | the voter replace-voter adds, as node=host:port |
| `-yes` |  | restore and free-lost: skip the confirm |

## upgrade

- `rock-solid upgrade`: restart the nodes one at a time onto a new binary; --pause, --resume, --finalize

| Flag | Default | Meaning |
| --- | --- | --- |
| `-admin-port` | `9400` | the admin port of a seed given without one |
| `-cluster` | `default` | the cluster's name, which names its saved node list |
| `-ctl` |  | the control-plane voters as node=host:port, for the export, the maintenance marks and --finalize |
| `-dry-run` |  | print the plan and change nothing |
| `-export-to` |  | the directory the export before the first node goes to |
| `-finalize` |  | raise the cluster's format level to this release |
| `-from` |  | read the node answers saved in these comma-separated `dirs` in place of a cluster, each file one node's GET /facts answer, read at the newest file's modification time, a node-<id>.down file saying why that node has none, or support bundles, unpacked or as their .tar.gz, read at the time their manifest says they were made; each read takes the next directory by that time, the last read again once they run out |
| `-group` | `1` | the control-plane group's ID, for --finalize |
| `-kubectl` | `kubectl` | the kubectl to run, with the operator's own context; none for a cluster not on Kubernetes |
| `-nodes` |  | comma-separated admin addresses to start from, in place of ROCK_SOLID_NODES, the saved list and Kubernetes |
| `-pause` |  | stop the running walk before its next node |
| `-peers` |  | storage nodes to dial at another address than the -listen they report, as node=host:port of their first loop, comma-separated, for the export |
| `-restart` |  | the command that restarts one node on its new release, {node} its name and {id} its ID; without it, on Kubernetes, the walk deletes the node's pod |
| `-resume` |  | continue a paused or stopped walk |
| `-skip` |  | comma-separated node IDs the walk leaves alone |
| `-timeout` | `3s` | how long to wait for each node |
| `-wait` | `30m0s` | how long to wait for a node to come back and status to read Healthy, and then for its groups' replica comparison |
