#!/bin/bash
# pg.sh V: two PostgreSQL clusters (recovery_init_sync_method fsync and syncfs) and the daemon die together during writes; both start again
V=$1; L=/home/user/lab; D=$L/$V/pg$$; B=/usr/lib/postgresql/16/bin; mkdir $D; chown postgres $D; chmod 755 /home/user 2>/dev/null
R=/tmp/rspg$$; mkdir $R; chown postgres $R
pg() { setpriv --reuid=postgres --regid=postgres --init-groups env HOME=$R "$@"; }
n=0; [ $V = B ] && n=10
for m in fsync syncfs; do n=$((n+1)); ( pg $B/initdb -N -D $D/$m -A trust >$R/init.$m 2>&1 || { tail -3 $R/init.$m; exit 1; }
printf "port=$((7000+n))\nlisten_addresses=''\nunix_socket_directories='$R'\nshared_buffers=16MB\ncheckpoint_timeout=30s\nmax_wal_size=64MB\nrecovery_init_sync_method=$m\nbgwriter_delay=10ms\nbgwriter_lru_maxpages=1000\n" >>$D/$m/postgresql.conf
pg $B/pg_ctl -D $D/$m -l $R/$m.log -w start >/dev/null && pg $B/pgbench -h $R -p $((7000+n)) -i -s 3 -q postgres >/dev/null 2>&1; pg $B/psql -qh $R -p $((7000+n)) postgres -c 'create table acked(i int)' ) & done; wait
n=0; [ $V = B ] && n=10
for m in fsync syncfs; do n=$((n+1)); setsid setpriv --reuid=postgres --regid=postgres --init-groups $B/pgbench -h $R -p $((7000+n)) -n -c 4 -T 60 postgres >$R/bench.$m 2>&1 & done
sleep 10
K=; for m in fsync syncfs; do q=$(head -1 $D/$m/postmaster.pid); K="$K $q $(pgrep -P $q)"; done; K="$K $(pgrep -f "pgbench -h $R")"
kill -9 $(cat $L/run/$V.pid); kill -9 $K; sleep .3; $L/start.sh $V
for i in $(seq 100); do kill -0 $K 2>/dev/null || break; sleep .1; done; rm -f $R/.s.*
n=0; [ $V = B ] && n=10
for m in fsync syncfs; do n=$((n+1)); for try in 1 2 3 4; do pg $B/pg_ctl -D $D/$m -l $R/$m.log -w -t 20 start >/dev/null 2>&1; r=$?; [ $r = 0 ] && break; done
echo "$V $m: start try $try exit=$r; checkpoint: $(pg $B/psql -Ath $R -p $((7000+n)) postgres -c checkpoint -c 'select sum(abalance)=(select sum(delta) from pgbench_history) from pgbench_accounts' 2>&1 | tr '\n' ' ')"
grep -E "PANIC|FATAL|ERROR|could not" $R/$m.log | sed "s/^.*\] /  $V $m log: /" | cut -c1-190 | sort | uniq -c | sort -rn | head -7; pg $B/pg_ctl -D $D/$m -m immediate stop >/dev/null 2>&1; done
