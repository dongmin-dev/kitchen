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
		{Agent: "codex", Task: "logic", Proof: reviewProof("logic")},
		{Agent: "claude", Task: "UI", Proof: reviewProof("UI"), After: []int{1}, NeedsDesign: true},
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
	plan := Plan{Title: "title", Acceptance: "requirements", Tasks: []Task{{Agent: "claude", Task: "first", Proof: reviewProof("first")}, {Agent: "codex", Task: "second", Proof: reviewProof("second"), After: []int{1}}}}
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
	job := buildJob{dir: run.Dir, args: []string{"sh", "-c", "cp README \"$1\"", "sh", "a 'file"}, artifactPath: "a 'file", destinationDir: dest, stderr: os.Stderr}
	must(t, job.run(t.Context()))
	if read(t, filepath.Join(dest, "a 'file")) != "base" {
		t.Fatal("not the committed version")
	}
	for _, bad := range []string{"../outside", "/tmp/test", "-T", "."} {
		job.args = []string{"true"}
		job.artifactPath = bad
		if job.run(t.Context()) == nil {
			t.Fatal(bad)
		}
	}
	if validHost("-oProxyCommand=unexpected") {
		t.Fatal("invalid host accepted")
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
	t.Run("local", func(t *testing.T) { testExpoCache(t, "") })
	t.Run("ssh", func(t *testing.T) { testExpoCache(t, "fixture") })
}
func testExpoCache(t *testing.T, host string) {
	fixture(t, "expo")
	run, err := dispatchTestRun(t, "--local")
	must(t, err)
	run.Config.BuildHost = host
	tools := os.Getenv("HOME")
	if host != "" {
		tools = fakeBuilder(t)
	}
	must(t, os.WriteFile("package-lock.json", []byte("{}"), 0600))
	gitOutput(t, "add", "package-lock.json")
	gitOutput(t, "commit", "-m", "lockfile")
	for tool, script := range map[string]string{
		"npm": `if [ "$1" = --version ]; then echo 11; exit; fi
test "$1" = ci
mkdir -p node_modules/.bin
printf '#!/bin/sh\nmkdir -p ios/Demo.xcworkspace\n' > node_modules/.bin/expo
chmod +x node_modules/.bin/expo`,
		"pod": `if [ "$1" = --version ]; then echo 1; else test "$1" = install; fi`,
		"node": `if [ "$1" = --version ]; then echo v24; exit; fi
test "$1" = -e
cat >/dev/null
if [ "$FP" = empty ]; then exit 1; fi
echo "$FP"`,
		"xcodebuild": `if [ "$1" = -version ]; then echo "Xcode $XCODE_VERSION"; exit; fi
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
echo "$XCODE_VERSION $FP" > "$app/Info.plist"`,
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
		if host != "" {
			must(t, os.WriteFile(filepath.Join(os.Getenv("HOME"), tool), []byte("#!/bin/sh\necho local >> \"$TRACE.local\"; exit 89\n"), 0700))
		}
		must(t, os.WriteFile(filepath.Join(tools, tool), []byte("#!/bin/sh\nset -eu\n"+script+"\n"), 0700))
	}
	updates := []struct{ xcode, fingerprint string }{
		{"27.2", "a"}, {"27.2", "a"}, {"27.2", "b"}, {"27.3", "b"},
	}
	for i, update := range updates {
		t.Setenv("XCODE_VERSION", update.xcode)
		t.Setenv("FP", update.fingerprint)
		content := strings.Repeat("update", i+1)
		must(t, os.WriteFile("README", []byte(content), 0600))
		gitOutput(t, "add", "README")
		gitOutput(t, "commit", "-m", "change")
		app, err := run.target("").expoSimulatorApp(t.Context(), run.Dir)
		must(t, err)
		if read(t, filepath.Join(app, "Info.plist")) != update.xcode+" "+update.fingerprint+"\n" || read(t, filepath.Join(app, "bundle")) != content {
			t.Fatalf("stale app for Xcode %s and fingerprint %s", update.xcode, update.fingerprint)
		}
	}
	t.Setenv("FP", "empty")
	if _, err := run.target("").expoSimulatorApp(t.Context(), run.Dir); err == nil {
		t.Fatal("invalid fingerprint accepted")
	}
	logs, err := filepath.Glob(run.path("expo-*.log"))
	must(t, err)
	var combined strings.Builder
	for _, path := range logs {
		combined.WriteString(read(t, path))
	}
	if strings.Count(combined.String(), "Expo native cache hit") != 1 || !strings.Contains(combined.String(), "invalid Expo fingerprint") {
		t.Fatalf("missing cache or fingerprint evidence: %s", combined.String())
	}
	builds := strings.Fields(read(t, os.Getenv("TRACE")+".derived"))
	if _, err := os.Stat(os.Getenv("TRACE") + ".local"); !os.IsNotExist(err) {
		t.Fatal("Expo step escaped SSH builder")
	}
	if host != "" && strings.Count(read(t, filepath.Join(tools, "calls")), "ssh") != len(updates)+1 {
		t.Fatal("expected one SSH command per app")
	}
	if len(builds) != 3 || builds[0] != builds[1] || builds[1] == builds[2] || !strings.HasPrefix(builds[0], tools+"/Library/Caches/Kitchen/") {
		t.Fatal(builds)
	}
}

func TestCloseDeviceSessionAfterSimulatorDisappears(t *testing.T) {
	fixture(t, "")
	home := os.Getenv("HOME")
	run := Run{ID: "fixture", dir: t.TempDir(), Repository: Repository{Dir: home}}
	device := Device{Name: "Kitchen-fixture", UDID: "owned"}
	must(t, saveJSON(run.path("simulator.json"), device))
	must(t, os.MkdirAll(filepath.Join(home, ".agent-device", "sessions", run.ID), 0700))
	must(t, os.WriteFile(filepath.Join(home, "xcrun"), []byte(`#!/bin/sh
set -eu
test "$*" = "simctl list devices --json"
echo '{"devices":{}}'
`), 0700))
	must(t, os.WriteFile(filepath.Join(home, "agent-device"), []byte(`#!/bin/sh
set -eu
if [ "$*" = "session list" ]; then
  echo '{"sessions":[{"Name":"fixture","device_udid":"other"},{"Name":"other","device_udid":"owned"},{"Name":"fixture","device_udid":"owned"}]}'
else
  echo "$*" >> "$TRACE"
fi
`), 0700))
	must(t, run.removeSimulator(t.Context()))
	must(t, run.removeSimulator(t.Context()))
	if closed := read(t, os.Getenv("TRACE")); closed != "close --session fixture --udid owned\n" {
		t.Fatal(closed)
	}
}
