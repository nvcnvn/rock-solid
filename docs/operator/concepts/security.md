# Security

rock-solid trusts the network it runs on. Plan for that.

## What exists today

- **Nothing authenticates.** No daemon port checks who connects: the voters' and storage nodes' data ports,
  and every admin port. Any host that can reach them can read and write any volume, change pools and take
  disks out. Run the cluster on a network only your hosts reach, and firewall the ports from everything
  else: the voters' port (7000 in the examples) and admin port (9401), each storage node's ports (7100 and
  one more per drive) and admin port (9400). The client daemons only dial out.
- **No encryption,** on the wire or on disk. Encrypt between hosts with WireGuard under the cluster: your
  CNI's WireGuard mode with node-to-node (host traffic) encryption on, since the daemons use `hostNetwork`,
  or outside Kubernetes a WireGuard mesh between the hosts; rock-solid ships none of its own. A service mesh
  does not help, as its sidecars never see `hostNetwork` traffic. Use disk encryption under the drives
  (dm-crypt) if the drives may leave your hands. We have not tested or measured rock-solid on dm-crypt yet.
- **The audit log is a record, not access control.** Each command that changes the control plane (`disk`,
  `pool`, `pg`, the node actions, `meta replace-voter`, `meta voter-addr` and `upgrade --finalize`) records
  its time, command, arguments and the operator's self-declared name in the control plane's audit log, in
  the commit that makes the change. The node actions and `upgrade --finalize` name the `kubectl` context's
  user, else the local user and host (`$USER@host`); `disk`, `pool`, `pg` and `meta` always name `$USER@host`.
  `volume create` writes to a metadata group, not the control plane, and records no entry.
- **The web UI's URL is its only key.** `rock-solid ui` binds `127.0.0.1` and answers only requests that
  carry the token in the URL it printed, which the page then keeps in a cookie its scripts cannot read, so
  other users of the machine and other pages in your browser get nothing. Browsers do not keep cookies
  apart by port, so another web service on the same host that your browser visits receives the cookie too. With `--listen` on another address, anyone who reaches it and holds the URL reads the cluster's
  state; `--actions` lets them run the node actions too, so give it only on a network as trusted as the
  admin ports.
- **The daemons run as root** in privileged pods with `hostNetwork`: a storage node opens raw drives, and a
  client mounts through `/dev/fuse`. The CSI mounter also shares the host's PID namespace (`hostPID`), so
  the daemon can read each caller's groups and capabilities, and which system call it waits in ([why](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/file-frontend-ops.md#kubernetes-integration-for-rwx)).
- **Support bundles are redacted:** names of hosts, volumes and pods are replaced by HMAC tokens under a
  key kept beside the bundle, never in it, so a bundle can go into a public issue.

## Why the platform encrypts and nothing authenticates yet

v1 keeps no authentication between daemons, as Longhorn does, and leaves encryption between hosts to the
platform's WireGuard; the design's
[authentication and encryption decision](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/operating.md#the-collector)
says why, and why not a service mesh or mutual TLS. Until daemons authenticate, the self-declared operator name is tracked as
[tech debt](https://github.com/nvcnvn/rock-solid/blob/main/docs/tech-debts.md#workaround-no-admin-authentication).
