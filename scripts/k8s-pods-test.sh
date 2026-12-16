# k8s-pods-test.sh, run by k8s-lima.sh pods on the k3s server as root: two pods on the two nodes
# write one ReadWriteMany PVC under an fsGroup; a file made before them keeps its group, so kubelet
# changed no ownership below the root; an SMB class's volume keeps case_index; the claim grows, in a
# running pod's df and a new one's.
k() { k3s kubectl "$@"; }
pod() { # name node uid fsGroup command
	local sc=""
	[ "$4" != - ] && sc="\"fsGroup\": $4,"
	k apply -f - <<YAML
{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "$1"},
 "spec": {"nodeName": "$2", "restartPolicy": "Never",
  "securityContext": {$sc "runAsUser": $3, "runAsGroup": $3},
  "containers": [{"name": "c", "image": "busybox:1.36", "command": ["sh", "-euc", $(printf '%s' "$5" | python3 -c 'import json,sys; print(json.dumps(sys.stdin.read()))')],
   "volumeMounts": [{"name": "v", "mountPath": "/data"}]}],
  "volumes": [{"name": "v", "persistentVolumeClaim": {"claimName": "shared"}}]}}
YAML
}
done_ok() { k wait --for=jsonpath='{.status.phase}'=Succeeded "pod/$1" --timeout=180s || { k describe pod "$1" | tail -20; k logs "$1"; exit 1; }; }

k delete pod --ignore-not-found seed a b c r >/dev/null
k delete -f /tmp/k8s-pods.yaml --ignore-not-found --wait >/dev/null
k apply -f /tmp/k8s-pods.yaml
k wait --for=jsonpath='{.status.phase}'=Bound pvc/shared pvc/smb --timeout=120s

pod seed lima-rs-rdma1 0 - 'echo old > /data/old; ls -ln /data'
done_ok seed
k delete pod seed --wait
pod a lima-rs-rdma1 1000 2000 'echo a > /data/a; until [ -f /data/b ]; do sleep 1; done; cat /data/b; ls -lnd /data /data/*'
pod b lima-rs-rdma2 1000 2000 'echo b > /data/b; until [ -f /data/a ]; do sleep 1; done; cat /data/a'
done_ok a
done_ok b
k logs a | tee /tmp/pods-a.log
# The root has the pod's fsGroup, group rwx and setgid, so uid 1000 wrote in it and what it made
# takes the root's group; the seed's file keeps its group, so nothing below the root changed.
grep -Eq '^drwxrwsr-x +[0-9]+ +0 +2000 .* /data$' /tmp/pods-a.log
grep -Eq ' 1000 +2000 .* /data/a$' /tmp/pods-a.log
grep -Eq ' 1000 +2000 .* /data/b$' /tmp/pods-a.log
grep -Eq ' 0 +0 .* /data/old$' /tmp/pods-a.log
[ "$(k get volumeattachments -o json | python3 -c 'import json,sys; print(sorted({a["spec"]["nodeName"] for a in json.load(sys.stdin)["items"] if a["spec"]["attacher"] == "csi.rock-solid.io"}))')" = "['lima-rs-rdma1', 'lima-rs-rdma2']" ]
smb=$(k get pv "$(k get pvc smb -o jsonpath='{.spec.volumeName}')" -o jsonpath='{.spec.csi.volumeHandle}')
/root/csi/rock-solid volume show "$smb" -ctl "$RS_CTL" -peers "$RS_PEERS" | tee /dev/stderr | grep -q 'case_index true'
k delete pod a b --wait
# The claim grows: its volume's record takes the new size, a running pod sees it in df within
# statfs_cache (5 s) of the resize, and a pod mounting it once the old mounts are gone sees it too.
# Wait for its attachments to go, so the new pod's mount is a new daemon; only its own: another
# test's attachment may linger in this cluster.
pod r lima-rs-rdma1 0 - 'size() { df -k /data | tail -n 1 | tr -s " " | cut -d " " -f 2; }; size; until [ "$(size)" = 131072 ]; do sleep 1; done; echo grown'
for _ in $(seq 120); do [ "$(k logs r 2>/dev/null | head -n 1)" = 65536 ] && break; sleep 1; done
[ "$(k logs r | head -n 1)" = 65536 ] || { k describe pod r | tail -20; k logs r; exit 1; }
k patch pvc shared -p '{"spec": {"resources": {"requests": {"storage": "128Mi"}}}}'
k wait --for=jsonpath='{.status.capacity.storage}'=128Mi pvc/shared --timeout=120s
k wait --for=jsonpath='{.status.phase}'=Succeeded pod/r --timeout=20s || { echo "== a running pod's df did not take the new size"; k logs r; exit 1; }
k delete pod r --wait
pv=$(k get pvc shared -o jsonpath='{.spec.volumeName}')
smbpv=$(k get pvc smb -o jsonpath='{.spec.volumeName}')
shared=$(k get pv "$pv" -o jsonpath='{.spec.csi.volumeHandle}')
/root/csi/rock-solid volume show "$shared" -ctl "$RS_CTL" -peers "$RS_PEERS" | tee /dev/stderr | grep -q 'size 134217728 bytes'
vas=$(k get volumeattachments -o json | python3 -c 'import json,sys; print(" ".join("volumeattachment/" + a["metadata"]["name"] for a in json.load(sys.stdin)["items"] if a["spec"]["source"].get("persistentVolumeName") == sys.argv[1]))' "$pv")
[ -z "$vas" ] || k wait --for=delete $vas --timeout=180s || { echo "== the shared claim's PV $pv is still attached 180 s after its pods went:"; k describe $vas; exit 1; }
pod c lima-rs-rdma2 0 - 'df -k /data'
done_ok c
k logs c | tee /dev/stderr | awk 'NR == 2 { exit !($2 == 131072) }'
k delete pod c --wait
k delete -f /tmp/k8s-pods.yaml --wait
# The provisioner deletes each PV once its attachments are gone, and DeleteVolume marks its record
# deleting; the purge of a volume this small may already have removed the record.
k wait --for=delete "pv/$pv" "pv/$smbpv" --timeout=180s
{ /root/csi/rock-solid volume show "$smb" -ctl "$RS_CTL" -peers "$RS_PEERS" -timeout 5s 2>&1 || true; } | tee /dev/stderr | grep -Eq ", deleting$|does not exist$"
echo "== pods test passed"
