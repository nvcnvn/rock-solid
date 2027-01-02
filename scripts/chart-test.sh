#!/bin/bash
# chart-test.sh [--update]: what the chart renders for the values of charts/testdata is what its golden files hold, so a value
# that is added changes nothing for who does not set it; --update writes them after a change that means to. Then the values that
# change where pods run and how objects are labelled reach each object they are for.
set -euo pipefail
cd "$(dirname "$0")/.."
render() { helm template rs charts/rock-solid -n rock-solid "$@"; }
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
command -v helm >/dev/null || { GOBIN=$out go install helm.sh/helm/v4/cmd/helm@v4.1.4 && PATH=$out:$PATH; }
fail() { echo "chart-test.sh: $*" >&2; exit 1; }

for m in external incluster; do
	render -f charts/testdata/$m.values.yaml >"$out/$m"
	[ "${1:-}" != --update ] || cp "$out/$m" charts/testdata/$m.golden.yaml
	diff -u charts/testdata/$m.golden.yaml "$out/$m" || fail "$m.values.yaml renders otherwise than charts/testdata/$m.golden.yaml: scripts/chart-test.sh --update if that is meant"
done

cat >"$out/values" <<'YAML'
labels: {team: storage, tier: "1"}
csi:
  mounter: {hostNetwork: false, annotations: {net: m-net}, resources: {limits: {example.com/nic: 2}}}
  controller: {hostNetwork: true, annotations: {net: c-net}, resources: {limits: {example.com/nic: 3}}, nodeSelector: {disk: c-disk}, tolerations: [{key: c-key, operator: Exists}]}
YAML
render -f charts/testdata/incluster.values.yaml -f "$out/values" >"$out/set"
# count WANT PATTERN WHAT: PATTERN is on WANT lines.
count() {
	local n
	n=$(grep -Ec -- "$2" "$out/set" || true)
	[ "$n" = "$1" ] || fail "$3: $n lines match $2, want $1"
}
objects=$(grep -c '^kind: ' "$out/set")
# The pods of the seven workloads, and of the two DaemonSets a voter or storage node has, are labelled too; the pool Job's is not.
count "$objects" '^  (labels: .*"team": "storage".*"tier": "1"|  team: storage)' "labels on each object"
count "$(grep -Ec '^kind: (DaemonSet|Deployment|CronJob)' "$out/set")" '^ {6,}labels: .*"team": "storage"' "labels on each pod"
count 2 'maxSurge: 0, maxUnavailable: 1' "the controller and the exporter stop before their successors start"
count 1 'net: m-net' "the mounter's annotations"
count 1 'hostNetwork: false' "the mounter's network"
count 1 'example.com/nic: 2' "the mounter's device"
# The controller, the exporter, the metadata export and the pool's job.
for p in 'net: c-net' 'dnsPolicy: ClusterFirstWithHostNet$' 'example.com/nic: 3' 'disk: c-disk' 'key: c-key'; do
	count $((4 + $([[ $p == dns* ]] && echo 1 || echo 0))) "$p" "csi.controller's settings"
done

render -f charts/testdata/incluster.values.yaml --set 'cluster.peers=11=192.168.0.11:7100' >"$out/set"
count 5 '-peers=11=192.168.0.11:7100,12=10.0.0.2:7100$' "cluster.peers goes before a storage node's listen"

render -f charts/testdata/incluster.values.yaml --set exporter.enabled=false >"$out/set"
count 0 'rock-solid-exporter|ServiceMonitor|PrometheusRule' "the exporter left out"
if render -f charts/testdata/external.values.yaml --set 'labels.app\.kubernetes\.io/name=x' >/dev/null 2>"$out/err"; then fail "labels took one of the chart's own"; fi
grep -q "the chart sets app.kubernetes.io/name itself" "$out/err" || fail "a label of the chart's own is refused with: $(cat "$out/err")"
echo "chart-test.sh: ok"
