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

var sshName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.@-]*$`)

// Resolve a per-user SSH destination, never a repository-provided default.
// A broken configuration must not silently move a build to another machine.
func defaultBuildHost() (string, error) {
	if value, ok := os.LookupEnv("KITCHEN_BUILD_HOST"); ok {
		return value, nil
	}
	path := filepath.Join(root(), "build-host")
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

func validHost(host string) bool { return host == "" || sshName.MatchString(host) }
func quote(arg string) string    { return "'" + strings.ReplaceAll(arg, "'", "'\\''") + "'" }
func buildShell(host, script string) []string {
	if host == "" {
		return []string{"/bin/sh", "-c", script}
	}
	return remoteShell(host, "build", script)
}
func buildCommand(ctx context.Context, dir, host string, args []string, out, dest string, log io.Writer) error {
	if len(args) == 0 || !validHost(host) || !filepath.IsLocal(out) || strings.HasPrefix(out, "-") || out == "." || filepath.Clean(out) != out {
		return errors.New("provide a build command and a relative artifact path")
	}
	var words []string
	for _, arg := range args {
		words = append(words, quote(arg))
	}
	// Only the committed tree crosses the SSH boundary. No shell input from
	// filenames, config, or the repository is interpolated into the runner.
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
test -e ` + quote(out) + `
COPYFILE_DISABLE=1 tar -cf - ` + quote(out)
	source := process(ctx, dir, "git", "archive", "--format=tar", "HEAD")
	source.Stderr = log
	run := process(ctx, dir, buildShell(host, script)...)
	run.Stderr = log
	input, e := source.StdoutPipe()
	if e != nil {
		return e
	}
	defer input.Close()
	run.Stdin = input
	archive, e := os.CreateTemp(root(), "artifact-*.tar")
	if e != nil {
		return e
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	run.Stdout = archive
	if e = source.Start(); e != nil {
		return e
	}
	runErr := run.Run()
	input.Close()
	if e = errors.Join(runErr, source.Wait()); e != nil {
		return fmt.Errorf("build failed: %w", e)
	}
	if _, e = archive.Seek(0, io.SeekStart); e != nil {
		return e
	}
	unpack := process(ctx, dest, "tar", "-xf", "-")
	unpack.Stdin = archive
	unpack.Stderr = log
	return unpack.Run()
}

func artifact(ctx context.Context, dir, host string, args []string, out, dest string, log io.Writer) error {
	if e := os.MkdirAll(root(), 0700); e != nil {
		return e
	}
	lock, e := resourceLock(ctx, "builder-"+host)
	if e != nil {
		return e
	}
	defer lock.Close()
	if e = buildCommand(ctx, dir, host, args, out, dest, log); e != nil {
		return e
	}
	path := filepath.Join(dest, out)
	resolved, e := filepath.EvalSymlinks(path)
	if e != nil {
		return e
	}
	real, e := filepath.EvalSymlinks(dest)
	if e != nil || !within(real, resolved) {
		return errors.New("invalid returned build path")
	}
	return nil
}
func buildCLI(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	initial, err := defaultBuildHost()
	if err != nil {
		return err
	}
	host := fs.String("host", initial, "SSH builder (empty for this machine)")
	out := fs.String("out", "", "relative output path in the built repository")
	if e := fs.Parse(args); e != nil {
		return e
	}
	dir, e := git(ctx, ".", "rev-parse", "--show-toplevel")
	if e != nil {
		return e
	}
	head, e := git(ctx, dir, "rev-parse", "HEAD")
	if e != nil {
		return e
	}
	if e = pristine(ctx, dir, head); e != nil {
		return errors.New("kitchen build uses committed HEAD, commit tracked changes first")
	}
	base := filepath.Join(root(), "artifacts")
	if e = os.MkdirAll(base, 0700); e != nil {
		return e
	}
	dest, e := os.MkdirTemp(base, "build-")
	if e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Minute)
	defer cancel()
	if e = artifact(ctx, dir, *host, fs.Args(), *out, dest, os.Stderr); e != nil {
		os.RemoveAll(dest)
		return e
	}
	fmt.Println(filepath.Join(dest, *out))
	return nil
}

func isExpo(dir string) bool {
	b, e := os.ReadFile(filepath.Join(dir, "package.json"))
	if e != nil {
		return false
	}
	var p struct{ Dependencies, DevDependencies map[string]string }
	return json.Unmarshal(b, &p) == nil && (p.Dependencies["expo"] != "" || p.DevDependencies["expo"] != "")
}

const nativeScript = `set -eu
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

func (j *Job) expo(ctx context.Context, dir string) (string, error) {
	log, e := os.CreateTemp(j.dir, "expo-*.log")
	if e != nil {
		return "", e
	}
	defer log.Close()
	fail := func(e error) (string, error) {
		return "", fmt.Errorf("Expo simulator build: %w (see %s)", e, log.Name())
	}
	run := func(args ...string) error {
		cmd := process(ctx, dir, args...)
		cmd.Stdout = log
		cmd.Stderr = log
		cmd.Env = append(cmd.Env, "CI=1")
		return cmd.Run()
	}
	if _, e = os.Stat(filepath.Join(dir, "package-lock.json")); e != nil {
		return fail(errors.New("Expo automatic builds require package-lock.json"))
	}
	if e = run("npm", "ci", "--no-audit", "--no-fund", "--prefer-offline"); e != nil {
		return fail(e)
	}
	fingerprint, e := command(ctx, dir, "npx", "--yes", "@expo/fingerprint@0.22.0", "fingerprint:generate", "--platform", "ios")
	if e != nil {
		return fail(e)
	}
	var fp struct {
		Hash    string
		Sources []json.RawMessage
	}
	if json.Unmarshal([]byte(fingerprint), &fp) != nil || fp.Hash == "" || len(fp.Sources) == 0 {
		return fail(errors.New("empty or invalid Expo fingerprint, refusing to reuse native binaries"))
	}
	var info strings.Builder
	probe := process(ctx, dir, buildShell(j.Config.BuildHost, toolchainProbe)...)
	probe.Stdout = &info
	probe.Stderr = log
	if e = probe.Run(); e != nil {
		return fail(e)
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(stringify([]string{j.Repo, j.Config.BuildHost, fp.Hash, info.String(), nativeScript}))))
	apps := filepath.Join(root(), "cache", "expo")
	if e = os.MkdirAll(apps, 0700); e != nil {
		return fail(e)
	}
	base := filepath.Join(apps, key)
	src := filepath.Join(base, "Kitchen.app")
	if _, e = os.Stat(filepath.Join(src, "Info.plist")); os.IsNotExist(e) {
		fmt.Println("  Expo · native build", key[:12])
		staging, e := os.MkdirTemp(apps, "native-")
		if e != nil {
			return fail(e)
		}
		defer os.RemoveAll(staging)
		derivedKey := fmt.Sprintf("%x", sha256.Sum256([]byte(stringify([]string{j.Repo, j.Config.BuildHost, info.String()}))))
		if e = artifact(ctx, dir, j.Config.BuildHost, []string{"sh", "-c", nativeScript, "native", derivedKey}, "Kitchen.app", staging, log); e != nil {
			return fail(e)
		}
		if _, e = os.Stat(filepath.Join(staging, "Kitchen.app", "Info.plist")); e != nil {
			return fail(e)
		}
		if e = os.Rename(staging, base); e != nil {
			return fail(e)
		}
	} else if e != nil {
		return fail(e)
	} else {
		fmt.Println("  Expo · native cache hit", key[:12])
	}
	dest, e := os.MkdirTemp(j.dir, "repacked-")
	if e != nil {
		return fail(e)
	}
	app := filepath.Join(dest, "Kitchen.app")
	if e = run("npx", "--yes", "@expo/repack-app@0.10.4", "--platform", "ios", "--source-app", src, "--js-bundle-only", "--embed-bundle-assets", "-o", app, "-w", filepath.Join(dest, "stage"), "."); e != nil {
		os.RemoveAll(dest)
		return fail(e)
	}
	if _, e = os.Stat(filepath.Join(app, "Info.plist")); e != nil {
		os.RemoveAll(dest)
		return fail(e)
	}
	return app, nil
}
