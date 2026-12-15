#!/bin/bash
# 6.12: the control and W1/W3 cases with the other client pausing 2 ms after each write (a tick is 1 ms at HZ=1000).
cd ~/k
for v in stock 612-final2; do
	out=results/$(uname -r)-$v-pause2ms-30s.txt
	{ ./swapfuse.sh $( [ $v = stock ] && echo stock || echo ~/k/ko/$v/fuse.ko ) && WS4_ARGS="-s 2000" ./repro/run.sh ~/k/libfuse/build 30 none readers write extend dwrite dread; } > $out 2>&1
	echo "$v: $(grep -E '^(==|other)' $out | tr '\n' ' ')"
done
echo batch-done
