#!/bin/bash
# cmp.sh SECS ROUNDS SHAPES BUILD...: the same loads on each build in turn, a fresh cluster each time; SHAPES separated by /
exec 9>/oldread/lock; flock 9; while pgrep -f "/oldread/rs-.* ctl " >/dev/null; do sleep 2; done; cd /oldread; S=$1 R=$2 IFS=/; shapes=($3); unset IFS; shift 3
for r in $(seq $R); do for b; do
 if ! DISK=2G ./up.sh /dev/shm/c1 23000 /oldread/rs-$b >/dev/shm/up.log 2>&1 9>&-; then echo "$b: no cluster"; tail -5 /dev/shm/up.log; tail -n 3 /dev/shm/c1/*.log; ./down.sh /dev/shm/c1; sleep 5; continue; fi
 c=$(tail -1 /dev/shm/c1/pids)
 for shape in "${shapes[@]}"; do t0=$(awk '{print $14+$15}' /proc/$c/stat); echo "$b [$shape] $(LINES_MAX=0 ./many.sh /dev/shm/c1/mnt ${shape%% *} -c -t $S ${shape#* } | tail -2 | tr -d '\n') cpu $(( $(awk '{print $14+$15}' /proc/$c/stat) - t0 ))"; done
 ./down.sh /dev/shm/c1 >/dev/null 2>&1; sleep 3; done; done
