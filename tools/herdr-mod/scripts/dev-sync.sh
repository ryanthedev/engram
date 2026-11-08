#!/bin/sh
# Copy the mod into the running Herdr app. Herdr hot-reloads mods on save but
# doesn't follow a symlinked mod folder, so development installs a copy.
set -e
here=$(cd "$(dirname "$0")/.." && pwd)
dest="${HERDR_APP_HOME:-$HOME/.config/herdr-app}/mods/engram"
mkdir -p "$dest"
rsync -a --delete --exclude jsconfig.json --exclude '*.d.ts' "$here/engram/" "$dest/"
herdr-app check "$dest"
