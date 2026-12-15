package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// These tools are scoped to agent shells. Never replace tools in the user's
// shell, the controller (which owns the simulator), or the SSH environment.
var buildTools = strings.Fields(`
    xcodebuild xcrun swift swiftc swift-build swift-test pod fastlane bundle rake
    cc c++ gcc g++ clang clang++ ld ar make gmake cmake ninja meson bazel bazelisk buck2
    pio platformio idf.py arduino-cli pip pip3 poetry
    npm npx yarn yarnpkg pnpm pnpx bun bunx deno corepack
    expo eas react-native next vite webpack esbuild rollup tsc turbo nx ng parcel
    go cargo rustc dotnet gradle mvn javac ant flutter dart mix zig
    buildctl xcodegen tuist ccache sccache gfortran tsx svelte-kit ngc
`)

func (run *Run) buildBin() string { return run.path("build-bin") }

func (run *Run) installBuildTools() error {
	if run.Config.BuildHost == "" || run.Plan.designOnly() {
		return nil
	}
	if !validHost(run.Config.BuildHost) {
		return errors.New("invalid build host")
	}
	return installBuildBin(run.buildBin(), run.Config.BuildHost, run.ID)
}

func chefBuildBin() string { return filepath.Join(stateDir(), "chef-build-bin") }

// Chef has no task checkout. Its shared entry points read the host and CLI
// from the session and use the committed snapshot rules of kitchen build.
func installBuildBin(bin, host, runID string) error {
	if strings.Contains(bin, ":") {
		return errors.New("the Kitchen state path cannot contain ':' for build routing")
	}
	if err := os.MkdirAll(bin, 0700); err != nil {
		return err
	}
	if info, err := os.Lstat(bin); err != nil || !info.IsDir() {
		return errors.New("invalid Kitchen build tools directory")
	}
	write := func(name, body string) error {
		path := filepath.Join(bin, name)
		tmp, err := os.CreateTemp(bin, ".new-")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		_, err = tmp.WriteString(body)
		if err = errors.Join(err, tmp.Chmod(0700), tmp.Close()); err != nil {
			return err
		}
		return os.Rename(tmp.Name(), path)
	}
	launcher := `#!/bin/sh
set -eu
tool=${0##*/}
if [ "$tool" = xcrun ]; then
  case "${1:-}" in simctl|devicectl|xctrace) exec /usr/bin/xcrun "$@";; esac
fi
`
	if runID == "" {
		launcher += `if [ "$tool" = kitchen-build ]; then
  exec "${KITCHEN_CLI:?}" build --host "${KITCHEN_BUILD_HOST:?}" "$@"
fi
exec "${KITCHEN_CLI:?}" build --host "${KITCHEN_BUILD_HOST:?}" -- "$tool" "$@"
`
	} else {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		launcher += "export KITCHEN_STATE_DIR=" + shellQuote(filepath.Dir(filepath.Dir(bin))) + "\n" +
			"exec " + shellQuote(exe) + " _build " + shellQuote(runID) + ` "$tool" "$@"
`
	}
	if err := write("kitchen-build", launcher); err != nil {
		return err
	}
	for _, name := range buildTools {
		path := filepath.Join(bin, name)
		if err := os.Symlink("kitchen-build", path); err != nil {
			if link, e := os.Readlink(path); e != nil || link != "kitchen-build" {
				return err
			}
		}
	}
	// macOS path_helper can put /usr/bin ahead of an injected PATH. Run
	// this after shell initialization, even for a non-interactive shell.
	init := ""
	if runID != "" {
		init = "export KITCHEN_BUILD_HOST=" + shellQuote(host) + "\n" +
			"export KITCHEN_BUILD_RUN=" + shellQuote(runID) + "\n" +
			"export KITCHEN_STATE_DIR=" + shellQuote(filepath.Dir(filepath.Dir(bin))) + "\n"
	}
	init += `export KITCHEN_BUILD=` + shellQuote(filepath.Join(bin, "kitchen-build")) + `
case "$PATH" in "${KITCHEN_BUILD%/*}":*) ;; *) export PATH="${KITCHEN_BUILD%/*}:$PATH" ;; esac
`
	init += buildShellFunctions()
	if err := write("init.sh", init); err != nil {
		return err
	}
	if err := write(".zshenv", init); err != nil {
		return err
	}
	if err := write(".zlogin", init); err != nil {
		return err
	}
	if runID == "" {
		return nil
	}
	return write("claude.json", toJSON(map[string]any{"env": buildEnvironment(bin, host, runID)}))
}

func buildEnvironment(bin, host, runID string) map[string]string {
	env := map[string]string{
		"ZDOTDIR": bin, "BASH_ENV": filepath.Join(bin, "init.sh"),
		"KITCHEN_BUILD_HOST": host, "KITCHEN_BUILD": filepath.Join(bin, "kitchen-build"),
		"PATH": bin + ":" + os.Getenv("PATH"),
	}
	if runID != "" {
		env["KITCHEN_BUILD_RUN"] = runID
		env["KITCHEN_STATE_DIR"] = filepath.Dir(filepath.Dir(bin))
	}
	return env
}

// A dispatch or resume can start a controller with an independent host.
// Do not let Chef's own shell wrappers reach that controller.
func leaveChefBuildShell() {
	bin := chefBuildBin()
	if os.Getenv("KITCHEN_BUILD") != filepath.Join(bin, "kitchen-build") {
		return
	}
	for key, value := range map[string]string{"ZDOTDIR": bin, "BASH_ENV": filepath.Join(bin, "init.sh")} {
		if os.Getenv(key) == value {
			_ = os.Unsetenv(key)
		}
	}
	_ = os.Unsetenv("KITCHEN_BUILD")
	path := slices.DeleteFunc(filepath.SplitList(os.Getenv("PATH")), func(dir string) bool { return dir == bin })
	_ = os.Setenv("PATH", strings.Join(path, string(os.PathListSeparator)))
}

// Shell functions also cover common paths that skip PATH lookup. Names
// come exclusively from the fixed tool lists below, never from project files.
func buildShellFunctions() string {
	var b strings.Builder
	for _, tool := range buildTools {
		for _, dir := range []string{"/usr/bin", "/usr/local/bin", "/opt/homebrew/bin"} {
			fmt.Fprintf(&b, "function %s/%s { \"${KITCHEN_BUILD%%/*}/%s\" \"$@\"; }\n", dir, tool, tool)
		}
	}
	for _, tool := range []string{"xcodebuild", "swift", "swiftc", "clang", "clang++"} {
		fmt.Fprintf(&b, "function /Applications/Xcode.app/Contents/Developer/usr/bin/%s { \"${KITCHEN_BUILD%%/*}/%s\" \"$@\"; }\n", tool, tool)
	}
	for _, script := range strings.Fields("./gradlew ./mvnw ./build.sh ./scripts/build.sh ./node_modules/.bin/expo ./node_modules/.bin/vite ./node_modules/.bin/next ./node_modules/.bin/webpack ./node_modules/.bin/tsc") {
		fmt.Fprintf(&b, "function %s { \"$KITCHEN_BUILD\" -- %s \"$@\"; }\n", script, script)
	}
	for _, tool := range []string{"sh", "bash", "zsh", "node", "ruby", "python", "python3"} {
		fmt.Fprintf(&b, `function %s {
    case "${1:-}" in
        build.*|*/build.*|scripts/build-*|*/scripts/build-*|gradlew|*/gradlew|mvnw|*/mvnw|*/node_modules/.bin/*) "$KITCHEN_BUILD" -- %s "$@"; return ;;
    esac
`, tool, tool)
		if strings.HasPrefix(tool, "python") {
			fmt.Fprintf(&b, `    case "${1:-} ${2:-}" in
        "-m platformio"|"-m pio") shift 2; "$KITCHEN_BUILD" -- pio "$@"; return ;;
        "-m build"|"-m pip"|"-m wheel"|"setup.py "*) "$KITCHEN_BUILD" -- %s "$@"; return ;;
    esac
`, tool)
		}
		fmt.Fprintf(&b, "    command %s \"$@\"\n}\n", tool)
	}
	for _, tool := range []string{"docker", "podman", "uv"} {
		fmt.Fprintf(&b, `function %s {
    case "%s ${1:-} ${2:-}" in
        docker" build"*|docker" compose build"|podman" build"*|uv" build "*) "$KITCHEN_BUILD" -- %s "$@" ;;
        *) command %s "$@" ;;
    esac
}
`, tool, tool, tool, tool)
	}
	return b.String()
}

func (run *Run) routeBuilds(provider Provider, flags []string) []string {
	if run.Config.BuildHost == "" || run.Plan.designOnly() {
		return flags
	}
	bin := run.buildBin()
	if provider == claude {
		return append(flags, "--settings", filepath.Join(bin, "claude.json"))
	}
	env := buildEnvironment(bin, run.Config.BuildHost, run.ID)
	for _, key := range slices.Sorted(maps.Keys(env)) {
		flags = append(flags, "-c", "shell_environment_policy.set."+key+"="+toJSON(env[key]))
	}
	return flags
}

func (run *Run) buildInstructions() string {
	if run.Config.BuildHost == "" || run.Plan.designOnly() {
		return ""
	}
	return fmt.Sprintf(`
Build host: %s. Work on files here. Use ONLY the following launcher for builds, package installs, exports, bundling, compilation, and tests that can build code. Use it also for scripts, absolute tools, language modules, project-local binaries and integration checks. Never compile locally through a tool, MCP server, alternate shell or subagent. If the builder or a dependency is unavailable, report BLOCKED. Never bypass the launcher or change hosts.
From the assigned checkout run: %s [--out RELATIVE_PATH] -- sh -ec 'COMMANDS'
Each call sends HEAD, edits, non-ignored new files and assigned siblings to a NEW temporary checkout on the builder. Ignored files, local services and local environment variables are unavailable there. Combine setup, build and tests in a single call. Use relative paths and the builder's TMPDIR. Do not send secrets. Without --out the output streams here. With --out only the returned local artifact path goes to stdout. Redirect stderr locally for logs. Keep the evidence, handoff, browser, simulator interactions and screenshots here. For UI, fetch the built .app or static site, then install or serve it locally without rebuilding. Record the host and commands in your evidence.
`, run.Config.BuildHost, shellQuote(filepath.Join(run.buildBin(), "kitchen-build")))
}

func agentBuildCLI(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return errors.New("missing Kitchen build assignment")
	}
	run, err := loadRun(args[0])
	if err != nil {
		return err
	}
	if run.Config.BuildHost == "" || !validHost(run.Config.BuildHost) || run.Plan.designOnly() || run.Phase.controllerStopped() {
		return errors.New("no active remote builder for this run")
	}
	tool := args[1]
	command := args[1:]
	out := ""
	if tool == "kitchen-build" {
		flags := flag.NewFlagSet("kitchen-build", flag.ContinueOnError)
		flags.StringVar(&out, "out", "", "relative artifact to return")
		host := flags.String("host", run.Config.BuildHost, "assigned builder")
		working := flags.Bool("worktree", true, "use assigned task checkouts")
		if err := flags.Parse(args[2:]); err != nil {
			return err
		}
		if *host != run.Config.BuildHost || !*working {
			return errors.New("Kitchen tasks must build their assigned checkouts on " + run.Config.BuildHost)
		}
		command = flags.Args()
	} else if !slices.Contains(buildTools, tool) {
		return errors.New("unknown build tool")
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(run.Config.TimeoutMinutes)*time.Minute)
	defer cancel()
	ws, err := run.buildWorkspace(ctx, dir)
	if err != nil {
		return err
	}
	job := buildJob{dir: dir, host: run.Config.BuildHost, workspace: &ws, args: command, out: out, stdout: os.Stdout, stderr: os.Stderr}
	fmt.Fprintln(os.Stderr, "Kitchen build host:", job.host, "· isolated checkout, use kitchen-build --out to return an artifact")
	start := time.Now()
	err = job.execute(ctx, run.artifacts(ws.root))
	run.recordBuild(start, tool, filepath.Base(ws.root), err)
	return err
}

func (run *Run) artifacts(group string) string {
	return run.path("products-" + filepath.Base(group))
}
