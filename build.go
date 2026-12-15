package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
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

type buildJob struct {
	dir, host      string
	args           []string
	workspace      *buildWorkspace
	out, dest      string
	stdout, stderr io.Writer
}

func (job buildJob) run(ctx context.Context) error {
	if len(job.args) == 0 || !validHost(job.host) || (job.out != "" && (!filepath.IsLocal(job.out) || strings.HasPrefix(job.out, "-") || job.out == "." || filepath.Clean(job.out) != job.out || job.dest == "")) {
		return errors.New("provide a build command and a relative artifact path")
	}
	if err := os.MkdirAll(stateDir(), 0700); err != nil {
		return err
	}
	lock, err := acquireLock(ctx, "builder-"+job.host)
	if err != nil {
		return err
	}
	defer lock.Close()
	setup := "tar -xf -\ngit init -q >&2\ngit add -f -A >&2\n"
	source := newProcess(ctx, job.dir, "git", "archive", "--format=tar", "HEAD")
	if job.workspace != nil {
		temp, err := os.MkdirTemp(stateDir(), "snapshot-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(temp)
		setup, err = job.workspace.pack(ctx, temp)
		if err != nil {
			return err
		}
		source = newProcess(ctx, temp, "tar", "-cf", "-", ".")
		source.Env = append(source.Env, "COPYFILE_DISABLE=1")
	}
	// Both processes run concurrently and the caller can supply one
	// non-thread-safe writer for stdout and stderr.
	var sourceErrors bytes.Buffer
	source.Stderr = &sourceErrors
	var words []string
	for _, arg := range job.args {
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
` + setup + "(" + strings.Join(words, " ") + ") </dev/null"
	if job.out != "" {
		script += " >&2\ntest -e " + shellQuote(job.out) + "\nCOPYFILE_DISABLE=1 tar -cf - " + shellQuote(job.out)
	}
	run := newProcess(ctx, job.dir, buildShell(job.host, script)...)
	run.Stdout, run.Stderr = job.stdout, job.stderr
	input, err := source.StdoutPipe()
	if err != nil {
		return err
	}
	defer input.Close()
	run.Stdin = input
	var archive *os.File
	if job.out != "" {
		archive, err = os.CreateTemp(stateDir(), "artifact-*.tar")
		if err != nil {
			return err
		}
		defer os.Remove(archive.Name())
		defer archive.Close()
		run.Stdout = archive
	}
	if err = source.Start(); err != nil {
		return err
	}
	runErr := run.Run()
	input.Close()
	err = errors.Join(runErr, source.Wait())
	if job.stderr != nil && sourceErrors.Len() != 0 {
		_, _ = job.stderr.Write(sourceErrors.Bytes())
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("build on %s failed: %w", buildHostLabel(job.host), err)
	}
	if archive == nil {
		return nil
	}
	if _, err = archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	unpack := newProcess(ctx, job.dest, "tar", "-xf", "-")
	unpack.Stdin = archive
	unpack.Stderr = job.stderr
	if err = unpack.Run(); err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(job.dest, job.out))
	if err != nil {
		return err
	}
	real, err := filepath.EvalSymlinks(job.dest)
	if err != nil || !within(real, resolved) {
		return errors.New("invalid returned build path")
	}
	return nil
}

func buildHostLabel(host string) string {
	if host == "" {
		return "this machine"
	}
	return host
}

func buildCLI(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("build", flag.ContinueOnError)
	initial, err := defaultBuildHost()
	if err != nil {
		return err
	}
	host := flags.String("host", initial, "SSH builder (empty for this machine)")
	out := flags.String("out", "", "relative artifact to return, omit to stream output")
	working := flags.Bool("worktree", false, "include edits and non-ignored new files in this repository")
	if err := flags.Parse(args); err != nil {
		return err
	}
	dir, err := git(ctx, ".", "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	job := buildJob{dir: dir, host: *host, args: flags.Args(), out: *out, stdout: os.Stdout, stderr: os.Stderr}
	if *working {
		if !filepath.IsAbs(stateDir()) || within(dir, stateDir()) {
			return errors.New("use an absolute KITCHEN_STATE_DIR outside the worktree")
		}
		job.workspace = &buildWorkspace{root: dir, cwd: ".", repos: []string{""}}
	} else {
		head, err := git(ctx, dir, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		if err = requirePristine(ctx, dir, head); err != nil {
			return errors.New("kitchen build uses committed HEAD, commit tracked changes first or use --worktree")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Minute)
	defer cancel()
	return job.execute(ctx, filepath.Join(stateDir(), "artifacts"))
}

func (job buildJob) execute(ctx context.Context, base string) error {
	if job.out == "" {
		return job.run(ctx)
	}
	if err := os.MkdirAll(base, 0700); err != nil {
		return err
	}
	dest, err := os.MkdirTemp(base, "build-")
	if err != nil {
		return err
	}
	job.dest = dest
	if err = job.run(ctx); err != nil {
		os.RemoveAll(dest)
		return err
	}
	fmt.Fprintln(job.stdout, filepath.Join(dest, job.out))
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

const toolchainProbe = "set -e; xcodebuild -version; uname -m; node --version; npm --version; pod --version"

//go:embed expo.sh
var expoBuildScript string

func (target Target) expoSimulatorApp(ctx context.Context, dir string) (string, error) {
	if _, err := os.Stat(filepath.Join(dir, "package-lock.json")); err != nil {
		return "", errors.New("Expo automatic builds require package-lock.json")
	}
	output, err := os.CreateTemp(target.dir, "expo-*.log")
	if err != nil {
		return "", err
	}
	defer output.Close()
	host := target.Config.BuildHost
	fmt.Println("  Expo ·", buildHostLabel(host), "·", output.Name())
	fmt.Fprintln(output, "Kitchen build host:", buildHostLabel(host))
	dest, err := os.MkdirTemp(target.dir, "repacked-")
	if err != nil {
		return "", err
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(toJSON([]string{target.Dir, host, expoBuildScript}))))
	args := []string{"sh", "-c", expoBuildScript, "expo", key}
	app := filepath.Join(dest, "Kitchen.app")
	start := time.Now()
	job := buildJob{dir: dir, host: host, args: args, out: "Kitchen.app", dest: dest, stderr: output}
	if target.Name != "" {
		var ws buildWorkspace
		ws, err = target.buildWorkspace(ctx, dir)
		job.workspace = &ws
	}
	if err == nil {
		err = job.run(ctx)
	}
	if err == nil {
		_, err = os.Stat(filepath.Join(app, "Info.plist"))
	}
	target.recordBuild(start, "expo-ios", target.Name, err)
	if err != nil {
		os.RemoveAll(dest)
		return "", fmt.Errorf("Expo simulator build on %s: %w (see %s)", buildHostLabel(host), err, output.Name())
	}
	return app, nil
}
