#!/bin/bash
# In the VM after setup.sh: fstests' FSTYP=fuse setup for libfuse's passthrough_ll (default options, so its attribute
# timeout is 1 s), as the fstests runs in results/ used. Recovered from the study's session log; the VM is gone.
set -e
cat << EOF | sudo tee /sbin/mount.fuse.passthrough_ll >/dev/null
#!/bin/bash
ulimit -n 1048576
exec $HOME/k/libfuse/build/example/passthrough_ll -ofsname="\$@"
EOF
sudo chmod +x /sbin/mount.fuse.passthrough_ll
sudo mkdir -p /mnt/test /mnt/scratch /home/test/test /home/test/scratch
cat > ~/k/fstests/local.config <<EOF
export TEST_DEV=non1
export TEST_DIR=/mnt/test
export SCRATCH_DEV=non2
export SCRATCH_MNT=/mnt/scratch
export FSTYP=fuse
export FUSE_SUBTYP=.passthrough_ll
export MOUNT_OPTIONS="-osource=/home/test/scratch,allow_other,default_permissions"
export TEST_FS_MOUNT_OPTS="-osource=/home/test/test,allow_other,default_permissions"
EOF
grep -q user_allow_other /etc/fuse.conf || echo user_allow_other | sudo tee -a /etc/fuse.conf
id fsgqa 2>/dev/null || sudo useradd -m fsgqa
id 123456-fsgqa 2>/dev/null || sudo useradd 123456-fsgqa
id fsgqa2 2>/dev/null || sudo useradd fsgqa2
