#!/bin/sh
# usage: ./build.sh <out dir>  (the source may be read-only, as in a Lima VM's view of the Mac)
# Fetches libfuse3-dev's headers without root (apt-get download, dpkg -x) and builds notifyfs, stress
# and nfs-stress into <out dir>; links the libfuse3 the system has (Ubuntu 26.04: fuse3 3.18.2).
set -e
src=$(cd "$(dirname "$0")" && pwd)
mkdir -p "$1" && cd "$1"
[ -d sysroot ] || { apt-get download libfuse3-dev && dpkg -x libfuse3-dev_*.deb sysroot; }
lib=$(ls -d sysroot/usr/lib/*-linux-gnu)
gcc -O2 -Wall -I sysroot/usr/include/fuse3 -o notifyfs "$src/notifyfs.c" -L "$lib" -lfuse3 -lpthread
gcc -O2 -Wall -o stress "$src/stress.c" -lpthread
gcc -O2 -Wall -o nfs-stress "$src/nfs-stress.c" -lpthread
