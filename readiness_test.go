package main

import (
	"context"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestManagedSimulator(t *testing.T) {
	if os.Getenv("KITCHEN_TEST_SIM") != "1" {
		t.Skip("set KITCHEN_TEST_SIM=1 on a Mac with an iOS runtime")
	}
	dir := t.TempDir()
	run := Run{dir: dir, ID: filepath.Base(dir) + "-test", Repository: Repository{Dir: dir}}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	role, cleanup, err := run.target("").prepareSimulator(ctx, dir)
	if cleanup != nil {
		defer func() { must(t, cleanup()) }()
	}
	must(t, err)
	if !strings.Contains(role, "--udid") {
		t.Fatal(role)
	}
	must(t, cleanup())
	if _, err = os.Stat(run.path("simulator.json")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func screen(t *testing.T) {
	t.Helper()
	path := os.Getenv("TRACE") + ".png"
	file, err := os.Create(path)
	must(t, err)
	must(t, png.Encode(file, image.NewRGBA(image.Rect(0, 0, 320, 480))))
	must(t, file.Close())
}
func designRun(t *testing.T, mode string) *Run {
	t.Helper()
	fixture(t, mode)
	screen(t)
	config, _, err := chefOptions(t.Context(), []string{"--local", "--figma", "--jobs", "2"})
	must(t, err)
	plan := Plan{Title: "Dependent", Acceptance: "verify", Design: "fixture UI", Web: "inspect", Tasks: []Task{
		{Agent: "codex", Task: "logic"},
		{Agent: "claude", Task: "UI", After: []int{1}, NeedsDesign: true},
	}}
	run, err := createRun(t.Context(), config, Request{"goal", plan})
	must(t, err)
	return run
}
func TestFigmaDependencyAndComparison(t *testing.T) {
	run := designRun(t, "design")
	must(t, runController(t.Context(), run))
	trace := read(t, os.Getenv("TRACE"))
	if !strings.Contains(trace, "compared") || !strings.Contains(trace, "worker2 claude") {
		t.Fatal(trace)
	}
	if strings.Count(read(t, os.Getenv("TRACE")+".herdr"), "agent start k-designer-") != 1 {
		t.Fatal("Designer session was not reused")
	}
	if _, err := run.readDesign(); err != nil {
		t.Fatal(err)
	}
}
func TestInvalidFigmaBlocksConsumer(t *testing.T) {
	run := designRun(t, "bad-design")
	if runController(t.Context(), run) == nil {
		t.Fatal("invalid design accepted")
	}
	trace := read(t, os.Getenv("TRACE"))
	if !strings.Contains(trace, "worker1") || strings.Contains(trace, "worker2") {
		t.Fatal(trace)
	}
}
func TestPlanValidation(t *testing.T) {
	run := Run{Config: Config{Workers: "mixed", MaxParallel: 1}}
	plan := Plan{Title: "title", Acceptance: "requirements", Tasks: []Task{{Agent: "claude", Task: "first"}, {Agent: "codex", Task: "second", After: []int{1}}}}
	must(t, run.setPlan(plan))
	for _, n := range []int{-1, 0, 2, 3} {
		plan.Tasks[1].After = []int{n}
		if run.setPlan(plan) == nil {
			t.Fatal(n)
		}
	}
}
func TestReuseAndCache(t *testing.T) {
	fixture(t, "fix")
	run, err := startRun(t, "--local")
	must(t, err)
	trace := read(t, os.Getenv("TRACE")+".herdr")
	if strings.Count(trace, "agent start k-worker-1-") != 1 || strings.Count(trace, "agent prompt k-worker-1-") != 2 {
		t.Fatal(trace)
	}
	check := run.target("").plannedChecks()[0]
	if report := run.target("").cachedCheck(t.Context(), check); report.Status != "PASS" {
		t.Fatal(report)
	}
	if read(t, os.Getenv("TRACE")+".herdr") != trace {
		t.Fatal("cache missed")
	}
	run.Clarifications = append(run.Clarifications, "new evidence")
	if report := run.target("").cachedCheck(t.Context(), check); report.Status != "PASS" {
		t.Fatal(report)
	}
	if read(t, os.Getenv("TRACE")+".herdr") == trace {
		t.Fatal("stale cache reused")
	}
}
func TestAbandonAndPurge(t *testing.T) {
	fixture(t, "worker-error")
	run, err := startRun(t, "--local")
	if err == nil {
		t.Fatal("worker should fail")
	}
	if run.cleanup(t.Context(), false, false) == nil {
		t.Fatal("discard should be explicit")
	}
	must(t, run.cleanup(t.Context(), true, true))
	if _, err = os.Stat(run.dir); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if strings.Count(gitOutput(t, "worktree", "list"), "\n") != 0 || read(t, "README") != "uncommitted" {
		t.Fatal("cleanup changed unrelated work")
	}
}
func TestBuildArchive(t *testing.T) {
	fixture(t, "build")
	run, err := dispatchTestRun(t, "--local")
	must(t, err)
	dest := t.TempDir()
	build := Build{Checkouts: []Checkout{committed(run.Dir)}, Command: []string{"sh", "-c", "cp README \"$1\"", "sh", "a 'file"}, Out: "a 'file"}
	must(t, build.run(t.Context(), dest, nil, os.Stderr))
	if read(t, filepath.Join(dest, "a 'file")) != "base" {
		t.Fatal("not the committed version")
	}
	for _, bad := range []string{"../outside", "/tmp/test", "-T", "."} {
		build.Out = bad
		if build.run(t.Context(), dest, nil, os.Stderr) == nil {
			t.Fatal(bad)
		}
	}
	build.Out = ""
	build.Checkouts = append(build.Checkouts, committed(run.Dir))
	if build.run(t.Context(), dest, nil, os.Stderr) == nil {
		t.Fatal("accepted two inputs with one name")
	}
	if validHost("-oProxyCommand=unexpected") {
		t.Fatal("invalid host accepted")
	}
}

func TestBuildSendsWorktreeAndSiblings(t *testing.T) {
	fixture(t, "build")
	repo := gitOutput(t, "rev-parse", "--show-toplevel")
	sibling := filepath.Join(filepath.Dir(repo), "sibling")
	must(t, os.Mkdir(sibling, 0700))
	must(t, os.WriteFile(filepath.Join(sibling, "contract"), []byte("contract"), 0600))
	for _, args := range [][]string{{"init", "-b", "main"}, {"add", "."}, {"commit", "-m", "contract"}} {
		_, err := git(t.Context(), sibling, args...)
		must(t, err)
	}
	must(t, os.WriteFile("new", []byte("untracked"), 0600))
	must(t, os.WriteFile(".gitignore", []byte("ignored\n"), 0600))
	must(t, os.WriteFile("ignored", []byte("local"), 0600))
	seen := filepath.Join(t.TempDir(), "seen")
	command := []string{"--", "sh", "-c", `test ! -e ignored && cat README new ../sibling/contract > "$1"`, "sh", seen}
	if buildCLI(t.Context(), append([]string{"--host="}, command...)) == nil {
		t.Fatal("sent uncommitted changes without --worktree")
	}
	must(t, buildCLI(t.Context(), append([]string{"--host=", "--worktree", "--siblings"}, command...)))
	if read(t, seen) != "uncommitted"+"untracked"+"contract" {
		t.Fatal(read(t, seen))
	}
	if gitOutput(t, "diff", "--cached", "--name-only") != "" || read(t, "README") != "uncommitted" {
		t.Fatal("changed the user's checkout")
	}
}

func TestBuilderRunsTestsAndInstructsAgents(t *testing.T) {
	fixture(t, "")
	must(t, os.WriteFile(filepath.Join(os.Getenv("HOME"), "ssh"), []byte("#!/bin/sh\necho ssh >> \"$TRACE.ssh\"\nfor command; do :; done\nexec /bin/sh -c \"$command\"\n"), 0700))
	run, err := startRun(t, "--local", "--build-host", "builder", "--test", `test -s a && test -s b && case "$PWD" in */kitchen-build.*) ;; *) exit 1;; esac`)
	must(t, err)
	if run.Phase != "done" || read(t, os.Getenv("TRACE")+".ssh") == "" {
		t.Fatal(run)
	}
	assignment := func(role string) string {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(run.dir, "*-"+role+"-*.md"))
		must(t, err)
		if len(files) == 0 {
			t.Fatal(role)
		}
		return read(t, files[0])
	}
	if !strings.Contains(assignment("worker-1"), "build --host 'builder' --worktree -- COMMAND") || !strings.Contains(assignment("r0-review-codex"), "build --host 'builder' -- COMMAND") {
		t.Fatal("agents not sent to the builder")
	}
	project := &Run{Config: Config{BuildHost: "builder"}, Repositories: make([]Repository, 2)}
	if rules, err := project.builderRules(false); err != nil || !strings.Contains(rules, "build --host 'builder' --siblings -- COMMAND") {
		t.Fatal(rules, err)
	}
	if rules, err := (&Run{}).builderRules(true); err != nil || rules != "" {
		t.Fatal(rules, err)
	}
}

func TestVisualCorrection(t *testing.T) {
	run := designRun(t, "visual-fix")
	must(t, runController(t.Context(), run))
	trace := read(t, os.Getenv("TRACE")+".herdr")
	if strings.Count(trace, "agent prompt k-worker-2-") != 2 || strings.Count(trace, "agent start k-worker-2-") != 1 ||
		strings.Count(read(t, os.Getenv("TRACE")), "compared") != 2 {
		t.Fatal(trace)
	}
}

func TestTruncatedScreenshot(t *testing.T) {
	fixture(t, "screen")
	screen(t)
	path := os.Getenv("TRACE") + ".png"
	must(t, os.Truncate(path, 42))
	if len(screenshots(filepath.Dir(path))) != 0 {
		t.Fatal("accepted truncated screenshot")
	}
}

func TestExpoNativeCache(t *testing.T) {
	fixture(t, "expo")
	run, err := dispatchTestRun(t, "--local")
	must(t, err)
	run.Config.BuildHost = ""
	must(t, os.WriteFile("package-lock.json", []byte("{}"), 0600))
	gitOutput(t, "add", "package-lock.json")
	gitOutput(t, "commit", "-m", "lockfile")
	for tool, script := range map[string]string{
		"npm": `if [ "$1" = --version ]; then echo 11; exit; fi
test "$1" = ci
mkdir -p node_modules/.bin
printf '#!/bin/sh\nmkdir -p ios/Demo.xcworkspace\n' > node_modules/.bin/expo
chmod +x node_modules/.bin/expo`,
		"pod":  `if [ "$1" = --version ]; then echo 1; else test "$1" = install; fi`,
		"node": `echo 'v24'`,
		"xcodebuild": `if [ "$1" = -version ]; then echo "Xcode 27"; exit; fi
test -d ios/Demo.xcworkspace
while [ "$#" -gt 0 ]; do
 case "$1" in
 -derivedDataPath) test -d "$2"; echo "$2" >> "$TRACE.derived";;
 BUILD_DIR=*) build=$(printf "%s" "$1" | cut -d= -f2);;
 esac
 shift
done
app="$build/Release-iphonesimulator/Demo.app"
mkdir -p "$app"
echo "$FP" > "$app/Info.plist"`,
		"npx": `case "$2" in
 @expo/fingerprint@*) if [ "$FP" = empty ]; then echo '{"hash":"a","sources":[]}'; exit; fi; printf '{"hash":"%s","sources":[{}]}\n' "$FP";;
 @expo/repack-app@*)
  while [ "$#" -gt 0 ]; do
   case "$1" in
    --source-app) source_app=$2;;
    -o) out=$2;;
   esac
   shift
  done
  cp -R "$source_app" "$out"
  cat README > "$out/bundle";;
 *) exit 1;;
esac`,
	} {
		must(t, os.WriteFile(filepath.Join(os.Getenv("HOME"), tool), []byte("#!/bin/sh\nset -eu\n"+script+"\n"), 0700))
	}
	for i, fingerprint := range []string{"a", "a", "b"} {
		t.Setenv("FP", fingerprint)
		content := strings.Repeat("update", i+1)
		must(t, os.WriteFile("README", []byte(content), 0600))
		gitOutput(t, "add", "README")
		gitOutput(t, "commit", "-m", "change")
		app, err := run.target("").expoSimulatorApp(t.Context(), run.Dir)
		must(t, err)
		if read(t, filepath.Join(app, "Info.plist")) != fingerprint+"\n" || read(t, filepath.Join(app, "bundle")) != content {
			t.Fatal("stale app")
		}
	}
	t.Setenv("FP", "empty")
	if _, err := run.target("").expoSimulatorApp(t.Context(), run.Dir); err == nil || !strings.Contains(err.Error(), "fingerprint") {
		t.Fatal("invalid fingerprint accepted", err)
	}
	builds := strings.Fields(read(t, os.Getenv("TRACE")+".derived"))
	if len(builds) != 2 || builds[0] != builds[1] || !strings.HasPrefix(builds[0], os.Getenv("HOME")+"/Library/Caches/Kitchen/") {
		t.Fatal(builds)
	}
}
