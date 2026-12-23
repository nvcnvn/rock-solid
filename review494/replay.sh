cd /root/h; exec 2>&1
./pg.sh stop immediate >/dev/null; ./pg.sh start; ./pg.sh sql checkpoint; ./pg.sh sql "update big2 set v='rp' where id between 1 and 12000"
python3 -c 'import sys; sys.path.insert(0,"/root/h"); from matrix import warm; warm()'
./pg.sh stop immediate >/dev/null; N=$(wc -l </tmp/pg/log); (./pg.sh start &) ; for i in $(seq 400); do tail -n +$((N+1)) /tmp/pg/log | grep -q "redo starts" && break; sleep .05; done; sleep .6; ./cluster.sh crash; echo crashed; sleep 4; tail -n +$((N+1)) /tmp/pg/log | cut -c1-150; echo "-- next start"; N=$(wc -l </tmp/pg/log); ./pg.sh start;  tail -n +$((N+1)) /tmp/pg/log | grep 'fsync\|FATAL\|ready' | cut -c1-150; ./pg.sh sql "select count(*) from big2 where v='rp'"
