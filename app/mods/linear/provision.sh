#!/bin/sh
# Puts herdr-linear <version> on this machine, once, and prints the binary's path.
#
#   sh provision.sh <version> <pins>
#
# <pins> holds one "<os>_<arch>=<sha256>" per line (LINEAR_SHA256 in main.js).
# The archive must match the pin shipped with the mod, not a checksum fetched
# next to it, so a replaced release is refused. A platform without a pin is
# refused before anything is downloaded: build it from a checkout instead
# (sh install.sh --app, with Go installed).
#
# It goes into a folder of its own version, so it never touches a herdr-linear
# installed for the TUI (it shares its sign-in).
v=$1
pins=$2
dest="$HOME/.local/share/herdr-linear/app/$v"
bin="$dest/herdr-linear"
[ -x "$bin" ] && { printf '%s' "$bin"; exit 0; }
case "$(uname -s)" in Darwin) os=darwin ;; Linux) os=linux ;; *) echo "no herdr-linear for $(uname -s)" >&2; exit 1 ;; esac
case "$(uname -m)" in x86_64|amd64) arch=amd64 ;; arm64|aarch64) arch=arm64 ;; *) echo "no herdr-linear for $(uname -m)" >&2; exit 1 ;; esac
want=$(printf '%s\n' "$pins" | sed -n "s/^${os}_${arch}=\([0-9a-f]\{64\}\)\$/\1/p" | head -n 1)
[ -n "$want" ] || { echo "herdr-linear $v has no pinned checksum for $os/$arch: run sh install.sh --app from a checkout with Go installed" >&2; exit 1; }
name="herdr-linear_$v""_$os""_$arch.tar.gz"
url="https://github.com/MartinCamen/herdr-linear/releases/download/v$v"
tmp=$(mktemp -d) || exit 1
trap 'rm -rf "$tmp"' EXIT
curl --proto '=https' --proto-redir '=https' --tlsv1.2 -fsSL "$url/$name" -o "$tmp/$name" || { echo "couldn't download herdr-linear $v" >&2; exit 1; }
if command -v sha256sum >/dev/null 2>&1; then have=$(sha256sum "$tmp/$name" | cut -d' ' -f1); else have=$(shasum -a 256 "$tmp/$name" | cut -d' ' -f1); fi
[ "$want" = "$have" ] || { echo "herdr-linear $v didn't match its pinned checksum" >&2; exit 1; }
tar -xzf "$tmp/$name" -C "$tmp" herdr-linear || exit 1
mkdir -p "$dest" && mv "$tmp/herdr-linear" "$bin.new" && chmod 755 "$bin.new" && mv "$bin.new" "$bin" || exit 1
printf '%s' "$bin"
