package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The generated launcher re-enters this executable, just as it does when
// installed. The child processes only need the build subcommands.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && (os.Args[1] == "_build" || os.Args[1] == "build") {
		main()
		return
	}
	os.Exit(m.Run())
}

func TestChefBuildHost(t *testing.T) {
	fixture(t, "")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Setenv("KITCHEN_WATCH_KEY", "")
	builder := fakeBuilder(t)
	gitOutput(t, "restore", "README")
	must(t, os.WriteFile("untracked", []byte("private"), 0600))
	must(t, os.WriteFile(filepath.Join(builder, "xcodebuild"), []byte(`#!/bin/sh
set -eu
test "$BUILDER" = fixture
test "$(cat README)" = base
test ! -e untracked
echo "built on $BUILDER"
`), 0700))
	exe, err := os.Executable()
	must(t, err)
	t.Setenv("KITCHEN_CLI", exe)
	settings, err := chefHooks(exe, "fixture")
	must(t, err)
	var config struct{ Env map[string]string }
	must(t, json.Unmarshal([]byte(settings), &config))
	for key, value := range config.Env {
		t.Setenv(key, value)
	}
	// A second Chef uses the same tools with a different session host.
	_, err = chefHooks(exe, "other")
	must(t, err)
	cmd := exec.CommandContext(t.Context(), "/bin/bash", "-ec", `test "$KITCHEN_BUILD_HOST" = fixture; /usr/bin/xcodebuild build`)
	output, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "built on fixture") {
		t.Fatalf("%s %v", output, err)
	}
	leaveChefBuildShell()
	if strings.Contains(os.Getenv("PATH"), chefBuildBin()) || os.Getenv("BASH_ENV") != "" || os.Getenv("ZDOTDIR") != "" || os.Getenv("KITCHEN_BUILD") != "" {
		t.Fatal("Chef tools leaked to controller")
	}
}

func TestAgentBuildLaunchers(t *testing.T) {
	fixture(t, "")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	builder := fakeBuilder(t)
	run, err := dispatchTestRun(t, "--local", "--build-host", "fixture")
	must(t, err)
	must(t, run.installBuildTools())
	must(t, run.installBuildTools())
	dir, err := run.target("").newTree(t.Context(), "worker-1", run.Base)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(dir, "uncommitted"), []byte("in progress"), 0600))
	exe, err := os.Executable()
	must(t, err)
	t.Setenv("FIXTURE_CLI", exe)
	for _, tool := range []string{"xcodebuild", "pio", "npm", "swift", "go", "node"} {
		script := `#!/bin/sh
set -eu
test "$BUILDER" = fixture
test "$(cat uncommitted)" = "in progress"
echo "${0##*/} $*"
`
		must(t, os.WriteFile(filepath.Join(builder, tool), []byte(script), 0700))
	}
	// Each generated entry point dispatches to the SSH fixture.
	bin := run.buildBin()
	for _, shell := range []string{"/bin/zsh", "/bin/bash"} {
		if _, err := os.Stat(shell); os.IsNotExist(err) {
			continue
		}
		cmd := exec.CommandContext(t.Context(), shell, "-ec", `
test "$KITCHEN_BUILD_HOST" = fixture
xcodebuild -version
/usr/bin/xcodebuild build
python3 -m platformio run
npm run build
node scripts/build.js
"$FIXTURE_CLI" build --worktree -- sh -ec 'test "$BUILDER" = fixture && test -s uncommitted && echo pinned'
if "$FIXTURE_CLI" build --host= -- true; then exit 82; fi
swift build
go test ./...
product=$(kitchen-build --out result -- sh -ec 'test "$BUILDER" = fixture; cp uncommitted result')
test "$(cat "$product")" = "in progress"
echo returned
`)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "BASH_ENV="+filepath.Join(bin, "init.sh"), "ZDOTDIR="+bin, "KITCHEN_BUILD_HOST=wrong")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", shell, err, output)
		}
		for _, s := range []string{"xcodebuild -version", "xcodebuild build", "pio run", "npm run build", "node scripts/build.js", "pinned", "swift build", "go test ./...", "returned"} {
			if !strings.Contains(string(output), s) {
				t.Fatalf("%s: missing %q in %s", shell, s, output)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "result")); !os.IsNotExist(err) {
		t.Fatal("artifact overwrote task tree")
	}
	data := read(t, run.path("builds.jsonl"))
	if strings.Contains(data, "cp uncommitted") || !strings.Contains(data, `"host":"fixture"`) || strings.Contains(data, `"success":false`) {
		t.Fatal(data)
	}
	must(t, os.WriteFile(filepath.Join(builder, "offline"), nil, 0600))
	cmd := exec.CommandContext(t.Context(), filepath.Join(bin, "kitchen-build"), "--host=", "--", "true")
	cmd.Dir = dir
	if err := cmd.Run(); err == nil {
		t.Fatal("host override accepted")
	}
	cmd = exec.CommandContext(t.Context(), filepath.Join(bin, "kitchen-build"), "--", "true")
	cmd.Dir = dir
	if err := cmd.Run(); err == nil {
		t.Fatal("offline succeeded")
	}
	if !strings.Contains(read(t, run.path("builds.jsonl")), `"success":false`) {
		t.Fatal("missing failure")
	}
	must(t, run.removeTreeGroup(t.Context(), dir, true))
	if _, err := os.Stat(run.artifacts(dir)); !os.IsNotExist(err) {
		t.Fatal("orphan build artifacts")
	}
}

func TestAllAgentRolesUseRunHost(t *testing.T) {
	fixture(t, "fix")
	run, err := startRun(t, "--local", "--build-host", "fixture")
	must(t, err)
	paths, err := filepath.Glob(run.path("*.md"))
	must(t, err)
	if len(paths) < 6 {
		t.Fatal(paths)
	}
	for _, path := range paths {
		prompt := read(t, path)
		if strings.Contains(prompt, "Disposable build directory:") {
			t.Fatal("remote agent was given a local build directory")
		}
		if !strings.Contains(prompt, "Build host: fixture") || !strings.Contains(prompt, filepath.Join(run.buildBin(), "kitchen-build")) {
			t.Fatal("missing build policy", path)
		}
	}
	for _, line := range strings.Split(read(t, os.Getenv("TRACE")+".herdr"), "\n") {
		if !strings.HasPrefix(line, "agent start ") {
			continue
		}
		if !strings.Contains(line, run.buildBin()) || !strings.Contains(line, "--dangerously-") {
			t.Fatal(line)
		}
		if strings.Contains(line, "--kind codex") && (!strings.Contains(line, "set.BASH_ENV") || !strings.Contains(line, "set.ZDOTDIR")) {
			t.Fatal(line)
		}
		if strings.Contains(line, "--kind claude") && !strings.Contains(line, "--settings") {
			t.Fatal(line)
		}
	}
	var settings struct {
		Env map[string]string `json:"env"`
	}
	must(t, json.Unmarshal([]byte(read(t, filepath.Join(run.buildBin(), "claude.json"))), &settings))
	if !strings.HasPrefix(settings.Env["PATH"], run.buildBin()+":") || settings.Env["KITCHEN_BUILD_HOST"] != "fixture" {
		t.Fatal("Claude environment")
	}
	run.Config.BuildHost = ""
	if run.buildInstructions() != "" || len(run.routeBuilds(codex, nil)) != 0 {
		t.Fatal("changed local run")
	}
}
