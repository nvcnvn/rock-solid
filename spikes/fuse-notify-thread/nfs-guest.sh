#!/bin/bash
# usage, as root on Ubuntu 24.04: ./nfs-guest.sh <work dir> '<command>'
# Runs a command in a QEMU guest, for a machine whose own kernel has no NFS client or nfsd. The guest runs Ubuntu's 7.0
# kernel (linux-image-virtual-hwe-24.04) with this directory at /spike and its programs built in /out. The first run
# builds the image in the work dir with debootstrap; needs qemu-system-x86, debootstrap and e2fsprogs. Without /dev/kvm the
# guest is emulated: erms and fsrm stay off there, as the emulator runs the kernel's `rep movsb` copy a byte at a time,
# and a read racing the copy sees 8-byte words half old and half new on any file system, ext4 too.
set -euo pipefail
src=$(cd "$(dirname "$0")" && pwd)
mkdir -p "$1/share/spike" && cd "$1"
mirror=http://archive.ubuntu.com/ubuntu
if [ ! -e image ]; then
	rm -rf root debs && mkdir debs
	debootstrap --variant=minbase --components=main,universe \
		--include=kmod,iproute2,procps,python3,fuse3,gcc,libc6-dev,libselinux1-dev,libfuse3-dev,nfs-kernel-server,nfs-common,e2fsprogs,dmsetup \
		noble root "$mirror"
	image=$(apt-cache depends linux-image-virtual-hwe-24.04 | awk '/Depends: linux-image-[0-9]/ { print $2 }')
	(cd debs && apt-get download "$image" "${image/image/modules}")
	for deb in debs/*.deb; do dpkg-deb --fsys-tarfile "$deb" | tar -x --keep-directory-symlink -C root; done
	chroot root depmod "${image#linux-image-}"
	cp root/boot/vmlinuz-* vmlinuz
	cat >root/spike-init <<'EOF'
#!/bin/bash
export PATH=/usr/sbin:/usr/bin HOME=/root
mount -t proc proc /proc && mount -t sysfs sys /sys && mount -t tmpfs tmp /run && mount -t tmpfs tmp /tmp
ip link set lo up && modprobe 9pnet_virtio && modprobe 9p && mkdir -p /share /out
mount -t 9p -o trans=virtio,version=9p2000.L share /share && ln -sfn /share/spike /spike
gcc -O2 -I /usr/include/fuse3 -o /out/notifyfs /spike/notifyfs.c -lfuse3 -lpthread
gcc -O2 -o /out/stress /spike/stress.c -lpthread && gcc -O2 -o /out/nfs-stress /spike/nfs-stress.c -lpthread
bash /share/command >/share/output 2>&1
echo $? >/share/status
sync && echo o >/proc/sysrq-trigger && sleep 60
EOF
	chmod +x root/spike-init
	truncate -s 6G image.new && mkfs.ext4 -q -F -d root image.new && mv image.new image
fi
cp "$src"/*.{c,py} share/spike/
rm -f share/{output,status}
echo "$2" >share/command
accel=(-accel tcg,thread=multi -cpu max,erms=off,fsrm=off)
[ ! -e /dev/kvm ] || accel=(-accel kvm -cpu host)
qemu-system-x86_64 -machine q35 "${accel[@]}" -smp 4 -m 5G -nographic -no-reboot -nic none \
	-kernel vmlinuz -append "root=/dev/vda rw console=ttyS0 init=/spike-init" \
	-drive file=image,if=virtio,format=raw,snapshot=on \
	-virtfs local,path=share,mount_tag=share,security_model=none >console.log 2>&1
cat share/output
exit "$(cat share/status)"
