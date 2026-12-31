#!/bin/bash
# up.sh DIR PORTBASE BIN: a three-node cluster and a mount at DIR/mnt, as scripts/suites/ltp.sh makes it; stop with down.sh DIR
set -eu; D=$1 b=$2 R=$3; mkdir -p $D/mnt; cd $D; truncate -s ${DISK:-8G} disk1 disk2 disk3; : >pids
ctl=1=127.0.0.1:$((b)); peers=11=127.0.0.1:$((b+110)),12=127.0.0.1:$((b+120)),13=127.0.0.1:$((b+130))
run(){ n=$1; shift; setsid $R "$@" >$n.log 2>&1 </dev/null & echo $! >>pids; }
run ctl ctl -node 1 -voters $ctl -disk ctl.disk -format -admin 127.0.0.1:$((b+401))
for i in 1 2 3; do run node1$i node -node 1$i -ctl $ctl -peers $peers -listen 127.0.0.1:$((b+100+10*i)) -device disk$i -admin 127.0.0.1:$((b+410+i)); done
timeout 40 bash -c "until $R pool 1 -ctl $ctl -preset rep3 2>>pool.log; do sleep 1; done"
$R volume create -pool 1 -size 1099511627776 -ctl $ctl -peers $peers -timeout 60s
run client node -role client -node 21 -ctl $ctl -peers $peers -listen 127.0.0.1:$((b+210)) -admin 127.0.0.1:$((b+421)) -mount 1:$D/mnt
timeout 40 bash -c "until mountpoint -q $D/mnt; do sleep 1; done"; chmod 777 $D/mnt; df -hT $D/mnt
