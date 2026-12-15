#!/bin/sh
set -eu
umask 077
volume_config="$HOME/.kitchen/build-volume"
require_ssd=$1
mode=$2
script=$3
fail() { echo "Kitchen SSD: $*" >&2; exit 1; }
unset KITCHEN_SSD KITCHEN_DERIVED KITCHEN_SWIFTPM KITCHEN_ARTIFACTS
if [ ! -e "$volume_config" ] && [ ! -L "$volume_config" ]; then
  if [ "$require_ssd" = yes ] || [ "$mode" = cache ] || [ "$(hostname -s)" = mac-mini ]; then
    fail "missing $volume_config"
  fi
  exec /bin/sh -c "$script"
fi
[ -f "$volume_config" ] && [ ! -L "$volume_config" ] || fail 'invalid volume configuration'
expected_uuid=$(cat "$volume_config")
volume=/Volumes/SSD
[ -d "$volume" ] && [ ! -L "$volume" ] || fail 'SSD not mounted'
info=$(diskutil info -plist "$volume" </dev/null) || fail 'cannot read volume information'
field() { printf '%s\n' "$info" | plutil -extract "$1" raw -o - -; }
[ "$(field MountPoint)" = "$volume" ] || fail 'not a mount point'
[ -n "$expected_uuid" ] && [ "$(field VolumeUUID)" = "$expected_uuid" ] || fail 'wrong volume UUID'
cd -P "$volume"
base="$volume/kitchen-build"
volume_device=$(stat -f %d .)
for subdir in . work derived-data npm cocoapods swiftpm tmp artifacts; do
  dir="$base/$subdir"
  [ "$subdir" != . ] || dir="$base"
  [ -d "$dir" ] && [ ! -L "$dir" ] && [ -w "$dir" ] && [ "$(stat -f %d "$dir")" = "$volume_device" ] || fail "invalid directory $dir"
done
available_kib=$(df -kP . | awk 'NR==2 {print $4}')
case "$available_kib" in ''|*[!0-9]*) fail 'cannot check free space';; esac
if [ "$mode" = build ] && [ "$available_kib" -lt 10485760 ]; then
  fail 'less than 10 GiB available'
fi
if [ "$mode" = doctor ] || [ "$mode" = cache ]; then
  printf '%s (%s GiB free)\n' "$base" "$((available_kib / 1048576))"
fi
if [ -e "$base/tools" ] || [ -L "$base/tools" ]; then
  for dir in "$base/tools" "$base/tools/bin"; do
    [ -d "$dir" ] && [ ! -L "$dir" ] && [ "$(stat -f %d "$dir")" = "$volume_device" ] || fail "invalid directory $dir"
  done
  export PATH="$base/tools/bin:$PATH"
fi
export KITCHEN_SSD="$base" KITCHEN_DERIVED="$base/derived-data" KITCHEN_SWIFTPM="$base/swiftpm"
export GOCACHE="$base/tmp/go-build" GOMODCACHE="$base/tmp/go-mod" PLATFORMIO_CORE_DIR="$base/tmp/platformio"
export TMPDIR="$base/tmp/" TMP="$base/tmp" TEMP="$base/tmp"
export npm_config_cache="$base/npm" CP_CACHE_DIR="$base/cocoapods/cache"
export CP_HOME_DIR="$base/cocoapods/home" CP_REPOS_DIR="$base/cocoapods/home/repos"
export XDG_CACHE_HOME="$base/tmp/cache" PYTHONPYCACHEPREFIX="$base/tmp/pycache"
export CLANG_MODULE_CACHE_PATH="$base/derived-data/ModuleCache.noindex"
export SWIFT_MODULECACHE_PATH="$base/derived-data/SwiftModuleCache.noindex"
[ ! -L "$base/.builder.lock" ] || fail 'invalid lock file'
exec /usr/bin/lockf -k -t 0 "$base/.builder.lock" /bin/sh -c "$script"
