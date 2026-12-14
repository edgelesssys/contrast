#!/usr/bin/env bash
# Copyright 2026 Edgeless Systems GmbH
# SPDX-License-Identifier: BUSL-1.1

set -euo pipefail

repo=$(git rev-parse --show-toplevel)
out="$repo/packages/by-name/kata/source/Cargo.nix"
hashes="$repo/packages/by-name/kata/source/crate-hashes.json"

echo "Building patched kata source" >&2
src=$(nix build --no-link --print-out-paths "$repo#base.kata.source.src")

workdir=$(mktemp -d)
trap 'rm -rf "$workdir"' EXIT
cp -r --no-preserve=mode,ownership "$src"/. "$workdir/"
cd "$workdir"

echo "Running crate2nix generate" >&2
crate2nix generate --crate-metadata -f Cargo.toml -o Cargo.nix

cp Cargo.nix "$out"
echo "Wrote $out" >&2

jq <crate-hashes.json >"$hashes"
echo "Wrote $hashes" >&2
