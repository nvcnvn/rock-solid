#!/bin/bash
# after a loss in big2's segment 0: kill PostgreSQL, start it with recovery_init_sync_method=syncfs
cd /root/h; ./pg.sh stop immediate; ./pg.sh start
sed -i '/recovery_init/d' w/mnt/pg/postgresql.conf; echo "recovery_init_sync_method=syncfs" >>w/mnt/pg/postgresql.conf
python3 -c 'import sys; sys.path.insert(0,"/root/h"); from matrix import warm; warm()'
./pg1g.sh y1 1 | grep -v checkpoint
N=$(wc -l </tmp/pg/log)
for k in 1 2; do ./pg.sh stop immediate; ./pg.sh start; done; tail -n +$N /tmp/pg/log | cut -c1-170 | grep -v 'listening\|starting Post' | head -40
echo "== back to fsync"; N=$(wc -l </tmp/pg/log); sed -i '/recovery_init/d' w/mnt/pg/postgresql.conf; ./pg.sh stop immediate; ./pg.sh start; tail -n +$N /tmp/pg/log | cut -c1-170| grep 'fsync\|ready\|FATAL'; ./pg.sh sql "select count(*) from big2 where v='y1'"
