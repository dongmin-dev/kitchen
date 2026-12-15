package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var sshHostPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.@-]*$`)

func defaultBuildHost() (string, error) {
	if value, ok := os.LookupEnv("KITCHEN_BUILD_HOST"); ok {
		return value, nil
	}
	path := filepath.Join(stateDir(), "build-host")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	host := strings.TrimSpace(string(data))
	if host == "" || !validHost(host) {
		return "", fmt.Errorf("expected one SSH host in %s", path)
	}
	return host, nil
}

func validHost(host string) bool   { return host == "" || sshHostPattern.MatchString(host) }
func shellQuote(arg string) string { return "'" + strings.ReplaceAll(arg, "'", "'\\''") + "'" }
func buildShell(host, script string) []string {
	if host == "" {
		return []string{"/bin/sh", "-c", script}
	}
	return remoteShell(host, "build", script)
}
func buildAndUnpack(ctx context.Context, dir, host string, args []string, out, dest string, log io.Writer) error {
	if len(args) == 0 || !validHost(host) || !filepath.IsLocal(out) || strings.HasPrefix(out, "-") || out == "." || filepath.Clean(out) != out {
		return errors.New("provide a build command and a relative artifact path")
	}
	var words []string
	for _, arg := range args {
		words = append(words, shellQuote(arg))
	}
	script := `set -eu
umask 077
work=${TMPDIR:-/tmp}
if [ -n "${KITCHEN_SSD:-}" ]; then work="$KITCHEN_SSD/work"; fi
stage=$(mktemp -d "$work/kitchen-build.XXXXXXXX")
cleanup() {
 rm -rf "$stage"
 if [ -n "${scratch:-}" ]; then rm -rf "$scratch"; fi
 if [ -n "${products:-}" ]; then rm -rf "$products"; fi
}
scratch= products=
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
if [ -n "${KITCHEN_SSD:-}" ]; then
 scratch=$(mktemp -d "$KITCHEN_SSD/tmp/run.XXXXXXXX")
 # The remote lock spans the build. Use a stable products path so Xcode
 # can reconcile its build database between runs with the same DerivedData.
 mkdir "$KITCHEN_SSD/artifacts/current" || { echo "Check leftover artifacts/current on the builder" >&2; exit 1; }
 products="$KITCHEN_SSD/artifacts/current"
 export TMPDIR="$scratch/" TMP="$scratch" TEMP="$scratch" KITCHEN_ARTIFACTS="$products"
 export XDG_CACHE_HOME="$scratch/cache" PYTHONPYCACHEPREFIX="$scratch/pycache" EXPO_HOME="$scratch/expo"
 export CFFIXED_USER_HOME="$scratch/User" SWIFTPM_MODULECACHE_OVERRIDE="$KITCHEN_DERIVED/SwiftModuleCache.noindex"
 mkdir -p "$CFFIXED_USER_HOME"
fi
cd "$stage"
tar -xf -
git init -q >&2
git add -f -A >&2
(` + strings.Join(words, " ") + `) </dev/null >&2
test -e ` + shellQuote(out) + `
COPYFILE_DISABLE=1 tar -cf - ` + shellQuote(out)
	source := newProcess(ctx, dir, "git", "archive", "--format=tar", "HEAD")
	source.Stderr = log
	run := newProcess(ctx, dir, buildShell(host, script)...)
	run.Stderr = log
	input, err := source.StdoutPipe()
	if err != nil {
		return err
	}
	defer input.Close()
	run.Stdin = input
	archive, err := os.CreateTemp(stateDir(), "artifact-*.tar")
	if err != nil {
		return err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	run.Stdout = archive
	if err = source.Start(); err != nil {
		return err
	}
	runErr := run.Run()
	input.Close()
	if err = errors.Join(runErr, source.Wait()); err != nil {
		return fmt.Errorf("build failed: %w", err)
	}
	if _, err = archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	unpack := newProcess(ctx, dest, "tar", "-xf", "-")
	unpack.Stdin = archive
	unpack.Stderr = log
	return unpack.Run()
}

func buildArtifact(ctx context.Context, dir, host string, args []string, out, dest string, log io.Writer) error {
	if err := os.MkdirAll(stateDir(), 0700); err != nil {
		return err
	}
	lock, err := acquireLock(ctx, "builder-"+host)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = buildAndUnpack(ctx, dir, host, args, out, dest, log); err != nil {
		return err
	}
	path := filepath.Join(dest, out)
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	real, err := filepath.EvalSymlinks(dest)
	if err != nil || !within(real, resolved) {
		return errors.New("invalid returned build path")
	}
	return nil
}
func buildCLI(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("build", flag.ContinueOnError)
	initial, err := defaultBuildHost()
	if err != nil {
		return err
	}
	host := flags.String("host", initial, "SSH builder (empty for this machine)")
	out := flags.String("out", "", "relative output path in the built repository")
	if err := flags.Parse(args); err != nil {
		return err
	}
	dir, err := git(ctx, ".", "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	head, err := git(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if err = requirePristine(ctx, dir, head); err != nil {
		return errors.New("kitchen build uses committed HEAD, commit tracked changes first")
	}
	base := filepath.Join(stateDir(), "artifacts")
	if err = os.MkdirAll(base, 0700); err != nil {
		return err
	}
	dest, err := os.MkdirTemp(base, "build-")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Minute)
	defer cancel()
	if err = buildArtifact(ctx, dir, *host, flags.Args(), *out, dest, os.Stderr); err != nil {
		os.RemoveAll(dest)
		return err
	}
	fmt.Println(filepath.Join(dest, *out))
	return nil
}

func isExpo(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return false
	}
	var manifest struct{ Dependencies, DevDependencies map[string]string }
	return json.Unmarshal(data, &manifest) == nil && (manifest.Dependencies["expo"] != "" || manifest.DevDependencies["expo"] != "")
}

const expoBuildScript = `set -eu
export CI=1
derived="${KITCHEN_DERIVED:-$HOME/Library/Caches/Kitchen/DerivedData}/$1"
products="${KITCHEN_ARTIFACTS:-$PWD/.products}"
mkdir -p "$derived"
npm ci --no-audit --no-fund --prefer-offline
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
mv "$1" Kitchen.app`

const toolchainProbe = "set -e; xcodebuild -version; uname -m; node --version; npm --version; pod --version"

type ExpoBuild struct {
	Target
	checkout string
	output   *os.File
}

func (target Target) expoSimulatorApp(ctx context.Context, dir string) (string, error) {
	output, err := os.CreateTemp(target.dir, "expo-*.log")
	if err != nil {
		return "", err
	}
	defer output.Close()
	app, err := ExpoBuild{target, dir, output}.simulatorApp(ctx)
	if err != nil {
		return "", fmt.Errorf("Expo simulator build: %w (see %s)", err, output.Name())
	}
	return app, nil
}

func (build ExpoBuild) simulatorApp(ctx context.Context) (string, error) {
	if _, err := os.Stat(filepath.Join(build.checkout, "package-lock.json")); err != nil {
		return "", errors.New("Expo automatic builds require package-lock.json")
	}
	if err := build.logged(ctx, "npm", "ci", "--no-audit", "--no-fund", "--prefer-offline"); err != nil {
		return "", err
	}
	fingerprint, err := build.nativeFingerprint(ctx)
	if err != nil {
		return "", err
	}
	toolchain, err := build.toolchain(ctx)
	if err != nil {
		return "", err
	}
	nativeApp, err := build.nativeApp(ctx, fingerprint, toolchain)
	if err != nil {
		return "", err
	}
	return build.repackWithCurrentBundle(ctx, nativeApp)
}

func (build ExpoBuild) logged(ctx context.Context, args ...string) error {
	cmd := newProcess(ctx, build.checkout, args...)
	cmd.Stdout = build.output
	cmd.Stderr = build.output
	cmd.Env = append(cmd.Env, "CI=1")
	return cmd.Run()
}

func (build ExpoBuild) nativeFingerprint(ctx context.Context) (string, error) {
	output, err := runCommand(ctx, build.checkout, "npx", "--yes", "@expo/fingerprint@0.22.0", "fingerprint:generate", "--platform", "ios")
	if err != nil {
		return "", err
	}
	var fingerprint struct {
		Hash    string
		Sources []json.RawMessage
	}
	if json.Unmarshal([]byte(output), &fingerprint) != nil || fingerprint.Hash == "" || len(fingerprint.Sources) == 0 {
		return "", errors.New("empty or invalid Expo fingerprint, refusing to reuse native binaries")
	}
	return fingerprint.Hash, nil
}

func (build ExpoBuild) toolchain(ctx context.Context) (string, error) {
	var versions strings.Builder
	probe := newProcess(ctx, build.checkout, buildShell(build.Config.BuildHost, toolchainProbe)...)
	probe.Stdout = &versions
	probe.Stderr = build.output
	err := probe.Run()
	return versions.String(), err
}

func cacheKey(parts ...string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(toJSON(parts))))
}

func (build ExpoBuild) nativeApp(ctx context.Context, fingerprint, toolchain string) (string, error) {
	key := cacheKey(build.Dir, build.Config.BuildHost, fingerprint, toolchain, expoBuildScript)
	cache := filepath.Join(stateDir(), "cache", "expo")
	if err := os.MkdirAll(cache, 0700); err != nil {
		return "", err
	}
	cached := filepath.Join(cache, key)
	cachedApp := filepath.Join(cached, "Kitchen.app")
	_, err := os.Stat(filepath.Join(cachedApp, "Info.plist"))
	if err == nil {
		fmt.Println("  Expo · native cache hit", key[:12])
		return cachedApp, nil
	}
	if !os.IsNotExist(err) {
		return "", err
	}
	fmt.Println("  Expo · native build", key[:12])
	staging, err := os.MkdirTemp(cache, "native-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	derivedData := cacheKey(build.Dir, build.Config.BuildHost, toolchain)
	if err = buildArtifact(ctx, build.checkout, build.Config.BuildHost, []string{"sh", "-c", expoBuildScript, "native", derivedData}, "Kitchen.app", staging, build.output); err != nil {
		return "", err
	}
	if _, err = os.Stat(filepath.Join(staging, "Kitchen.app", "Info.plist")); err != nil {
		return "", err
	}
	return cachedApp, os.Rename(staging, cached)
}

func (build ExpoBuild) repackWithCurrentBundle(ctx context.Context, nativeApp string) (string, error) {
	repacked, err := os.MkdirTemp(build.dir, "repacked-")
	if err != nil {
		return "", err
	}
	app := filepath.Join(repacked, "Kitchen.app")
	err = build.logged(ctx, "npx", "--yes", "@expo/repack-app@0.10.4", "--platform", "ios", "--source-app", nativeApp, "--js-bundle-only", "--embed-bundle-assets", "-o", app, "-w", filepath.Join(repacked, "stage"), ".")
	if err == nil {
		_, err = os.Stat(filepath.Join(app, "Info.plist"))
	}
	if err != nil {
		os.RemoveAll(repacked)
		return "", err
	}
	return app, nil
}
