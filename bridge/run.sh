#!/usr/bin/env bash
# Starts the WhatsApp bridge (rustzap), fetching the release that
# rustzap.sums names when it isn't here yet: the first run, or the first
# after an update. A `rustzap` next to this script (a build of your own) goes
# first. The log goes to a file; stdout carries only JSON lines.
#
# Usage: run.sh <data dir> <cache dir>
set -uo pipefail
# The session, the messages and the media are yours alone: folders 0700,
# files 0600, also the ones an older version left readable.
umask 077
here="$(cd "$(dirname "$0")" && pwd)"
data="$1"
cache="$2"
mkdir -p "$data" "$cache"
chmod 700 "$data" "$cache"
chmod 600 "$data"/*.db "$data"/*.db-* "$data"/bridge.log* 2>/dev/null
# What the bridge says goes to a log, kept short.
log="$data/bridge.log"
[ -f "$log" ] && [ "$(stat -c%s "$log")" -gt 5000000 ] && mv -f "$log" "$log.1"
exec 2>>"$log"
bin="$here/rustzap"

if [ ! -x "$bin" ]; then
  arch=$(uname -m)
  version=$(awk '$1 == "version" { print $2 }' "$here/rustzap.sums")
  sum=$(awk -v arch="$arch" '$1 == arch { print $2 }' "$here/rustzap.sums")
  bindir="$data/bin"
  bin="$bindir/rustzap-$version"
  failed() { rm -f "$bin.tmp"; echo "{\"t\":\"build\",\"state\":\"failed\",\"error\":\"$1\"}"; exit 3; }
  if ! echo "$sum  $bin" | sha256sum -c --status 2>/dev/null; then
    [ -n "$sum" ] || failed arch
    echo '{"t":"build","state":"start"}'
    mkdir -p "$bindir"
    curl -fsSL --proto '=https' --retry 3 --connect-timeout 20 --max-time 300 -o "$bin.tmp" \
      "https://github.com/leonavas/rustzap/releases/download/v$version/rustzap-$arch" >&2 || failed download
    echo "$sum  $bin.tmp" | sha256sum -c --status || failed checksum
    chmod 700 "$bin.tmp" && mv "$bin.tmp" "$bin" || failed download
    # The older programs go, and the caches of the Go build that came before rustzap.
    find "$bindir" -maxdepth 1 \( -name 'rustzap-*' -o -name 'omawhats-bridge-*' -o -name 'whatsapp-claude-bridge-*' \) ! -name "rustzap-$version" -delete
    rm -rf "$cache/go"
    echo '{"t":"build","state":"done"}'
  fi
fi

exec "$bin" --mode=omawhats --live "$data" "$cache"
