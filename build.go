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
	"os/exec"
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
	artifactPath   string
	destinationDir string
	stdout, stderr io.Writer
}

func (job buildJob) validArtifactPath() bool {
	path := job.artifactPath
	if path == "" {
		return true
	}
	return job.destinationDir != "" && filepath.IsLocal(path) && !strings.HasPrefix(path, "-") && path != "." && filepath.Clean(path) == path
}

func (job buildJob) run(ctx context.Context) error {
	if len(job.args) == 0 || !validHost(job.host) || !job.validArtifactPath() {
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
		snapshotDir, err := os.MkdirTemp(stateDir(), "snapshot-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(snapshotDir)
		setup, err = job.workspace.pack(ctx, snapshotDir)
		if err != nil {
			return err
		}
		source = newProcess(ctx, snapshotDir, "tar", "-cf", "-", ".")
		source.Env = append(source.Env, "COPYFILE_DISABLE=1")
	}
	builder := newProcess(ctx, job.dir, buildShell(job.host, job.script(setup))...)
	builder.Stdout, builder.Stderr = job.stdout, job.stderr
	if job.artifactPath == "" {
		return job.streamBuild(ctx, source, builder)
	}
	archive, err := os.CreateTemp(stateDir(), "artifact-*.tar")
	if err != nil {
		return err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	builder.Stdout = archive
	if err := job.streamBuild(ctx, source, builder); err != nil {
		return err
	}
	return job.unpackArtifact(ctx, archive)
}

func (job buildJob) script(setup string) string {
	var quotedArgs []string
	for _, arg := range job.args {
		quotedArgs = append(quotedArgs, shellQuote(arg))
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
 mkdir "$KITCHEN_SSD/artifacts/current" || { echo "Check leftover artifacts/current on the builder" >&2; exit 1; }
 products="$KITCHEN_SSD/artifacts/current"
 export TMPDIR="$scratch/" TMP="$scratch" TEMP="$scratch" KITCHEN_ARTIFACTS="$products"
 export XDG_CACHE_HOME="$scratch/cache" PYTHONPYCACHEPREFIX="$scratch/pycache" EXPO_HOME="$scratch/expo"
 export CFFIXED_USER_HOME="$scratch/User" SWIFTPM_MODULECACHE_OVERRIDE="$KITCHEN_DERIVED/SwiftModuleCache.noindex"
 mkdir -p "$CFFIXED_USER_HOME"
fi
cd "$stage"
` + setup + "(" + strings.Join(quotedArgs, " ") + ") </dev/null"
	if job.artifactPath != "" {
		script += " >&2\ntest -e " + shellQuote(job.artifactPath) + "\nCOPYFILE_DISABLE=1 tar -cf - " + shellQuote(job.artifactPath)
	}
	return script
}

func (job buildJob) streamBuild(ctx context.Context, source, builder *exec.Cmd) error {
	var bufferedSourceErrors bytes.Buffer
	source.Stderr = &bufferedSourceErrors
	input, err := source.StdoutPipe()
	if err != nil {
		return err
	}
	builder.Stdin = input
	if err = source.Start(); err != nil {
		input.Close()
		return err
	}
	buildErr := builder.Run()
	input.Close()
	err = errors.Join(buildErr, source.Wait())
	if job.stderr != nil && bufferedSourceErrors.Len() != 0 {
		_, _ = job.stderr.Write(bufferedSourceErrors.Bytes())
	}
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("build on %s failed: %w", buildHostLabel(job.host), err)
}

func (job buildJob) unpackArtifact(ctx context.Context, archive *os.File) error {
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	unpack := newProcess(ctx, job.destinationDir, "tar", "-xf", "-")
	unpack.Stdin = archive
	unpack.Stderr = job.stderr
	if err := unpack.Run(); err != nil {
		return err
	}
	resolvedArtifact, err := filepath.EvalSymlinks(filepath.Join(job.destinationDir, job.artifactPath))
	if err != nil {
		return err
	}
	resolvedDestination, err := filepath.EvalSymlinks(job.destinationDir)
	if err != nil || !within(resolvedDestination, resolvedArtifact) {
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
	artifactPath := flags.String("out", "", "relative artifact to return, omit to stream output")
	includeWorktree := flags.Bool("worktree", false, "include edits and non-ignored new files in this repository")
	if err := flags.Parse(args); err != nil {
		return err
	}
	dir, err := git(ctx, ".", "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	job := buildJob{
		dir: dir, host: *host, args: flags.Args(), artifactPath: *artifactPath,
		stdout: os.Stdout, stderr: os.Stderr,
	}
	if *includeWorktree {
		if !filepath.IsAbs(stateDir()) || within(dir, stateDir()) {
			return errors.New("use an absolute KITCHEN_STATE_DIR outside the worktree")
		}
		job.workspace = &buildWorkspace{root: dir, relativeDir: ".", checkoutNames: []string{""}}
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
	if job.artifactPath == "" {
		return job.run(ctx)
	}
	if err := os.MkdirAll(base, 0700); err != nil {
		return err
	}
	dest, err := os.MkdirTemp(base, "build-")
	if err != nil {
		return err
	}
	job.destinationDir = dest
	if err = job.run(ctx); err != nil {
		os.RemoveAll(dest)
		return err
	}
	fmt.Fprintln(job.stdout, filepath.Join(dest, job.artifactPath))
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
	cacheKey := fmt.Sprintf("%x", sha256.Sum256([]byte(toJSON([]string{target.Dir, host, expoBuildScript}))))
	args := []string{"sh", "-c", expoBuildScript, "expo", cacheKey}
	app := filepath.Join(dest, "Kitchen.app")
	start := time.Now()
	job := buildJob{
		dir: dir, host: host, args: args, stderr: output,
		artifactPath: "Kitchen.app", destinationDir: dest,
	}
	if target.Name != "" {
		var workspace buildWorkspace
		workspace, err = target.buildWorkspace(ctx, dir)
		job.workspace = &workspace
	}
	if err == nil {
		err = job.run(ctx)
	}
	if err == nil {
		_, err = os.Stat(filepath.Join(app, "Info.plist"))
	}
	target.recordBuild(start, "expo-ios", target.Name, err == nil)
	if err != nil {
		os.RemoveAll(dest)
		return "", fmt.Errorf("Expo simulator build on %s: %w (see %s)", buildHostLabel(host), err, output.Name())
	}
	return app, nil
}
