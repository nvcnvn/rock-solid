#!/bin/bash
# The third mainline batch: w2t (an append's range dropped only once the attributes expired), page-cache drop counts.
set -x
cd ~/k/mainline
git checkout -q HEAD~2 -- fs/fuse && ~/k/edits.py w2t . && make -j8 M=fs/fuse modules >/dev/null && mkdir -p ~/k/ko/mainline-w2t &&
	cp fs/fuse/fuse.ko ~/k/ko/mainline-w2t/
git checkout -q HEAD -- fs/fuse
set +x
cd ~/k
k=$(uname -r)
./variants.sh 30 mainline-w2t
./bench/invals.sh ~/k/libfuse/build 10 stock mainline-k185 mainline-w1 mainline-w2 mainline-w2t mainline-all > results/$k-bench-invals.txt 2>&1
./bench/append.sh ~/k/libfuse/build 20 5 stock mainline-w2 mainline-w2t > results/$k-bench-append-w2t.txt 2>&1
cat results/$k-bench-invals.txt results/$k-bench-append-w2t.txt
echo batch-done
