#!/bin/bash
cd /root/h; I=/tmp/pg/in.$$; X=${1:-seg0}
./pg.sh sql "checkpoint" >/dev/null; mkfifo $I 2>/dev/null; chmod 666 $I
rm -f /tmp/pg/out; (cd /tmp/pg; psql -h /tmp/pg -p 5433 -U postgres -At <$I >/tmp/pg/out 2>&1 &) ; exec 7>$I
echo "select count(*) from big2 where id=559000; select pg_prewarm('filler'); update big2 set v='$X' where id between 1000 and 1200; select pg_prewarm('filler'); update big2 set v='seg1' where id=559000; select 'done';" >&7
echo; for i in $(seq 100); do grep -q done /tmp/pg/out && break; sleep .2; done
S=$(date -u +%T); ./cluster.sh crash; echo "crash at $S"; N=$(wc -l </tmp/pg/log)
echo "select 'q', count(*) from big2 where id between 1000 and 1100;" >&7
for i in $(seq ${2:-75}); do sleep 1; tail -n +$N /tmp/pg/log | grep -q "ready to accept" && break; done
cat /tmp/pg/out; tail -n +$N /tmp/pg/log | cut -c1-230 | head -40; echo "now $(date -u +%T)"
