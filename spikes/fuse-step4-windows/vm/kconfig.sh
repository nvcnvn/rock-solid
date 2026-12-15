#!/bin/bash
# usage: kconfig.sh <tree> <localversion>: the running Ubuntu config cut to the loaded modules, fuse as a module, no debug info.
set -e
cd ~/k/$1
cp /boot/config-$(uname -r) .config
yes '' | make localmodconfig >/dev/null 2>&1
scripts/config --disable DEBUG_INFO_DWARF5 --disable DEBUG_INFO_DWARF4 --disable DEBUG_INFO_DWARF_TOOLCHAIN_DEFAULT \
  --enable DEBUG_INFO_NONE --disable DEBUG_INFO_BTF --set-str SYSTEM_TRUSTED_KEYS "" --set-str SYSTEM_REVOCATION_KEYS "" \
  --module FUSE_FS --module CUSE --disable VIRTIO_FS --set-str LOCALVERSION "$2" --disable LOCALVERSION_AUTO
make olddefconfig >/dev/null
grep -E '^CONFIG_(FUSE_FS|DEBUG_INFO_NONE|LOCALVERSION)=' .config
grep -c '=m$' .config
