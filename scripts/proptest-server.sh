#!/usr/bin/env bash
# Run the server property tests (test/proptest) in an overlay tree.
#
#   scripts/overlay-tree.sh server DIR            # once, under the CPU lock
#   scripts/proptest-server.sh DIR [module...]    # every run; light
#
# qcheck and its dependencies are dev dependencies the daemon's manifest locks.
# The tree's test/ is only compiled for `gleam run`/`gleam test`, never for the
# package.
# ALBEDO_PROPERTY_CASES sets cases per property and ALBEDO_PROPERTY_SEED the
# seed (`random` for a fresh one), as upstream's albedo_property reads them.
set -euo pipefail
cd "$(dirname "$0")/.."
dir=$(realpath -m "${1:?usage: proptest-server.sh DIR [module...]}")
shift
[ -f "$dir/.tree" ] || {
	echo "no tree: run scripts/overlay-tree.sh server $dir" >&2; exit 2
}
tree=$(cat "$dir/.tree")
scripts/overlay-tree.sh sync server "$dir" >/dev/null
cp test/proptest/* "$tree/test/"
if [ $# -eq 0 ]; then
	for file in test/proptest/*_prop.gleam; do
		name=${file##*/}
		set -- "$@" "${name%.gleam}"
	done
fi
# The inner bash expands these.
# shellcheck disable=SC2016
"$dir/shell" bash -c 'status=0; for module; do echo "== $module"; gleam run -m "$module" || status=1; done; exit $status' bash "$@"
