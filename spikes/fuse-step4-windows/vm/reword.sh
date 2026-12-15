#!/bin/bash
# Gives the w1 and w2 commits their changelogs and writes the series to ~/k/patches-<tree>.
set -e
for t in mainline 612; do
	cd ~/k/$t
	git diff --quiet HEAD -- fs/fuse
	git reset -q --soft HEAD~2
	git commit -q -F /tmp/msgs/w1.txt -- fs/fuse/inode.c
	git commit -q -F /tmp/msgs/w2.txt -- fs/fuse/file.c
	git diff --quiet HEAD -- fs/fuse
	rm -rf ~/k/patches-$t; git format-patch -q -3 -o ~/k/patches-$t
	git log --oneline -4
done
