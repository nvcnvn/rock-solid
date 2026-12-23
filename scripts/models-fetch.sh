#!/bin/bash
# Fetches the TLC jar that scripts/models.sh pins, trying again when the download fails: GitHub's answer of 504 to one request once ended a
# gate. The retry is not in models.sh, whose content is part of every model pass's cache key. Run it from the root of the tree to check:
#   scripts/models-fetch.sh
set -uo pipefail
for wait in 5 15 30 60 ''; do
	scripts/models.sh fetch && exit 0
	[ -n "$wait" ] || break
	echo "models-fetch.sh: the TLC jar was not fetched; trying again in $wait s" >&2
	sleep "$wait"
done
echo "models-fetch.sh: the TLC jar was not fetched in 5 tries" >&2
exit 1
