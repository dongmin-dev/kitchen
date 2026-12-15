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
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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

type Checkout struct {
	Dir      string
	Name     string
	Revision string
}

func committed(dir string) Checkout { return Checkout{dir, filepath.Base(dir), "HEAD"} }

type Build struct {
	Host      string
	Checkouts []Checkout
	Uploads   []string
	Command   []string
	Out       string
}

const buildStage = `set -eu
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
tar --ignore-zeros -xf -
`

func (build Build) inputNames() []string {
	var names []string
	for _, checkout := range build.Checkouts {
		names = append(names, checkout.Name)
	}
	for _, upload := range build.Uploads {
		names = append(names, filepath.Base(upload))
	}
	return names
}

func (build Build) validate() error {
	out := build.Out
	if len(build.Checkouts) == 0 || len(build.Command) == 0 || !validHost(build.Host) || (out != "" && (!filepath.IsLocal(out) || strings.HasPrefix(out, "-") || out == "." || filepath.Clean(out) != out)) {
		return errors.New("provide a build command and a relative artifact path")
	}
	names := build.inputNames()
	slices.Sort(names)
	if len(slices.Compact(names)) != len(names) {
		return errors.New("build inputs need distinct directory names")
	}
	return nil
}

func (build Build) script() string {
	var command, checkouts []string
	for _, arg := range build.Command {
		command = append(command, shellQuote(arg))
	}
	for _, checkout := range build.Checkouts {
		checkouts = append(checkouts, shellQuote(checkout.Name))
	}
	script := buildStage + `for checkout in ` + strings.Join(checkouts, " ") + `; do
 (cd "./$checkout" && git init -q && git add -f -A) >&2
done
cd ./` + checkouts[0] + `
`
	if build.Out == "" {
		return script + `(` + strings.Join(command, " ") + `) </dev/null`
	}
	return script + `(` + strings.Join(command, " ") + `) </dev/null >&2
test -e ` + shellQuote(build.Out) + `
COPYFILE_DISABLE=1 tar -cf - ` + shellQuote(build.Out)
}

func (build Build) pack(ctx context.Context, log io.Writer) (*os.File, error) {
	var archivers []*exec.Cmd
	for _, checkout := range build.Checkouts {
		archivers = append(archivers, newProcess(ctx, checkout.Dir, "git", "archive", "--format=tar", "--prefix="+checkout.Name+"/", checkout.Revision))
	}
	for _, upload := range build.Uploads {
		archivers = append(archivers, newProcess(ctx, filepath.Dir(upload), "tar", "-cf", "-", filepath.Base(upload)))
	}
	source, err := os.CreateTemp(stateDir(), "source-*.tar")
	if err != nil {
		return nil, err
	}
	for _, archiver := range archivers {
		archiver.Env = append(archiver.Env, "COPYFILE_DISABLE=1")
		archiver.Stdout = source
		archiver.Stderr = log
		if err = archiver.Run(); err != nil {
			break
		}
	}
	if err == nil {
		_, err = source.Seek(0, io.SeekStart)
	}
	if err != nil {
		source.Close()
		os.Remove(source.Name())
		return nil, fmt.Errorf("build inputs: %w", err)
	}
	return source, nil
}

func (build Build) receive(ctx context.Context, archive *os.File, dest string, log io.Writer) error {
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	unpack := newProcess(ctx, dest, "tar", "-xf", "-")
	unpack.Stdin = archive
	unpack.Stderr = log
	if err := unpack.Run(); err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(dest, build.Out))
	if err != nil {
		return err
	}
	real, err := filepath.EvalSymlinks(dest)
	if err != nil || !within(real, resolved) {
		return errors.New("invalid returned build path")
	}
	return nil
}

func (build Build) run(ctx context.Context, dest string, stdout, log io.Writer) error {
	if err := build.validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir(), 0700); err != nil {
		return err
	}
	lock, err := acquireLock(ctx, "builder-"+build.Host)
	if err != nil {
		return err
	}
	defer lock.Close()
	source, err := build.pack(ctx, log)
	if err != nil {
		return err
	}
	defer os.Remove(source.Name())
	defer source.Close()
	remote := newProcess(ctx, build.Checkouts[0].Dir, buildShell(build.Host, build.script())...)
	remote.Stdin = source
	remote.Stderr = log
	if build.Out == "" {
		remote.Stdout = stdout
		if err = remote.Run(); err != nil {
			return fmt.Errorf("build failed: %w", err)
		}
		return nil
	}
	archive, err := os.CreateTemp(stateDir(), "artifact-*.tar")
	if err != nil {
		return err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	remote.Stdout = archive
	if err = remote.Run(); err != nil {
		return fmt.Errorf("build failed: %w", err)
	}
	return build.receive(ctx, archive, dest, log)
}

func worktreeSnapshot(ctx context.Context, dir string) (string, error) {
	scratch, err := os.MkdirTemp("", "kitchen-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(scratch)
	var tree string
	for _, args := range [][]string{{"read-tree", "HEAD"}, {"add", "-A"}, {"write-tree"}} {
		cmd := newProcess(ctx, dir, append([]string{"git"}, args...)...)
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+filepath.Join(scratch, "index"))
		cmd.Stderr = os.Stderr
		output, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("git %s: %w", args[0], err)
		}
		tree = strings.TrimSpace(string(output))
	}
	return tree, nil
}

func checkoutsBeside(dir string) ([]Checkout, error) {
	parent := filepath.Dir(dir)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return nil, err
	}
	var beside []Checkout
	for _, entry := range entries {
		path := filepath.Join(parent, entry.Name())
		if path == dir || !entry.IsDir() || !validMemberName(entry.Name()) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
			beside = append(beside, committed(path))
		}
	}
	return beside, nil
}

func buildCLI(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("build", flag.ContinueOnError)
	initial, err := defaultBuildHost()
	if err != nil {
		return err
	}
	host := flags.String("host", initial, "SSH builder (empty for this machine)")
	out := flags.String("out", "", "relative path in the built repository to bring back")
	worktree := flags.Bool("worktree", false, "send tracked changes and new unignored files instead of the committed HEAD")
	siblings := flags.Bool("siblings", false, "also send the committed HEAD of each Git checkout beside this one as ../NAME")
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
	build := Build{Host: *host, Checkouts: []Checkout{committed(dir)}, Command: flags.Args(), Out: *out}
	if *worktree {
		if build.Checkouts[0].Revision, err = worktreeSnapshot(ctx, dir); err != nil {
			return err
		}
	} else if err = requirePristine(ctx, dir, head); err != nil {
		return errors.New("kitchen build uses committed HEAD, commit tracked changes first or pass --worktree")
	}
	if *siblings {
		beside, err := checkoutsBeside(dir)
		if err != nil {
			return err
		}
		build.Checkouts = append(build.Checkouts, beside...)
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Minute)
	defer cancel()
	if *out == "" {
		return build.run(ctx, "", os.Stdout, os.Stderr)
	}
	base := filepath.Join(stateDir(), "artifacts")
	if err = os.MkdirAll(base, 0700); err != nil {
		return err
	}
	dest, err := os.MkdirTemp(base, "build-")
	if err != nil {
		return err
	}
	if err = build.run(ctx, dest, nil, os.Stderr); err != nil {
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

const expoFingerprintScript = `set -eu
export CI=1
npm ci --no-audit --no-fund --prefer-offline >&2
npx --yes @expo/fingerprint@0.22.0 fingerprint:generate --platform ios`

const expoRepackScript = `set -eu
export CI=1
npm ci --no-audit --no-fund --prefer-offline
npx --yes @expo/repack-app@0.10.4 --platform ios --source-app "$PWD/../Kitchen.app" --js-bundle-only --embed-bundle-assets -o "$PWD/Kitchen.app" -w "$PWD/../repack" .`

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

func (build ExpoBuild) onBuilder(script string, args ...string) Build {
	return Build{Host: build.Config.BuildHost, Checkouts: []Checkout{{build.checkout, "checkout", "HEAD"}}, Command: append([]string{"sh", "-c", script}, args...)}
}

func (build ExpoBuild) nativeFingerprint(ctx context.Context) (string, error) {
	var output strings.Builder
	if err := build.onBuilder(expoFingerprintScript).run(ctx, "", &output, build.output); err != nil {
		return "", err
	}
	var fingerprint struct {
		Hash    string
		Sources []json.RawMessage
	}
	if json.Unmarshal([]byte(output.String()), &fingerprint) != nil || fingerprint.Hash == "" || len(fingerprint.Sources) == 0 {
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
	native := build.onBuilder(expoBuildScript, "native", cacheKey(build.Dir, build.Config.BuildHost, toolchain))
	native.Out = "Kitchen.app"
	if err = native.run(ctx, staging, nil, build.output); err != nil {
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
	repack := build.onBuilder(expoRepackScript)
	repack.Uploads = []string{nativeApp}
	repack.Out = "Kitchen.app"
	err = repack.run(ctx, repacked, nil, build.output)
	if err == nil {
		_, err = os.Stat(filepath.Join(app, "Info.plist"))
	}
	if err != nil {
		os.RemoveAll(repacked)
		return "", err
	}
	return app, nil
}
