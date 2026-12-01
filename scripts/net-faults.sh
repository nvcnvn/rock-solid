#!/bin/bash
# net-faults.sh [go test flags]: the TCP driver's tests under faults the kernel makes (RS_NETFAULTS),
# as root through sudo, in a network namespace of their own, so netem and nftables touch only that
# namespace's loopback, never the host's interfaces. The namespace is deleted on every exit.
set -euo pipefail
cd "$(dirname "$0")/.."
ns=rs-netfaults-$$
work=$(mktemp -d)
cleanup() {
	sudo ip netns del "$ns" 2>/dev/null || true
	rm -rf "$work"
}
trap cleanup EXIT
go test -c -o "$work/tcp.test" ./internal/driver/tcp
sudo ip netns add "$ns"
sudo ip netns exec "$ns" ip link set lo up
sudo timeout --kill-after=30s 20m ip netns exec "$ns" env RS_NETFAULTS=1 "$work/tcp.test" -test.count=1 -test.v \
	-test.run '^(TestSuiteUnderLossAndDelay|TestASilentDropEndsInOnePeerLost|TestAResetMidFrameDeliversNoPartialFrame|TestAPeerThatStopsReadingFillsTheSendBufferThenPeerLost|TestADialIntoASilentDropEndsInPeerLost)$' "$@"
