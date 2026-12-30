#!/bin/bash
# Jepsen, the test distributed databases are judged by, on a rock-solid cluster of five nodes: clients on every node run
# transactions on shared files under flock, while Jepsen kills and pauses daemons and cuts the network, and its checker, Elle,
# looks for a result that no one-at-a-time order of the transactions explains.
#   scripts/suites/jepsen.sh [OPTION...]     --time-limit SECONDS (1200 unless given), --power-cuts (a killed
#                                            node also loses what its disks had not synced), --no-locks (must fail), and Jepsen's own
# Needs Linux 6.12 or later with FUSE and io_uring, root through sudo, Go, Docker, a JDK 21 or later, and: gnuplot graphviz leiningen
# openssh-client.
# It exits with Jepsen's own result. The history, its graphs and each daemon's log stay in /var/lib/rs-suite/jepsen/store/latest.
set -euo pipefail
cd "$(dirname "$0")/../.."

# (a) Five machines, as containers of one Docker network that Jepsen reaches by SSH: a node each, with the rock-solid binary.
CGO_ENABLED=0 scripts/build.sh ./cmd/rock-solid
sudo mkdir /var/lib/rs-suite # fails if an earlier run's files are still there: look at them, then remove them
sudo chown "$(id -u)" /var/lib/rs-suite
cp -R scripts/suites/jepsen /var/lib/rs-suite/jepsen
cp bin/rock-solid /var/lib/rs-suite/jepsen/
cd /var/lib/rs-suite/jepsen
ssh-keygen -q -t rsa -b 3072 -m PEM -N '' -f key
cat >Dockerfile <<'END'
FROM debian:trixie-slim
RUN apt-get update && apt-get install -yq --no-install-recommends iproute2 iptables openssh-server procps python3 sudo \
	ca-certificates cmake fuse3 g++ git libfuse3-dev make && mkdir -p /run/sshd /root/.ssh && echo user_allow_other >>/etc/fuse.conf
# LazyFS 0.3.0, a file system that forgets on command what was not synced to it; Jepsen looks for it here.
RUN git clone -q --branch 0.3.0 https://github.com/dsrhaslab/lazyfs.git /opt/jepsen/lazyfs && cd /opt/jepsen/lazyfs/libs/libpcache && ./build.sh && \
	cd ../../lazyfs && ./build.sh
COPY key.pub /root/.ssh/authorized_keys
COPY rock-solid /usr/local/bin/
COPY txn.py /
CMD ["/usr/sbin/sshd", "-D"]
END
docker build -q -t rs-jepsen .
docker network create --subnet 172.31.99.0/24 rs-jepsen
trap 'docker rm -f -v n1 n2 n3 n4 n5; docker network rm rs-jepsen' EXIT
for n in 1 2 3 4 5; do
	docker run -d --init --privileged --name n$n --hostname n$n --network rs-jepsen --ip 172.31.99.1$n -v /var/lib/rs rs-jepsen
	echo "172.31.99.1$n n$n" | sudo tee -a /etc/hosts
done

# (b) Jepsen sets up the cluster on them, by the operator's own commands, runs the test and checks it: src/rock_solid.clj.
lein run test --nodes n1,n2,n3,n4,n5 --ssh-private-key key --concurrency 2n --time-limit 1200 "$@"
