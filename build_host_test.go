package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fakeBuilder(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("FAKE_BUILDER", root)
	must(t, os.WriteFile(filepath.Join(root, "hostname"), []byte("#!/bin/sh\necho fake-builder\n"), 0700))
	script := `#!/bin/sh
set -eu
for arg in "$@"; do last="$arg"; done
echo ssh >> "$FAKE_BUILDER/calls"
if test -e "$FAKE_BUILDER/offline"; then echo offline >&2; exit 255; fi
case "$last" in "zsh -lc "*) ;; *) exit 91;; esac
export HOME="$FAKE_BUILDER" TMPDIR="$FAKE_BUILDER" BUILDER=fixture
export PATH="$HOME:/usr/bin:/bin:/usr/sbin:/sbin"
unset KITCHEN_BUILD_HOST KITCHEN_STATE_DIR BASH_ENV ZDOTDIR
exec /bin/sh -c "exec /bin/sh -c ${last#zsh -lc }"
`
	must(t, os.WriteFile(filepath.Join(os.Getenv("HOME"), "ssh"), []byte(script), 0700))
	return root
}

func TestWorktreeBuildAndFailure(t *testing.T) {
	fixture(t, "")
	builder := fakeBuilder(t)
	t.Setenv("KITCHEN_BUILD_HOST", "fixture")
	parentCommit := gitOutput(t, "rev-parse", "HEAD")
	must(t, os.WriteFile("deleted", []byte("before deletion"), 0600))
	gitOutput(t, "add", "deleted")
	gitOutput(t, "commit", "-m", "track file")
	must(t, os.Remove("deleted"))
	gitOutput(t, "remote", "add", "origin", "example.invalid/repo")
	originalHead := gitOutput(t, "rev-parse", "HEAD")
	must(t, os.WriteFile(".gitignore", []byte("ignored\n"), 0600))
	must(t, os.WriteFile("ignored", []byte("not sent"), 0600))
	must(t, os.WriteFile("new 'script", []byte("#!/bin/sh\necho added\n"), 0700))
	must(t, os.Symlink("README", "link"))
	gitOutput(t, "add", "README")
	must(t, os.WriteFile("README", []byte("latest"), 0600))
	originalIndex := gitOutput(t, "write-tree")
	if err := buildCLI(t.Context(), []string{"--", "true"}); err == nil {
		t.Fatal("unexpected dirty default")
	}
	command := `set -eu
test "$BUILDER" = fixture
test "$(git rev-parse HEAD)" = "$1"
test "$(git show HEAD:README)" = base
test "$(git show HEAD:deleted)" = "before deletion"
test ! -e deleted
test "$(git rev-list --count HEAD)" = 1
if git cat-file -e "$3" 2>/dev/null; then exit 1; fi
git diff --cached --exit-code
test "$(cat link)" = latest
test "$("./new 'script")" = added
test ! -e ignored
test -z "$(git remote)"
echo "$2" > "product file"
`
	must(t, buildCLI(t.Context(), []string{"--worktree", "--out", "product file", "--", "sh", "-c", command, "job", originalHead, "a 'quoted' & value", parentCommit}))
	files, err := filepath.Glob(filepath.Join(stateDir(), "artifacts", "*", "product file"))
	must(t, err)
	if len(files) != 1 || read(t, files[0]) != "a 'quoted' & value\n" {
		t.Fatal(files)
	}
	if gitOutput(t, "write-tree") != originalIndex || gitOutput(t, "rev-parse", "HEAD") != originalHead || read(t, "README") != "latest" {
		t.Fatal("source mutated")
	}
	must(t, os.WriteFile(filepath.Join(builder, "offline"), nil, 0600))
	marker := filepath.Join(builder, "should-not-run")
	err = buildCLI(t.Context(), []string{"--worktree", "--", "touch", marker})
	if err == nil || !strings.Contains(err.Error(), "exit status 255") {
		t.Fatal(err)
	}
	if _, err = os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("local fallback")
	}
	for _, p := range []string{"artifact-*.tar", "snapshot-*"} {
		files, err = filepath.Glob(filepath.Join(stateDir(), p))
		must(t, err)
		if len(files) != 0 {
			t.Fatal(files)
		}
	}
}

func TestRequiredCommandUsesAssignedBuilder(t *testing.T) {
	project := projectFixture(t, "project-chain", false)
	builder := fakeBuilder(t)
	plan := projectPlan()
	run := projectRun(t, project, plan, "--local", "--build-host", "fixture", "--test", `set -eu
test "$BUILDER" = fixture
test "$(cat ../one/README)" = one
test "$(cat '../two words/README')" = 'two words'
test "$(cat ../zeta/README)" = zeta
test ! -e ../notes
test -z "$(git status --porcelain)"
echo "$BUILDER:$(git rev-parse HEAD)"
`)
	target := run.target("two words")
	dir, err := target.newTree(t.Context(), "tests", target.Base)
	must(t, err)
	group := filepath.Dir(dir)
	heads := make(map[string]string)
	for _, r := range run.targets() {
		heads[r.Name] = r.Base
	}
	must(t, run.placeSiblings(t.Context(), group, target.Name, heads))
	log, err := target.runTestCommand(t.Context(), dir)
	must(t, err)
	if !strings.Contains(read(t, log), "fixture:"+target.Base) {
		t.Fatal(read(t, log))
	}
	workspace, err := run.buildWorkspace(t.Context(), group)
	must(t, err)
	var stream bytes.Buffer
	job := buildJob{dir: group, host: "fixture", workspace: &workspace, args: []string{"sh", "-ec", `test ! -e .git; cat 'two words/README'`}, stdout: &stream, stderr: &stream}
	must(t, job.run(t.Context()))
	if stream.String() != "two words" {
		t.Fatal(stream.String())
	}
	if _, err := run.buildWorkspace(t.Context(), project.Root); err == nil {
		t.Fatal("accepted working copies")
	}
	t.Setenv("BUILD_TOKEN", "private-environment-value")
	run.Config.TestCommand = "echo report $BUILD_TOKEN >&2;exit 27"
	log, err = target.runTestCommand(t.Context(), dir)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 27 || !strings.Contains(read(t, log), "report private-environment-value") {
		t.Fatal(err, read(t, log))
	}
	records := read(t, run.path("builds.jsonl"))
	for _, private := range []string{"echo report", "BUILD_TOKEN", "private-environment-value"} {
		if strings.Contains(records, private) {
			t.Fatal("build metadata includes command or output")
		}
	}
	must(t, os.WriteFile(filepath.Join(builder, "offline"), nil, 0600))
	run.Config.TestCommand = "true"
	log, err = target.runTestCommand(t.Context(), dir)
	if err == nil || !strings.Contains(read(t, log), "offline") {
		t.Fatal("ran offline", err)
	}
	must(t, run.removeTreeGroup(t.Context(), group, false))
	checkOriginals(t, project, run)
}

func TestBuilderWaitIsCancellable(t *testing.T) {
	fixture(t, "")
	builder := fakeBuilder(t)
	must(t, os.MkdirAll(stateDir(), 0700))
	lock, err := acquireLock(t.Context(), "builder-fixture")
	must(t, err)
	defer lock.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err = buildCLI(ctx, []string{"--host", "fixture", "--worktree", "--", "true"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(builder, "calls")); !os.IsNotExist(err) {
		t.Fatal("ran without lock")
	}
}

func TestBuildStreamsShareOneWriter(t *testing.T) {
	ctx := t.Context()
	var output bytes.Buffer
	job := buildJob{stdout: &output, stderr: &output}
	source := newProcess(ctx, ".", "sh", "-c", "echo source >&2; echo payload")
	builder := newProcess(ctx, ".", "sh", "-c", "cat; echo builder >&2")
	builder.Stdout, builder.Stderr = job.stdout, job.stderr
	must(t, job.streamBuild(ctx, source, builder))
	if output.String() != "payload\nbuilder\nsource\n" {
		t.Fatal(output.String())
	}
}
