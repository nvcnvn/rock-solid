#!/bin/bash
# usage: build.sh <tree> <localversion> <k185 patch>: builds and installs the kernel (fuse as a module), then commits
# #185's patch, w1 and w2 on branch ws4 and builds fuse.ko for each variant into ~/k/ko/<tree>-<variant>/.
set -ex
cd ~/k/$1
git config user.email ws4@example.org; git config user.name ws4
~/k/kconfig.sh $1 $2
time make -j8 bindeb-pkg >../build-$1.log 2>&1 || make -j8 bindeb-pkg >>../build-$1.log 2>&1
sudo dpkg -i ../linux-image-*$2_*.deb >/dev/null
git checkout -q -B ws4
git am -q ~/k/$3
~/k/edits.py w1 . && git commit -qam "fuse: w1"
~/k/edits.py w2 . && git commit -qam "fuse: w2"
for v in k185:HEAD~2 w1:HEAD~1 all:HEAD; do
	git checkout -q ${v#*:} -- fs/fuse
	make -j8 M=fs/fuse modules >/dev/null
	mkdir -p ~/k/ko/$1-${v%%:*} && cp fs/fuse/fuse.ko ~/k/ko/$1-${v%%:*}/
done
git checkout -q HEAD~2 -- fs/fuse && ~/k/edits.py w2 . && make -j8 M=fs/fuse modules >/dev/null
mkdir -p ~/k/ko/$1-w2 && cp fs/fuse/fuse.ko ~/k/ko/$1-w2/
git checkout -q HEAD -- fs/fuse
git format-patch -q -3 -o ~/k/patches-$1
echo build-ok $1
