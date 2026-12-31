#!/bin/bash
# many.sh DIR COPIES ARGS...: COPIES iogenlike at once, each on two files of its own; prints the hits and the totals
D=$1 n=$2; shift 2; o=$(mktemp -d)
for i in $(seq $n); do $(dirname "$0")/iogenlike "$@" $D/a$i $D/b$i >$o/$i 2>&1 & done; wait
grep -hE -A6 'HIT' $o/* | head -${LINES_MAX:-21}
grep -h 'writes read back\|errno\|: ' $o/* | grep -v '^  ' | awk '/read back,/{w+=$2;r+=$6;h+=$8;if(/FAILED/)f++;next} !/^HIT/{print} END{printf "TOTAL writes %d reads %d hits %d failed %d\n",w,r,h,f}'; echo " hits whose stored bytes were old too: $(cat $o/* | grep O_DIRECT | grep -vc 'bad=0$'); still old after 0.1 s: $(cat $o/* | grep 'after 0.1' | grep -vc 'bad=0$')"; rm -r $o
