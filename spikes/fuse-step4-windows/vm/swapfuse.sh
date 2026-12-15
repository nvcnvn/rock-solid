#!/bin/bash
# usage: swapfuse.sh <fuse.ko | stock>: unmount every fuse and fusectl mount, then load the given fuse module
# (stock: the installed one).
set -e
awk '$3 ~ /^fuse/ {print $2}' /proc/mounts | sort -r | while read -r m; do sudo umount "$m"; done
if lsmod | grep -q '^fuse '; then sudo rmmod fuse; fi
if [ "$1" = stock ]; then sudo modprobe fuse; else sudo insmod "$1"; fi
sudo chmod 0666 /dev/fuse
echo "$(uname -r) fuse from $1: srcversion $(cat /sys/module/fuse/srcversion)"
