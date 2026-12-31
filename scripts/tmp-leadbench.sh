#!/bin/bash
# Throwaway: reads per disk of three storage nodes on one machine, before and after leads are spread.
set -uo pipefail
cd "$(dirname "$0")/.."
sudo apt-get install -y fio jq >/dev/null 2>&1
W=$(mktemp -d); base=${BASE:-28e42c6c8}
git cat-file -e $base 2>/dev/null || git fetch -q --depth=1 origin $(git ls-remote origin main | cut -f1) 
git cat-file -e $base 2>/dev/null || git fetch -q --unshallow origin
git worktree add -f "$W/src" $base >/dev/null 2>&1 || { echo no base; exit 1; }
(cd "$W/src" && go build -o "$W/old" ./cmd/rock-solid) & go build -o "$W/new" ./cmd/rock-solid; wait
ls -l "$W/old" "$W/new"; nproc; free -g | head -2; df -h "$W" | tail -1
ctl=1=127.0.0.1:7000 peers=11=127.0.0.1:7110,12=127.0.0.1:7120,13=127.0.0.1:7130
L=(); D=$W/d; mkdir "$D" "$W/m"
nodes=127.0.0.1:9401,127.0.0.1:9411,127.0.0.1:9412,127.0.0.1:9413
up() { # binary, then -format
  sudo systemd-run -q --unit=rs-ctl --collect "$1" ctl -node 1 -voters $ctl -disk "$D/ctl.disk" ${2:-} -admin 127.0.0.1:9401
  for i in 1 2 3; do sudo systemd-run -q --unit=rs-n$i --collect "$1" node -node 1$i -ctl $ctl -peers $peers -listen 127.0.0.1:71${i}0 -device "${L[i-1]}" -admin 127.0.0.1:941$i; done
  sudo systemd-run -q --unit=rs-cl --collect "$1" node -role client -node 21 -ctl $ctl -peers $peers -listen 127.0.0.1:7210 -admin 127.0.0.1:9421 -mount "1:$W/m"
}
down() { sudo umount -l "$W/m"; sudo systemctl stop rs-cl rs-n1 rs-n2 rs-n3 rs-ctl; sleep 1; }
disks() { L=(); for i in 1 2 3; do rm -f "$D/disk$i"; fallocate -l 10G "$D/disk$i"; L+=("$(sudo losetup -f --show --direct-io=on "$D/disk$i")"); done; echo "loops ${L[*]}"; }
undisk() { for l in "${L[@]}"; do sudo losetup -d $l; done; rm -f "$D"/disk? "$D/ctl.disk"; }
rd() { for l in "${L[@]}"; do awk '{printf "%s ", $1}' /sys/block/$(basename $l)/stat; done; }
leads() { "$1" explain pool 1 --nodes $nodes --kubectl none 2>&1 | grep '^disk'; }
# without the view: from the status JSON's PGs
ledjson() { "$W/new" status -o json --nodes $nodes --kubectl none 2>/dev/null | jq -c '[(.pgs // [])[] | [.members[] | select(.mark=="up")][0].disk] | group_by(.) | map({(.[0]|tostring): length}) | add'; }
fresh() { up "$1" -format
  until timeout 20 "$1" pool 1 -ctl $ctl -preset rep3 >/dev/null 2>&1; do sleep 1; done
  "$1" volume create -pool 1 -size 1099511627776 -ctl $ctl -peers $peers -timeout 60s
  timeout 60 bash -c "until mountpoint -q $W/m; do sleep 1; done" || { echo no mount; sudo journalctl -u rs-cl | tail; exit 1; }; sleep 5; }
bench() { # label secs
  local a=($(rd)); local j
  j=$(sudo fio --name=r --filename="$W/m/f" --size=2g --rw=randread --bs=4k --direct=1 --ioengine=io_uring --iodepth=16 --numjobs=2 --group_reporting --time_based --runtime=$2 --output-format=json | sed -n '/^{/,$p')
  local b=($(rd))
  echo "$1: $(jq -r '.jobs[0].read|"\(.iops|floor) IOPS, mean \(.clat_ns.mean/1000|floor) us, p99 \(.clat_ns.percentile["99.000000"]/1000|floor) us"' <<<"$j"); reads by disk $((b[0]-a[0])) $((b[1]-a[1])) $((b[2]-a[2]))"; }
cap() { for i in 1 2 3; do sudo systemctl set-property --runtime rs-n$i "IOReadIOPSMax=${L[i-1]} $1"; done; }
echo "== old release, new cluster"; disks; fresh "$W/old"
sudo fio --name=w --filename="$W/m/f" --size=2g --rw=write --bs=1m --direct=1 --ioengine=io_uring --iodepth=8 >/dev/null; sleep 10
echo "leads $(ledjson)"
bench "old run 1" 60; bench "old run 2" 60
cap 3000; bench "old, disks capped at 3000 reads/s, run 1" 20; bench "old, capped, run 2" 20
down
echo "== restarted on the new build"
up "$W/new"; timeout 60 bash -c "until mountpoint -q $W/m; do sleep 1; done"; t0=$SECONDS
sudo fio --name=lat --filename="$W/m/f" --size=2g --rw=randrw --bs=4k --direct=1 --ioengine=io_uring --iodepth=4 --time_based --runtime=90 --output-format=json >"$W/lat.json" 2>&1 &
last=
while (( SECONDS - t0 < 95 )); do
  s="$(ledjson) $("$W/new" status --nodes $nodes --kubectl none 2>/dev/null | grep -E '^(HEALTHY|DEGRADED|AT RISK|UNAVAILABLE)' )"
  [[ $s == "$last" ]] || echo "$((SECONDS-t0)) s: $s"; last=$s; sleep 1
done
wait %1 2>/dev/null
sed -n '/^{/,$p' "$W/lat.json" | jq -r '.jobs[0]|"while leads move: read p99.9 \(.read.clat_ns.percentile["99.900000"]/1000|floor) us max \(.read.clat_ns.max/1000|floor) us; write p99.9 \(.write.clat_ns.percentile["99.900000"]/1000|floor) us max \(.write.clat_ns.max/1000|floor) us; errors \(.error)"'
sleep 60; echo "leads $(ledjson)"; leads "$W/new"
t=$("$W/new" status -o json --nodes $nodes --kubectl none | jq '[.pgs[].interval]|add'); sleep 30
echo "intervals over 30 s settled: $t -> $("$W/new" status -o json --nodes $nodes --kubectl none | jq '[.pgs[].interval]|add')"
sudo fio --name=lat --filename="$W/m/f" --size=2g --rw=randrw --bs=4k --direct=1 --ioengine=io_uring --iodepth=4 --time_based --runtime=30 --output-format=json | sed -n '/^{/,$p' | jq -r '.jobs[0]|"settled, same load: read p99.9 \(.read.clat_ns.percentile["99.900000"]/1000|floor) us max \(.read.clat_ns.max/1000|floor) us; write p99.9 \(.write.clat_ns.percentile["99.900000"]/1000|floor) us max \(.write.clat_ns.max/1000|floor) us"'
bench "new run 1" 60; bench "new run 2" 60
cap 3000; bench "new, disks capped at 3000 reads/s, run 1" 20; bench "new, capped, run 2" 20
down; undisk
echo "== new build, new cluster"; disks; fresh "$W/new"; echo "leads $(ledjson)"; down; undisk
git worktree remove -f "$W/src"
