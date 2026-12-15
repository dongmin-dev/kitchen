#!/bin/sh
# Runs as one build, including fingerprinting and the final JS bundle.
set -eu
export CI=1
root="${KITCHEN_DERIVED:-$HOME/Library/Caches/Kitchen/DerivedData}/$1"
versions=$(set -e; xcodebuild -version; uname -m; node --version; npm --version; pod --version)
tools=$(printf '%s' "$versions" | shasum -a 256 | cut -c1-64)
derived="$root/$tools"
products="${KITCHEN_ARTIFACTS:-$PWD/.products}"
mkdir -p "$derived"

npm ci --no-audit --no-fund --prefer-offline
stage=$(mktemp -d "${TMPDIR:-/tmp}/expo.XXXXXXXX")
trap 'rm -rf "$stage"' EXIT
npx --yes @expo/fingerprint@0.22.0 fingerprint:generate --platform ios > "$stage/fingerprint.json"
if ! key=$(node -e '
 const fp = JSON.parse(require("fs").readFileSync(0, "utf8"))
 if (typeof fp.hash !== "string" || !fp.hash.trim() || !Array.isArray(fp.sources) || !fp.sources.length)
   throw Error("empty or invalid Expo fingerprint, refusing to reuse native binaries")
 process.stdout.write(require("crypto").createHash("sha256").update(fp.hash).digest("hex"))
' < "$stage/fingerprint.json"); then
  echo 'invalid Expo fingerprint' >&2
  exit 1
fi
case "$key" in ''|*[!0-9a-f]*) echo 'invalid Expo fingerprint' >&2; exit 1;; esac
cache="$derived/native/$key"
if [ -f "$cache/Kitchen.app/Info.plist" ]; then
  echo "Expo native cache hit $key"
else
  echo "Expo native build $key"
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
  temp=$(mktemp -d "$derived/native/.staging.XXXXXXXX")
  trap 'rm -rf "$stage" "$temp"' EXIT
  mv "$1" "$temp/Kitchen.app"
  test ! -e "$cache"
  mv "$temp" "$cache"
fi

npx --yes @expo/repack-app@0.10.4 --platform ios --source-app "$cache/Kitchen.app" \
  --js-bundle-only --embed-bundle-assets -o "$PWD/Kitchen.app" -w "$stage/repack" .
test -f Kitchen.app/Info.plist
