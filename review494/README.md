# Repros of the second review of issue #494's fix

Run as root on Linux with PostgreSQL 16 (Ubuntu's packages, contrib included), from a copy of this directory at `/root/h`, with `rock-solid` built at `/tmp/rs`.
`cluster.sh up` starts a control plane, a storage node and a client node with a holder, all on loopback, and mounts volume 1 at `/root/h/w/mnt`;
`cluster.sh crash` kills the client daemon with SIGKILL and starts its successor (`RS=` another build). Start `crashd.sh` and `bg.py` in the
background first: the scripts ask the first for a crash, as a fork of their own would flush the file, and the second keeps a space grant, without which
nothing is buffered and nothing is lost.

- `pg1g.sh`: a table over 1 GB (`big2`, 560,000 rows of `char(1900)` with plain storage) whose first segment lost writes; needs `pg.sh init` and `filler`.
- `idle.sh`: a table that lost hint bits alone on an idle server. `retry.sh`: `data_sync_retry=on`. `pgsync.sh`: `recovery_init_sync_method=syncfs`. `replay.sh`: a crash during recovery.
- `shm.py`, `sq.py`: SQLite in WAL mode. `matrix.py`, `m2.py`, `q4.py`, `q4b.py`: system calls against a loss. `guide.py`: the guide's command.
- `lossbench_test.go.txt`: the cost of the losses kept, to copy into `internal/fsclient`.
