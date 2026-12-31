#!/usr/bin/env bash
# Materialize a component's patched build tree for incremental compiles.
#
#   scripts/overlay-tree.sh server [dir]   # unpack, overlay, fetch deps, build once
#   scripts/overlay-tree.sh client [dir]
#   scripts/overlay-tree.sh sync server [dir]  # recopy src/<component> after edits
#
# The tree is the pinned upstream source plus the overlay, as the packages
# build it, so incremental `gleam build`/`go build` there need no Nix rebuild.
# Tools come from the overlay-tree dev shell, built from upstream's nixpkgs, and
# fetch Hex and Go modules on first use. Run them with `<dir>/shell gleam build`
# (in apps/albedo) or `<dir>/shell go build ./...` (in cli). Overlay files that
# still hold conflict markers are replaced by pristine upstream in the tree,
# with a note.
set -euo pipefail
cd "$(dirname "$0")/.."
suite=$(pwd -P)
sync=false
if [ "${1-}" = sync ]; then
	sync=true
	shift
fi
component=${1:?usage: overlay-tree.sh [sync] server|client [dir]}
case $component in server | client) ;; *) echo "unknown component: $component" >&2 && exit 2 ;; esac
dir=$(realpath -m "${2:-/tmp/albedo-overlay-$component}")
case $dir/ in "$suite"/*) echo "tree must be outside the checkout" >&2 && exit 2 ;; esac
case $suite/ in "${dir%/}"/*) echo "tree must not contain the checkout" >&2 && exit 2 ;; esac

markers='^(<<<<<<<|\|\|\|\|\|\|\||>>>>>>>) '
sync_tree() {
	# Overlays mirror the unpacked source, which may contain the build directory.
	root=$(cat "$dir/.root")
	# Restore or drop what an earlier overlay added and this one no longer has,
	# so the tree keeps matching pristine plus the overlay. A restored file is
	# plain pristine: edits the package's postPatch made to it are gone.
	if [ -f "$dir/.overlay" ]; then
		while IFS= read -r name; do
			if [ -e "src/$component/$name" ] || [ -L "src/$component/$name" ]; then continue; fi
			if [ -f "$(cat "$dir/.src")/$name" ]; then
				install -D -m644 "$(cat "$dir/.src")/$name" "$root/$name"
			else
				rm -f "$root/$name"
			fi
		done <"$dir/.overlay"
	fi
	cp -r --no-preserve=mode "src/$component/." "$root/"
	# Unresolved files compile as pristine upstream so other owners can build.
	{ grep -rlIE --exclude-dir=__pycache__ "$markers" "src/$component" || true; } | while read -r file; do
		name=${file#"src/$component/"}
		install -m644 "$(cat "$dir/.src")/$name" "$root/$name"
		echo "pristine (unresolved): $name" >&2
	done
	# The client's protocol package is generated from the contract, which the
	# server overlay carries.
	contract=src/server/docs/openapi.yaml
	if [ "$component" = client ] && [ -f "$contract" ] && ! grep -qE "$markers" "$contract"; then
		install -D -m644 "$contract" "$root/docs/openapi.yaml"
	fi
	(cd "src/$component" && find . \( -type f -o -type l \) -printf '%P\n' | LC_ALL=C sort) >"$dir/.overlay"
	echo "tree: $(cat "$dir/.tree")"
}

if $sync; then
	sync_tree
	exit 0
fi

# A rebuild deletes the directory, so it must be empty or an earlier tree,
# which always has its shell wrapper or tree pointer.
if [ -n "$(ls -A "$dir" 2>/dev/null)" ] && [ ! -f "$dir/shell" ] && [ ! -f "$dir/.tree" ]; then
	echo "$dir is not an overlay tree; remove it or pick another directory" >&2
	exit 2
fi
upstream=$(nix eval --no-update-lock-file --raw .#albedo-defaults.upstream.outPath)
# Copied store trees are read-only.
if [ -e "$dir" ]; then chmod -R u+w "$dir"; fi
rm -rf "$dir"
mkdir -p "$dir/home"
cp -r "$upstream" "$dir/source"
chmod -R u+w "$dir/source"
echo "$dir/source" >"$dir/.root"
echo "$upstream" >"$dir/.src"
case $component in
server) echo "$dir/source/apps/albedo" >"$dir/.tree" && codegen=--gleam ;;
client) echo "$dir/source/cli" >"$dir/.tree" && codegen=--go ;;
esac
# `<dir>/shell <command...>` runs a command in the tree inside the dev shell,
# after upstream's codegen, which returns at once for unchanged contracts.
{
	echo '#!/usr/bin/env bash'
	printf 'cd %q && exec nix develop --no-update-lock-file .#overlay-tree' "$suite"
	# The inner bash expands these.
	# shellcheck disable=SC2016
	printf ' --command bash -c %q bash "$@"\n' 'export HOME='"$dir"'/home && bash '"$dir"'/source/scripts/codegen.sh '"$codegen"' && cd "$(cat '"$dir"'/.tree)" && "$@"'
} >"$dir/shell"
chmod +x "$dir/shell"
sync_tree
case $component in
server) build=(gleam build) ;;
client) build=(go build ./...) ;;
esac
"$dir/shell" "${build[@]}" || echo "initial build failed; the tree is left to inspect" >&2
