#!/bin/bash
# pg.sh init | sql "..." | start | stop MODE ; data on the mount
B=/usr/lib/postgresql/16/bin; D=/root/h/w/mnt/pg; L=/tmp/pg/log
as(){ setpriv --reuid=postgres --regid=postgres --init-groups "$@"; }
case $1 in
init) mkdir -p /tmp/pg; chown postgres /tmp/pg; cd /tmp/pg; mkdir -p $D; chown postgres $D; as $B/initdb -D $D -A trust --no-sync >/tmp/pg/initdb.log || exit 1
 cat >>$D/postgresql.conf <<C
port=5433
unix_socket_directories='/tmp/pg'
listen_addresses=''
shared_buffers=8MB
wal_level=minimal
max_wal_senders=0
checkpoint_timeout=30s
max_wal_size=2GB
autovacuum=off
log_checkpoints=on
log_line_prefix='%m %b[%p] '
C
 /root/h/pg.sh start;;
start) cd /tmp/pg; as $B/pg_ctl -D $D -l $L -w -t 60 start >/dev/null; echo start=$?;;
stop) cd /tmp/pg; as $B/pg_ctl -D $D -w -t 60 -m $2 stop; echo stop=$?;;
sql) cd /tmp/pg; psql -h /tmp/pg -p 5433 -U postgres -Atc "$2" 2>&1;;
esac
