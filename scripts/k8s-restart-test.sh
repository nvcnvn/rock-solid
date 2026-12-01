# k8s-restart-test.sh, run by k8s-lima.sh restart on the k3s server as root: a pod on rs-rdma2
# appends a line and fsyncs it, over one descriptor, while the mounter pod of its node is deleted.
# Its writes go on through the same descriptor, every line acknowledged before or after is in the
# file, and the volume's device is the one it started with: the successor adopted the mount the
# node plugin's holder kept, and nothing mounted it again.
k() { k3s kubectl "$@"; }
node=lima-rs-rdma2
lines=600

k delete pod --ignore-not-found writer reader >/dev/null
k delete pvc --ignore-not-found restart --wait >/dev/null
k apply -f - <<'YAML'
{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": {"name": "restart"},
 "spec": {"accessModes": ["ReadWriteMany"], "storageClassName": "rock-solid", "resources": {"requests": {"storage": "64Mi"}}}}
YAML
pod() { # name node command
	k apply -f - <<YAML
{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "$1"},
 "spec": {"nodeName": "$2", "restartPolicy": "Never",
  "containers": [{"name": "c", "image": "busybox:1.36", "command": ["sh", "-uc", $(printf '%s' "$3" | python3 -c 'import json,sys; print(json.dumps(sys.stdin.read()))')],
   "volumeMounts": [{"name": "v", "mountPath": "/data"}]}],
  "volumes": [{"name": "v", "persistentVolumeClaim": {"claimName": "restart"}}]}}
YAML
}
# An error is printed and the loop goes on: a write the dead daemon held unflushed fails the
# handle's next call with EIO, once, which is the design, not a lost acknowledged write.
pod writer $node "echo dev \$(stat -c %d /data); exec 3>>/data/log; i=0
while [ \$i -lt $lines ]; do i=\$((i+1)); if echo \$i >&3 && fsync /data/log; then echo acked \$i; else echo failed \$i; fi; sleep 0.1; done
echo dev \$(stat -c %d /data)"
k wait --for=condition=Ready pod/writer --timeout=180s
until k logs writer | grep -qx 'acked 50'; do sleep 1; done
old=$(k get pod -l app.kubernetes.io/name=rock-solid-mounter --field-selector spec.nodeName=$node -o name)
k delete "$old" --wait
echo "== deleted $old at line $(k logs writer | grep -c '^acked')"
k wait --for=jsonpath='{.status.phase}'=Succeeded pod/writer --timeout=300s || { k describe pod writer | tail -20; k logs writer | tail; exit 1; }
k logs writer > /tmp/writer.log
new=$(k get pod -l app.kubernetes.io/name=rock-solid-mounter --field-selector spec.nodeName=$node -o name)
k logs "$new" | grep 'adopted at'
pod reader lima-rs-rdma1 'cat /data/log'
k wait --for=jsonpath='{.status.phase}'=Succeeded pod/reader --timeout=180s
k logs reader > /tmp/reader.log
python3 - /tmp/writer.log /tmp/reader.log $lines <<'PY'
import sys
w = open(sys.argv[1]).read().split("\n")
have = set(open(sys.argv[2]).read().split())
acked = [l.split()[1] for l in w if l.startswith("acked ")]
failed = [l for l in w if l.startswith("failed ")]
devs = {l for l in w if l.startswith("dev ")}
lost = [a for a in acked if a not in have]
print(f"{len(acked)} acknowledged, {len(failed)} failed {failed}, devices {devs}, lost {lost[:10]}")
assert not lost, "acknowledged lines missing"
assert len(devs) == 1, "the volume was mounted again"
assert len(failed) <= 1 and acked[-1] == sys.argv[3], "the writes did not go on"
PY
k delete pod writer reader --wait
k delete pvc restart --wait
echo "== restart test passed"
