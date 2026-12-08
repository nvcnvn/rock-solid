# Security

rock-solid trusts the network it runs on. Plan for that.

## What exists today

- **Nothing authenticates.** No daemon port checks who connects: the voters' and storage nodes' data ports,
  and every admin port. Any host that can reach them can read and write any volume, change pools and take
  disks out. Run the cluster on a network only your hosts reach, and firewall the ports from everything
  else: the voters' port (7000 in the examples) and admin port (9401), each storage node's ports (7100 and
  one more per drive) and admin port (9400). The client daemons only dial out.
- **No encryption,** on the wire or on disk. Use disk encryption under the drives (dm-crypt) if the drives
  may leave your hands, and a private network or an encrypted overlay between hosts.
- **The audit log is a record, not access control.** Each command that changes the control plane (`disk`,
  `pool`, `pg`, the node actions, `meta replace-voter`, `meta voter-addr` and `upgrade --finalize`) records
  its time, command, arguments and the operator's self-declared name (the `kubectl` context's user, else
  the local user and host) in the control plane's audit log, in the commit that makes the change.
  `volume create` writes to a metadata group, not the control plane, and records no entry.
- **The daemons run as root** in privileged pods with `hostNetwork`: a storage node opens raw drives, and a
  client mounts through `/dev/fuse`.
- **Support bundles are redacted:** names of hosts, volumes and pods are replaced by HMAC tokens under a
  key kept beside the bundle, never in it, so a bundle can go into a public issue.

## Why not mutual TLS on the admin port alone

Authentication on the admin port would protect nothing while the data ports stay open, and its
certificates could expire, or be impossible to issue, during the outage you are debugging. Authentication
between daemons is outside the first release's goals; until it exists, this is tracked as
[tech debt](https://github.com/nvcnvn/rock-solid/blob/main/docs/tech-debts.md#workaround-no-admin-authentication).
