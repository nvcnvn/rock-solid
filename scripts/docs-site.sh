#!/bin/bash
# Builds the docs site from README.md, docs/ and blogs/ (mkdocs.yml, scripts/mkdocs_hooks.py) into DIR, failing on any
# warning, as the pages workflow publishes it:
#   scripts/docs-site.sh [DIR]        DIR defaults to _site; read it with python3 -m http.server -d _site
#   scripts/docs-site.sh --installed  builds nothing: whether the tools are there
# The pinned tools go to a virtualenv of their own under the user's cache. Needs python3 and the network on first use.
set -euo pipefail
cd "$(dirname "$0")/.."
pins="mkdocs==1.6.1 mkdocs-material==9.8.2 pymdown-extensions==13.1.2 mdx-truly-sane-lists==1.3 Markdown==3.11.4 Pygments==2.21.0"
venv=${XDG_CACHE_HOME:-$HOME/.cache}/rock-solid/mkdocs-$(cksum <<<"$pins" | cut -d' ' -f1)
if [ "${1:-}" = --installed ]; then [ -e "$venv/ok" ]; exit; fi
if [ ! -e "$venv/ok" ]; then
	python3 -m venv "$venv"
	# shellcheck disable=SC2086
	"$venv/bin/pip" install --quiet $pins
	touch "$venv/ok"
fi
NO_MKDOCS_2_WARNING=1 "$venv/bin/mkdocs" build --strict -d "${1:-_site}"
