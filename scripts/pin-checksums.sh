#!/bin/sh
# Pins a release's archive checksums into the app mod, after the release is out:
#
#   sh scripts/pin-checksums.sh <version> [path/to/main.js]
#
# Reads the release's checksums.txt once, now, and writes each archive's sum
# into LINEAR_SHA256. From then on the mod refuses any archive that doesn't
# match, even if the release is replaced. Review the diff before committing it.
set -eu
version=$1
mod=${2:-"$(cd "$(dirname "$0")/.." && pwd)/app/mods/linear/main.js"}
url="https://github.com/MartinCamen/herdr-linear/releases/download/v$version/checksums.txt"

sums=$(curl --proto '=https' --proto-redir '=https' --tlsv1.2 -fsSL "$url")
pins=$(printf '%s\n' "$sums" | sed -n "s/^\([0-9a-f]\{64\}\)  herdr-linear_${version}_\([a-z0-9]*_[a-z0-9]*\)\.tar\.gz\$/  \"\2\": \"\1\",/p")
[ -n "$pins" ] || { echo "no archive checksums for $version at $url" >&2; exit 1; }

tmp="$mod.new"
PINS=$pins awk '
	/^export const LINEAR_SHA256 = \{$/ { print; print ENVIRON["PINS"]; skipping = 1; next }
	skipping && /^\};$/ { skipping = 0 }
	!skipping { print }
' "$mod" > "$tmp"
mv "$tmp" "$mod"
echo "pinned $(printf '%s\n' "$pins" | wc -l | tr -d ' ') archives of $version in $mod"
