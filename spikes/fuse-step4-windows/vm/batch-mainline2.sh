#!/bin/bash
# The second mainline batch: which change costs what (append load, mixed load), and how often each drops the cache.
cd ~/k
k=$(uname -r)
./bench/append.sh ~/k/libfuse/build 20 5 stock mainline-k185 mainline-w1 mainline-w2 mainline-all > results/$k-bench-append.txt 2>&1
./bench/bench.sh ~/k/libfuse/build 20 3 stock mainline-w1 mainline-w2 > results/$k-bench-mixed-w1w2.txt 2>&1
./bench/invals.sh ~/k/libfuse/build 10 stock mainline-k185 mainline-w1 mainline-w2 mainline-all > results/$k-bench-invals.txt 2>&1
cat results/$k-bench-append.txt results/$k-bench-mixed-w1w2.txt results/$k-bench-invals.txt
echo batch-done
