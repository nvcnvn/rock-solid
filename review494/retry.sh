cd /root/h; exec 2>&1
./pg.sh stop immediate; echo "data_sync_retry=on" >>w/mnt/pg/postgresql.conf; ./pg.sh start
./pg.sh sql "drop table if exists small,s2; create table small(id int, v text) with (fillfactor=50); insert into small select g,'old' from generate_series(1,20000) g; create index on small(id); create table s2(i int)"; ./pg.sh sql "checkpoint"
python3 -c 'import sys; sys.path.insert(0,"/root/h"); from matrix import warm; warm()'
I=/tmp/pg/r.$$; mkfifo $I; chmod 666 $I; rm -f /tmp/pg/rout; (cd /tmp/pg; psql -h /tmp/pg -p 5433 -U postgres -At <$I >/tmp/pg/rout 2>&1 &); exec 7>$I
echo "select count(*) from small where v='new'; update small set v='new' where id between 1 and 400; select pg_prewarm('filler') from generate_series(1,6); select 'done';" >&7; for i in $(seq 60); do grep -q done /tmp/pg/rout && break; sleep .2; done
N=$(wc -l </tmp/pg/log); ./cluster.sh crash; cat /tmp/pg/rout; echo "select count(*) from small where v='new';" >&7
for i in $(seq 65); do sleep 1; tail -n +$((N+1)) /tmp/pg/log | grep -q "checkpoint complete" && break; done
tail -n +$((N+1)) /tmp/pg/log | cut -c1-140; echo "rows with the committed value, of 400: $(./pg.sh sql "set enable_indexscan=off; select count(*) from small where v='new'")"; echo "all rows of 20000: $(./pg.sh sql "select count(*) from small")"
sed -i '/data_sync_retry/d' w/mnt/pg/postgresql.conf
