#!/usr/bin/env bash
# Put the Mermaid release that upstream/mermaid/package.json asks for into
# defaults/static/js, and record the release and the bundle's checksum in that
# file. A run without a version change must leave `git diff` empty.
set -euo pipefail
cd "$(dirname "$0")/.."
pin=upstream/mermaid/package.json
version=$(jq -r .dependencies.mermaid "$pin")
# Exact releases only: a range or a tag would move the bundle without a review.
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "not an exact release: $version" >&2; exit 1; }
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
base=https://registry.npmjs.org/mermaid
want=$(curl -fsSL --proto '=https' --retry 3 "$base/$version" | jq -r .dist.integrity)
curl -fsSL --proto '=https' --retry 3 -o "$tmp/m.tgz" "$base/-/mermaid-$version.tgz"
got=sha512-$(openssl dgst -sha512 -binary "$tmp/m.tgz" | openssl base64 -A)
[[ "$got" == "$want" ]] || { echo "tarball is $got, npm published $want" >&2; exit 1; }
tar -xzf "$tmp/m.tgz" -C "$tmp" package/dist/mermaid.min.js package/LICENSE
sum=$(openssl dgst -sha256 -r "$tmp/package/dist/mermaid.min.js" | cut -d' ' -f1)
# The checksum of mermaid-init.js is changed by hand only: that file is ours.
jq --arg v "$version" --arg s "$sum" \
	'.vendored.release = $v | .vendored.sha256["mermaid.min.js"] = $s' "$pin" > "$tmp/pin"
cp "$tmp/package/dist/mermaid.min.js" defaults/static/js/mermaid.min.js
cp "$tmp/package/LICENSE" upstream/mermaid/LICENSE
cp "$tmp/pin" "$pin"
echo "mermaid $version is in defaults/static/js; see \"Updating Mermaid\" in CONTRIBUTING.md for the browser check"
