#!/bin/bash
# cluster.sh up|crash|down  : ctl 1, storage node 2, client node 3 (holder) mounted at $W/mnt; BIN overrides the client daemon
W=${W:-/root/h/w}; RS=${RS:-/tmp/rs}; P=${P:-24100}; CTL="1=127.0.0.1:$P"; DEV=${DEV:-6G}; VOL=${VOL:-4}
client(){ n=$(ls $W/n3-*.log 2>/dev/null | wc -l); setsid $RS node -node 3 -admin 127.0.0.1:$((P+23)) -ctl $CTL -listen 127.0.0.1:$((P+10)) -peers 2=127.0.0.1:$((P+1)) -role client -mount 1:$W/mnt -holder $W/holder.sock -recorder "" >$W/n3-$n.log 2>&1 </dev/null & echo $! >$W/n3.pid; L=$W/n3-$n.log; }
case $1 in
up) mkdir -p $W/mnt; fallocate -l $DEV $W/dev
 setsid $RS ctl -node 1 -admin 127.0.0.1:$((P+21)) -voters $CTL -disk $W/ctl-disk -format -disk-bytes $((512<<20)) -max-replay-bytes $((64<<20)) -recorder "" >$W/ctl.log 2>&1 </dev/null & echo $! >$W/ctl.pid
 setsid $RS node -node 2 -admin 127.0.0.1:$((P+22)) -ctl $CTL -listen 127.0.0.1:$((P+1)) -device $W/dev -recorder "" >$W/n2.log 2>&1 </dev/null & echo $! >$W/n2.pid
 setsid $RS holder -socket $W/holder.sock >$W/holder.log 2>&1 </dev/null & echo $! >$W/holder.pid
 for i in $(seq 30); do $RS pool 1 -ctl $CTL -replicas 1 -min-live 1 -failure-domain disk -pg-count 8 -timeout 5s && break; sleep 1; done
 $RS volume create -pool 1 -size $((VOL<<30)) -ctl $CTL -peers 2=127.0.0.1:$((P+1)) -timeout 60s || exit 1
 client; for i in $(seq 120); do mountpoint -q $W/mnt && break; sleep .5; done; mountpoint $W/mnt
 for i in $(seq 60); do grep -q "held by" $W/n3-*.log && break; sleep .5; done; chmod 755 /root /root/h $W;  chmod 777 $W/mnt;;
crash) kill -9 $(cat $W/n3.pid); client; for i in $(seq 200); do grep -q "adopted at" $L && exit 0; sleep .1; done; tail $L; exit 1;;
down) umount -l $W/mnt; for p in n3 n2 ctl holder; do kill -9 $(cat $W/$p.pid); done; sleep 1; rm -rf $W;;
esac
