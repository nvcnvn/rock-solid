#!/usr/bin/env bash
# Downloads the patches and specs the study cites, at the commits it read, and prints each patch's title.
# Usage: ./fetch.sh [dir]   (default ./work). Needs curl.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
out=${1:-"$here/work"}
mkdir -p "$out"
cd "$out"

get() { # repo commit path
	local f
	f=$(echo "$1/$3" | tr / _)
	[ -s "$f" ] || curl -sSfL --retry 3 -o "$f" "https://raw.githubusercontent.com/$1/$2/$3"
}
patches() { # repo full-sha...
	local repo=$1 c f
	shift
	echo "== $repo"
	for c in "$@"; do
		f="$(echo "$repo" | tr / _)_$c.patch"
		[ -s "$f" ] || curl -sSfL --retry 3 -o "$f" "https://github.com/$repo/commit/$c.patch"
		echo "${c:0:11} $(grep -m1 '^Subject:' "$f" | cut -c10-140)"
	done
}

get ceph/ceph b7e6787889ed0783df44063506dcacaaf672758f src/osd/scrubber/scrub_backend.cc
get cockroachdb/cockroach d30c905fff79ef825adc96bcc647f1872a90f2ff docs/tla-plus/StoreLiveness/StoreLiveness.tla
get mongodb/mongo a387e4c984c648c19cafef3895c1a36430c35e0a src/mongo/tla_plus/Streams/BufferedInitialSync/BufferedInitialSync.tla
get mongodb/mongo a387e4c984c648c19cafef3895c1a36430c35e0a src/mongo/tla_plus/Replication/PipelinedOplog/PipelinedOplog.tla
get mongodb/mongo a387e4c984c648c19cafef3895c1a36430c35e0a src/mongo/tla_plus/Sharding/RangeDeletionsSecondaryNodes/RangeDeletionsSecondaryNodes.tla
get mongodb/mongo a387e4c984c648c19cafef3895c1a36430c35e0a src/mongo/tla_plus/Replication/MongoReplReconfig/MongoReplReconfig.tla
patches ceph/ceph \
	00f279db37fc648584c4c741e0453b1d4f4320e4 \
	00fb37d37755a8b387ec4b465dd1db8ea365c051 \
	0c611b362fb9cc4225f18283f74299551c2c5953 \
	0cff6d5d487972a850e7c64b1e3b8ca283bf3c03 \
	202606c26dadc5f7e65a8aed69fbc11fb0767405 \
	230962e8781882a72f824b6b71fc2ea279ab1165 \
	2499b4a572b5c9962ad032cda07b0dfbf53b14e7 \
	2afb951a490aac9ca4d01614867396cbd06b793d \
	2e72738592a775bf96e33d6bd1b3fd2380b59f0d \
	2fc5486ea2f89e0ca7fce9e36ee2dfbe3743725d \
	31a8d03a2ea3f65dc946c2ba0be9921a2087801f \
	3266786527a9e4e05922abdedc640facc8260dee \
	37ca0e0f773b3e31d6f7d71a621513a718819525 \
	3aa891dbf6dafd3b1983fbe2efcbfd1d11d52b40 \
	3b024c54e590e68e2cf35d20cbc5ee3e1122dedd \
	4960f579a234f9984d73767fde073c419e884c17 \
	613575719191ce55bc8997577965f3a03e22453c \
	642a1c165499bcbd4cfdf907af313ac7ffe44ff4 \
	6ff3a8274a72f4052f343b284cc84d25c4796d0b \
	7182fc60302684c78c0bba77ec3d73f2c11c64e2 \
	71b5b39220b5f69995faffad1ef6992db6a337df \
	7559a6c0d11b5c8f2443e208c8188a9201b82a4d \
	791614e6eb09edc696e3843386a5ecd9fa91137b \
	7967f28c774f3f3830f10e02e88d6ef3e82b9f82 \
	7bbc724d99e998bf6e06c3d32dc68348ab6aa45a \
	96d6bf22a5dbf14da1de0ee6128585b9dd9d60d8 \
	983b10506dc8466a0e47ff0d320d480dd09999ec \
	99463cb523949289384a6210ea250114fbe852f4 \
	9fbde6da076f2d7c8bfde50c3f9e581e967c0df0 \
	a8c63c7919a78497190995b1a542fbcc05e68d92 \
	b5ed9812f3fb00cda32d25566872f450f0d7a68d \
	c3ee87cff64f8222a57c23cfbb59b9add3b9677d \
	caeca396e8b149cfa09ed99eda4f7a7186b005b4 \
	d8f78adf85f8cb11deeae3683a28db92046779b5 \
	e152d092f7b7839bb27ac7a5cf1c95f4d3752b32 \
	e5f8892a1249a0ce631082d1fbf8884237434a0f \
	eb7be6fdd81b1384701c1d223bcdc2e1361b3f93 \
	eef1928e0153f09dc2522bb885b0ad9f5c65f4bd \
	f2b33bc9719fa5f7bafbbd0a4e591ae350fc85af \
	fb915c4805c5fa0342c95eb6cd201529ea16e72e
patches vitalif/vitastor \
	238037ae31c57834248c062e27c68cdcc47a356e \
	44656fbf67e2f8bf7e4fce90a0448c849b9f2fe7 \
	5b9031fecca852c090ab9b4540c82e9b538e0e08 \
	5e41c652142dc9cab6f6fc90456a48bf2d0f1177 \
	7784df8bcf3b913632ee7ba8d71aa2b7f9f8d8ff \
	79b0ec5d79ad764c25846449e6ff797886912d81 \
	8398ad011735cb2230f141b7fea2b1d6bee65e5f \
	a7929931eb260c218064f81fe1b974752a15d1ec \
	d1bbb4578f71793ce15b787c3c77ee2becdee575
patches cockroachdb/cockroach \
	15b1c6ae6058c8060eb8afe2110e582106380e96 \
	19e1155730e87a70c78646db6427e32c5eff9769 \
	231aba1977f4503258e6244e4cb6b82743d9e925 \
	52a10036973235cad41c01b0a39e1eda40838f47 \
	6dd54b46cc56b7d2b302e0d5ec1509658a1c86f7 \
	8105ddbf232c2065944e7f3b721bc52b0a1bb2ea \
	af5b0de8f267091355c294e0cfb65113a2b4d2a4 \
	b2ac52a4e6044c4505c037f1d989b419373a7722 \
	f69fce23bba479822945ee785dc1b1d4a42a5c8f
patches etcd-io/raft \
	2f28e8aa16a46e8d4024eab2d03e3e2c4f59425c \
	3189a66afb31e98e2c5d4f4b1d01df669b056f08 \
	437bcb8e9a03b3601fd151c03dfb1202c884f8b6 \
	897e1cfe96547b2f4f85080e36f6a90aa77a1858 \
	abb533c2704b0d2bf484c4f183bcec8ad8dabc63 \
	f1f74e0d5510fb2b39efe205aeb10d96257b937a
