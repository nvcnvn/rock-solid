#!/bin/bash
# The steps of the release workflow, which says what is published when. From the repository's root:
#   scripts/release.sh names      prints the image tags, chart versions and appVersion the ref gets
#   scripts/release.sh login      logs docker and helm in to ghcr.io with TOKEN
#   scripts/release.sh image      builds and pushes the image for amd64 and arm64
#   scripts/release.sh chart      packages and pushes the chart
#   scripts/release.sh binaries   builds dist/: the static binaries, CHART_VERSION and SHA256SUMS
#   scripts/release.sh release    publishes dist/ as the tag's release, or moves the pre-release v0.0.0-edge to main
#   scripts/release.sh check      runs the operator pages' download blocks against the release and compares with dist/
# names and binaries publish nothing and run on any machine; login, image, chart and release run only in the workflow, as
# from a machine they would replace what main or a tag published. The ref comes
# from the variables GitHub sets: GITHUB_REF_TYPE (default branch), GITHUB_REF_NAME (the checked-out branch),
# GITHUB_EVENT_NAME (workflow_dispatch), GITHUB_SHA (HEAD), GITHUB_REPOSITORY and GITHUB_REPOSITORY_OWNER.
#   GITHUB_REF_TYPE=tag GITHUB_REF_NAME=v1.2.3 GITHUB_EVENT_NAME=push scripts/release.sh names
# Every command refuses a release's tag, any v* but v0.0.0-*, while the tests still have -frozen.update, which rewrites
# the encodings a release freezes ("Compatibility starts at the first release" in docs/design/file-frontend-ops.md).
set -euo pipefail
cd "$(dirname "$0")/.."
GITHUB_SHA=${GITHUB_SHA:-$(git rev-parse HEAD)}
GITHUB_REF_TYPE=${GITHUB_REF_TYPE:-branch}
GITHUB_REF_NAME=${GITHUB_REF_NAME:-$(git rev-parse --abbrev-ref HEAD)}
GITHUB_EVENT_NAME=${GITHUB_EVENT_NAME:-workflow_dispatch}
GITHUB_REPOSITORY=${GITHUB_REPOSITORY:-nvcnvn/rock-solid}
GITHUB_SERVER_URL=${GITHUB_SERVER_URL:-https://github.com}
GITHUB_STEP_SUMMARY=${GITHUB_STEP_SUMMARY:-/dev/null}
short=${GITHUB_SHA::8}
owner=$(tr '[:upper:]' '[:lower:]' <<<"${GITHUB_REPOSITORY_OWNER:-${GITHUB_REPOSITORY%%/*}}")

case $GITHUB_REF_TYPE/$GITHUB_EVENT_NAME in
tag/*) v=${GITHUB_REF_NAME#v}; TAGS=$v CHART=$v APP=$v ;;
branch/push) TAGS="main sha-$short 0.0.0-edge" CHART="0.0.0-main-$short 0.0.0-edge" APP=sha-$short ;;
*) b=$(printf %s "$GITHUB_REF_NAME" | tr -c 'A-Za-z0-9' -); TAGS=$b-$short CHART=0.0.0-$b-$short APP=$b-$short ;;
esac
case $GITHUB_REF_TYPE/$GITHUB_REF_NAME in
tag/v0.0.0-*) ;;
tag/*)
	if flag=$(grep -rn --include='*.go' '"frozen\.update"' internal); then
		echo "release: $GITHUB_REF_NAME is a release, and the frozen encodings can still be rewritten: the commit before its tag removes the flag at $flag" >&2
		exit 1
	fi ;;
esac
IMAGE=ghcr.io/$owner/rock-solid CHARTS=oci://ghcr.io/$owner/charts
case ${1:-} in login | image | chart | release)
	[ "${GITHUB_ACTIONS:-}" = true ] || { echo "release: $1 publishes, so only the release workflow runs it" >&2; exit 2; } ;;
esac

case ${1:-} in
names)
	printf '%s\n' "TAGS=$TAGS" "CHART=$CHART" "APP=$APP" "IMAGE=$IMAGE" "CHARTS=$CHARTS"
	;;
login)
	echo "$TOKEN" | docker login ghcr.io -u "$GITHUB_ACTOR" --password-stdin
	echo "$TOKEN" | helm registry login ghcr.io -u "$GITHUB_ACTOR" --password-stdin
	;;
image)
	docker buildx create --use
	args=()
	for t in $TAGS; do args+=(-t "$IMAGE:$t"); done
	docker buildx build --push --platform linux/amd64,linux/arm64 \
		--build-arg GO_VERSION="$(sed -n 's/^toolchain go//p' go.mod)" --build-arg BUILD="$APP" \
		--label org.opencontainers.image.source="$GITHUB_SERVER_URL/$GITHUB_REPOSITORY" \
		--label org.opencontainers.image.revision="$GITHUB_SHA" \
		"${args[@]}" .
	;;
chart)
	tmp=${RUNNER_TEMP:-$(mktemp -d)}
	for c in $CHART; do
		helm package charts/rock-solid --version "$c" --app-version "$APP" -d "$tmp"
		# ghcr.io can answer "not found" for a manifest right after it took it: a push is the same each time.
		for try in 1 2 3 4 5; do
			helm push "$tmp/rock-solid-$c.tgz" "$CHARTS" && continue 2
			sleep $((try * ${RETRY_WAIT:-5}))
		done
		echo "release: chart $c was not taken in $try tries" >&2
		exit 1
	done
	echo "published $IMAGE:{${TAGS// /,}} and $CHARTS/rock-solid --version {${CHART// /,}}" >>"$GITHUB_STEP_SUMMARY"
	;;
binaries)
	build=${GITHUB_REF_NAME#v} chart=${GITHUB_REF_NAME#v}
	[ "$GITHUB_REF_TYPE" = tag ] || build=sha-$short chart=0.0.0-main-$short
	for a in amd64 arm64; do
		CGO_ENABLED=0 GOOS=linux GOARCH=$a go build -trimpath -ldflags "-X main.tag=$build" -o "dist/rock-solid-linux-$a" ./cmd/rock-solid
	done
	echo "$chart" >dist/CHART_VERSION
	cd dist && sha256sum rock-solid-linux-* CHART_VERSION >SHA256SUMS && cat SHA256SUMS
	;;
release)
	rel=$GITHUB_REF_NAME
	if [ "$GITHUB_REF_TYPE" = branch ]; then
		rel=v0.0.0-edge
		# Delete, move the tag, then create: gh uploads into a draft it publishes last, so a failed
		# run leaves the old release or none, never binaries and SHA256SUMS of two commits.
		err=$(gh release delete "$rel" --yes 2>&1) || [[ $err == *'release not found'* ]] || { echo "$err" >&2; exit 1; }
		git push --force origin "$GITHUB_SHA:refs/tags/$rel"
		gh release create "$rel" --verify-tag --prerelease --latest=false --title "edge: main at $short" --notes "A development build of main at $GITHUB_SERVER_URL/$GITHUB_REPOSITORY/commit/$GITHUB_SHA, replaced on every push to main, with no compatibility promise.

- image \`ghcr.io/$owner/rock-solid:0.0.0-edge\`, also \`sha-$short\`
- chart \`oci://ghcr.io/$owner/charts/rock-solid\` version \`0.0.0-edge\`, also \`0.0.0-main-$short\`" dist/*
	else
		flags=()
		[ "$GITHUB_EVENT_NAME" = push ] || flags+=(--draft)
		[[ $rel != *-* ]] || flags+=(--prerelease)
		if gh release view "$rel" >/dev/null 2>&1; then
			gh release upload --clobber "$rel" dist/*
		else
			gh release create "$rel" --verify-tag --generate-notes ${flags[@]+"${flags[@]}"} dist/*
		fi
	fi
	gh release view "$rel" --json url,isDraft,assets --jq '{url, isDraft, assets: [.assets[].name]}' >>"$GITHUB_STEP_SUMMARY"
	;;
check)
	# Runs each page's block that downloads from the release as a reader would, but for the install,
	# and checks it fetched this run's files and the chart they name.
	root=$PWD
	for page in docs/operator/how-to/install.md docs/operator/getting-started.md; do
		steps=$(awk '/^```/ { if (b && blk ~ /releases\/download/) { printf "%s", blk; exit } b = !b; blk = ""; next } b { blk = blk $0 "\n" }' "$page" |
			sed -e 's/^\$ //' -e '/^sudo install /d' -e 's/ && install .*//')
		[ -n "$steps" ] || { echo "$page: no block downloads from the release" >&2; exit 1; }
		d=$(mktemp -d)
		(cd "$d" && bash -ec "$steps" && cmp SHA256SUMS "$root/dist/SHA256SUMS" &&
			{ [ ! -e CHART_VERSION ] || helm show chart "$CHARTS/rock-solid" --version "$(cat CHART_VERSION)"; })
	done
	;;
*) echo "usage: $0 names|login|image|chart|binaries|release|check" >&2; exit 2 ;;
esac
