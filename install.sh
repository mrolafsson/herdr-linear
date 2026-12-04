#!/bin/sh
# Installs herdr-linear for the herdr TUI, the Herdr app, or both.
#
#   sh install.sh          whichever of the two is on this computer (both: both)
#   sh install.sh --tui    the herdr plugin (herdr plugin install)
#   sh install.sh --app    the Herdr app's Linear mod, from this checkout
#
# --app installs the mod from this checkout and, with Go installed, builds the
# herdr-linear it runs into the folder the mod looks in first. Without Go the
# mod downloads its release, checked against the checksums pinned in main.js.
set -eu
REPO=MartinCamen/herdr-linear

tui() {
	command -v herdr >/dev/null 2>&1 || { echo "herdr isn't installed: https://herdr.dev" >&2; return 1; }
	herdr plugin install "$REPO"
}

# The app's command: on the PATH, or inside the app bundle (installed from the
# .dmg, it isn't put on the PATH). Prints it, or nothing.
app_cli() {
	command -v herdr-app 2>/dev/null && return
	for c in /Applications/*.app/Contents/MacOS/herdr-app "$HOME"/Applications/*.app/Contents/MacOS/herdr-app \
		/Applications/*.app/Contents/Resources/herdr-app "$HOME"/Applications/*.app/Contents/Resources/herdr-app; do
		[ -x "$c" ] && { printf '%s\n' "$c"; return; }
	done
	return 0 # none: not a failure, under set -e
}

# Whether the app is on this computer: its command, or its home folder (made
# the first time it runs).
has_app() {
	[ -n "$(app_cli)" ] || [ -d "${HERDR_APP_HOME:-$HOME/.config/herdr-app}" ]
}

app() {
	has_app || { echo "the Herdr app isn't installed: https://herdr.dev" >&2; return 1; }
	home=${HERDR_APP_HOME:-$HOME/.config/herdr-app}
	cli=$(app_cli)
	here=$(cd "$(dirname "$0")" 2>/dev/null && pwd || true)
	src="$here/app"
	[ -d "$src/mods/linear" ] || { echo "run install.sh from a herdr-linear checkout" >&2; return 1; }
	build_for_app "$here"
	mkdir -p "$home/mods/linear"
	cp -R "$src/mods/linear/." "$home/mods/linear/"
	keys "$src/keys.json" "$home/keys.json"
	if [ -n "$cli" ] && [ -z "${HERDR_LINEAR_SKIP_CHECK:-}" ]; then
		"$cli" check "$home/mods/linear"
	fi
	echo "Linear is installed: ⌘L opens it."
}

# Builds this checkout's herdr-linear where the mod's provision.sh looks first
# (~/.local/share/herdr-linear/app/<version>/), so nothing is downloaded.
build_for_app() {
	command -v go >/dev/null 2>&1 || { echo "Go isn't installed: the mod will download its pinned release instead" >&2; return 0; }
	version=$(sed -n 's/^version *= *"\(.*\)"/\1/p' "$1/herdr-plugin.toml" | head -n 1)
	dest="$HOME/.local/share/herdr-linear/app/$version"
	mkdir -p "$dest"
	(cd "$1" && go build -trimpath -ldflags "-s -w" -o "$dest/herdr-linear.new" .)
	mv "$dest/herdr-linear.new" "$dest/herdr-linear"
}

# Adds the mod's keys to the person's keys.json: its sections and keys, never
# replacing a key already bound to something else (those are listed instead).
keys() {
	if [ ! -f "$2" ]; then
		cp "$1" "$2"
		return
	fi
	if ! command -v python3 >/dev/null 2>&1; then
		echo "Add these to $2 by hand:" >&2
		cat "$1" >&2
		return
	fi
	python3 - "$1" "$2" <<'PY'
import json, sys
new, path = json.load(open(sys.argv[1])), sys.argv[2]
have = json.load(open(path))
kept = []
for section, binds in new.items():
    mine = have.setdefault(section, {})
    for key, cmd in binds.items():
        if key in mine and mine[key] != cmd:
            kept.append(f"{section} {key}: yours ({mine[key]}) kept, Linear's would be {cmd}")
        else:
            mine[key] = cmd
json.dump(have, open(path + ".tmp", "w"), indent=2, ensure_ascii=False)
import os; os.replace(path + ".tmp", path)
for k in kept: print("keys.json:", k, file=sys.stderr)
PY
}

case "${1:-}" in
--tui) tui ;;
--app) app ;;
"")
	did=
	command -v herdr >/dev/null 2>&1 && { tui; did=1; }
	has_app && { app; did=1; }
	[ -n "$did" ] || { echo "Neither herdr nor the Herdr app is installed: https://herdr.dev" >&2; exit 1; }
	;;
*) echo "usage: sh install.sh [--tui | --app]" >&2; exit 2 ;;
esac
