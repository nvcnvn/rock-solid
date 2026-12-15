#!/bin/bash
# Replaces the w2 commit by w2t (an append's range dropped only when the attributes had expired) in both trees,
# builds the series' fuse.ko as <tree>-final (and 612-w2t), and writes the series to ~/k/patches-<tree>.
set -ex
for t in mainline 612; do
	cd ~/k/$t
	git diff --quiet HEAD -- fs/fuse
	git checkout -q HEAD~1 -- fs/fuse/file.c
	~/k/edits.py w2t .
	git commit -q --amend -F /tmp/msgs/w2.txt -- fs/fuse/file.c
	make -j8 M=fs/fuse modules >/dev/null
	mkdir -p ~/k/ko/$t-final && cp fs/fuse/fuse.ko ~/k/ko/$t-final/
	rm -rf ~/k/patches-$t; git format-patch -q -3 -o ~/k/patches-$t
done
cd ~/k/612
git checkout -q HEAD~1 -- fs/fuse/inode.c && make -j8 M=fs/fuse modules >/dev/null
mkdir -p ~/k/ko/612-w2t && cp fs/fuse/fuse.ko ~/k/ko/612-w2t/
git checkout -q HEAD -- fs/fuse
set +x
cd ~/k
./variants.sh 30 mainline-final
./fstests.sh mainline-final -g quick
echo batch-done
