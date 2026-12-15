#!/bin/bash
# The mainline batch: reproducer per variant, fstests quick stock vs all, fio cost.
cd ~/k
./variants.sh 30 stock mainline-k185 mainline-w1 mainline-w2 mainline-all
./fstests.sh stock -g quick
./fstests.sh mainline-all -g quick
./bench/bench.sh ~/k/libfuse/build 20 5 stock mainline-k185 mainline-all > results/$(uname -r)-bench-mixed.txt 2>&1
./bench/append.sh ~/k/libfuse/build 20 5 stock mainline-k185 mainline-all > results/$(uname -r)-bench-append.txt 2>&1
cat results/$(uname -r)-bench-*.txt
echo batch-done
