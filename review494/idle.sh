cd /root/h; exec >/tmp/idle.out 2>&1
./pg.sh sql "create table hb as select g id, repeat('h',1000) v from generate_series(1,16000) g"; ./pg.sh sql "checkpoint"; ./pg.sh sql "checkpoint"
python3 -c 'import sys; sys.path.insert(0,"/root/h"); from matrix import warm; warm()'
I=/tmp/pg/idle.$$; mkfifo $I; chmod 666 $I; rm -f /tmp/pg/iout; (cd /tmp/pg; psql -h /tmp/pg -p 5433 -U postgres -At <$I >/tmp/pg/iout 2>&1 &); exec 7>$I
echo "select count(*) from hb; select pg_prewarm('filler'); select 'done';" >&7; for i in $(seq 60); do grep -q done /tmp/pg/iout && break; sleep .2; done
N=$(wc -l </tmp/pg/log); ./cluster.sh crash; echo "crash $(date -u +%T)"; echo "select count(*) from hb;" >&7; sleep 1; cat /tmp/pg/iout; for k in 1 2 3 4; do sleep 30; echo "$(date -u +%T) $(tail -n +$N /tmp/pg/log | grep -c 'checkpoint starting') checkpoints; $(./pg.sh sql 'select count(*) from hb')"; done
tail -n +$N /tmp/pg/log | cut -c1-150
