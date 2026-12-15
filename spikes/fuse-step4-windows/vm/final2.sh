#!/bin/bash
# Replaces w1 by w1t (a discarded reply drops the cache only when it carries no attribute timeout) in both trees,
# builds <tree>-w1t and the series as <tree>-final2, writes the series, then runs the reproducer, fstests and fio.
set -ex
for t in mainline 612; do
	cd ~/k/$t
	git diff --quiet HEAD -- fs/fuse
	git reset -q --soft HEAD~2
	git checkout -q HEAD -- fs/fuse/inode.c
	~/k/edits.py w1t .
	git commit -q -F /tmp/msgs/w1.txt -- fs/fuse/inode.c
	git commit -q -F /tmp/msgs/w2.txt -- fs/fuse/file.c
	git diff --quiet HEAD -- fs/fuse
	make -j8 M=fs/fuse modules >/dev/null
	mkdir -p ~/k/ko/$t-final2 && cp fs/fuse/fuse.ko ~/k/ko/$t-final2/
	git checkout -q HEAD~1 -- fs/fuse/file.c && make -j8 M=fs/fuse modules >/dev/null
	mkdir -p ~/k/ko/$t-w1t && cp fs/fuse/fuse.ko ~/k/ko/$t-w1t/
	git checkout -q HEAD -- fs/fuse
	rm -rf ~/k/patches-$t; git format-patch -q -3 -o ~/k/patches-$t
done
set +x
cd ~/k
k=$(uname -r)
./variants.sh 30 mainline-w1t mainline-final2
./fstests.sh mainline-final2 -g quick
./bench/bench.sh ~/k/libfuse/build 20 3 stock mainline-w1 mainline-w1t > results/$k-bench-mixed-timeout1.txt 2>&1
PLL_OPTS=timeout=0 ./bench/bench.sh ~/k/libfuse/build 20 3 stock mainline-w1 mainline-w1t > results/$k-bench-mixed-timeout0.txt 2>&1
cat results/$k-bench-mixed-timeout*.txt
echo batch-done
