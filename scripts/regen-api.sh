#!/usr/bin/env bash
# Regenerate API files derived from the overlay's docs/openapi.yaml.
#
# Upstream's cli/tools/apigen runs with upstream's toolchain on a scratch copy
# of the pinned source with the suite contract. Every generated file that the
# overlay carries, or that the suite contract changes, is copied back: cli/
# files into src/client, the rest into src/server. Reference pages under docs/
# and the unshipped web client are left out. This also resolves update
# conflicts in generated files. Merge openapi.yaml by hand first.
set -euo pipefail
cd "$(dirname "$0")/.."
contract=src/server/docs/openapi.yaml
if grep -qE '^(<<<<<<<|\|\|\|\|\|\|\||>>>>>>>) ' "$contract"; then
  echo "resolve conflict markers in $contract first" >&2
  exit 1
fi
source_path=$(nix eval --no-update-lock-file --raw .#albedo-defaults.upstream.outPath)
scratch=$(mktemp -d)
trap 'chmod -R u+w "$scratch" && rm -rf "$scratch"' EXIT
cp -r --no-preserve=mode "$source_path/." "$scratch"
cp "$contract" "$scratch/docs/openapi.yaml"
# Files apigen writes are newer than this marker.
touch "$scratch/.copied"
# apigen is its own Go module, which gomod2nix does not lock, so its modules
# are fetched.
nix develop --no-update-lock-file .#overlay-tree --command \
  env CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=mod go -C "$scratch/cli/tools/apigen" run .
generated=$(cd "$scratch" && find . -type f -newer .copied ! -path './cli/tools/*' ! -path './docs/*' ! -path './web/*' -printf '%P\n' | LC_ALL=C sort)
while IFS= read -r name; do
  case $name in
  cli/*) overlay=src/client/$name ;;
  *) overlay=src/server/$name ;;
  esac
  if [ -f "$overlay" ] || ! cmp -s "$scratch/$name" "$source_path/$name"; then
    install -Dm644 "$scratch/$name" "$overlay"
    echo "regenerated $overlay"
  fi
done <<<"$generated"
