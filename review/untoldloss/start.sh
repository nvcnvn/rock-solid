#!/bin/bash
# start.sh V [binary]: starts client daemon V and waits until its mount answers
L=/home/user/lab; cd $L; P=31000; v=$1; b=${2:-$v}
case $v in O) n=3;; A) n=4;; B) n=5;; esac
i=$(ls run/$v.*.log 2>/dev/null | wc -l); log=run/$v.$i.log
setsid ./bin/rs$b node -node $n -admin 127.0.0.1:$((P+20+n)) -ctl 1=127.0.0.1:$P -listen 127.0.0.1:$((P+10*n)) -peers 2=127.0.0.1:$((P+1)) -role client -mount 1:$L/$v -holder run/h$v.sock >$log 2>&1 </dev/null & echo $! >run/$v.pid
for _ in $(seq 600); do if [ $i = 0 ]; then mountpoint -q $v && grep -q 'held by' $log && exit 0; else grep -q 'adopted at' $log && exit 0; fi; sleep .1; done
echo "start $v failed" >&2; tail -20 $log; exit 1
