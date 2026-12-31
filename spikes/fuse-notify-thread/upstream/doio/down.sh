#!/bin/bash
# down.sh DIR: ends the cluster up.sh made there; never touches the mount itself, which may hang
dev=$(awk -v m=$1/mnt '$5==m{split($3,a,":");print a[2]}' /proc/self/mountinfo)
[ -z "$dev" ] || echo 1 >/sys/fs/fuse/connections/$dev/abort; sleep 1
umount -l $1/mnt; kill $(cat $1/pids); sleep 2; rm -rf --one-file-system $1
