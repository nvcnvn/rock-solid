#!/bin/bash
# up.sh: one voter, one storage node, clients node 3 (O: before), 4 (A), 5 (B) each mounting volume 1 at /home/user/lab/{O,A,B}
L=/home/user/lab; cd $L; P=31000; B=$L/bin/rsB
rm -rf run; mkdir -p run O A B; fallocate -l 20G run/dev
$B ctl -node 1 -admin 127.0.0.1:$((P+21)) -voters 1=127.0.0.1:$P -disk run/ctl -format -disk-bytes $((512<<20)) -max-replay-bytes $((64<<20)) >run/ctl.log 2>&1 & echo $! >run/ctl.pid
$B node -node 2 -admin 127.0.0.1:$((P+22)) -ctl 1=127.0.0.1:$P -listen 127.0.0.1:$((P+1)) -device run/dev >run/n2.log 2>&1 & echo $! >run/n2.pid
until $B pool 1 -ctl 1=127.0.0.1:$P -replicas 1 -min-live 1 -failure-domain disk -pg-count 8 -timeout 5s; do sleep 1; done
$B volume create -pool 1 -size $((14<<30)) -ctl 1=127.0.0.1:$P -peers 2=127.0.0.1:$((P+1)) -timeout 60s
for v in O A B; do ./bin/rs$v holder -socket run/h$v.sock >run/h$v.log 2>&1 & echo $! >run/h$v.pid; done
for v in O A B; do ./start.sh $v; done
