package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func gitOutput(t *testing.T, args ...string) string {
	t.Helper()
	output, err := git(t.Context(), ".", args...)
	must(t, err)
	return output
}
func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	must(t, err)
	return string(data)
}
func fixture(t *testing.T, mode string) {
	t.Helper()
	for _, key := range []string{"KITCHEN_BUILD_HOST", "KITCHEN_BUILD_RUN", "KITCHEN_BUILD", "KITCHEN_SSD", "KITCHEN_ARTIFACTS", "KITCHEN_DERIVED", "KITCHEN_SWIFTPM", "ZDOTDIR", "BASH_ENV"} {
		t.Setenv(key, "")
		must(t, os.Unsetenv(key))
	}
	home := t.TempDir()
	for agent, file := range map[string]string{
		"claude": "agent.sh", "codex": "codex.py", "gh": "gh.sh",
		"herdr": "herdr.sh", "project-agent.sh": "project-agent.sh",
	} {
		must(t, os.WriteFile(filepath.Join(home, agent), []byte(read(t, "testdata/"+file)), 0700))
	}
	repo := filepath.Join(home, "repo with spaces")
	must(t, os.Mkdir(repo, 0700))
	t.Setenv("HOME", home)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_BIN_PATH", filepath.Join(home, "herdr"))
	t.Setenv("KITCHEN_STATE_DIR", filepath.Join(home, ".codex", "worktrees", "kitchen-test"))
	t.Setenv("PATH", home+":"+os.Getenv("PATH"))
	t.Setenv("MODE", mode)
	t.Setenv("TRACE", filepath.Join(home, "trace"))
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "Fixture")
	t.Setenv("GIT_COMMITTER_NAME", "Fixture")
	t.Setenv("GIT_AUTHOR_EMAIL", "fixture@example.invalid")
	t.Setenv("GIT_COMMITTER_EMAIL", "fixture@example.invalid")
	t.Chdir(repo)
	gitOutput(t, "init", "-b", "main")
	must(t, os.WriteFile("README", []byte("base"), 0644))
	gitOutput(t, "add", ".")
	gitOutput(t, "commit", "-m", "base")
	must(t, os.WriteFile("README", []byte("uncommitted"), 0644))
}
func startRun(t *testing.T, opts ...string) (*Run, error) {
	t.Helper()
	run, err := dispatchTestRun(t, opts...)
	must(t, err)
	outcome := runController(t.Context(), run)
	latest, err := loadRun(run.ID)
	must(t, err)
	if read(t, "README") != "uncommitted" || gitOutput(t, "branch", "--show-current") != "main" {
		t.Fatal("changed user's checkout")
	}
	return latest, outcome
}
func TestMixedAndFix(t *testing.T) {
	fixture(t, "fix")
	run, err := startRun(t, "--local")
	must(t, err)
	if run.Round != 1 || run.Phase != "done" || gitOutput(t, "show", run.resultBranch()+":fixed") != "corrected" {
		t.Fatal(run)
	}
	trace := read(t, os.Getenv("TRACE"))
	for _, line := range []string{"worker1 claude", "worker2 codex", "review claude", "review codex", "fix"} {
		if !strings.Contains(trace, line) {
			t.Fatal(trace)
		}
	}
	if strings.Count(trace, "review ") != 4 {
		t.Fatal(trace)
	}
	must(t, run.cleanup(t.Context(), false, false))
	if n := strings.Count(gitOutput(t, "worktree", "list", "--porcelain"), "worktree "); n != 1 {
		t.Fatal(n)
	}
}

func TestNoCommentsRoutesFindingToOwner(t *testing.T) {
	fixture(t, "comments")
	run, err := startRun(t, "--local")
	must(t, err)
	if run.Round != 1 || gitOutput(t, "show", run.resultBranch()+":bin/label") != "#!/bin/sh\necho b" {
		t.Fatal("expected one repair that preserved the shebang", run.Reports)
	}
	worker := prompts(t, run, "worker-2")
	if len(worker) != 2 || !strings.Contains(worker[1], "bin/label:2") || len(prompts(t, run, "worker-1")) != 1 {
		t.Fatal("comment finding did not reach the owner")
	}
	for _, role := range []string{"worker-1", "worker-2", "r0-review-claude", "r0-review-codex", "r1-review-claude", "r1-review-codex"} {
		turns := prompts(t, run, role)
		if len(turns) == 0 {
			t.Fatal("missing assignment", role)
		}
		for _, turn := range turns {
			if !strings.Contains(turn, noCommentsRule) {
				t.Fatal("missing comment policy", role)
			}
			if isCheck(role) && (!strings.Contains(turn, "Schema: "+reviewSchema+"\n") || !json.Valid([]byte(reviewSchema))) {
				t.Fatal("missing or invalid review schema", role)
			}
		}
	}
	var proof strings.Builder
	must(t, run.writeProof(&proof, false))
	if !strings.Contains(proof.String(), "/no-comments · kept bin/label:1 shebang") {
		t.Fatal("lost reason for keeping the directive", proof.String())
	}
}

func TestNoCommentsRequiresReview(t *testing.T) {
	fixture(t, "missing-comments")
	run, err := startRun(t, "--local", "--workers", "claude")
	if err == nil || run.Phase != phaseBlocked || !strings.Contains(run.Problem, "/no-comments") || run.Round != 0 {
		t.Fatal("accepted an unchecked diff or spent a fix", err, run.Reports)
	}
	t.Setenv("MODE", "")
	must(t, runController(t.Context(), run))
	if latest := reloaded(t, run); latest.Phase != phaseDone || latest.Round != 0 {
		t.Fatal(latest.Reports)
	}
}

func TestNoCommentsInvalidatesIncompletePasses(t *testing.T) {
	review := Check{name: reviewCheck(codex)}
	for _, audit := range []*CommentReview{
		nil, {}, {Keep: []CommentNote{}}, {Fix: []CommentNote{}},
		{Keep: []CommentNote{{"../other", 1, "license"}}, Fix: []CommentNote{}},
		{Keep: []CommentNote{{"main.go", 0, "license"}}, Fix: []CommentNote{}},
		{Keep: []CommentNote{{"main.go", 1, " "}}, Fix: []CommentNote{}},
		{Keep: []CommentNote{}, Fix: []CommentNote{{"main.go", 3, "remove narration"}}},
	} {
		report := Report{Name: review.name, Status: verdictPass, Detail: "checked diff", Comments: audit}
		if (Target{}).evidenceAvailable(review, report) {
			t.Fatal("reused an invalid review", audit)
		}
		report.applyCommentReview()
		if report.Status == verdictPass {
			t.Fatal("accepted an invalid review", audit)
		}
	}
}

func TestStops(t *testing.T) {
	for _, mode := range []string{"blocked", "skip", "error", "dialog", "corrupt", "dirty", "ui", "broken"} {
		t.Run(mode, func(t *testing.T) {
			fixture(t, mode)
			run, err := startRun(t, "--local", "--fixes", "1")
			if err == nil || run.Phase != "blocked" || gitOutput(t, "branch", "--list", run.resultBranch()) != "" {
				t.Fatalf("unexpected result: %v %+v", err, run)
			}
			if mode == "broken" && run.Round != 1 {
				t.Fatal(run)
			}
			if mode != "broken" && run.Round != 0 {
				t.Fatal("environment failure caused edit")
			}
		})
	}
}
func TestResume(t *testing.T) {
	fixture(t, "worker-error")
	run, err := startRun(t, "--local", "--test", "test -s a && test -s b")
	if err == nil || run.TaskCommits[0] == "" || run.TaskCommits[1] != "" {
		t.Fatal(run)
	}
	file, err := run.lock()
	must(t, err)
	if runController(t.Context(), run) == nil {
		t.Fatal("missing exclusive lock")
	}
	file.Close()
	t.Setenv("MODE", "")
	must(t, runController(t.Context(), run))
	trace := read(t, os.Getenv("TRACE"))
	if strings.Count(trace, "worker1") != 1 || strings.Count(trace, "worker2") != 2 || strings.Count(trace, "plan") != 0 || strings.Contains(trace, "tests") {
		t.Fatal(trace)
	}
}
func TestRealCommandCannotFalsePass(t *testing.T) {
	fixture(t, "")
	run, err := startRun(t, "--local", "--test", "exit 1")
	if err == nil || run.Phase != "blocked" || !strings.Contains(run.Problem, "override") {
		t.Fatal(run)
	}
	for _, report := range run.Reports {
		if report.Name == testsCheck {
			if info, err := os.Lstat(report.Evidence); err != nil || !info.Mode().IsRegular() {
				t.Fatal("missing command log", report)
			}
			return
		}
	}
	t.Fatal("missing test report")
}
func TestConflict(t *testing.T) {
	fixture(t, "conflict")
	run, err := startRun(t, "--local")
	must(t, err)
	if gitOutput(t, "show", run.resultBranch()+":a") != "both" {
		t.Fatal(run)
	}
}
func remote(t *testing.T) {
	path := filepath.Join(os.Getenv("HOME"), "origin.git")
	gitOutput(t, "init", "--bare", "-b", "main", path)
	gitOutput(t, "remote", "add", "origin", path)
	gitOutput(t, "push", "origin", "main")
}
func TestPublication(t *testing.T) {
	fixture(t, "")
	remote(t)
	run, err := startRun(t, "--workers", "codex")
	must(t, err)
	if run.PR == "" || !strings.HasPrefix(gitOutput(t, "ls-remote", "origin", "refs/heads/"+run.resultBranch()), run.Candidate) || len(run.Reports) != 2 {
		t.Fatal(run)
	}
	target := run.target("")
	dest, err := target.pushRepository(t.Context())
	must(t, err)
	must(t, target.publish(t.Context(), dest))
	if strings.Count(read(t, os.Getenv("TRACE")), "created") != 1 {
		t.Fatal("duplicate PR")
	}
}
func TestBaseChanged(t *testing.T) {
	fixture(t, "")
	remote(t)
	run, err := dispatchTestRun(t)
	must(t, err)
	gitOutput(t, "commit", "--allow-empty", "-m", "advanced")
	gitOutput(t, "push", "origin", "main")
	err = runController(t.Context(), run)
	must(t, err)
	latest, err := loadRun(run.ID)
	must(t, err)
	if latest.BaseUpdates != 1 || latest.Base != gitOutput(t, "rev-parse", "HEAD") || strings.Count(read(t, os.Getenv("TRACE")), "review ") != 4 {
		t.Fatal(err)
	}
}
func TestCancel(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := runCommand(ctx, ".", "sh", "-c", "sleep 30 & wait")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 4*time.Second {
		t.Fatal(err)
	}
}
func TestHerdrInteractive(t *testing.T) {
	fixture(t, "")
	run, err := startRun(t, "--local")
	must(t, err)
	if err := focusAgent(t.Context(), run.ID, "worker-2"); err == nil {
		t.Fatal("retired worker still focusable")
	}
	trace := read(t, os.Getenv("TRACE")+".herdr")
	for _, s := range []string{"workspace create", "tab create", "pane split", "--kind codex", "--kind claude", "pane close", "--dangerously-bypass-approvals-and-sandbox", "--dangerously-skip-permissions"} {
		if !strings.Contains(trace, s) {
			t.Fatalf("missing %s", s)
		}
	}
	if strings.Count(trace, "agent start ") != 5 || strings.Count(trace, "agent prompt ") != 5 || len(openPanels(run)) != 0 || strings.Count(trace, "pane close ") != 5 {
		t.Fatal(trace)
	}
	for _, panel := range openPanels(run) {
		if panel.State != "finished" {
			t.Fatal(panel)
		}
	}
}
func TestRejectOutside(t *testing.T) {
	fixture(t, "")
	t.Setenv("HERDR_ENV", "")
	if _, _, err := chefOptions(t.Context(), []string{"--local", "goal"}); err == nil || !strings.Contains(err.Error(), "Herdr") {
		t.Fatal(err)
	}
	if _, err := os.Stat(os.Getenv("TRACE") + ".herdr"); !os.IsNotExist(err) {
		t.Fatal("called Herdr outside a pane")
	}
}
func TestIdentity(t *testing.T) {
	fixture(t, "replaced")
	_, err := startRun(t, "--local")
	if err == nil || !strings.Contains(err.Error(), "identity changed") || strings.Contains(read(t, os.Getenv("TRACE")+".herdr"), "agent prompt") {
		t.Fatal(err)
	}
}
func TestInterruptHerdr(t *testing.T) {
	fixture(t, "hang")
	run, err := dispatchTestRun(t, "--local")
	must(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err = runController(ctx, run); err == nil {
		t.Fatal("cancel ignored")
	}
	if !strings.Contains(read(t, os.Getenv("TRACE")+".herdr"), "agent send-keys") {
		t.Fatal("missing interrupt")
	}
}

func createRun(ctx context.Context, config Config, request Request) (*Run, error) {
	project, err := discoverProject(ctx, ".")
	if err != nil {
		return nil, err
	}
	return project.createRun(ctx, config, request)
}
func dispatchTestRun(t *testing.T, opts ...string) (*Run, error) {
	t.Helper()
	config, _, err := chefOptions(t.Context(), opts)
	must(t, err)
	repo := gitOutput(t, "rev-parse", "--show-toplevel")
	t.Setenv("KITCHEN_SESSION", toJSON(ChefSession{Root: repo, Config: config}))
	plan := Plan{Title: "Two tasks", Acceptance: "verify both files", Tasks: []Task{{Agent: "claude", Task: "write a", Proof: reviewProof("write a")}, {Agent: "codex", Task: "write b", Proof: reviewProof("write b")}}}
	if os.Getenv("MODE") == "ui" {
		plan.Web = "open home"
	}
	return dispatch(t.Context(), strings.NewReader(toJSON(Request{"a goal with $(echo shell)", plan})))
}
func TestOrchestratorSession(t *testing.T) {
	fixture(t, "")
	run, err := dispatchTestRun(t, "--local")
	must(t, err)
	if !run.Config.Local || run.Plan == nil {
		t.Fatal("lost session policy")
	}
	must(t, runController(t.Context(), run))
	must(t, waitForResult(t.Context(), run.ID, time.Millisecond))
	data := read(t, os.Getenv("TRACE")+".herdr")
	if strings.Contains(data, "k-chef-") || strings.Contains(data, "agent focus") {
		t.Fatal("unexpected second Chef or focus change")
	}
	for _, body := range []string{"{}", `{"goal":"x","plan":{"tasks":[]}}`, `{"goal":"x","local":false}`} {
		if _, err = dispatch(t.Context(), strings.NewReader(body)); err == nil {
			t.Fatal(body)
		}
	}
}
func TestDialogRoutedToChef(t *testing.T) {
	fixture(t, "dialog")
	run, err := startRun(t, "--local")
	if err == nil || !strings.Contains(run.Problem, "Orchestrator") {
		t.Fatal(run.Problem)
	}
	data := read(t, os.Getenv("TRACE")+".herdr")
	if strings.Contains(data, "agent focus") || strings.Contains(data, "agent send-keys") || strings.Contains(data, "agent prompt") {
		t.Fatal(data)
	}
}
func TestClarification(t *testing.T) {
	fixture(t, "worker-error")
	run, err := startRun(t, "--local")
	if err == nil {
		t.Fatal("expected blocked worker")
	}
	must(t, clarify(run.ID, strings.NewReader("Use the offline fixture.")))
	next, err := loadRun(run.ID)
	must(t, err)
	if !strings.Contains(next.brief(), "Use the offline fixture.") {
		t.Fatal("missing decision")
	}
	t.Setenv("MODE", "")
	must(t, runController(t.Context(), next))
	trace := read(t, os.Getenv("TRACE"))
	if strings.Count(trace, "worker1") != 1 || strings.Count(trace, "worker2") != 2 {
		t.Fatal(trace)
	}
	if clarify(run.ID, strings.NewReader("another answer")) == nil {
		t.Fatal("accepted late clarification")
	}
}

func TestKitchenDefaults(t *testing.T) {
	fixture(t, "")
	t.Setenv("KITCHEN_STATE_DIR", "")
	t.Setenv("KITCHEN_CHEF", "")
	t.Setenv("KITCHEN_CLAUDE", "")
	t.Setenv("KITCHEN_CODEX", "")
	if got := stateDir(); got != filepath.Join(os.Getenv("HOME"), ".kitchen") {
		t.Fatal(got)
	}
	config, _, err := chefOptions(t.Context(), nil)
	must(t, err)
	if config.ChefModel != "claude-mythos-5-2" || config.ClaudeModel != "claude-opus-5-6" || config.CodexModel != "gpt-6.3-astra" {
		t.Fatalf("unexpected model defaults: %+v", config)
	}
}
