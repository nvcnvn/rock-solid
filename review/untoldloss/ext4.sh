#!/bin/bash
# ext4.sh: scen.py on ext4 over a loop device whose backing tmpfs is full: every block not yet written fails its write
L=/home/user/lab; T=$L/tm; B=$T/img
umount $L/e4 2>/dev/null; umount $T 2>/dev/null; mkdir -p $T $L/e4; mount -t tmpfs -o size=130m tmpfs $T
dd if=/dev/zero of=$B bs=1M count=96 status=none
mkfs.ext4 -q -b 4096 -E lazy_itable_init=0,lazy_journal_init=0,nodiscard $B
fallocate -l 96M $B; dev=$(losetup -f --show $B); mount -o nodiscard,errors=continue $dev $L/e4
cat >$L/break.sh <<X
#!/bin/bash
sync -f $L/e4/nothing 2>/dev/null
dumpe2fs $dev 2>/dev/null | sed -n 's/^  Free blocks: //p' | tr ',' '\n' | tr -d ' ' | while IFS=- read a b; do [ -n "\$a" ] && fallocate -p -o \$((a*4096)) -l \$(((\${b:-\$a}-a+1)*4096)) $B; done
dd if=/dev/zero of=$T/fill bs=4k status=none 2>/dev/null
$L/wbkick $L/e4
rm $T/fill
X
chmod +x $L/break.sh
python3 $L/scen.py $L/e4 $L/break.sh
dmesg | tail -4; umount $L/e4; losetup -d $dev; umount $T
