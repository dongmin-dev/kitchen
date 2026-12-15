#!/bin/sh
set -eu
export CI=1
root="${KITCHEN_DERIVED:-$HOME/Library/Caches/Kitchen/DerivedData}/$1"
toolchain_versions=$(set -e; xcodebuild -version; uname -m; node --version; npm --version; pod --version)
toolchain_hash=$(printf '%s' "$toolchain_versions" | shasum -a 256 | cut -c1-64)
derived="$root/$toolchain_hash"
products="${KITCHEN_ARTIFACTS:-$PWD/.products}"
mkdir -p "$derived"

npm ci --no-audit --no-fund --prefer-offline
stage=$(mktemp -d "${TMPDIR:-/tmp}/expo.XXXXXXXX")
trap 'rm -rf "$stage"' EXIT
npx --yes @expo/fingerprint@0.22.0 fingerprint:generate --platform ios > "$stage/fingerprint.json"
if ! fingerprint_hash=$(node -e '
 const fingerprint = JSON.parse(require("fs").readFileSync(0, "utf8"))
 if (typeof fingerprint.hash !== "string" || !fingerprint.hash.trim() || !Array.isArray(fingerprint.sources) || !fingerprint.sources.length)
   throw Error("empty or invalid Expo fingerprint, refusing to reuse native binaries")
 process.stdout.write(require("crypto").createHash("sha256").update(fingerprint.hash).digest("hex"))
' < "$stage/fingerprint.json"); then
  echo 'invalid Expo fingerprint' >&2
  exit 1
fi
case "$fingerprint_hash" in ''|*[!0-9a-f]*) echo 'invalid Expo fingerprint' >&2; exit 1;; esac
native_cache="$derived/native/$fingerprint_hash"
if [ -f "$native_cache/Kitchen.app/Info.plist" ]; then
  echo "Expo native cache hit $fingerprint_hash"
else
  echo "Expo native build $fingerprint_hash"
  if [ ! -d ios ]; then
   ./node_modules/.bin/expo prebuild --platform ios --no-install
  fi
  (cd ios && pod install)
  set -- ios/*.xcworkspace
  [ "$#" -eq 1 ] && [ -d "$1" ] || { echo "Expected a single Xcode workspace"; exit 1; }
  scheme=$(basename "$1" .xcworkspace)
  workspace=$1
  set --
  if [ -n "${KITCHEN_SWIFTPM:-}" ]; then
   set -- -clonedSourcePackagesDirPath "$KITCHEN_SWIFTPM/${derived##*/}" -packageCachePath "$KITCHEN_SWIFTPM/cache"
  fi
  xcodebuild "$@" -workspace "$workspace" -scheme "$scheme" -configuration Release -sdk iphonesimulator -destination 'generic/platform=iOS Simulator' -derivedDataPath "$derived" "BUILD_DIR=$products" CODE_SIGNING_ALLOWED=NO -quiet
  set -- "$products"/Release-iphonesimulator/*.app
  [ "$#" -eq 1 ] && [ -d "$1" ] || { echo "Expected a single simulator product"; exit 1; }
  test -f "$1/Info.plist"
  mkdir -p "$derived/native"
  staged_cache=$(mktemp -d "$derived/native/.staging.XXXXXXXX")
  trap 'rm -rf "$stage" "$staged_cache"' EXIT
  mv "$1" "$staged_cache/Kitchen.app"
  test ! -e "$native_cache"
  mv "$staged_cache" "$native_cache"
fi

npx --yes @expo/repack-app@0.10.4 --platform ios --source-app "$native_cache/Kitchen.app" \
  --js-bundle-only --embed-bundle-assets -o "$PWD/Kitchen.app" -w "$stage/repack" .
test -f Kitchen.app/Info.plist
